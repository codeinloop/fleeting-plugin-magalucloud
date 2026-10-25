//go:build integration

package magalucloud

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MagaluCloud/mgc-sdk-go/compute"
	"github.com/hashicorp/go-hclog"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
)

// T10: quota exhaustion. The plugin is asked for VMs until the tenant's
// quota refuses one, and the test records how the refusal comes,
// which limit it names, after how many VMs, and that Increase stops at the
// first quota error and never hangs.
//
// Discovery, from source only: neither mgc-sdk-go v1.21.1 nor the Magalu
// CLI's OpenAPI documents (MagaluCloud/magalu e072245,
// mgc/sdk/openapi/openapis) have an endpoint that reads compute quotas or
// limits. The compute API has images, instance-types, instances,
// machine-types and snapshots; the network API only takes a validate_quota
// flag on some creates. So the quota is unknown before the run, and the test
// grows in batches.

// T10 caps and timings. Every wait has a bound; the caps keep the worst
// case to 40 VMs of BV1-1-10, each deleted within 25 minutes of the first
// create.
const (
	// m2T10Batch VMs are asked of the plugin per Increase.
	m2T10Batch = 5
	// m2T10MaxVMs bounds the creates the test asks for, probe included.
	m2T10MaxVMs = 40
	// m2T10Lifetime bounds how long any VM of the test lives: growth stops
	// early enough for the teardown to delete every VM within it.
	m2T10Lifetime = 25 * time.Minute
	// m2T10SetupWait bounds the claim, the baseline reads and the plugin's
	// Init.
	m2T10SetupWait = 3 * time.Minute
	// m2T10ReadyWait bounds the wait for a batch to settle: each VM running,
	// or in a creation error.
	m2T10ReadyWait = 5 * time.Minute
	// m2T10MinBatch is the least growth time left to start another batch.
	m2T10MinBatch = 2 * time.Minute
	// m2T10CreateBound bounds one create inside Increase: the plugin's HTTP
	// timeout (60 s, one attempt) plus a margin.
	m2T10CreateBound = m2HTTPTimeout + 10*time.Second
	// m2T10DecreaseWait bounds the teardown's Decrease, and m2T10GoneWait the
	// wait for each VM to answer 404 after it.
	m2T10DecreaseWait = 3 * time.Minute
	m2T10GoneWait     = 5 * time.Minute
	// m2T10Margin is kept before the -timeout deadline for the session
	// cleanup.
	m2T10Margin = 15 * time.Minute
)

// m2T10WorstCase is the sum of the bounded phases: setup, growth, Decrease
// and the wait for 404.
const m2T10WorstCase = m2T10SetupWait + (m2T10Lifetime - m2T10DecreaseWait - m2T10GoneWait) + m2T10DecreaseWait + m2T10GoneWait

// m2T10Need is the least time to the -timeout deadline that T10 starts
// with; m2T10GrowFor is how long after the first Increase growth may go on;
// m2T10ReadyFor and m2T10GoneFor bound the waits; m2T10Poll paces the reads
// while waiting. The fake tenant changes them.
var (
	m2T10Need     = m2T10WorstCase + m2T10Margin
	m2T10GrowFor  = m2T10Lifetime - m2T10DecreaseWait - m2T10GoneWait
	m2T10ReadyFor = m2T10ReadyWait
	m2T10GoneFor  = m2T10GoneWait
	m2T10Poll     = m2StatePoll
)

// TestM2_T10_Quota runs T10 on the real API. It has its own session,
// claimed before anything is armed, its own ledger and its own cleanup:
//
//	M2_CONFIRM=yes M2_SSH_KEY_NAME=<key> go test -tags integration \
//	  -run '^TestM2_T10_Quota$' -count=1 -p 1 -timeout 50m -v .
//
// with MGC_API_KEY in the environment and M2_SESSION unset. The quota is
// the tenant's: nothing else may need to create VMs while it runs.
func TestM2_T10_Quota(t *testing.T) {
	m2RunT10(t, m2Setup(t))
}

// m2T10 is the state of one T10 run.
type m2T10 struct {
	env   *m2Env
	g     *InstanceGroup
	plog  *m2LogBuffer
	group string
	// setupBy bounds the claim, the baseline reads and Init.
	setupBy time.Time

	// The machine type's size, and the tenant before the test: counts only.
	vmVCPU, vmRAM int
	base          m2TenantCount

	// requested counts the creates asked of the plugin; vms are the VMs it
	// logged as created, by ID, with their names; errored are the ones it
	// found in a creation error, with their status.
	requested int
	batches   int
	vms       map[string]string
	errored   map[string]string
	// firstIncrease starts the lifetime clock.
	firstIncrease time.Time
	// stop, once set, ends growth: why it ended before a quota error.
	stop string

	hit *m2QuotaHit
	// stopVerdict is what was seen of Increase stopping at the first quota
	// error.
	stopVerdict string
	// atHit is the tenant as the first listing after the quota error saw it.
	atHit *m2TenantCount
}

// m2QuotaHit is the first quota error.
type m2QuotaHit struct {
	Async bool
	// Status is the HTTP status of a synchronous refusal.
	Status int
	// Slug is the error slug: the body's for a synchronous refusal, the VM's
	// error for an asynchronous one.
	Slug string
	// VMStatus is the status of the VM of an asynchronous one.
	VMStatus string
	Batch    int
	// Accepted is the number of this test's VMs the API had accepted, and
	// not failed, when it came.
	Accepted int
}

// m2TenantCount is what counts against a quota: the VMs that are not
// deleted, deleting or in a creation error, and their size.
type m2TenantCount struct {
	VMs, VCPU, RAM int
	// Ours are this test's VMs among them; Unsized lack a machine type size.
	Ours, Unsized int
}

