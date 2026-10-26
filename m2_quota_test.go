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
	"sync/atomic"
	"testing"
	"time"

	"github.com/MagaluCloud/mgc-sdk-go/compute"
	"github.com/hashicorp/go-hclog"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
)

// T10: the tenant's VM limit, and the plugin's pause after a creation
// failure.
//
// The plugin is asked for VMs in batches until a create fails. On the real
// tenant an exhausted quota is a generic creation error: the create is
// accepted, and seconds later the VM is in status creating_error with slug
// create_instance.error. So the first creation failure of any kind, refused
// at once or found later by Update, marks the limit. Once every VM of the
// test is running or gone, the test records L, the tenant's VMs alive and
// not in error (the ones that existed before the test included), and
// confirms it three ways:
//   - pause: while the plugin's creation pause runs, Increase(1) returns 0
//     with an error about the pause, and no create reaches the wire;
//   - stable: once the pause is over, one more create fails again, with the
//     tenant at the same L;
//   - freed: with one VM of the test deleted and the pause over, one more
//     create reaches running.
//
// A sample only counts the failure of its own VM. If another VM of the
// test fails while a sample runs, the sample proves nothing.
//
// No endpoint reads compute quotas: neither mgc-sdk-go v1.21.1 nor the
// Magalu CLI's OpenAPI documents (MagaluCloud/magalu e072245) have one. So L
// is measured, not read.

// T10 caps and timings. Every wait has a bound.
const (
	// m2T10Batch VMs are asked of the plugin per Increase while growing.
	m2T10Batch = 5
	// m2T10MaxVMs caps the creates the test asks for, all included.
	m2T10MaxVMs = 40
	// m2T10Samples of them are kept for the confirmation: the pause check,
	// the second sample and the create after freeing one VM.
	m2T10Samples = 3
	// m2T10SetupWait bounds the claim, the baseline reads and Init.
	m2T10SetupWait = 3 * time.Minute
	// m2T10ReadyWait bounds the wait for a batch to settle: each VM running,
	// or in a creation error.
	m2T10ReadyWait = 5 * time.Minute
	// m2T10SampleWait bounds the wait for a single create to fail or run.
	m2T10SampleWait = 3 * time.Minute
	// m2T10PauseWait bounds the wait for the plugin's 1-minute creation
	// pause to end.
	m2T10PauseWait = 2 * time.Minute
	// m2T10MinBatch is the least growth time left to start another batch.
	m2T10MinBatch = 2 * time.Minute
	// m2T10CreateBound bounds one create inside Increase: the plugin's HTTP
	// timeout (60 s, one attempt) plus a margin.
	m2T10CreateBound = m2HTTPTimeout + 10*time.Second
	// m2T10DecreaseWait bounds the teardown's Decrease, and m2T10GoneWait a
	// wait for VMs to answer 404.
	m2T10DecreaseWait = 3 * time.Minute
	m2T10GoneWait     = 5 * time.Minute
	// m2T10GrowWindow is how long after the first create growth may go on.
	m2T10GrowWindow = 12 * time.Minute
	// m2T10Margin is kept before the -timeout deadline for the session
	// cleanup.
	m2T10Margin = 15 * time.Minute
)

// m2T10ConfirmWait bounds the confirmation after the first failure: the
// wait for every VM of the test to settle, the pause, the second sample,
// freeing one VM, the pause again and the last create.
const m2T10ConfirmWait = m2T10ReadyWait + 2*m2T10PauseWait + 2*m2T10SampleWait + m2T10GoneWait

// m2T10Lifetime bounds how long any VM of the test lives: growth, the
// confirmation, then the teardown's Decrease and the wait for 404.
const m2T10Lifetime = m2T10GrowWindow + m2T10ConfirmWait + m2T10DecreaseWait + m2T10GoneWait

// m2T10WorstCase is the setup plus the lifetime bound.
const m2T10WorstCase = m2T10SetupWait + m2T10Lifetime

// The fake tenant changes these: m2T10Need is the least time to the
// -timeout deadline that T10 starts with; the others pace and bound its
// waits. m2T10Sleep waits out the plugin's creation pause; against the fake
// it moves the plugin's clock instead of sleeping.
var (
	m2T10Need      = m2T10WorstCase + m2T10Margin
	m2T10GrowFor   = m2T10GrowWindow
	m2T10ReadyFor  = m2T10ReadyWait
	m2T10SampleFor = m2T10SampleWait
	m2T10GoneFor   = m2T10GoneWait
	m2T10Poll      = m2StatePoll
	m2T10Sleep     = func(_ *m2T10, d time.Duration) { time.Sleep(d) }
)

// m2GenericCreateError is the message of the generic creation error that
// the real tenant gave at its VM limit.
const m2GenericCreateError = "An error occurred while creating your instance. Please try again later or contact support for assistance."

// TestM2_T10_Quota runs T10 on the real API. It has its own session,
// claimed before anything is armed, its own ledger and its own cleanup:
//
//	M2_CONFIRM=yes M2_SSH_KEY_NAME=<key> go test -tags integration \
//	  -run '^TestM2_T10_Quota$' -count=1 -p 1 -timeout 60m -v .
//
// with MGC_API_KEY in the environment and M2_SESSION unset. The limit is
// the tenant's: nothing else may need to create VMs while it runs.
func TestM2_T10_Quota(t *testing.T) {
	m2RunT10(t, m2Setup(t))
}

// m2PostCounter wraps the transport that the plugin's client takes at Init
// and counts the VM creates that reach it: POST .../compute/v1/instances.
// It sees the wire, so it does not depend on what the plugin logs.
type m2PostCounter struct {
	next    http.RoundTripper
	creates atomic.Int64
}

// RoundTrip implements http.RoundTripper.
func (c *m2PostCounter) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/compute/v1/instances") {
		c.creates.Add(1)
	}
	return c.next.RoundTrip(r)
}

