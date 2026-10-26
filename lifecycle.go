package magalucloud

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"gitlab.com/gitlab-org/fleeting/fleeting/provider"

	"gitlab.com/codeinloop/fleeting-plugin-magalucloud/internal/mgcclient"
	"gitlab.com/codeinloop/fleeting-plugin-magalucloud/internal/state"
)

// maxInitLogLines is the most boot log lines logged on a creation timeout
// (REQ-009, D-055).
const maxInitLogLines = 50

// Redaction windows (D-055, D-057, D-060): a boot log line, or an
// asynchronous error text, that contains a window of this many bytes of the
// matching secret is replaced as a whole.
const (
	// minUserDataFragment applies to each trimmed line of the decoded
	// user_data (D-055, D-057).
	minUserDataFragment = 8
	// minUserDataBase64Fragment applies to the base64 user_data (D-060).
	minUserDataBase64Fragment = 16
	// minAPIKeyFragment applies to the API key (D-060).
	minAPIKeyFragment = 12
)

// publicIPWindow is the most the created_at of a leaked public IP may differ
// from the created_at of its VM for the IP to be deleted (D-059).
const publicIPWindow = 10 * time.Minute

// reissueBackoff is the shortest time between two deletes of the same
// self-deleted VM (D-061).
const reissueBackoff = 60 * time.Second

// creationPause is how long new creations stay paused after a creation
// failure. It is fixed on purpose and not configurable: Magalu reports an
// exhausted tenant quota as a generic creation error, so without a pause the
// plugin would create, fail and delete a VM on every request of the runner.
const creationPause = time.Minute

// errCreationsPaused is returned by Increase while creations are paused.
var errCreationsPaused = errors.New("creations are paused")

// pendingIP is a public IPv4 to check once its VM is gone (D-023, D-059).
type pendingIP struct {
	address string
	// vmCreatedAt is the created_at of the VM; zero when unknown.
	vmCreatedAt time.Time
}

// tracker is the plugin's memory of its own actions (D-024 rule 2, D-023).
// It records what the plugin did, never a VM's previous state (CON-006,
// D-007). It lives only in memory and is lost when the manager restarts.
type tracker struct {
	mu sync.Mutex
	// selfDeleted maps the IDs of the VMs the plugin deleted on its own
	// after a creation error or timeout (D-024 rules 2, 3 and 5) to the time
	// of the last delete attempt, which paces the re-issues (D-061).
	selfDeleted map[string]time.Time
	// pendingIPs maps a deleted VM's ID to its public IPv4 and creation
	// time, checked once the VM is no longer listed (D-023, D-054, D-059).
	pendingIPs map[string]pendingIP
	// pausedUntil is when new creations may start again after the last
	// creation failure; zero when none failed.
	pausedUntil time.Time
}

// pauseCreations starts, or restarts, the creation pause at now and returns
// when it ends. A restart never shortens a pause: Update reads its clock
// before its loop, so its now may be earlier than that of a failure an
// Increase recorded in the meantime.
func (t *tracker) pauseCreations(now time.Time) time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	if until := now.Add(creationPause); until.After(t.pausedUntil) {
		t.pausedUntil = until
	}
	return t.pausedUntil
}

// creationPauseLeft returns how long creations stay paused at now, 0 when
// they are not paused.
func (t *tracker) creationPauseLeft(now time.Time) time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	return max(t.pausedUntil.Sub(now), 0)
}

func newTracker() *tracker {
	return &tracker{selfDeleted: map[string]time.Time{}, pendingIPs: map[string]pendingIP{}}
}

func (t *tracker) isSelfDeleted(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, ok := t.selfDeleted[id]
	return ok
}

// addSelfDeleted puts a VM in the self-deletion set with the time of its
// first delete attempt (D-024, D-061).
func (t *tracker) addSelfDeleted(id string, at time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.selfDeleted[id] = at
}

// reissueDue reports whether the delete of a self-deleted VM may be re-issued
// at now, at least reissueBackoff after the last attempt, and if so records
// now as the last attempt (D-061).
func (t *tracker) reissueDue(id string, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	last, ok := t.selfDeleted[id]
	if !ok || now.Sub(last) < reissueBackoff {
		return false
	}
	t.selfDeleted[id] = now
	return true
}