// m2CountsAgainstQuota reports whether a VM in this state and status holds
// quota.
func m2CountsAgainstQuota(st, status string) bool {
	switch {
	case st == "deleted", status == "deleted", status == "deleting", status == "deleting_pending":
		return false
	case strings.HasPrefix(status, "creating_") && strings.Contains(status, "error"):
		return false
	}
	return true
}

// m2CountTenant counts vms against the quotas; ours names this test's.
func m2CountTenant(vms []compute.Instance, ours map[string]string) m2TenantCount {
	var c m2TenantCount
	for i := range vms {
		vm := &vms[i]
		if !m2CountsAgainstQuota(vm.State, vm.Status) {
			continue
		}
		c.VMs++
		if _, ok := ours[vm.ID]; ok {
			c.Ours++
		}
		if mt := vm.MachineType; mt != nil && mt.Vcpus != nil && mt.Ram != nil {
			c.VCPU += *mt.Vcpus
			c.RAM += *mt.Ram
		} else {
			c.Unsized++
		}
	}
	return c
}

// String renders the counts for the summary.
func (c m2TenantCount) String() string {
	s := fmt.Sprintf("%d VMs (%d of this test), %d vCPU, %d RAM in the API's unit", c.VMs, c.Ours, c.VCPU, c.RAM)
	if c.Unsized > 0 {
		s += fmt.Sprintf(", %d VMs without a machine type size", c.Unsized)
	}
	return s
}

// m2QuotaKind names the limit a quota slug or status points to.
func m2QuotaKind(s string) string {
	switch {
	case strings.Contains(s, "instance"):
		return "instances"
	case strings.Contains(s, "vcpu"):
		return "vCPU"
	case strings.Contains(s, "ram"):
		return "RAM"
	case strings.Contains(s, "disk"):
		return "disk"
	case strings.Contains(s, "floating_ip"):
		return "public IPs"
	case strings.Contains(s, "network"):
		return "network"
	case strings.Contains(s, "capacity"):
		return "capacity (not a quota)"
	}
	return "none named by the slug"
}

// m2RunT10 is TestM2_T10_Quota after its guards, so that tests can drive it
// against a fake tenant. Before anything is armed or created it checks the
// deadline, the machine type the caps are priced for, and claims the
// session.
func m2RunT10(t *testing.T, env *m2Env) {
	deadline, hasDeadline := t.Deadline()
	if err := m2CheckDeadline(time.Now(), deadline, hasDeadline, m2T10Need, "T10"); err != nil {
		t.Fatal(err)
	}
	if env.cfg.MachineType != m2DefaultMachineType {
		t.Fatalf("T10 runs only with M2_MACHINE_TYPE %s, which its caps and cost are priced for", m2DefaultMachineType)
	}
	if env.cfg.SSHKeyName == "" {
		t.Fatal("M2_SSH_KEY_NAME is empty: set it to the name of the SSH key registered in the console")
	}
	q := &m2T10{env: env, plog: &m2LogBuffer{}, group: env.cfg.GroupName(), setupBy: time.Now().Add(m2T10SetupWait),
		vms: map[string]string{}, errored: map[string]string{}}
	cctx, cancel := context.WithDeadline(t.Context(), q.setupBy)
	err := m2ClaimSession(cctx, env)
	cancel()
	if err != nil {
		m2Fatalf(t, "claiming the session, nothing armed or created: %v", err)
	}
	// Registered before the cleanup, so it runs after it and counts its
	// deletions too.
	t.Cleanup(func() { q.reportUsage(t) })
	m2ArmCleanup(t, env)

	if !t.Run("Setup", q.setup) {
		return
	}
	t.Run("Exhaust", q.exhaust)
	t.Run("Teardown", q.teardown)
}

// setup reads the machine type's size and the tenant's counts, and
// initializes the plugin group: no public IP, no security group.
func (q *m2T10) setup(t *testing.T) {
	env := q.env
	ctx, cancel := context.WithDeadline(t.Context(), q.setupBy)
	defer cancel()

	env.sum.Addf("T10 quota read endpoint: none in mgc-sdk-go v1.21.1 nor in the Magalu CLI OpenAPIs; growing in batches of %d, up to %d VMs",
		m2T10Batch, m2T10MaxVMs)
	types, err := env.client.ListInstanceTypes(ctx)
	if err != nil {
		m2Fatalf(t, "listing machine types: %v", err)
	}
	i := slices.IndexFunc(types, func(it compute.InstanceType) bool { return it.Name == env.cfg.MachineType })
	if i < 0 {
		m2Fatalf(t, "machine type %s not found", env.cfg.MachineType)
	}
	q.vmVCPU, q.vmRAM = types[i].VCPUs, types[i].RAM
	vms, err := env.client.ListInstances(ctx)
	if err != nil {
		m2Fatalf(t, "listing the tenant's VMs: %v", err)
	}
	q.base = m2CountTenant(vms, nil)
	env.sum.Addf("T10 machine type %s: %d vCPU, %d RAM in the API's unit; tenant before the test: %s",
		env.cfg.MachineType, q.vmVCPU, q.vmRAM, q.base)

	pc := m2PluginConfig(env.cfg, q.group, m2T10MaxVMs, false)
	pc["creation_timeout"] = m2CreationTimeout
	data, err := json.Marshal(pc)
	if err != nil {
		m2Fatalf(t, "%v", err)
	}
	q.g = &InstanceGroup{}
	if err := json.Unmarshal(data, q.g); err != nil {
		m2Fatalf(t, "decoding the plugin config: %v", err)
	}
	start := time.Now()
	info, err := q.g.Init(ctx, q.pluginLogger(), provider.Settings{
		ConnectorConfig: provider.ConnectorConfig{Username: env.cfg.Username},
	})
	if err != nil {
		q.g = nil
		m2Fatalf(t, "plugin Init: %s", m2PluginError(err))
	}
	env.sum.Addf("T10 plugin Init: ok in %s, max size %d, no public IP, no security group", time.Since(start).Round(time.Millisecond), info.MaxSize)
}