// Creates returns the VM creates seen so far.
func (c *m2PostCounter) Creates() int { return int(c.creates.Load()) }

// m2T10 is the state of one T10 run.
type m2T10 struct {
	env   *m2Env
	g     *InstanceGroup
	plog  *m2LogBuffer
	group string
	// setupBy bounds the claim, the baseline reads and Init.
	setupBy time.Time
	// skew moves the plugin's clock ahead of the wall clock; only the fake
	// tenant moves it.
	skew atomic.Int64
	// posts counts the plugin's creates on the wire.
	posts *m2PostCounter

	// The machine type's size, and the tenant before the test: counts only.
	vmVCPU, vmRAM int
	base          m2TenantCount

	// requested counts the creates asked of the plugin; attempts the create
	// attempts it logged; vms are the VMs it logged as created, by ID, with
	// their names; errored the ones it found in a creation error.
	requested int
	attempts  int
	batches   int
	vms       map[string]string
	errored   map[string]string
	// firstIncrease starts the lifetime clock.
	firstIncrease time.Time
	// stop, once set, ends growth: why it ended before a creation failure.
	stop string

	// first is the first creation failure, second the second sample's.
	first, second *m2T10Failure
	// The three confirmations and what was seen of each.
	pauseHeld, stable, freedRuns              bool
	pauseVerdict, stableVerdict, freedVerdict string
	// notSettled says why the confirmation did not start, if it did not.
	notSettled string
}

// m2T10Failure is a creation failure.
type m2T10Failure struct {
	Async bool
	// HTTPStatus is the status of a synchronous refusal.
	HTTPStatus int
	// Status is the VM status of an asynchronous failure.
	Status  string
	Slug    string
	Message string
	Batch   int
	// VM is the ID of the VM of an asynchronous failure.
	VM string
	// Tenant is the tenant as a listing saw it: for the first failure once
	// every VM of the test settled, for a sample's right after it.
	Tenant *m2TenantCount
}

// form renders the failure for the summary.
func (f *m2T10Failure) form() string {
	if f.Async {
		return fmt.Sprintf("asynchronous: the create was accepted, then the VM showed status %q with error slug %q and %s",
			f.Status, f.Slug, m2SafeMessage(f.Message))
	}
	return fmt.Sprintf("synchronous: HTTP %d with slug %q and %s", f.HTTPStatus, f.Slug, m2SafeMessage(f.Message))
}

// m2SafeMessage renders an API error message for the summary. Only a
// message known to carry no tenant data is quoted; any other stays in the
// raw log.
func m2SafeMessage(msg string) string {
	switch msg {
	case "":
		return "no message"
	case m2GenericCreateError:
		return fmt.Sprintf("message %q", msg)
	}
	return fmt.Sprintf("a message of %d characters, kept in the raw log", len(msg))
}

// m2TenantCount is what counts against a limit: the VMs that are not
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

// m2CountTenant counts vms against the limits; ours names this test's.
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