// pruneSelfDeleted drops the entries whose VM is no longer listed (D-024).
func (t *tracker) pruneSelfDeleted(listed map[string]struct{}) {
	t.mu.Lock()
	defer t.mu.Unlock()
	maps.DeleteFunc(t.selfDeleted, func(id string, _ time.Time) bool {
		_, ok := listed[id]
		return !ok
	})
}

// recordIP remembers the public IPv4 and the created_at of a VM being
// deleted (D-023, D-059). A VM without a public IPv4 records nothing and
// keeps any earlier entry.
func (t *tracker) recordIP(inst *mgcclient.Instance) {
	if inst.PublicIPv4 == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pendingIPs[inst.ID] = pendingIP{address: inst.PublicIPv4, vmCreatedAt: inst.CreatedAt}
}

func (t *tracker) dropIP(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.pendingIPs, id)
}

// gonePendingIPs returns the pending entries whose VM is no longer listed.
func (t *tracker) gonePendingIPs(listed map[string]struct{}) map[string]pendingIP {
	t.mu.Lock()
	defer t.mu.Unlock()
	gone := map[string]pendingIP{}
	for id, p := range t.pendingIPs {
		if _, ok := listed[id]; !ok {
			gone[id] = p
		}
	}
	return gone
}

// clock returns the current time from the injected clock, if any.
func (g *InstanceGroup) clock() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now()
}

// Update lists the VMs of the group and reports the D-024 state of each one
// by its UUID (REQ-006, REQ-015, D-024), never timeout (D-058). It acts on
// the mapping: a creation error is logged with its redacted error slug and
// message (REQ-010, D-032, D-060), a creation timeout with the redacted tail
// of the boot log (REQ-009, D-055, D-057, D-060), and both are deleted with
// their public IP and kept in the self-deletion set, whose deletes are
// re-issued while no delete is in progress (D-024 rule 2).
//
// A listing error is returned before fn is called for any VM, so the runner
// does not count it as a missed update (D-044). A failed delete is logged and
// never stops the rest of the Update (REL-004). Every Update logs the group
// inventory at info level (CST-003) and checks the public IPs left behind by
// deleted VMs (D-023, D-054). Only members of the group are seen (SEC-003).
func (g *InstanceGroup) Update(ctx context.Context, fn func(instance string, state provider.State)) error {
	if g.client == nil || g.cfg == nil || g.tracker == nil {
		return errNotInitialized
	}
	members, err := g.groupInstances(ctx)
	if err != nil {
		return fmt.Errorf("listing instances of group %q: %w", g.cfg.Name(), err)
	}

	listed := make(map[string]struct{}, len(members))
	ids := make([]string, 0, len(members))
	for i := range members {
		listed[members[i].ID] = struct{}{}
		ids = append(ids, members[i].ID)
	}
	// CST-003: a grep-able inventory of every VM carrying the group label.
	g.logger.Info("instance group inventory", "count", len(ids), "instances", ids)

	now := g.clock()
	for i := range members {
		inst := &members[i]
		r := state.Map(state.Input{
			State:           inst.State,
			Status:          inst.Status,
			CreatedAt:       inst.CreatedAt,
			Now:             now,
			CreationTimeout: g.cfg.CreationTimeout,
			SelfDeleted:     g.tracker.isSelfDeleted(inst.ID),
		})
		if r.Unknown {
			g.logger.Warn("instance has an unknown state or status literal, reporting it running (D-024)",
				"instance", inst.ID, "state", inst.State, "status", inst.Status)
		}
		if r.MissingCreatedAt {
			g.logger.Warn("instance has no created_at, creation_timeout cannot apply (D-039)",
				"instance", inst.ID, "state", inst.State, "status", inst.Status)
		}

		fn(inst.ID, r.State)

		switch r.Action {
		case state.ActionDelete:
			g.selfDelete(ctx, inst, r, now)
		case state.ActionReissueDelete:
			// D-061: at most one re-issue per VM every reissueBackoff; in
			// between the VM is only reported deleting.
			if !g.tracker.reissueDue(inst.ID, now) {
				g.logger.Debug("delete of a self-deleted instance re-issued recently, waiting (D-061)",
					"instance", inst.ID, "status", inst.Status)
				break
			}
			g.logger.Info("re-issuing delete of a self-deleted instance (D-024)",
				"instance", inst.ID, "status", inst.Status)
			g.tracker.recordIP(inst)
			g.deleteLogged(ctx, inst.ID)
		default:
		}
	}

	g.tracker.pruneSelfDeleted(listed)
	g.checkPublicIPs(ctx, listed)
	return nil
}