// pluginLogger writes the plugin logs at Trace to the raw log and to plog.
func (q *m2T10) pluginLogger() hclog.Logger {
	return m2PluginLogger(q.env, q.plog)
}

// growUntil is when growth must end for every VM to be deleted within
// m2T10Lifetime of the first create.
func (q *m2T10) growUntil() time.Time {
	if q.firstIncrease.IsZero() {
		return time.Now().Add(m2T10GrowFor)
	}
	return q.firstIncrease.Add(m2T10GrowFor)
}

// mayGrow returns why n more creates may not be asked for, or "".
func (q *m2T10) mayGrow(n int) string {
	switch {
	case q.stop != "":
		return q.stop
	case q.env.halt.Raised():
		return "the watchdog fired"
	case q.requested+n > m2T10MaxVMs:
		return fmt.Sprintf("the cap of %d VMs was reached", m2T10MaxVMs)
	case !q.firstIncrease.IsZero() && time.Until(q.growUntil()) < m2T10MinBatch:
		// The lifetime clock starts with the first create.
		return fmt.Sprintf("the %s lifetime cap leaves no time for another batch", m2T10Lifetime)
	}
	return ""
}

// exhaust asks the plugin for VMs in batches until a quota error, a cap, or
// a failure that is not a quota error.
func (q *m2T10) exhaust(t *testing.T) {
	if q.g == nil {
		t.Skip("the plugin is not initialized")
	}
	for q.hit == nil {
		n := min(m2T10Batch, m2T10MaxVMs-q.requested)
		why := q.mayGrow(n)
		if n <= 0 {
			why = fmt.Sprintf("the cap of %d VMs was reached", m2T10MaxVMs)
		}
		if why != "" {
			if q.stop == "" {
				q.env.sum.Addf("T10 growth ended without a quota error: %s", why)
			}
			break
		}
		res, ok := q.increase(t, n)
		if !ok {
			break
		}
		at, after := m2QuotaStop(res.Events)
		switch {
		case at > 0:
			q.hit = &m2QuotaHit{Status: res.status(res.Events[at-1].Slug), Slug: res.Events[at-1].Slug, Batch: q.batches,
				Accepted: len(q.vms) - len(q.errored)}
			if after > 0 {
				m2Errorf(t, "T10 batch %d: Increase(%d) made %d more attempts after the first quota error", q.batches, n, after)
				q.stopVerdict = fmt.Sprintf("violated: %d attempts after the first quota error", after)
			} else if at < n {
				q.stopVerdict = fmt.Sprintf("observed: Increase(%d) stopped at attempt %d of %d, its first quota error", n, at, n)
			}
		case res.Failures > 0:
			m2Errorf(t, "T10 batch %d: creates failed without a quota or capacity slug: %s", q.batches, m2ErrString(res.Err))
			q.stop = "a create failed without a quota or capacity slug"
		case res.Err != nil:
			m2Errorf(t, "T10 batch %d: Increase(%d): %s", q.batches, n, m2ErrString(res.Err))
			q.stop = "Increase was cut short"
		}
		q.settle(t)
	}
	if q.hit == nil {
		m2Errorf(t, "T10 ended without a quota error, so the plugin's handling of an exhausted quota was not exercised: %d VMs asked for in %d batches",
			q.requested, q.batches)
		return
	}
	q.probeStop(t)
	q.reportHit()
}

// m2T10Increase is one Increase as T10 saw it.
type m2T10Increase struct {
	Accepted int
	Err      error
	Events   []m2IncreaseEvent
	Failures int
}

// status returns the HTTP status of the API error with slug in the
// Increase error, 0 when there is none.
func (r m2T10Increase) status(slug string) int {
	for _, apiErr := range m2APIErrors(r.Err) {
		if apiErr.Slug == slug {
			return apiErr.StatusCode
		}
	}
	return 0
}

// increase asks the plugin for n VMs, bound in time and by the halt, and
// records in the ledger every VM it logs as created. It returns false when
// nothing could be asked.
func (q *m2T10) increase(t *testing.T, n int) (m2T10Increase, bool) {
	env := q.env
	if err := env.ledger.PluginCreate(q.group, n); err != nil {
		m2Errorf(t, "recording the plugin create, nothing created: %v", err)
		q.stop = "the plugin create could not be recorded"
		return m2T10Increase{}, false
	}
	if q.firstIncrease.IsZero() {
		q.firstIncrease = time.Now()
	}
	q.requested += n
	q.batches++

	bound := min(time.Duration(n)*m2T10CreateBound, time.Until(q.growUntil()))
	ctx, cancel := context.WithTimeout(t.Context(), bound)
	ictx, unbind := env.halt.Bind(ctx)
	mark := q.plog.Len()
	start := time.Now()
	accepted, err := q.g.Increase(ictx, n)
	elapsed := time.Since(start)
	unbind()
	cancel()

	logs := q.plog.Since(mark)
	for _, pc := range m2PluginCreated(logs) {
		q.vms[pc[0]] = pc[1]
		if lerr := env.ledger.CreatedAt(m2TypeVM, pc[1], pc[0], 0, time.Now()); lerr != nil {
			m2Errorf(t, "recording a plugin VM: %v", lerr)
		}
	}
	res := m2T10Increase{Accepted: accepted, Err: err, Events: m2IncreaseEvents(logs)}
	for _, e := range res.Events {
		if !e.Created && !isQuotaOrCapacity(e.Slug) {
			res.Failures++
		}
	}
	env.sum.Addf("T10 batch %d: Increase(%d) returned %d accepted in %s (bound %s), %d attempts, error returned %v",
		q.batches, n, accepted, elapsed.Round(time.Millisecond), bound.Round(time.Second), len(res.Events), err != nil)
	if elapsed >= bound {
		m2Errorf(t, "T10 batch %d: Increase(%d) did not return within %s", q.batches, n, bound)
		q.stop = "Increase hit its time bound"
	}
	return res, true
}