// m2QuotaKind names the limit a slug or status points to.
func m2QuotaKind(s string) string {
	switch {
	case strings.Contains(s, "instance") && strings.Contains(s, "quota"):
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
	return "none named"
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
	t.Run("Grow", q.grow)
	t.Run("Confirm", q.confirm)
	t.Run("Teardown", q.teardown)
	q.report(t)
}

// setup reads the machine type's size and the tenant's counts, and
// initializes the plugin group, with no public IP and no security group,
// on a transport that counts its creates.
func (q *m2T10) setup(t *testing.T) {
	env := q.env
	ctx, cancel := context.WithDeadline(t.Context(), q.setupBy)
	defer cancel()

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
	// The plugin's client takes http.DefaultTransport at Init: wrapped for
	// the call, it counts every create the plugin sends.
	prev := http.DefaultTransport
	q.posts = &m2PostCounter{next: prev}
	http.DefaultTransport = q.posts
	start := time.Now()
	info, err := q.g.Init(ctx, m2PluginLogger(env, q.plog), provider.Settings{
		ConnectorConfig: provider.ConnectorConfig{Username: env.cfg.Username},
	})
	http.DefaultTransport = prev
	if err != nil {
		q.g = nil
		m2Fatalf(t, "plugin Init: %s", m2PluginError(err))
	}
	q.g.now = func() time.Time { return time.Now().Add(time.Duration(q.skew.Load())) }
	env.sum.Addf("T10 plugin Init: ok in %s, max size %d, no public IP, no security group; its creates are counted on the wire",
		time.Since(start).Round(time.Millisecond), info.MaxSize)
}

// growUntil is when growth must end for every VM to be deleted within
// m2T10Lifetime of the first create.
func (q *m2T10) growUntil() time.Time {
	if q.firstIncrease.IsZero() {
		return time.Now().Add(m2T10GrowFor)
	}
	return q.firstIncrease.Add(m2T10GrowFor)
}

// mayGrow returns why n more creates may not be asked for while growing,
// or "".
func (q *m2T10) mayGrow(n int) string {
	switch {
	case q.stop != "":
		return q.stop
	case q.env.halt.Raised():
		return "the watchdog fired"
	case n <= 0 || q.requested+n > m2T10MaxVMs-m2T10Samples:
		return fmt.Sprintf("the cap of %d creates, %d of them kept for the confirmation, was reached", m2T10MaxVMs, m2T10Samples)
	case !q.firstIncrease.IsZero() && time.Until(q.growUntil()) < m2T10MinBatch:
		// The lifetime clock starts with the first create.
		return fmt.Sprintf("the %s growth window leaves no time for another batch", m2T10GrowWindow)
	}
	return ""
}

// grow asks the plugin for VMs in batches until a create fails, a cap is
// reached, or something else goes wrong. At the first failure it checks the
// pause at once, while it runs.
func (q *m2T10) grow(t *testing.T) {
	if q.g == nil {
		t.Skip("the plugin is not initialized")
	}
	for q.first == nil {
		n := min(m2T10Batch, m2T10MaxVMs-m2T10Samples-q.requested)
		if why := q.mayGrow(n); why != "" {
			if q.stop == "" {
				q.env.sum.Addf("T10 growth ended without a creation failure: %s", why)
			}
			break
		}
		q.batches++
		res, ok := q.increase(t, n, fmt.Sprintf("batch %d", q.batches))
		if !ok {
			break
		}
		at, after := m2FailStop(res.Events)
		switch {
		case at > 0:
			if after > 0 {
				m2Errorf(t, "T10 batch %d: Increase(%d) made %d more attempts after a failed create", q.batches, n, after)
			}
			q.first = q.syncFailure(res)
			q.checkPause(t)
		case res.Err != nil:
			m2Errorf(t, "T10 batch %d: Increase(%d): %s", q.batches, n, m2ErrString(res.Err))
			q.stop = "Increase was cut short"
		}
		q.settle(t)
	}
	if q.first == nil {
		m2Errorf(t, "T10 not exercised: no create failed within %d creates, so the limit and the pause were not seen", q.requested)
	}
}

// m2T10Increase is one Increase as T10 saw it.
type m2T10Increase struct {
	Accepted int
	Err      error
	Events   []m2IncreaseEvent
	// Sent is the number of creates that reached the wire.
	Sent int
}

// increase asks the plugin for n VMs, bound in time and by the halt, and
// records in the ledger every VM it logs as created. While growing, the
// bound also ends at the growth window. It returns false when nothing could
// be asked.
func (q *m2T10) increase(t *testing.T, n int, what string) (m2T10Increase, bool) {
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

	bound := time.Duration(n) * m2T10CreateBound
	if q.first == nil {
		bound = min(bound, time.Until(q.growUntil()))
	}
	ctx, cancel := context.WithTimeout(t.Context(), bound)
	ictx, unbind := env.halt.Bind(ctx)
	mark, posts := q.plog.Len(), q.posts.Creates()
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
	res := m2T10Increase{Accepted: accepted, Err: err, Events: m2IncreaseEvents(logs), Sent: q.posts.Creates() - posts}
	q.attempts += len(res.Events)
	env.sum.Addf("T10 %s: Increase(%d) returned %d accepted in %s (bound %s), %d attempts logged, %d creates on the wire, error returned %v",
		what, n, accepted, elapsed.Round(time.Millisecond), bound.Round(time.Second), len(res.Events), res.Sent, err != nil)
	if res.Sent != len(res.Events) {
		m2Errorf(t, "T10 %s: the plugin logged %d create attempts but %d creates reached the wire", what, len(res.Events), res.Sent)
	}
	if elapsed >= bound {
		m2Errorf(t, "T10 %s: Increase(%d) did not return within %s", what, n, bound)
		q.stop = "Increase hit its time bound"
	}
	return res, true
}

// syncFailure is the creation failure of an Increase whose create was
// refused, from its API error.
func (q *m2T10) syncFailure(res m2T10Increase) *m2T10Failure {
	f := &m2T10Failure{Batch: q.batches}
	if at, _ := m2FailStop(res.Events); at > 0 {
		f.Slug = res.Events[at-1].Slug
	}
	if errs := m2APIErrors(res.Err); len(errs) > 0 {
		f.HTTPStatus, f.Slug, f.Message = errs[0].StatusCode, errs[0].Slug, errs[0].Message
	}
	return f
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

// m2FailStop reads the attempts of one Increase: the position, from 1, of
// the first failed create, 0 without one, and how many attempts came after
// it, which the creation pause must prevent.
func m2FailStop(events []m2IncreaseEvent) (at, after int) {
	for i, e := range events {
		switch {
		case at > 0:
			after++
		case !e.Created:
			at = i + 1
		}
	}
	return at, after
}

// m2CreationFailedRE finds a VM the plugin's Update found in a creation
// error: its ID, status, error slug and error message.
var m2CreationFailedRE = regexp.MustCompile(
	`instance creation failed, deleting it:[^\n]*?\sinstance=(\S+)[^\n]*?\sstatus=(\S+)[^\n]*?\serror_slug=("(?:[^"\\]|\\.)*"|\S*)` +
		`(?:[^\n]*?\serror_message=("(?:[^"\\]|\\.)*"|\S*))?`)

// creationFailures returns the creation failures logged since mark that
// were not seen before, recording them.
func (q *m2T10) creationFailures(mark int) []*m2T10Failure {
	var out []*m2T10Failure
	for _, m := range m2CreationFailedRE.FindAllStringSubmatch(q.plog.Since(mark), -1) {
		if _, seen := q.errored[m[1]]; seen {
			continue
		}
		q.errored[m[1]] = m[2]
		out = append(out, &m2T10Failure{Async: true, Status: m[2], Slug: m2LogValue(m[3]), Message: m2LogValue(m[4]),
			Batch: q.batches, VM: m[1]})
	}
	return out
}

// settle runs the plugin's Update until every VM of the test is running or
// was found in a creation error, within m2T10ReadyFor and the growth
// window. The first creation failure found here is the limit: the pause is
// checked at once, and the tenant is counted once the batch has settled.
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
		if failures := q.creationFailures(mark); len(failures) > 0 && q.first == nil {
			q.first = failures[0]
			q.checkPause(t)
		}
		if strings.Contains(q.plog.Since(mark), "did not become ready within creation_timeout") {
			m2Errorf(t, "T10 batch %d: the plugin timed out a VM's creation", q.batches)
			q.stop = "a VM did not become ready within creation_timeout"
		}
		pending = len(q.unsettled(states))
		if pending == 0 || time.Now().After(deadline) || env.halt.Raised() {
			break
		}
		time.Sleep(m2T10Poll)
	}
	env.sum.Addf("T10 batch %d settled in %s: Update reports %s; %d of this test's VMs in a creation error, %d not running yet",
		q.batches, time.Since(start).Round(time.Second), m2StateCounts(states), len(q.errored), pending)
	if pending > 0 && q.stop == "" && q.first == nil {
		q.stop = fmt.Sprintf("batch %d did not settle in time", q.batches)
	}
	q.countTenant(t)
}