// selfDelete handles a creation error (D-024 rule 3) or a creation timeout
// (rule 5): it logs the reason, records the public IP for the D-023 check,
// adds the VM to the self-deletion set with now as its last delete attempt
// even if the delete then fails (D-061), and deletes it with its public IP.
func (g *InstanceGroup) selfDelete(ctx context.Context, inst *mgcclient.Instance, r state.Result, now time.Time) {
	switch {
	case r.CreationError:
		// REQ-010, D-032: the asynchronous error of the instance, redacted
		// like the boot log (D-060).
		red := g.newRedactor()
		g.logger.Error("instance creation failed, deleting it",
			"instance", inst.ID, "status", inst.Status,
			"error_slug", red.redact(inst.ErrorSlug), "error_message", red.redact(inst.ErrorMessage))
		// A creation error pauses new creations. It starts once per VM: on
		// the next Updates the VM is in the self-deletion set below, which
		// maps it to deleting without a creation error.
		g.pauseCreations(now, "instance", inst.ID, "status", inst.Status, "error_slug", red.redact(inst.ErrorSlug))
	case r.TimedOut:
		g.logTimeout(ctx, inst)
	default:
	}

	g.tracker.recordIP(inst)
	g.tracker.addSelfDeleted(inst.ID, now)
	g.deleteLogged(ctx, inst.ID)
}

// logTimeout logs a creation timeout with the redacted tail of the boot log
// (REQ-009, AC-006, D-055). Failing to read the boot log only warns.
func (g *InstanceGroup) logTimeout(ctx context.Context, inst *mgcclient.Instance) {
	lines, err := g.client.InitLogs(ctx, inst.ID, maxInitLogLines)
	if err != nil {
		g.logger.Warn("could not read the boot log of a timed out instance", "instance", inst.ID, "err", err)
	}
	g.logger.Error("instance did not become ready within creation_timeout, deleting it",
		"instance", inst.ID, "state", inst.State, "status", inst.Status,
		"created_at", inst.CreatedAt, "creation_timeout", g.cfg.CreationTimeout,
		"init_logs", strings.Join(g.newRedactor().initLogs(lines), "\n"))
}

// newRedactor returns the redactor of the configured secrets.
func (g *InstanceGroup) newRedactor() *redactor {
	return newRedactor(g.cfg.APIKey.Value(), g.cfg.UserData.Value())
}

// deleteLogged deletes a VM with its public IP (REQ-005). A missing VM is
// success; any other failure is logged and never aborts the rest of the
// Update (REL-004).
func (g *InstanceGroup) deleteLogged(ctx context.Context, id string) {
	err := g.client.DeleteInstance(ctx, id, true)
	switch {
	case err == nil:
	case errors.Is(err, mgcclient.ErrNotFound):
		g.logger.Debug("instance already gone", "instance", id)
	default:
		g.logger.Error("deleting instance failed", "instance", id, "err", err)
	}
}

// checkPublicIPs runs the D-023/D-054 check for every pending public IP
// whose VM is no longer listed. Public IPs are listed at most once, and only
// when something is pending. An address that no longer exists is resolved;
// one with an empty port_id (D-041) was leaked and is deleted; one with a
// port_id was reused by another VM and is left untouched (SEC-003). Errors of
// the public IP API only warn: the entry stays pending and the Update does
// not fail.
func (g *InstanceGroup) checkPublicIPs(ctx context.Context, listed map[string]struct{}) {
	gone := g.tracker.gonePendingIPs(listed)
	if len(gone) == 0 {
		return
	}
	ips, err := g.client.ListPublicIPs(ctx)
	if err != nil {
		g.logger.Warn("could not list public IPs to check the ones of deleted instances (D-023)",
			"pending", len(gone), "err", err)
		return
	}

	for _, id := range slices.Sorted(maps.Keys(gone)) {
		g.checkPublicIP(ctx, id, gone[id], ips)
	}
}