// m2IncreaseEvent is one create attempt of an Increase, from the plugin's
// log: created, or failed with a slug.
type m2IncreaseEvent struct {
	Created bool
	Slug    string
}

// m2CreateFailedRE finds the slug of a failed create in the plugin's log.
var m2CreateFailedRE = regexp.MustCompile(`creating instance failed:[^\n]*?\sslug=("(?:[^"\\]|\\.)*"|\S*)`)

// m2IncreaseEvents returns the create attempts that logs show, in order.
func m2IncreaseEvents(logs string) []m2IncreaseEvent {
	var out []m2IncreaseEvent
	for line := range strings.SplitSeq(logs, "\n") {
		switch {
		case strings.Contains(line, "instance created:"):
			out = append(out, m2IncreaseEvent{Created: true})
		case strings.Contains(line, "creating instance failed:"):
			var slug string
			if m := m2CreateFailedRE.FindStringSubmatch(line); m != nil {
				slug = m2LogValue(m[1])
			}
			out = append(out, m2IncreaseEvent{Slug: slug})
		}
	}
	return out
}

// m2LogValue unquotes an hclog value written quoted.
func m2LogValue(v string) string {
	if u, err := strconv.Unquote(v); err == nil {
		return u
	}
	return v
}

// m2QuotaStop reads the attempts of one Increase: the position, from 1, of
// the first quota or capacity error, 0 without one, and how many attempts
// came after it, which must be none.
func m2QuotaStop(events []m2IncreaseEvent) (at, after int) {
	for i, e := range events {
		switch {
		case at > 0:
			after++
		case !e.Created && isQuotaOrCapacity(e.Slug):
			at = i + 1
		}
	}
	return at, after
}

// m2CreationFailedRE finds a VM the plugin's Update found in a creation
// error: its ID, status and error slug.
var m2CreationFailedRE = regexp.MustCompile(
	`instance creation failed, deleting it:[^\n]*?\sinstance=(\S+)[^\n]*?\sstatus=(\S+)[^\n]*?\serror_slug=("(?:[^"\\]|\\.)*"|\S*)`)

// settle runs the plugin's Update until every VM of the test is running or
// was found in a creation error, within m2T10ReadyFor and the growth time.
// An asynchronous quota error found here is the hit, when none came before.
func (q *m2T10) settle(t *testing.T) {
	env := q.env
	deadline := time.Now().Add(m2T10ReadyFor)
	if grow := q.growUntil(); grow.Before(deadline) {
		deadline = grow
	}
	mark := q.plog.Len()
	start := time.Now()
	var (
		states  map[string]provider.State
		pending int
	)
	for {
		states = q.update(t)
		logs := q.plog.Since(mark)
		hitNow := false
		for _, m := range m2CreationFailedRE.FindAllStringSubmatch(logs, -1) {
			if _, seen := q.errored[m[1]]; seen {
				continue
			}
			q.errored[m[1]] = m[2]
			slug := m2LogValue(m[3])
			switch {
			case isQuotaOrCapacity(slug) || isQuotaOrCapacity(m[2]):
				if q.hit == nil {
					q.hit, hitNow = &m2QuotaHit{Async: true, Slug: slug, VMStatus: m[2], Batch: q.batches}, true
				}
			default:
				m2Errorf(t, "T10 batch %d: a VM ended in status %q, slug %q, which is not a quota error", q.batches, m[2], slug)
				q.stop = "a VM ended in a creation error that is not a quota error"
			}
		}
		if hitNow {
			// Counted once every VM this pass found failed is known.
			q.hit.Accepted = len(q.vms) - len(q.errored)
		}
		if strings.Contains(logs, "did not become ready within creation_timeout") {
			m2Errorf(t, "T10 batch %d: the plugin timed out a VM's creation", q.batches)
			q.stop = "a VM did not become ready within creation_timeout"
		}
		pending = 0
		for id := range q.vms {
			if _, bad := q.errored[id]; !bad && states[id] != provider.StateRunning {
				pending++
			}
		}
		if pending == 0 || time.Now().After(deadline) || env.halt.Raised() {
			break
		}
		time.Sleep(m2T10Poll)
	}
	env.sum.Addf("T10 batch %d settled in %s: Update reports %s; %d of this test's VMs in a creation error, %d not running yet",
		q.batches, time.Since(start).Round(time.Second), m2StateCounts(states), len(q.errored), pending)
	if pending > 0 && q.stop == "" {
		q.stop = fmt.Sprintf("batch %d did not settle in time", q.batches)
	}

	// The API's created_at of each VM, for the usage, and the tenant's counts.
	vms, err := env.client.ListInstances(t.Context())
	if err != nil {
		m2Errorf(t, "listing the tenant's VMs: %v", err)
		return
	}
	for i := range vms {
		if name, ok := q.vms[vms[i].ID]; ok && !vms[i].CreatedAt.IsZero() {
			if err := env.ledger.CreatedAt(m2TypeVM, name, vms[i].ID, 0, vms[i].CreatedAt); err != nil {
				m2Errorf(t, "recording a plugin VM: %v", err)
			}
		}
	}
	if q.hit != nil && q.atHit == nil {
		c := m2CountTenant(vms, q.vms)
		q.atHit = &c
	}
}