// unsettled returns the VMs of the test that are neither running nor known
// gone: still being created, or not listed yet. Any of them may still fail.
func (q *m2T10) unsettled(states map[string]provider.State) []string {
	var out []string
	for id := range q.vms {
		if _, bad := q.errored[id]; !bad && states[id] != provider.StateRunning {
			out = append(out, id)
		}
	}
	return out
}

// awaitSettled waits, within m2T10ReadyFor, until every VM of the test is
// running or gone. A VM still being created could fail later, during a
// sample, so no sample may start before; and L counts only VMs whose fate
// is known.
func (q *m2T10) awaitSettled(t *testing.T) bool {
	deadline := time.Now().Add(m2T10ReadyFor)
	mark := q.plog.Len()
	for {
		states := q.update(t)
		q.creationFailures(mark) // late failures of earlier creates
		pending := q.unsettled(states)
		switch {
		case len(pending) == 0:
			return true
		case time.Now().After(deadline) || q.env.halt.Raised():
			q.notSettled = fmt.Sprintf("%d VMs of the test still neither running nor gone after %s", len(pending), m2T10ReadyFor)
			m2Errorf(t, "T10 not settled: %s; the confirmation did not start", q.notSettled)
			return false
		}
		time.Sleep(m2T10Poll)
	}
}

// countTenant lists the tenant, records the API's created_at of the test's
// VMs, and returns the counts; nil when the listing failed.
func (q *m2T10) countTenant(t *testing.T) *m2TenantCount {
	env := q.env
	vms, err := env.client.ListInstances(t.Context())
	if err != nil {
		m2Errorf(t, "listing the tenant's VMs: %v", err)
		return nil
	}
	for i := range vms {
		if name, ok := q.vms[vms[i].ID]; ok && !vms[i].CreatedAt.IsZero() {
			if err := env.ledger.CreatedAt(m2TypeVM, name, vms[i].ID, 0, vms[i].CreatedAt); err != nil {
				m2Errorf(t, "recording a plugin VM: %v", err)
			}
		}
	}
	c := m2CountTenant(vms, q.vms)
	return &c
}

// checkPause asks the plugin for one VM while its creation pause runs: it
// must return 0 with an error about the pause, and send no create.
func (q *m2T10) checkPause(t *testing.T) {
	left := q.g.tracker.creationPauseLeft(q.g.clock())
	if left <= 0 {
		q.pauseVerdict = "did not hold: the plugin did not pause creations after the failed create"
		m2Errorf(t, "T10 %s", q.pauseVerdict)
		return
	}
	res, ok := q.increase(t, 1, "pause check")
	mentions := res.Err != nil && strings.Contains(res.Err.Error(), "paused")
	q.pauseHeld = ok && res.Accepted == 0 && mentions && res.Sent == 0
	q.pauseVerdict = fmt.Sprintf("Increase(1) with %s of the pause left returned %d accepted, an error about the pause %v, and %d creates on the wire",
		left.Round(time.Second), res.Accepted, mentions, res.Sent)
	if !q.pauseHeld {
		q.pauseVerdict = "did not hold: " + q.pauseVerdict
		m2Errorf(t, "T10 the pause %s", q.pauseVerdict)
		return
	}
	q.pauseVerdict = "held: " + q.pauseVerdict
}

// awaitPauseEnd waits, within m2T10PauseWait, until the plugin's creation
// pause is over.
func (q *m2T10) awaitPauseEnd(t *testing.T) bool {
	deadline := time.Now().Add(m2T10PauseWait)
	for {
		left := q.g.tracker.creationPauseLeft(q.g.clock())
		switch {
		case left <= 0:
			return true
		case time.Now().After(deadline) || q.env.halt.Raised():
			m2Errorf(t, "T10 the plugin's creation pause did not end within %s", m2T10PauseWait)
			return false
		}
		m2T10Sleep(q, min(left+500*time.Millisecond, max(time.Until(deadline), 0)+time.Millisecond))
	}
}

// sample asks the plugin for one VM and waits, within m2T10SampleFor, until
// that VM fails or runs. It returns the failure, with the tenant counted
// right after it, or the VM's outcome. Only the failure of the VM this
// sample's Increase created counts: if another VM of the test fails
// meanwhile, the count may have moved, and the sample is inconclusive.
func (q *m2T10) sample(t *testing.T, what string) (*m2T10Failure, string) {
	known := maps.Clone(q.vms)
	res, ok := q.increase(t, 1, what)
	if !ok {
		return nil, "not asked"
	}
	if at, _ := m2FailStop(res.Events); at > 0 {
		f := q.syncFailure(res)
		f.Tenant = q.countTenant(t)
		return f, "failed"
	}
	if res.Accepted != 1 {
		return nil, "not accepted: " + m2ErrString(res.Err)
	}
	var ids []string
	for vm := range q.vms {
		if _, old := known[vm]; !old {
			ids = append(ids, vm)
		}
	}
	if len(ids) != 1 {
		return nil, fmt.Sprintf("inconclusive: the plugin logged %d new VMs for one accepted create", len(ids))
	}
	id := ids[0]
	deadline := time.Now().Add(m2T10SampleFor)
	mark := q.plog.Len()
	for {
		states := q.update(t)
		var own *m2T10Failure
		for _, f := range q.creationFailures(mark) {
			if f.VM != id {
				return nil, "inconclusive: another VM of the test failed during the sample"
			}
			own = f
		}
		if own != nil {
			own.Tenant = q.countTenant(t)
			return own, "failed"
		}
		if states[id] == provider.StateRunning {
			return nil, "reached running"
		}
		if time.Now().After(deadline) || q.env.halt.Raised() {
			return nil, fmt.Sprintf("neither failed nor ran within %s", m2T10SampleFor)
		}
		time.Sleep(m2T10Poll)
	}
}