// checkPublicIP checks one pending public IP whose VM is gone (D-023, D-054,
// D-059). The IP is deleted only when its address matches, its port_id is
// empty (D-041) and its created_at is within publicIPWindow of the VM's;
// otherwise it is never touched.
func (g *InstanceGroup) checkPublicIP(ctx context.Context, id string, p pendingIP, ips []mgcclient.PublicIP) {
	idx := slices.IndexFunc(ips, func(ip mgcclient.PublicIP) bool { return ip.Address == p.address })
	if idx < 0 {
		g.logger.Debug("public IP of deleted instance released", "instance", id, "address", p.address)
		g.tracker.dropIP(id)
		return
	}
	ip := ips[idx]
	if ip.PortID != "" {
		g.logger.Info("public IP of deleted instance is now attached elsewhere, leaving it (D-054)",
			"instance", id, "address", p.address, "public_ip", ip.ID)
		g.tracker.dropIP(id)
		return
	}
	if p.vmCreatedAt.IsZero() || ip.CreatedAt.IsZero() {
		g.logger.Warn("unattached public IP of deleted instance has no comparable created_at, leaving it (D-059)",
			"instance", id, "address", p.address, "public_ip", ip.ID,
			"vm_created_at", p.vmCreatedAt, "ip_created_at", ip.CreatedAt)
		g.tracker.dropIP(id)
		return
	}
	if d := ip.CreatedAt.Sub(p.vmCreatedAt).Abs(); d > publicIPWindow {
		g.logger.Warn("unattached public IP with the address of a deleted instance was created at another time, leaving it (D-059)",
			"instance", id, "address", p.address, "public_ip", ip.ID,
			"vm_created_at", p.vmCreatedAt, "ip_created_at", ip.CreatedAt)
		g.tracker.dropIP(id)
		return
	}
	err := g.client.DeletePublicIP(ctx, ip.ID)
	if err != nil && !errors.Is(err, mgcclient.ErrNotFound) {
		g.logger.Warn("could not delete leaked public IP, will retry (D-023)",
			"instance", id, "address", p.address, "public_ip", ip.ID, "err", err)
		return
	}
	g.logger.Warn("deleted leaked public IP of a deleted instance (D-023)",
		"instance", id, "address", p.address, "public_ip", ip.ID)
	g.tracker.dropIP(id)
}

// Increase creates n VMs one after the other (REQ-004, D-053). Each VM gets
// a name from the group identity, the group label first and then the extra
// labels (D-027, D-037), and the configured machine, image, network and
// base64 user_data (D-030).
//
// It returns how many creations the API accepted and the joined errors of
// the others (AC-005). Each failure is logged with its slug (REQ-010,
// D-032); the first quota or capacity error stops the remaining creations of
// this call (D-053). An ambiguous create error counts as not accepted: if
// the VM exists anyway, a later Update finds it by name and label (D-028).
//
// A failed create, unless the caller cancelled the context, pauses new
// creations for creationPause, and so does a VM that Update finds in a
// creation error. While creations are paused, no create is sent: this call,
// and every call until the pause ends, stops with an error that says so.
func (g *InstanceGroup) Increase(ctx context.Context, n int) (int, error) {
	if g.client == nil || g.cfg == nil || g.tracker == nil {
		return 0, errNotInitialized
	}

	var errs []error
	created := make([]string, 0, max(n, 0))
	for range max(n, 0) {
		if err := ctx.Err(); err != nil {
			errs = append(errs, fmt.Errorf("creating instances: %w", err))
			break
		}
		if left := g.tracker.creationPauseLeft(g.clock()); left > 0 {
			g.logger.Debug("creations are paused, not creating", "left", left)
			errs = append(errs, creationsPausedError(left))
			break
		}
		name, err := g.cfg.NewInstanceName()
		if err != nil {
			g.logger.Error("could not name a new instance", "err", err)
			errs = append(errs, err)
			continue
		}
		id, err := g.client.CreateInstance(ctx, g.createRequest(name))
		if err != nil {
			slug := errorSlug(err)
			g.logger.Error("creating instance failed", "name", name, "slug", slug, "err", err)
			errs = append(errs, fmt.Errorf("creating instance %s: %w", name, err))
			if ctx.Err() == nil {
				g.pauseCreations(g.clock(), "name", name, "http_status", httpStatus(err), "slug", slug)
			}
			if isQuotaOrCapacity(slug) {
				g.logger.Warn("quota or capacity exhausted, stopping the remaining creations (D-053)",
					"slug", slug, "requested", n, "created", len(created))
				break
			}
			continue
		}
		g.logger.Debug("instance created", "instance", id, "name", name)
		created = append(created, id)
	}

	g.logger.Info("increase done", "requested", n, "created", len(created), "instances", created)
	return len(created), errors.Join(errs...)
}