// probeStop makes the stop at the first quota error observable when the
// synchronous refusal came on the last attempt of its batch: one more
// Increase(2), at the quota, must make one attempt only.
func (q *m2T10) probeStop(t *testing.T) {
	if q.hit == nil || q.hit.Async || q.stopVerdict != "" {
		return
	}
	if why := q.mayGrow(2); why != "" {
		q.stopVerdict = "not observed: the quota error came on the last attempt of its batch, and no probe was made: " + why
		return
	}
	res, ok := q.increase(t, 2)
	if !ok {
		return
	}
	at, after := m2QuotaStop(res.Events)
	switch {
	case at == 1 && after == 0:
		q.stopVerdict = "observed in a probe: Increase(2) at the quota made one attempt, refused for quota, and no second one"
	case at > 0 && after > 0:
		m2Errorf(t, "T10 probe: Increase(2) made %d more attempts after the first quota error", after)
		q.stopVerdict = fmt.Sprintf("violated in a probe: %d attempts after the first quota error", after)
	default:
		q.stopVerdict = fmt.Sprintf("not observed: the probe Increase(2) made %d attempts and %d were accepted", len(res.Events), res.Accepted)
	}
	q.settle(t)
}

// reportHit adds the findings to the summary.
func (q *m2T10) reportHit() {
	sum, h := q.env.sum, q.hit
	if h.Async {
		sum.Addf("T10 quota error: asynchronous: Increase accepted the create, then the VM showed status %q with error slug %q",
			h.VMStatus, h.Slug)
		sum.Addf("T10 limit hit first: %s (from the status), %s (from the slug)", m2QuotaKind(h.VMStatus), m2QuotaKind(h.Slug))
		if q.stopVerdict == "" {
			q.stopVerdict = "not applicable: the error is asynchronous, so Increase accepted every create of the batch"
		}
	} else {
		sum.Addf("T10 quota error: synchronous: HTTP %d with slug %q at the root of the body", h.Status, h.Slug)
		sum.Addf("T10 limit hit first: %s (from the slug)", m2QuotaKind(h.Slug))
	}
	sum.Addf("T10 the limit came in batch %d, with %d VMs of this test accepted and not failed; tenant before the test: %s",
		h.Batch, h.Accepted, q.base)
	if q.atHit != nil {
		sum.Addf("T10 tenant counted right after the quota error: %s", *q.atHit)
	}
	sum.Addf("T10 stop at the first quota error: %s", q.stopVerdict)
	sum.Addf("T10 VMs: %d asked for in %d Increase calls, %d accepted by the API, %d ended in a creation error and were deleted by the plugin",
		q.requested, q.batches, len(q.vms), len(q.errored))
}

// update runs the plugin's Update and returns what it reported.
func (q *m2T10) update(t *testing.T) map[string]provider.State {
	t.Helper()
	got := map[string]provider.State{}
	if err := q.g.Update(t.Context(), func(id string, st provider.State) { got[id] = st }); err != nil {
		m2Errorf(t, "plugin Update: %s", m2PluginError(err))
	}
	return got
}

// teardown deletes, through the plugin's Decrease, every VM the plugin
// logged as created and every VM its Update still reports, then waits for
// each to answer 404, the ones it deleted itself included. The listing is
// not trusted alone: a VM it shows late is still in the plugin's log.
func (q *m2T10) teardown(t *testing.T) {
	if q.g == nil {
		t.Skip("the plugin is not initialized")
	}
	env := q.env
	all := maps.Clone(q.vms)
	for id := range q.update(t) {
		if _, ok := all[id]; !ok {
			all[id] = ""
		}
	}
	ids := slices.Sorted(maps.Keys(all))
	ctx, cancel := context.WithTimeout(t.Context(), m2T10DecreaseWait)
	start := time.Now()
	accepted, err := q.g.Decrease(ctx, ids)
	cancel()
	env.sum.Addf("T10 teardown Decrease(%d): %d accepted in %s, error returned %v",
		len(ids), len(accepted), time.Since(start).Round(time.Second), err != nil)
	if err != nil {
		// A VM the plugin is already deleting may refuse a second delete: the
		// wait below decides.
		m2Logf(t, "T10 teardown Decrease: %s", m2ErrString(err))
	}

	start = time.Now()
	left := q.awaitGone(t, all)
	env.sum.Addf("T10 teardown: %d of %d VMs confirmed gone (404 or deleted) within %s",
		len(all)-len(left), len(all), time.Since(start).Round(time.Second))
	if len(left) > 0 {
		m2Errorf(t, "%d VMs of T10 still exist after %s: the session cleanup takes over", len(left), m2T10GoneFor)
	}
	after := q.update(t)
	env.sum.Addf("T10 teardown: the plugin's Update reports %d VMs", len(after))
	if len(after) != 0 {
		m2Errorf(t, "the plugin still reports %d VMs after the teardown", len(after))
	}
}