// confirm checks that the first failure was the limit: one more create
// after the pause fails at the same count, and one create after freeing a
// VM of the test runs.
func (q *m2T10) confirm(t *testing.T) {
	if q.first == nil {
		t.Skip("no creation failure to confirm")
	}
	q.stableVerdict, q.freedVerdict = "not checked: the VMs of the test did not settle", "not checked: the VMs of the test did not settle"
	if !q.awaitSettled(t) {
		return
	}
	if q.first.Tenant = q.countTenant(t); q.first.Tenant == nil {
		t.Fatal("the tenant could not be counted at the failure")
	}
	limit := q.first.Tenant.VMs

	q.stableVerdict = "not checked: the pause did not end"
	if !q.awaitPauseEnd(t) {
		return
	}
	var outcome string
	q.second, outcome = q.sample(t, "second sample")
	switch {
	case q.second == nil && strings.HasPrefix(outcome, "inconclusive"):
		q.stableVerdict = "not confirmed: the second sample was " + outcome
	case q.second == nil:
		now := q.countTenant(t)
		q.stableVerdict = fmt.Sprintf("not a stable limit: the second sample %s, with the tenant at %s", outcome, now)
	case q.second.Tenant == nil:
		q.stableVerdict = "not checked: the tenant could not be counted at the second failure"
	case q.second.Tenant.VMs != limit:
		q.stableVerdict = fmt.Sprintf("not a stable limit: the second sample failed with the tenant at %d VMs, the first failure at %d",
			q.second.Tenant.VMs, limit)
	default:
		q.stable = true
		q.stableVerdict = fmt.Sprintf("failed again with the tenant at %d VMs, %s", limit, q.second.form())
	}
	if !q.stable {
		m2Errorf(t, "T10 second sample: %s", q.stableVerdict)
		q.freedVerdict = "not checked: the limit is not confirmed"
		return
	}
	if left := q.g.tracker.creationPauseLeft(q.g.clock()); left <= 0 {
		m2Errorf(t, "T10 the plugin did not pause creations again after the second failure")
	}
	q.freeOneAndCreate(t)
}

// freeOneAndCreate deletes one running VM of the test through the plugin,
// waits for its 404 and for the pause to end, then asks for one VM, which
// must run.
func (q *m2T10) freeOneAndCreate(t *testing.T) {
	states := q.update(t)
	running := slices.Sorted(maps.Keys(states))
	running = slices.DeleteFunc(running, func(id string) bool { return states[id] != provider.StateRunning })
	if len(running) == 0 {
		q.freedVerdict = "not checked: no VM of the test is running"
		m2Errorf(t, "T10 %s", q.freedVerdict)
		return
	}
	id := running[0]
	ctx, cancel := context.WithTimeout(t.Context(), m2T10DecreaseWait)
	accepted, err := q.g.Decrease(ctx, []string{id})
	cancel()
	if len(accepted) != 1 {
		q.freedVerdict = "not checked: Decrease(1) failed: " + m2ErrString(err)
		m2Errorf(t, "T10 %s", q.freedVerdict)
		return
	}
	if left := q.awaitGone(t, map[string]string{id: q.vms[id]}); len(left) > 0 {
		q.freedVerdict = fmt.Sprintf("not checked: the freed VM still exists after %s", m2T10GoneFor)
		m2Errorf(t, "T10 %s", q.freedVerdict)
		return
	}
	if !q.awaitPauseEnd(t) {
		q.freedVerdict = "not checked: the pause did not end"
		return
	}
	f, outcome := q.sample(t, "create after freeing one VM")
	if f == nil && outcome == "reached running" {
		q.freedRuns = true
		q.freedVerdict = "the create reached running with one VM of the test freed"
		return
	}
	q.freedVerdict = "the create after freeing one VM failed: " + outcome
	if f != nil {
		q.freedVerdict += ", " + f.form()
	}
	m2Errorf(t, "T10 %s", q.freedVerdict)
}