// createRequest builds the creation request of a VM (REQ-004, D-030, D-037).
func (g *InstanceGroup) createRequest(name string) mgcclient.CreateRequest {
	return mgcclient.CreateRequest{
		Name:              name,
		MachineType:       g.cfg.MachineType,
		Image:             g.cfg.Image,
		AvailabilityZone:  g.cfg.AvailabilityZone,
		SSHKeyName:        g.cfg.SSHKeyName,
		UserDataBase64:    g.cfg.UserData.Value(),
		Labels:            g.cfg.Labels(),
		VPCID:             g.cfg.VPCID,
		SubnetID:          g.cfg.SubnetID,
		SecurityGroupIDs:  slices.Clone(g.cfg.SecurityGroupIDs),
		AssociatePublicIP: g.cfg.AssociatePublicIP,
	}
}

// pauseCreations starts, or restarts, the creation pause at now and logs
// one warning with the failure that started it.
func (g *InstanceGroup) pauseCreations(now time.Time, reason ...any) {
	until := g.tracker.pauseCreations(now)
	g.logger.Warn("a creation failed, pausing new creations; the tenant quota may be exhausted",
		append(reason, "pause", creationPause, "until", until)...)
}

// creationsPausedError is the error of an Increase while creations are
// paused for left more.
func creationsPausedError(left time.Duration) error {
	return fmt.Errorf("%w for %s more after a creation failure; the tenant quota may be exhausted",
		errCreationsPaused, left.Round(time.Second))
}

// httpStatus returns the HTTP status of an API error, or 0.
func httpStatus(err error) int {
	var apiErr *mgcclient.APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode
	}
	return 0
}

// errorSlug returns the slug of a synchronous API error, or "" (D-032).
func errorSlug(err error) string {
	var apiErr *mgcclient.APIError
	if errors.As(err, &apiErr) {
		return apiErr.Slug
	}
	return ""
}

// isQuotaOrCapacity reports whether a slug is a quota or capacity error
// (D-053).
func isQuotaOrCapacity(slug string) bool {
	return strings.Contains(slug, "quota") || strings.Contains(slug, "capacity")
}

// Decrease deletes the given VMs with their public IPs, each one on its own
// (REQ-005, REL-004, D-054). A VM that no longer exists counts as deleted. A
// VM outside the group is never deleted: it is reported with a warning and
// an error (SEC-003, AC-004). The public IPv4 of each deleted VM is recorded
// for the D-023 check. Nothing here suspends or stops a VM (CST-001, AC-007).
//
// It returns the IDs whose deletion was accepted and the joined errors of
// the others.
func (g *InstanceGroup) Decrease(ctx context.Context, ids []string) ([]string, error) {
	if g.client == nil || g.cfg == nil || g.tracker == nil {
		return nil, errNotInitialized
	}

	var errs []error
	succeeded := make([]string, 0, len(ids))
	for _, id := range ids {
		if err := g.decreaseOne(ctx, id); err != nil {
			errs = append(errs, err)
			continue
		}
		succeeded = append(succeeded, id)
	}

	g.logger.Info("decrease done", "requested", len(ids), "deleted", len(succeeded), "instances", succeeded)
	return succeeded, errors.Join(errs...)
}