// awaitGone reads each VM until it answers 404 or state deleted, within
// m2T10GoneFor, recording each deletion; it returns the IDs still there.
func (q *m2T10) awaitGone(t *testing.T, vms map[string]string) []string {
	env := q.env
	pending := slices.Sorted(maps.Keys(vms))
	deadline := time.Now().Add(m2T10GoneFor)
	for len(pending) > 0 {
		pending = slices.DeleteFunc(pending, func(id string) bool {
			inst, err := env.client.GetInstance(t.Context(), id)
			if !m2IsNotFound(err) && (err != nil || !m2InstanceGone(inst)) {
				return false
			}
			if err := env.ledger.Deleted(m2TypeVM, vms[id], id); err != nil {
				m2Errorf(t, "recording a deletion: %v", err)
			}
			return true
		})
		if len(pending) == 0 || time.Now().After(deadline) || t.Context().Err() != nil {
			break
		}
		time.Sleep(m2T10Poll)
	}
	return pending
}

// reportUsage adds the VM time and cost from the ledger, and fails the test
// when a VM outlived the lifetime cap.
func (q *m2T10) reportUsage(t *testing.T) {
	idx, err := m2SessionLedger(q.env)
	if err != nil {
		q.env.sum.Addf("usage: reading the ledger: %v", err)
		return
	}
	now := time.Now()
	u := m2SummarizeUsage(q.env, idx, now)
	longest := m2LongestVMLife(idx, now)
	q.env.sum.Addf("usage: T10 %d VMs, %.0f VM-seconds, estimated R$ %.4f at R$ %.6f/h; longest VM lifetime %s (cap %s)",
		u.VMs, u.Seconds, u.Cost(), m2BV1PricePerHour, longest.Round(time.Second), m2T10Lifetime)
	if longest > m2T10Lifetime {
		m2Errorf(t, "a VM of T10 lived %s, past the %s cap", longest.Round(time.Second), m2T10Lifetime)
	}
}

// m2FakeQuotaSlug is the slug of the fake tenant's quota errors.
const m2FakeQuotaSlug = "create_error_quota_instance"

// m2FakeQuotaTenant is the fake tenant with room for that many more VMs
// before its quota (none when room is 0), refused synchronously or, with
// async, in the VM.
func m2FakeQuotaTenant(room int, async bool) *m2Fake {
	tenant := m2FakeTenant()
	if room > 0 {
		tenant.quota = tenant.quotaHeld() + room
	}
	tenant.quotaAsync, tenant.quotaSlug = async, m2FakeQuotaSlug
	return tenant
}

// m2FakeT10 runs T10 against tenant in a subtest, audits the tenant, and
// returns whether T10 passed.
func m2FakeT10(t *testing.T, tenant *m2Fake) (*m2Fake, *m2Env, bool) {
	t.Helper()
	f := m2InstallFake(t, tenant)
	env := m2FakeEnv(t, f, m2FakeSession)
	passed := t.Run("T10", func(t *testing.T) { m2RunT10(t, env) })
	m2FakeAudit(t, f, env)
	return f, env, passed
}

// m2PluginWrites counts the plugin's VM creates and deletes.
func m2PluginWrites(f *m2Fake) (creates, deletes int) {
	writes := m2FakeWrites(f.Requests())
	return m2CountWrites(writes, "POST /compute/v1/instances (plugin)"), m2CountWrites(writes, "DELETE /compute/v1/instances/{id} (plugin)")
}

// m2WantLines fails the test for each want missing from the summary.
func m2WantLines(t *testing.T, env *m2Env, wants ...string) {
	t.Helper()
	lines := strings.Join(env.sum.Lines(), "\n")
	for _, want := range wants {
		if !strings.Contains(lines, want) {
			t.Errorf("summary lacks %q", want)
		}
	}
	if t.Failed() {
		t.Logf("summary:\n%s", lines)
	}
}

// The quota refuses the third create of the second batch with a 4xx: the
// plugin stops that Increase there, the test reports the refusal, and the
// teardown deletes the 7 VMs.
func TestM2_FakeT10QuotaSync(t *testing.T) {
	f, env, passed := m2FakeT10(t, m2FakeQuotaTenant(7, false))
	if !passed {
		t.Error("T10 failed against a synchronous quota")
	}
	m2WantLines(t, env,
		`T10 quota error: synchronous: HTTP 403 with slug "create_error_quota_instance" at the root of the body`,
		"T10 limit hit first: instances (from the slug)",
		"T10 the limit came in batch 2, with 7 VMs of this test accepted and not failed; tenant before the test: 4 VMs (0 of this test), 4 vCPU, 4096 RAM",
		"T10 tenant counted right after the quota error: 11 VMs (7 of this test), 11 vCPU, 11264 RAM",
		"T10 stop at the first quota error: observed: Increase(5) stopped at attempt 3 of 5, its first quota error",
		"T10 VMs: 10 asked for in 2 Increase calls, 7 accepted by the API, 0 ended in a creation error",
		"T10 teardown: 7 of 7 VMs confirmed gone",
		"T10 teardown: the plugin's Update reports 0 VMs",
		"usage: T10 7 VMs",
	)
	if creates, deletes := m2PluginWrites(f); creates != 8 || deletes != 7 {
		t.Errorf("the plugin sent %d creates and %d deletes, want 8 (7 accepted, then the refused one) and 7", creates, deletes)
	}
}

// The quota refuses the last create of a batch, where stopping cannot show:
// a probe Increase(2) at the quota makes one attempt only.
func TestM2_FakeT10QuotaSyncLastAttempt(t *testing.T) {
	f, env, passed := m2FakeT10(t, m2FakeQuotaTenant(9, false))
	if !passed {
		t.Error("T10 failed against a synchronous quota")
	}
	m2WantLines(t, env,
		"T10 stop at the first quota error: observed in a probe: Increase(2) at the quota made one attempt, refused for quota, and no second one",
		"T10 VMs: 12 asked for in 3 Increase calls, 9 accepted by the API",
	)
	if creates, _ := m2PluginWrites(f); creates != 11 {
		t.Errorf("the plugin sent %d creates, want 11: 9 accepted, the refused last one of batch 2, the refused probe", creates)
	}
}