// report adds the findings to the summary.
func (q *m2T10) report(t *testing.T) {
	sum := q.env.sum
	sum.Addf("T10 creates: %d asked for, %d attempts logged by the plugin, %d on the wire, %d accepted by the API, %d ended in a creation error and were deleted by the plugin",
		q.requested, q.attempts, q.posts.Creates(), len(q.vms), len(q.errored))
	if q.posts.Creates() != q.attempts {
		m2Errorf(t, "T10 the plugin logged %d create attempts but %d creates reached the wire", q.attempts, q.posts.Creates())
	}
	f := q.first
	if f == nil {
		sum.Addf("T10 result: not exercised, no create failed")
		return
	}
	if q.notSettled != "" {
		sum.Addf("T10 not settled: %s; the limit was not measured", q.notSettled)
	}
	if f.Tenant != nil {
		sum.Addf("T10 observed limit: %d VMs alive and not in error in the tenant once the first failure settled (%d before the test, %d of this test), %d vCPU, %d RAM in the API's unit",
			f.Tenant.VMs, q.base.VMs, f.Tenant.Ours, f.Tenant.VCPU, f.Tenant.RAM)
	}
	sum.Addf("T10 failure form: %s, in batch %d", f.form(), f.Batch)
	sum.Addf("T10 limit named by the failure: %s", m2QuotaKind(f.Slug+" "+f.Status))
	sum.Addf("T10 pause check: %s", q.pauseVerdict)
	sum.Addf("T10 second sample: %s", q.stableVerdict)
	sum.Addf("T10 after freeing one VM: %s", q.freedVerdict)
	if q.pauseHeld && q.stable && q.freedRuns {
		sum.Addf("T10 result: the limit is confirmed: the pause held, the limit is stable, and one VM freed makes room for one create")
		return
	}
	sum.Addf("T10 result: the limit is not confirmed")
	m2Errorf(t, "T10 the limit is not confirmed: pause held %v, stable %v, create after freeing one ran %v", q.pauseHeld, q.stable, q.freedRuns)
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
// when a VM outlived the lifetime bound.
func (q *m2T10) reportUsage(t *testing.T) {
	idx, err := m2SessionLedger(q.env)
	if err != nil {
		q.env.sum.Addf("usage: reading the ledger: %v", err)
		return
	}
	now := time.Now()
	u := m2SummarizeUsage(q.env, idx, now)
	longest := m2LongestVMLife(idx, now)
	q.env.sum.Addf("usage: T10 %d VMs, %.0f VM-seconds, estimated R$ %.4f at R$ %.6f/h; longest VM lifetime %s (bound %s)",
		u.VMs, u.Seconds, u.Cost(), m2BV1PricePerHour, longest.Round(time.Second), m2T10Lifetime)
	if longest > m2T10Lifetime {
		m2Errorf(t, "a VM of T10 lived %s, past the %s bound", longest.Round(time.Second), m2T10Lifetime)
	}
}

// m2FakeGenericLimit is the fake tenant with room for that many more VMs
// before its limit (none when room is 0), reached as on the real tenant:
// the create is accepted, then the VM shows the generic creation error.
func m2FakeGenericLimit(room int) *m2Fake {
	tenant := m2FakeTenant()
	if room > 0 {
		tenant.quota = tenant.quotaHeld() + room
	}
	tenant.quotaAsync, tenant.quotaStatus = true, "creating_error"
	tenant.quotaSlug, tenant.quotaMessage = "create_instance.error", m2GenericCreateError
	return tenant
}

// m2FakeQuotaLimit is the fake tenant with room for that many more VMs
// before a quota refused at once with HTTP 403 and a quota slug.
func m2FakeQuotaLimit(room int) *m2Fake {
	tenant := m2FakeTenant()
	tenant.quota, tenant.quotaSlug = tenant.quotaHeld()+room, "create_error_quota_instance"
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

// The limit comes as on the real tenant: accepted creates that end in the
// generic creation error. T10 confirms it: the pause holds with no create
// on the wire, a second sample fails at the same count, and a create runs
// once a VM is freed.
func TestM2_FakeT10GenericLimit(t *testing.T) {
	f, env, passed := m2FakeT10(t, m2FakeGenericLimit(7))
	if !passed {
		t.Error("T10 failed against a stable generic limit")
	}
	m2WantLines(t, env,
		"T10 observed limit: 11 VMs alive and not in error in the tenant once the first failure settled (4 before the test, 7 of this test), 11 vCPU, 11264 RAM",
		`T10 failure form: asynchronous: the create was accepted, then the VM showed status "creating_error" with error slug "create_instance.error" and message "`+m2GenericCreateError+`", in batch 2`,
		"T10 limit named by the failure: none named",
		"T10 pause check: held: Increase(1) with 1m0s of the pause left returned 0 accepted, an error about the pause true, and 0 creates on the wire",
		"T10 second sample: failed again with the tenant at 11 VMs",
		"T10 after freeing one VM: the create reached running with one VM of the test freed",
		"T10 creates: 13 asked for, 12 attempts logged by the plugin, 12 on the wire, 12 accepted by the API, 4 ended in a creation error",
		"T10 result: the limit is confirmed",
		"T10 teardown: 12 of 12 VMs confirmed gone",
	)
	if creates, deletes := m2PluginWrites(f); creates != 12 || deletes != 12 {
		t.Errorf("the plugin sent %d creates and %d deletes, want 12 and 12", creates, deletes)
	}
}

// The limit is a synchronous 403 with a quota slug: the failed create
// pauses the rest of its Increase, and T10 confirms the limit the same way.
func TestM2_FakeT10QuotaLimit(t *testing.T) {
	f, env, passed := m2FakeT10(t, m2FakeQuotaLimit(7))
	if !passed {
		t.Error("T10 failed against a stable quota limit")
	}
	m2WantLines(t, env,
		"T10 observed limit: 11 VMs alive and not in error in the tenant once the first failure settled (4 before the test, 7 of this test)",
		`T10 failure form: synchronous: HTTP 403 with slug "create_error_quota_instance" and a message of `,
		"T10 limit named by the failure: instances",
		"T10 batch 2: Increase(5) returned 2 accepted",
		"T10 pause check: held",
		"T10 second sample: failed again with the tenant at 11 VMs, synchronous: HTTP 403",
		"T10 after freeing one VM: the create reached running",
		"T10 creates: 13 asked for, 10 attempts logged by the plugin, 10 on the wire, 8 accepted by the API, 0 ended in a creation error",
		"T10 result: the limit is confirmed",
	)
	if creates, _ := m2PluginWrites(f); creates != 10 {
		t.Errorf("the plugin sent %d creates, want 10: 7 accepted and the refused 8th, the refused sample, the create after freeing one", creates)
	}
}

// A halt raised while Increase runs stops it before its next create: the
// watchdog's halt reaches the plugin through the Increase context. The halt
// cancels that context from another goroutine, so the fake holds the first
// create until the cancellation has arrived.
func TestM2_FakeT10HaltStopsIncrease(t *testing.T) {
	f := m2InstallFake(t, m2FakeGenericLimit(0))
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
	res, ok := q.increase(t, m2T10Batch, "batch 1")
	if !ok || res.Accepted != 1 || res.Err == nil {
		t.Errorf("Increase(%d) with a halt raised by its first create = %d accepted, %v; want 1 and an error", m2T10Batch, res.Accepted, res.Err)
	}
	if creates, _ := m2PluginWrites(f); creates != 1 || q.posts.Creates() != 1 {
		t.Errorf("the plugin sent %d creates (%d counted on the wire) after the halt, want only the one that raised it", creates, q.posts.Creates())
	}
	if why := q.mayGrow(m2T10Batch); why != "the watchdog fired" {
		t.Errorf("mayGrow after the halt = %q", why)
	}
	m2FakeSessionCleanup(t, env)
	m2FakeAudit(t, f, env)
}

// m2ChildT10NoLimit runs T10 on a tenant without a limit: it must stop at
// its cap and fail, not exercised.
func m2ChildT10NoLimit(t *testing.T) m2ChildReport {
	f := m2InstallFake(t, m2FakeGenericLimit(0))
	env := m2FakeEnv(t, f, m2FakeSession)
	return m2ChildReport{Runs: []m2ChildRun{m2ChildSession(t, f, env, "T10", m2RunT10)}}
}

// m2ChildT10Lifetime runs T10 on a tenant without a limit and a growth
// window of seconds: it must stop after one batch.
func m2ChildT10Lifetime(t *testing.T) m2ChildReport {
	f := m2InstallFake(t, m2FakeGenericLimit(0))
	prev := m2T10GrowFor
	m2T10GrowFor = 3 * time.Second
	t.Cleanup(func() { m2T10GrowFor = prev })
	env := m2FakeEnv(t, f, m2FakeSession)
	return m2ChildReport{Runs: []m2ChildRun{m2ChildSession(t, f, env, "T10", m2RunT10)}}
}

// m2ChildT10Unstable runs T10 on a tenant whose limit grows by one just
// before the second sample, the 11th create: the sample runs.
func m2ChildT10Unstable(t *testing.T) m2ChildReport {
	tenant := m2FakeGenericLimit(7)
	f := m2InstallFake(t, tenant)
	posts := 0
	tenant.onPluginCreate = func(*http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if posts++; posts == 11 {
			f.quota++
		}
	}
	env := m2FakeEnv(t, f, m2FakeSession)
	return m2ChildReport{Runs: []m2ChildRun{m2ChildSession(t, f, env, "T10", m2RunT10)}}
}

// m2ChildT10Moved runs T10 on a tenant where another workload creates a
// VM, and the limit grows by one, just before the second sample: the
// sample fails, but with the tenant at another count.
func m2ChildT10Moved(t *testing.T) m2ChildReport {
	tenant := m2FakeGenericLimit(7)
	f := m2InstallFake(t, tenant)
	posts := 0
	tenant.onPluginCreate = func(*http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if posts++; posts == 11 {
			vm := f.newPrivateVM("web-other", []string{"team-b"})
			f.external = append(f.external, vm.ID)
			f.quota++
		}
	}
	env := m2FakeEnv(t, f, m2FakeSession)
	return m2ChildReport{Runs: []m2ChildRun{m2ChildSession(t, f, env, "T10", m2RunT10)}}
}

// m2ChildT10FreedFails runs T10 on a tenant whose limit drops by one just
// before the create after freeing a VM, the 12th create: it fails.
func m2ChildT10FreedFails(t *testing.T) m2ChildReport {
	tenant := m2FakeGenericLimit(7)
	f := m2InstallFake(t, tenant)
	posts := 0
	tenant.onPluginCreate = func(*http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if posts++; posts == 12 {
			f.quota--
		}
	}
	env := m2FakeEnv(t, f, m2FakeSession)
	return m2ChildReport{Runs: []m2ChildRun{m2ChildSession(t, f, env, "T10", m2RunT10)}}
}

// flipToGenericError puts a running VM of the session in the generic
// creation error, as if it failed late. The fake's lock is held.
func (f *m2Fake) flipToGenericError(vm *m2FakeVM) {
	vm.State, vm.Status, vm.ErrorSlug = "error", "creating_error", "create_instance.error"
}

// m2ChildT10PendingFails runs T10 on a tenant where the first create of
// the second batch stays in creation, and fails only at the 11th create,
// the second sample, if one is sent. With the limit raised then, the
// sample itself would run.
func m2ChildT10PendingFails(t *testing.T) m2ChildReport {
	tenant := m2FakeGenericLimit(7)
	tenant.provisioningCreate = 6
	f := m2InstallFake(t, tenant)
	tenant.onPluginCreate = func(*http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.pluginCreates == 10 { // this is the 11th
			f.flipToGenericError(f.provisioning)
			f.quota++
		}
	}
	env := m2FakeEnv(t, f, m2FakeSession)
	return m2ChildReport{Runs: []m2ChildRun{m2ChildSession(t, f, env, "T10", m2RunT10)}}
}

// m2ChildT10OtherFails runs T10 on a tenant where, at the 11th create, the
// second sample, a running VM of the test fails and the limit grows by
// one: the sample's own VM runs while another VM's failure shows up.
func m2ChildT10OtherFails(t *testing.T) m2ChildReport {
	tenant := m2FakeGenericLimit(7)
	f := m2InstallFake(t, tenant)
	tenant.onPluginCreate = func(*http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.pluginCreates != 10 { // this is the 11th
			return
		}
		for _, vm := range f.vms {
			if !vm.Gone && vm.ErrorSlug == "" && strings.HasPrefix(vm.Name, m2Prefix+m2FakeSession+"-") {
				f.flipToGenericError(vm)
				break
			}
		}
		f.quota++
	}
	env := m2FakeEnv(t, f, m2FakeSession)
	return m2ChildReport{Runs: []m2ChildRun{m2ChildSession(t, f, env, "T10", m2RunT10)}}
}

// childT10 runs a T10 scenario in a child, expecting it to fail with want
// in its summary after the given number of plugin creates, and nothing left.
func childT10(t *testing.T, scenario, want string, creates int) {
	t.Helper()
	run := m2RunChild(t, scenario, 5*time.Minute).Run(t, "T10")
	if run.Passed {
		t.Errorf("T10 passed in scenario %s", scenario)
	}
	if n := m2CountWrites(run.Writes, "POST /compute/v1/instances (plugin)"); n != creates {
		t.Errorf("the plugin sent %d creates, want %d", n, creates)
	}
	if !slices.ContainsFunc(run.Summary, func(l string) bool { return strings.Contains(l, want) }) {
		t.Errorf("the summary lacks %q: %q", want, run.Summary)
	}
	for _, p := range run.Problems {
		t.Error(p)
	}
}

// Without a limit, T10 stops at its cap less the confirmation's share,
// deletes every VM, and fails as not exercised.
func TestM2_FakeT10StopsAtTheCap(t *testing.T) {
	childT10(t, "t10-no-limit", "T10 growth ended without a creation failure: the cap of 40 creates, 3 of them kept for the confirmation, was reached",
		m2T10MaxVMs-m2T10Samples)
}

// T10 stops growing when the growth window leaves no time for another
// batch, and fails as not exercised.
func TestM2_FakeT10StopsAtTheGrowthWindow(t *testing.T) {
	childT10(t, "t10-lifetime", "growth window leaves no time for another batch", m2T10Batch)
}

// A limit that moves between the first failure and the second sample is
// not confirmed: the sample runs, and T10 fails without freeing a VM.
func TestM2_FakeT10UnstableLimit(t *testing.T) {
	childT10(t, "t10-unstable", "T10 second sample: not a stable limit: the second sample reached running", 11)
}

// A second sample that fails with the tenant at another count does not
// confirm the limit either.
func TestM2_FakeT10LimitAtAnotherCount(t *testing.T) {
	childT10(t, "t10-moved", "T10 second sample: not a stable limit: the second sample failed with the tenant at 12 VMs, the first failure at 11", 11)
}

// A VM of the first failure's batch is still being created when growth
// ends: the confirmation does not start, and T10 fails as not settled,
// before any sample could take that VM's later failure for its own.
func TestM2_FakeT10PendingVMNotSettled(t *testing.T) {
	childT10(t, "t10-pending-fails", "T10 not settled: 1 VMs of the test still neither running nor gone", 10)
}

// Another VM of the test fails while the second sample runs, and the
// sample's own VM runs: the sample is inconclusive, never a confirmation
// at the same count.
func TestM2_FakeT10OtherVMFailsDuringSample(t *testing.T) {
	childT10(t, "t10-other-fails", "T10 second sample: not confirmed: the second sample was inconclusive: another VM of the test failed during the sample", 11)
}

// When the create after freeing a VM fails, the limit is not confirmed.
func TestM2_FakeT10FreedCreateFails(t *testing.T) {
	childT10(t, "t10-freed-fails", "T10 after freeing one VM: the create after freeing one VM failed: failed", 12)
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
	lg.Error("instance creation failed, deleting it", "instance", m2FixtureVMID, "status", "creating_error",
		"error_slug", "create_instance.error", "error_message", m2GenericCreateError)
	events := m2IncreaseEvents(buf.String())
	want := []m2IncreaseEvent{{Created: true}, {Slug: "bad_request"}, {Slug: "create_error_quota_vcpu"}, {Slug: ""}, {Created: true}}
	if !slices.Equal(events, want) {
		t.Errorf("m2IncreaseEvents() = %+v, want %+v", events, want)
	}
	if at, after := m2FailStop(events); at != 2 || after != 3 {
		t.Errorf("m2FailStop() = %d, %d; want the first failure at 2 and 3 attempts after it", at, after)
	}
	if at, after := m2FailStop(events[:1]); at != 0 || after != 0 {
		t.Errorf("m2FailStop(no failure) = %d, %d", at, after)
	}
	m := m2CreationFailedRE.FindStringSubmatch(buf.String())
	if m == nil || m[1] != m2FixtureVMID || m[2] != "creating_error" || m2LogValue(m[3]) != "create_instance.error" ||
		m2LogValue(m[4]) != m2GenericCreateError {
		t.Errorf("m2CreationFailedRE = %q", m)
	}

	for s, want := range map[string]string{
		"create_error_quota_instance":      "instances",
		"creating_error_quota_vcpu":        "vCPU",
		"create_error_quota_ram":           "RAM",
		"create_instance.error":            "none named",
		"creating_error":                   "none named",
		"creating_error_capacity":          "capacity (not a quota)",
		"creating_error_quota_floating_ip": "public IPs",
	} {
		if got := m2QuotaKind(s); got != want {
			t.Errorf("m2QuotaKind(%q) = %q, want %q", s, got, want)
		}
	}
	for msg, want := range map[string]string{
		"":                   "no message",
		m2GenericCreateError: `message "` + m2GenericCreateError + `"`,
		"tenant acme-corp":   "a message of 16 characters, kept in the raw log",
	} {
		if got := m2SafeMessage(msg); got != want {
			t.Errorf("m2SafeMessage(%q) = %q, want %q", msg, got, want)
		}
	}

	one, two := 1, 2
	mt := func(vcpu, ram *int) *compute.InstanceTypes { return &compute.InstanceTypes{Vcpus: vcpu, Ram: ram} }
	vms := []compute.Instance{
		{ID: "a", State: "running", Status: "completed", MachineType: mt(&one, &two)},
		{ID: "b", State: "stopped", Status: "completed", MachineType: mt(&two, &two)},
		{ID: "c", State: "error", Status: "creating_error", MachineType: mt(&one, &one)},
		{ID: "d", State: "running", Status: "deleting", MachineType: mt(&one, &one)},
		{ID: "e", State: "deleted", Status: "deleted"},
		{ID: "f", State: "new", Status: "provisioning"},
	}
	got := m2CountTenant(vms, map[string]string{"a": "", "c": "", "f": ""})
	if want := (m2TenantCount{VMs: 3, VCPU: 3, RAM: 4, Ours: 2, Unsized: 1}); got != want {
		t.Errorf("m2CountTenant() = %+v, want %+v", got, want)
	}

	if m2T10Lifetime != 40*time.Minute || m2T10WorstCase != 43*time.Minute || m2SuggestTimeout(m2T10WorstCase+m2T10Margin) != 60 {
		t.Errorf("T10 lifetime %s, worst case %s, suggested -timeout %dm; want 40m, 43m and 60m",
			m2T10Lifetime, m2T10WorstCase, m2SuggestTimeout(m2T10WorstCase+m2T10Margin))
	}
}