// decreaseOne deletes one VM of the group; nil means success.
func (g *InstanceGroup) decreaseOne(ctx context.Context, id string) error {
	inst, err := g.getMember(ctx, id)
	var notMember *notMemberError
	switch {
	case errors.Is(err, mgcclient.ErrNotFound):
		g.logger.Debug("instance to delete is already gone", "instance", id)
		return nil
	case errors.As(err, &notMember):
		g.logger.Warn("refusing to delete an instance outside the group (D-054)", "instance", id)
		return fmt.Errorf("decrease: %w", err)
	case err != nil:
		g.logger.Error("could not read instance to delete", "instance", id, "err", err)
		return fmt.Errorf("decrease: reading instance %s: %w", id, err)
	}

	g.tracker.recordIP(inst)
	err = g.client.DeleteInstance(ctx, id, true)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, mgcclient.ErrNotFound):
		g.logger.Debug("instance already gone", "instance", id)
		return nil
	default:
		g.logger.Error("deleting instance failed", "instance", id, "err", err)
		return fmt.Errorf("decrease: deleting instance %s: %w", id, err)
	}
}

// redactor replaces with redactedMarker any text that contains the API key
// or a window of it, or a window of the user_data, decoded or base64 (D-055,
// D-057, D-060, SEC-001, SEC-002). Matching is by bytes and case-sensitive,
// and windows made only of whitespace never count (D-057).
//
// It holds the API key and fragments of the secrets, so every fmt verb
// renders it as a fixed redacted marker, on the value and on the pointer
// alike (SEC-001, D-037). Every method has a value receiver for that reason;
// the windows map is shared by the copies.
type redactor struct {
	apiKey string
	// windows maps a window size to the set of secret windows of that size.
	windows map[int]map[string]struct{}
}

// redactedRedactor is how a redactor renders through fmt (SEC-001, D-037).
const redactedRedactor = "magalucloud.redactor{" + redactedMarker + "}"

// Format implements fmt.Formatter: every verb renders a redacted marker
// (SEC-001, AC-008).
func (r redactor) Format(f fmt.State, verb rune) {
	if verb == 'q' {
		_, _ = io.WriteString(f, `"`+redactedRedactor+`"`)
		return
	}
	_, _ = io.WriteString(f, redactedRedactor)
}

// String implements fmt.Stringer with a redacted marker (SEC-001).
func (r redactor) String() string { return redactedRedactor }

// GoString implements fmt.GoStringer with a redacted marker (SEC-001).
func (r redactor) GoString() string { return redactedRedactor }

// MarshalJSON renders the redacted marker, for JSON logs (SEC-001).
func (r redactor) MarshalJSON() ([]byte, error) { return json.Marshal(redactedRedactor) }

// newRedactor builds the windows of the API key and of the user_data, given
// base64 encoded (D-030).
func newRedactor(apiKey, userDataBase64 string) *redactor {
	r := &redactor{apiKey: apiKey, windows: map[int]map[string]struct{}{}}
	r.add(apiKey, minAPIKeyFragment)
	if userDataBase64 == "" {
		return r
	}
	r.add(userDataBase64, minUserDataBase64Fragment)
	raw, err := base64.StdEncoding.DecodeString(userDataBase64)
	if err != nil {
		return r
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		r.add(strings.TrimSpace(line), minUserDataFragment)
	}
	return r
}

// add records every window of size n of secret that is not only whitespace.
func (r redactor) add(secret string, n int) {
	for i := 0; i+n <= len(secret); i++ {
		w := secret[i : i+n]
		if strings.TrimSpace(w) == "" {
			continue
		}
		if r.windows[n] == nil {
			r.windows[n] = map[string]struct{}{}
		}
		r.windows[n][w] = struct{}{}
	}
}

// matches reports whether s contains the API key or any recorded window.
func (r redactor) matches(s string) bool {
	if r.apiKey != "" && strings.Contains(s, r.apiKey) {
		return true
	}
	for n, set := range r.windows {
		for i := 0; i+n <= len(s); i++ {
			if _, ok := set[s[i:i+n]]; ok {
				return true
			}
		}
	}
	return false
}

// redact returns s, or redactedMarker when s echoes a secret.
func (r redactor) redact(s string) string {
	if r.matches(s) {
		return redactedMarker
	}
	return s
}

// initLogs keeps the last maxInitLogLines boot log lines and redacts each
// one (REQ-009, D-055).
func (r redactor) initLogs(lines []string) []string {
	if len(lines) > maxInitLogLines {
		lines = lines[len(lines)-maxInitLogLines:]
	}
	out := make([]string, len(lines))
	for i, line := range lines {
		out[i] = r.redact(line)
	}
	return out
}