// The quota refuses the 40th create, the last the cap allows: the probe
// that would show the stop does not run, so the cap holds.
func TestM2_FakeT10QuotaAtTheCap(t *testing.T) {
	f, env, passed := m2FakeT10(t, m2FakeQuotaTenant(m2T10MaxVMs-1, false))
	if !passed {
		t.Error("T10 failed against a quota at its cap")
	}
	m2WantLines(t, env,
		"T10 stop at the first quota error: not observed: the quota error came on the last attempt of its batch, and no probe was made: the cap of 40 VMs was reached",
		"T10 VMs: 40 asked for in 8 Increase calls, 39 accepted by the API",
	)
	if creates, _ := m2PluginWrites(f); creates != m2T10MaxVMs {
		t.Errorf("the plugin sent %d creates, want the cap, %d", creates, m2T10MaxVMs)
	}
}

// The quota accepts the creates and then fails the VMs: Update reports
// them deleting, the plugin logs their error slug and deletes them.
func TestM2_FakeT10QuotaAsync(t *testing.T) {
	f, env, passed := m2FakeT10(t, m2FakeQuotaTenant(7, true))
	if !passed {
		t.Error("T10 failed against an asynchronous quota")
	}
	m2WantLines(t, env,
		`T10 quota error: asynchronous: Increase accepted the create, then the VM showed status "creating_error_quota_instance" with error slug "create_error_quota_instance"`,
		"T10 limit hit first: instances (from the status), instances (from the slug)",
		"T10 the limit came in batch 2, with 7 VMs of this test accepted and not failed",
		"T10 stop at the first quota error: not applicable: the error is asynchronous",
		"T10 VMs: 10 asked for in 2 Increase calls, 10 accepted by the API, 3 ended in a creation error and were deleted by the plugin",
		"Update reports deleting x3, running x7",
		"T10 teardown: 10 of 10 VMs confirmed gone",
	)
	if creates, deletes := m2PluginWrites(f); creates != 10 || deletes != 10 {
		t.Errorf("the plugin sent %d creates and %d deletes, want 10 and 10 (3 by Update, 7 by Decrease)", creates, deletes)
	}
}

// A halt raised while Increase runs stops it before its next create: the
// watchdog's halt reaches the plugin through the Increase context. The halt
// cancels that context from another goroutine, so the fake holds the first
// create until the cancellation has arrived.
func TestM2_FakeT10HaltStopsIncrease(t *testing.T) {
	f := m2InstallFake(t, m2FakeQuotaTenant(0, false))
	env := m2FakeEnv(t, f, m2FakeSession)
	q := &m2T10{env: env, plog: &m2LogBuffer{}, group: env.cfg.GroupName(), setupBy: time.Now().Add(time.Minute),
		vms: map[string]string{}, errored: map[string]string{}}
	if !t.Run("Setup", q.setup) {
		t.FailNow()
	}
	f.mu.Lock()
	f.onPluginCreate = func(r *http.Request) {
		env.halt.Raise()
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}
	f.mu.Unlock()
	res, ok := q.increase(t, m2T10Batch)
	if !ok || res.Accepted != 1 || res.Err == nil {
		t.Errorf("Increase(%d) with a halt raised by its first create = %d accepted, %v; want 1 and an error", m2T10Batch, res.Accepted, res.Err)
	}
	if creates, _ := m2PluginWrites(f); creates != 1 {
		t.Errorf("the plugin sent %d creates after the halt, want only the one that raised it", creates)
	}
	if why := q.mayGrow(m2T10Batch); why != "the watchdog fired" {
		t.Errorf("mayGrow after the halt = %q", why)
	}
	m2FakeSessionCleanup(t, env)
	m2FakeAudit(t, f, env)
}

// m2ChildT10NoQuota runs T10 on a tenant without a quota: it must stop at
// its cap.
func m2ChildT10NoQuota(t *testing.T) m2ChildReport {
	f := m2InstallFake(t, m2FakeQuotaTenant(0, false))
	env := m2FakeEnv(t, f, m2FakeSession)
	return m2ChildReport{Runs: []m2ChildRun{m2ChildSession(t, f, env, "T10", m2RunT10)}}
}

// m2ChildT10Lifetime runs T10 on a tenant without a quota and a growth
// window of seconds: it must stop after one batch.
func m2ChildT10Lifetime(t *testing.T) m2ChildReport {
	f := m2InstallFake(t, m2FakeQuotaTenant(0, false))
	prev := m2T10GrowFor
	m2T10GrowFor = 3 * time.Second
	t.Cleanup(func() { m2T10GrowFor = prev })
	env := m2FakeEnv(t, f, m2FakeSession)
	return m2ChildReport{Runs: []m2ChildRun{m2ChildSession(t, f, env, "T10", m2RunT10)}}
}

// Without a quota error, T10 stops at 40 VMs, deletes them all, and fails:
// the plugin's handling of an exhausted quota was not exercised.
func TestM2_FakeT10StopsAtTheCap(t *testing.T) {
	run := m2RunChild(t, "t10-no-quota", 5*time.Minute).Run(t, "T10")
	if run.Passed {
		t.Error("T10 passed without a quota error")
	}
	if n := m2CountWrites(run.Writes, "POST /compute/v1/instances (plugin)"); n != m2T10MaxVMs {
		t.Errorf("the plugin sent %d creates, want the cap, %d", n, m2T10MaxVMs)
	}
	if !slices.ContainsFunc(run.Summary, func(l string) bool {
		return strings.Contains(l, "T10 growth ended without a quota error: the cap of 40 VMs was reached")
	}) {
		t.Errorf("the summary does not say the cap stopped T10: %q", run.Summary)
	}
	for _, p := range run.Problems {
		t.Error(p)
	}
}

