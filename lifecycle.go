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

const maxInitLogLines = 50

const (
	minUserDataFragment = 8

	minUserDataBase64Fragment = 16

	minAPIKeyFragment = 12
)

const publicIPWindow = 10 * time.Minute

const reissueBackoff = 60 * time.Second

const creationPause = time.Minute

var errCreationsPaused = errors.New("creations are paused")

type pendingIP struct {
	address string

	vmCreatedAt time.Time
}

type tracker struct {
	mu sync.Mutex

	selfDeleted map[string]time.Time

	pendingIPs map[string]pendingIP

	pausedUntil time.Time
}

func (t *tracker) pauseCreations(now time.Time) time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	if until := now.Add(creationPause); until.After(t.pausedUntil) {
		t.pausedUntil = until
	}
	return t.pausedUntil
}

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

func (t *tracker) addSelfDeleted(id string, at time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.selfDeleted[id] = at
}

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

func (t *tracker) pruneSelfDeleted(listed map[string]struct{}) {
	t.mu.Lock()
	defer t.mu.Unlock()
	maps.DeleteFunc(t.selfDeleted, func(id string, _ time.Time) bool {
		_, ok := listed[id]
		return !ok
	})
}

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

func (g *InstanceGroup) clock() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now()
}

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

func (g *InstanceGroup) selfDelete(ctx context.Context, inst *mgcclient.Instance, r state.Result, now time.Time) {
	switch {
	case r.CreationError:

		red := g.newRedactor()
		g.logger.Error("instance creation failed, deleting it",
			"instance", inst.ID, "status", inst.Status,
			"error_slug", red.redact(inst.ErrorSlug), "error_message", red.redact(inst.ErrorMessage))

		g.pauseCreations(now, "instance", inst.ID, "status", inst.Status, "error_slug", red.redact(inst.ErrorSlug))
	case r.TimedOut:
		g.logTimeout(ctx, inst)
	default:
	}

	g.tracker.recordIP(inst)
	g.tracker.addSelfDeleted(inst.ID, now)
	g.deleteLogged(ctx, inst.ID)
}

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

func (g *InstanceGroup) newRedactor() *redactor {
	return newRedactor(g.cfg.APIKey.Value(), g.cfg.UserData.Value())
}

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

func (g *InstanceGroup) pauseCreations(now time.Time, reason ...any) {
	until := g.tracker.pauseCreations(now)
	g.logger.Warn("a creation failed, pausing new creations; the tenant quota may be exhausted",
		append(reason, "pause", creationPause, "until", until)...)
}

func creationsPausedError(left time.Duration) error {
	return fmt.Errorf("%w for %s more after a creation failure; the tenant quota may be exhausted",
		errCreationsPaused, left.Round(time.Second))
}

func httpStatus(err error) int {
	var apiErr *mgcclient.APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode
	}
	return 0
}

func errorSlug(err error) string {
	var apiErr *mgcclient.APIError
	if errors.As(err, &apiErr) {
		return apiErr.Slug
	}
	return ""
}

func isQuotaOrCapacity(slug string) bool {
	return strings.Contains(slug, "quota") || strings.Contains(slug, "capacity")
}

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

type redactor struct {
	apiKey string

	windows map[int]map[string]struct{}
}

const redactedRedactor = "magalucloud.redactor{" + redactedMarker + "}"

func (r redactor) Format(f fmt.State, verb rune) {
	if verb == 'q' {
		_, _ = io.WriteString(f, `"`+redactedRedactor+`"`)
		return
	}
	_, _ = io.WriteString(f, redactedRedactor)
}

func (r redactor) String() string { return redactedRedactor }

func (r redactor) GoString() string { return redactedRedactor }

func (r redactor) MarshalJSON() ([]byte, error) { return json.Marshal(redactedRedactor) }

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

func (r redactor) redact(s string) string {
	if r.matches(s) {
		return redactedMarker
	}
	return s
}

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