// T10 stops growing when the lifetime cap leaves no time for another batch.
func TestM2_FakeT10StopsAtTheLifetimeCap(t *testing.T) {
	run := m2RunChild(t, "t10-lifetime", 5*time.Minute).Run(t, "T10")
	if run.Passed {
		t.Error("T10 passed without a quota error")
	}
	if n := m2CountWrites(run.Writes, "POST /compute/v1/instances (plugin)"); n != m2T10Batch {
		t.Errorf("the plugin sent %d creates, want one batch, %d", n, m2T10Batch)
	}
	if !slices.ContainsFunc(run.Summary, func(l string) bool { return strings.Contains(l, "lifetime cap leaves no time for another batch") }) {
		t.Errorf("the summary does not say the lifetime cap stopped T10: %q", run.Summary)
	}
	for _, p := range run.Problems {
		t.Error(p)
	}
}

func TestM2_T10Helpers(t *testing.T) {
	// Real hclog lines, with the implied args the plugin's Init adds.
	var buf strings.Builder
	lg := hclog.New(&hclog.LoggerOptions{Name: "plugin", Output: &buf, Level: hclog.Trace}).With("group", "m2t-s", "region", "br-se1")
	lg.Debug("instance created", "instance", m2FixtureVMID, "name", "m2t-s-0123abcd")
	lg.Error("creating instance failed", "name", "m2t-s-0123abce", "slug", "bad_request", "err", "x")
	lg.Error("creating instance failed", "name", "m2t-s-0123abcf", "slug", "create_error_quota_vcpu", "err", `creating: slug "q"`)
	lg.Error("creating instance failed", "name", "m2t-s-0123abd0", "slug", "", "err", "timeout")
	lg.Debug("instance created", "instance", m2FixtureOtherID, "name", "m2t-s-0123abd1")
	lg.Error("instance creation failed, deleting it", "instance", m2FixtureVMID, "status", "creating_error_quota_ram",
		"error_slug", "create_error_quota_ram", "error_message", "tenant acme-corp has no quota")
	events := m2IncreaseEvents(buf.String())
	want := []m2IncreaseEvent{{Created: true}, {Slug: "bad_request"}, {Slug: "create_error_quota_vcpu"}, {Slug: ""}, {Created: true}}
	if !slices.Equal(events, want) {
		t.Errorf("m2IncreaseEvents() = %+v, want %+v", events, want)
	}
	if at, after := m2QuotaStop(events); at != 3 || after != 2 {
		t.Errorf("m2QuotaStop() = %d, %d; want the quota error at 3 and 2 attempts after it", at, after)
	}
	if at, after := m2QuotaStop(events[:2]); at != 0 || after != 0 {
		t.Errorf("m2QuotaStop(no quota) = %d, %d", at, after)
	}
	m := m2CreationFailedRE.FindStringSubmatch(buf.String())
	if m == nil || m[1] != m2FixtureVMID || m[2] != "creating_error_quota_ram" || m2LogValue(m[3]) != "create_error_quota_ram" {
		t.Errorf("m2CreationFailedRE = %q", m)
	}

	for s, want := range map[string]string{
		"create_error_quota_instance":      "instances",
		"creating_error_quota_vcpu":        "vCPU",
		"create_error_quota_ram":           "RAM",
		"creating_error_quota":             "none named by the slug",
		"creating_error_capacity":          "capacity (not a quota)",
		"creating_error_quota_floating_ip": "public IPs",
	} {
		if got := m2QuotaKind(s); got != want {
			t.Errorf("m2QuotaKind(%q) = %q, want %q", s, got, want)
		}
	}

	one, two := 1, 2
	mt := func(vcpu, ram *int) *compute.InstanceTypes { return &compute.InstanceTypes{Vcpus: vcpu, Ram: ram} }
	vms := []compute.Instance{
		{ID: "a", State: "running", Status: "completed", MachineType: mt(&one, &two)},
		{ID: "b", State: "stopped", Status: "completed", MachineType: mt(&two, &two)},
		{ID: "c", State: "error", Status: "creating_error_quota_ram", MachineType: mt(&one, &one)},
		{ID: "d", State: "running", Status: "deleting", MachineType: mt(&one, &one)},
		{ID: "e", State: "deleted", Status: "deleted"},
		{ID: "f", State: "new", Status: "provisioning"},
	}
	got := m2CountTenant(vms, map[string]string{"a": "", "c": "", "f": ""})
	if want := (m2TenantCount{VMs: 3, VCPU: 3, RAM: 4, Ours: 2, Unsized: 1}); got != want {
		t.Errorf("m2CountTenant() = %+v, want %+v", got, want)
	}

	if m2T10WorstCase != 28*time.Minute || m2SuggestTimeout(m2T10WorstCase+m2T10Margin) != 50 {
		t.Errorf("T10 worst case %s, suggested -timeout %dm; want 28m and 50m", m2T10WorstCase, m2SuggestTimeout(m2T10WorstCase+m2T10Margin))
	}
	if m2T10GrowFor+m2T10DecreaseWait+m2T10GoneWait != m2T10Lifetime {
		t.Errorf("growth %s plus the teardown waits do not add up to the %s lifetime cap", m2T10GrowFor, m2T10Lifetime)
	}
}
