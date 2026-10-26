//go:build integration

package magalucloud

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
)

const (
	m2T06Attempts = 2

	m2T06FirstShare = 60
	m2T06RetryShare = 85

	m2T06DefaultReady = 20 * time.Second
	m2T06MaxReady     = 5 * time.Minute

	m2T06SetupWait = 3 * time.Minute

	m2T06CreateBound = m2HTTPTimeout + 10*time.Second

	m2T06TimeoutSlack = 2 * time.Minute

	m2T06DecreaseWait = 3 * time.Minute

	m2T06GoneWait = 5 * time.Minute

	m2T06Margin = 15 * time.Minute
)

const m2T06AttemptWait = m2T06CreateBound + m2T06MaxReady*m2T06RetryShare/100 + m2T06TimeoutSlack +
	m2T06DecreaseWait + m2T06GoneWait

const m2T06WorstCase = m2T06SetupWait + m2T06Attempts*m2T06AttemptWait

var (
	m2T06Need     = m2T06WorstCase + m2T06Margin
	m2T06MinReady = m2T06DefaultReady
	m2T06Poll     = m2StatePoll
	m2T06SlackFor = m2T06TimeoutSlack
	m2T06GoneFor  = m2T06GoneWait
)

const (
	m2TimeoutMessage     = "instance did not become ready within creation_timeout, deleting it"
	m2BootLogFailMessage = "could not read the boot log of a timed out instance"
)

const m2NotListed = "not listed"

func TestM2_T06_CreationTimeout(t *testing.T) {
	m2RunT06(t, m2Setup(t))
}

type m2T06 struct {
	env   *m2Env
	plog  *m2LogBuffer
	group string

	ready time.Duration

	userData, canary string

	creates  int
	attempts []*m2T06Attempt
}

type m2T06Attempt struct {
	N       int
	Share   int
	Timeout time.Duration

	Skipped string

	Created   bool
	CreateErr string

	id, name string
	start    time.Time

	States       []string
	AfterTimeout []string

	SawTimeoutState bool

	RanFirst bool
	RanAfter time.Duration

	TimedOut      bool
	TimedOutAfter time.Duration

	Level    string
	VMState  string
	InitLogs m2InitLogs

	CanaryLeak, KeyLeak bool

	DeleteQueries []string
	Gone          bool
	GoneAfter     time.Duration
}

type m2InitLogs struct {
	Err string

	Lines, Redacted int
}

func (l m2InitLogs) String() string {
	switch {
	case l.Err != "":
		return "an error, " + l.Err
	case l.Lines == 0:
		return "empty"
	}
	return fmt.Sprintf("%d lines, %d of them redacted", l.Lines, l.Redacted)
}

func m2T06Share(ready time.Duration, share int) time.Duration {
	return ready * time.Duration(share) / 100
}

func m2RunT06(t *testing.T, env *m2Env) {
	deadline, hasDeadline := t.Deadline()
	if err := m2CheckDeadline(time.Now(), deadline, hasDeadline, m2T06Need, "T06"); err != nil {
		t.Fatal(err)
	}
	if env.cfg.MachineType != m2DefaultMachineType {
		t.Fatalf("T06 runs only with M2_MACHINE_TYPE %s, which its cost is priced for", m2DefaultMachineType)
	}
	if env.cfg.SSHKeyName == "" {
		t.Fatal("M2_SSH_KEY_NAME is empty: set it to the name of the SSH key registered in the console")
	}
	ready := cmp.Or(env.cfg.T06Ready, m2T06MinReady)
	if ready < m2T06MinReady || ready > m2T06MaxReady {
		t.Fatalf("M2_T06_READY is %s: it must be between %s and %s", ready, m2T06MinReady, m2T06MaxReady)
	}
	r := &m2T06{env: env, plog: &m2LogBuffer{}, group: env.cfg.GroupName(), ready: ready}
	ctx, cancel := context.WithTimeout(t.Context(), m2T06SetupWait)
	err := m2ClaimSession(ctx, env)
	cancel()
	if err != nil {
		m2Fatalf(t, "claiming the session, nothing armed or created: %v", err)
	}

	t.Cleanup(func() { r.reportUsage(t) })
	m2ArmCleanup(t, env)

	if r.userData, r.canary, err = m2WriteCanaryUserData(env.cfg); err != nil {
		m2Fatalf(t, "%v", err)
	}
	source := "M2_T06_READY"
	if env.cfg.T06Ready == 0 {
		source = "the default; M2_T06_READY changes it"
	}
	env.sum.Addf("T06 measured time to running/completed: %s (%s); creation_timeout %s, then %s if a retry is needed",
		ready, source, m2T06Share(ready, m2T06FirstShare), m2T06Share(ready, m2T06RetryShare))
	env.sum.Addf("T06 worst case: %d VMs without a public IP, one at a time, each living at most %s: R$ %.4f at the BV1-1-10 price",
		m2T06Attempts, m2T06AttemptWait, m2WorstVMCost(m2T06Attempts, m2T06AttemptWait))

	for i, share := range []int{m2T06FirstShare, m2T06RetryShare} {
		a := &m2T06Attempt{N: i + 1, Share: share, Timeout: m2T06Share(ready, share)}
		r.attempts = append(r.attempts, a)
		t.Run(fmt.Sprintf("Attempt%d", a.N), func(t *testing.T) { r.run(t, a) })
		if !a.Retry() {
			break
		}
	}
	r.report(t)
}

func (a *m2T06Attempt) Retry() bool {
	return a.TimedOut && a.Gone && len(a.Problems()) == 0 && a.InitLogs.Lines == 0
}

func (r *m2T06) run(t *testing.T, a *m2T06Attempt) {
	env := r.env
	if a.Skipped = r.mayCreate(); a.Skipped != "" {
		m2Errorf(t, "T06 attempt %d not run: %s", a.N, a.Skipped)
		return
	}

	pc := m2PluginConfig(env.cfg, r.group, 1, false)
	pc["creation_timeout"] = a.Timeout.String()
	pc["user_data_file"] = r.userData
	ctx, cancel := context.WithTimeout(t.Context(), m2T06SetupWait)
	g, wire, err := m2InitPlugin(ctx, env, pc, m2PluginJSONLogger(env, r.plog))
	cancel()
	if err != nil {
		a.Skipped = "plugin Init failed"
		m2Errorf(t, "T06 attempt %d: plugin Init: %s", a.N, m2PluginError(err))
		return
	}
	if err := env.ledger.PluginCreate(r.group, 1); err != nil {
		a.Skipped = "the plugin create could not be recorded"
		m2Errorf(t, "T06 attempt %d: recording the plugin create, nothing created: %v", a.N, err)
		return
	}

	mark := r.plog.Len()
	cctx, ccancel := context.WithTimeout(t.Context(), m2T06CreateBound)
	ictx, unbind := env.halt.Bind(cctx)
	accepted, err := g.Increase(ictx, 1)
	unbind()
	ccancel()
	a.start = time.Now()
	r.creates += wire.Creates()
	created := m2JSONCreated(r.plog.Since(mark))
	for _, c := range created {
		if lerr := env.ledger.CreatedAt(m2TypeVM, c[1], c[0], 0, time.Now()); lerr != nil {
			m2Errorf(t, "recording a plugin VM: %v", lerr)
		}
	}
	if accepted != 1 || len(created) != 1 {
		a.CreateErr = fmt.Sprintf("Increase(1) returned %d accepted and %d VMs logged as created, error %s",
			accepted, len(created), m2ErrString(err))
	} else {
		a.Created, a.id, a.name = true, created[0][0], created[0][1]
		r.watchTimeout(t, g, a, mark)
		if !a.TimedOut {
			r.remove(t, g, a)
		}
		r.awaitGone(t, g, a)
		a.DeleteQueries = wire.DeleteQueries(a.id)
	}
	a.CanaryLeak = r.canaryLeaked()
	key := os.Getenv(APIKeyEnv)
	a.KeyLeak = key != "" && strings.Contains(r.plog.Since(0), key)
	for _, p := range a.Problems() {
		m2Errorf(t, "T06 attempt %d: %s", a.N, p)
	}
}

func (r *m2T06) mayCreate() string {
	switch {
	case r.env.halt.Raised():
		return "the watchdog fired"
	case r.creates >= m2T06Attempts:
		return fmt.Sprintf("the cap of %d creates was reached", m2T06Attempts)
	}
	return ""
}

func (r *m2T06) canaryLeaked() bool {
	if strings.Contains(r.plog.Since(0), r.canary) {
		return true
	}
	raw, err := os.ReadFile(filepath.Join(r.env.cfg.LogDir(), r.env.raw.Name))
	return err == nil && strings.Contains(string(raw), r.canary)
}

func (r *m2T06) update(t *testing.T, g *InstanceGroup) map[string]provider.State {
	t.Helper()
	got := map[string]provider.State{}
	if err := g.Update(t.Context(), func(id string, st provider.State) { got[id] = st }); err != nil {
		m2Errorf(t, "plugin Update: %s", m2PluginError(err))
	}
	return got
}

func (a *m2T06Attempt) note(states map[string]provider.State) string {
	st := m2NotListed
	if s, ok := states[a.id]; ok {
		st = string(s)
	}
	if len(a.States) == 0 || a.States[len(a.States)-1] != st {
		a.States = append(a.States, st)
	}
	if st == string(provider.StateTimeout) {
		a.SawTimeoutState = true
	}
	return st
}

func (r *m2T06) watchTimeout(t *testing.T, g *InstanceGroup, a *m2T06Attempt, mark int) {
	deadline := a.start.Add(a.Timeout + m2T06SlackFor)
	for {
		st := a.note(r.update(t, g))
		if e, ok := m2FindEntry(r.plog.Since(mark), m2TimeoutMessage, a.id); ok {
			a.TimedOut, a.TimedOutAfter = true, time.Since(a.start)
			a.AfterTimeout = append(a.AfterTimeout, st)
			a.Level = m2EntryString(e, "@level")
			a.VMState = m2EntryString(e, "state") + "/" + m2EntryString(e, "status")
			a.InitLogs = m2ReadInitLogs(e, r.plog.Since(mark), a.id)
			return
		}
		if st == string(provider.StateRunning) {
			a.RanFirst, a.RanAfter = true, time.Since(a.start)
			return
		}
		if time.Now().After(deadline) || r.env.halt.Raised() {
			return
		}
		time.Sleep(m2T06Poll)
	}
}

func (r *m2T06) remove(t *testing.T, g *InstanceGroup, a *m2T06Attempt) {
	ctx, cancel := context.WithTimeout(t.Context(), m2T06DecreaseWait)
	defer cancel()
	if done, err := g.Decrease(ctx, []string{a.id}); len(done) != 1 {
		m2Errorf(t, "T06 attempt %d: Decrease of the VM that did not time out: %s", a.N, m2ErrString(err))
	}
}

func (r *m2T06) awaitGone(t *testing.T, g *InstanceGroup, a *m2T06Attempt) {
	start := time.Now()
	deadline := start.Add(m2T06GoneFor)
	for {
		time.Sleep(m2T06Poll)
		st := a.note(r.update(t, g))
		if a.TimedOut {
			a.AfterTimeout = append(a.AfterTimeout, st)
		}
		inst, err := r.env.client.GetInstance(t.Context(), a.id)
		if m2IsNotFound(err) || (err == nil && m2InstanceGone(inst)) {
			a.Gone, a.GoneAfter = true, time.Since(start)
			if lerr := r.env.ledger.Deleted(m2TypeVM, a.name, a.id); lerr != nil {
				m2Errorf(t, "recording a deletion: %v", lerr)
			}
			return
		}
		if time.Now().After(deadline) || t.Context().Err() != nil {
			return
		}
	}
}

func (a *m2T06Attempt) Problems() []string {
	switch {
	case a.Skipped != "":
		return []string{"not run: " + a.Skipped}
	case !a.Created:
		return []string{"the create did not give one VM: " + a.CreateErr}
	}
	var p []string
	switch {
	case a.RanFirst:
		p = append(p, fmt.Sprintf("not exercised: the VM reached running %s after its create, before its %s creation_timeout; raise M2_T06_READY",
			a.RanAfter.Round(time.Second), a.Timeout))
	case !a.TimedOut:
		p = append(p, fmt.Sprintf("the plugin did not time the VM out within %s of its %s creation_timeout", m2T06SlackFor, a.Timeout))
	}
	if a.SawTimeoutState {
		p = append(p, "the plugin reported the VM in the timeout state")
	}
	if a.TimedOut {
		p = append(p, a.timeoutProblems()...)
	}
	if a.CanaryLeak {
		p = append(p, "the logs show the user_data canary")
	}
	if a.KeyLeak {
		p = append(p, "the plugin's log shows the API key")
	}
	if !a.Gone {
		p = append(p, fmt.Sprintf("the VM is not confirmed gone (404) %s after its delete: the session cleanup takes over", m2T06GoneFor))
	}
	return p
}

func (a *m2T06Attempt) timeoutProblems() []string {
	var p []string
	if a.Level != "error" {
		p = append(p, fmt.Sprintf("the timeout was logged at level %q, not error", a.Level))
	}
	if a.InitLogs.Lines > maxInitLogLines {
		p = append(p, fmt.Sprintf("the timeout log carries %d boot log lines, more than %d", a.InitLogs.Lines, maxInitLogLines))
	}
	if !slices.Contains(a.AfterTimeout, string(provider.StateDeleting)) {
		p = append(p, "the plugin never reported the timed-out VM as deleting")
	}
	if bad := slices.DeleteFunc(slices.Clone(a.AfterTimeout), func(s string) bool {
		return s == string(provider.StateDeleting) || s == m2NotListed
	}); len(bad) > 0 {
		p = append(p, fmt.Sprintf("after the timeout the plugin reported the VM %q, not deleting", m2Distinct(bad)))
	}
	withIP := 0
	for _, q := range a.DeleteQueries {
		if v, err := url.ParseQuery(q); err == nil && v.Get("delete_public_ip") == "true" {
			withIP++
			continue
		}
		p = append(p, fmt.Sprintf("the plugin deleted the VM with the query %q", q))
	}
	if withIP == 0 {
		p = append(p, "the plugin sent no delete of the VM with delete_public_ip=true")
	}
	return p
}

func m2Distinct(s []string) []string {
	return slices.Compact(slices.Clone(s))
}

func (r *m2T06) report(t *testing.T) {
	sum := r.env.sum
	held, timedOut := true, false
	for _, a := range r.attempts {
		sum.Addf("T06 attempt %d: %s", a.N, a.outcome())
		held = held && len(a.Problems()) == 0
		timedOut = timedOut || a.TimedOut
	}
	sum.Addf("T06 creates: %d, at most %d, one VM per attempt, no public IP", r.creates, m2T06Attempts)
	switch {
	case !held || !timedOut:
		sum.Addf("T06 result: not confirmed")
		m2Errorf(t, "T06 the creation timeout is not confirmed")
	case r.attempts[len(r.attempts)-1].InitLogs.Lines == 0:
		sum.Addf("T06 result: the creation timeout held on every attempt; no attempt read a boot log line")
	default:
		sum.Addf("T06 result: the creation timeout held on every attempt")
	}
}

func (a *m2T06Attempt) outcome() string {
	switch {
	case a.Skipped != "":
		return "not run: " + a.Skipped
	case !a.Created:
		return "no VM: " + a.CreateErr
	}
	var b strings.Builder
	fmt.Fprintf(&b, "creation_timeout %s (%d%%); Update reported %q", a.Timeout, a.Share, a.States)
	switch {
	case a.TimedOut:
		fmt.Fprintf(&b, "; timed out %s after the create, in %s, logged at level %s; boot log: %s",
			a.TimedOutAfter.Round(time.Second), a.VMState, a.Level, a.InitLogs)
	case a.RanFirst:
		fmt.Fprintf(&b, "; ran first, %s after the create", a.RanAfter.Round(time.Second))
	default:
		b.WriteString("; neither timed out nor ran")
	}
	fmt.Fprintf(&b, "; plugin deletes %q", a.DeleteQueries)
	if a.Gone {
		fmt.Fprintf(&b, "; gone (404) %s later", a.GoneAfter.Round(time.Second))
	} else {
		b.WriteString("; NOT confirmed gone")
	}
	fmt.Fprintf(&b, "; canary in the logs %v, key in the plugin's log %v", a.CanaryLeak, a.KeyLeak)
	return b.String()
}

func (r *m2T06) reportUsage(t *testing.T) {
	idx, err := m2SessionLedger(r.env)
	if err != nil {
		r.env.sum.Addf("usage: reading the ledger: %v", err)
		return
	}
	now := time.Now()
	u := m2SummarizeUsage(r.env, idx, now)
	longest := m2LongestVMLife(idx, now)
	r.env.sum.Addf("usage: T06 %d VMs, %.0f VM-seconds, estimated R$ %.4f; longest VM lifetime %s (bound %s)",
		u.VMs, u.Seconds, u.Cost(), longest.Round(time.Second), m2T06AttemptWait)
	if longest > m2T06AttemptWait {
		m2Errorf(t, "a VM of T06 lived %s, past the %s bound", longest.Round(time.Second), m2T06AttemptWait)
	}
}

type m2WireRequest struct{ Method, Path, Query string }

type m2PluginWire struct {
	next http.RoundTripper
	mu   sync.Mutex
	reqs []m2WireRequest
}

func (w *m2PluginWire) RoundTrip(r *http.Request) (*http.Response, error) {
	w.mu.Lock()
	w.reqs = append(w.reqs, m2WireRequest{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery})
	w.mu.Unlock()
	return w.next.RoundTrip(r)
}

func (w *m2PluginWire) Requests() []m2WireRequest {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.reqs)
}

func (w *m2PluginWire) Creates() int {
	n := 0
	for _, r := range w.Requests() {
		if r.Method == http.MethodPost && strings.HasSuffix(r.Path, "/compute/v1/instances") {
			n++
		}
	}
	return n
}

func (w *m2PluginWire) DeleteQueries(id string) []string {
	var out []string
	for _, r := range w.Requests() {
		if r.Method == http.MethodDelete && strings.HasSuffix(r.Path, "/compute/v1/instances/"+id) {
			out = append(out, r.Query)
		}
	}
	return out
}

func m2InitPlugin(ctx context.Context, env *m2Env, pc map[string]any, logger hclog.Logger) (*InstanceGroup, *m2PluginWire, error) {
	data, err := json.Marshal(pc)
	if err != nil {
		return nil, nil, err
	}
	g := &InstanceGroup{}
	if err := json.Unmarshal(data, g); err != nil {
		return nil, nil, fmt.Errorf("decoding the plugin config: %w", err)
	}
	prev := http.DefaultTransport
	wire := &m2PluginWire{next: prev}
	http.DefaultTransport = wire
	_, err = g.Init(ctx, logger, provider.Settings{
		ConnectorConfig: provider.ConnectorConfig{Username: env.cfg.Username},
	})
	http.DefaultTransport = prev
	if err != nil {
		return nil, nil, err
	}
	return g, wire, nil
}

func m2PluginJSONLogger(env *m2Env, plog *m2LogBuffer) hclog.Logger {
	return hclog.New(&hclog.LoggerOptions{
		Name:       "plugin",
		Output:     io.MultiWriter(env.raw.Writer, plog),
		Level:      hclog.Trace,
		JSONFormat: true,
	})
}

func m2LogEntries(logs string) []map[string]any {
	var out []map[string]any
	for line := range strings.SplitSeq(logs, "\n") {
		var e map[string]any
		if json.Unmarshal([]byte(line), &e) == nil {
			out = append(out, e)
		}
	}
	return out
}

func m2EntryString(e map[string]any, key string) string {
	s, _ := e[key].(string)
	return s
}

func m2FindEntry(logs, msg, id string) (map[string]any, bool) {
	for _, e := range m2LogEntries(logs) {
		if m2EntryString(e, "@message") == msg && m2EntryString(e, "instance") == id {
			return e, true
		}
	}
	return nil, false
}

func m2JSONCreated(logs string) [][2]string {
	var out [][2]string
	for _, e := range m2LogEntries(logs) {
		if m2EntryString(e, "@message") == "instance created" && m2EntryString(e, "instance") != "" {
			out = append(out, [2]string{m2EntryString(e, "instance"), m2EntryString(e, "name")})
		}
	}
	return out
}

var m2APIStatusRE = regexp.MustCompile(`status (\d+)(?:, slug "([^"]*)")?`)

func m2ReadInitLogs(e map[string]any, logs, id string) m2InitLogs {
	var l m2InitLogs
	if w, ok := m2FindEntry(logs, m2BootLogFailMessage, id); ok {
		l.Err = "no HTTP status"
		if m := m2APIStatusRE.FindStringSubmatch(m2EntryString(w, "err")); m != nil {
			l.Err = "HTTP " + m[1]
			if m[2] != "" {
				l.Err += fmt.Sprintf(", slug %q", m[2])
			}
		}
		return l
	}
	logged := m2EntryString(e, "init_logs")
	if logged == "" {
		return l
	}
	for line := range strings.SplitSeq(logged, "\n") {
		l.Lines++
		if line == redactedMarker {
			l.Redacted++
		}
	}
	return l
}

func m2FakeBootLog(vm *m2FakeVM) []string {
	lines := make([]string, 0, 60)
	for i := range 57 {
		lines = append(lines, fmt.Sprintf("systemd[1]: step %02d of the fake image", i))
	}
	var echo string
	for line := range strings.SplitSeq(vm.UserData, "\n") {
		if strings.Contains(line, "canary") {
			echo = line
		}
	}
	return append(lines, "user-data line: "+echo, "curl -H X-API-Key: "+m2FakeKey, "systemd[1]: reached the end")
}

func m2FakeT06Tenant(first func() (int, []string)) *m2Fake {
	tenant := m2FakeTenant()
	tenant.pluginStuck = true
	tenant.initLogs = func(n int, vm *m2FakeVM) (int, []string) {
		if n == 1 && first != nil {
			return first()
		}
		return http.StatusOK, m2FakeBootLog(vm)
	}
	return tenant
}

func TestM2_FakeT06CreationTimeout(t *testing.T) {
	for _, tc := range []struct {
		name    string
		first   func() (int, []string)
		creates int
		want    []string
	}{
		{"empty boot log, then lines", func() (int, []string) { return http.StatusOK, []string{} }, 2, []string{
			"T06 attempt 1: creation_timeout 180ms (60%)",
			"in new/provisioning, logged at level error; boot log: empty",
			"T06 attempt 2: creation_timeout 255ms (85%)",
			"boot log: 50 lines, 2 of them redacted",
		}},
		{"boot log read fails, then lines", func() (int, []string) { return http.StatusConflict, nil }, 2, []string{
			`boot log: an error, HTTP 409, slug "fake_init_logs"`,
			"T06 attempt 2: creation_timeout 255ms (85%)",
			"boot log: 50 lines, 2 of them redacted",
		}},
		{"lines at once", nil, 1, []string{
			"T06 attempt 1: creation_timeout 180ms (60%)",
			"boot log: 50 lines, 2 of them redacted",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := m2InstallFake(t, m2FakeT06Tenant(tc.first))
			env := m2FakeEnv(t, f, m2FakeSession)
			if !t.Run("T06", func(t *testing.T) { m2RunT06(t, env) }) {
				t.Error("T06 failed against VMs that stay in creation")
			}
			m2WantLines(t, env, append(tc.want,
				`Update reported ["creating" "deleting" "not listed"]`,
				`plugin deletes ["delete_public_ip=true"]; gone (404)`,
				"canary in the logs false, key in the plugin's log false",
				fmt.Sprintf("T06 creates: %d, at most 2", tc.creates),
				"T06 result: the creation timeout held on every attempt",
				"T06 measured time to running/completed: 300ms (the default; M2_T06_READY changes it)",
				"T06 worst case: 2 VMs without a public IP, one at a time, each living at most 15m25s: R$ 0.0246",
			)...)
			if creates, deletes := m2PluginWrites(f); creates != tc.creates || deletes != tc.creates {
				t.Errorf("the plugin sent %d creates and %d deletes, want %d and %d", creates, deletes, tc.creates, tc.creates)
			}
			m2FakeAudit(t, f, env)
		})
	}
}

func m2ChildT06(tenant func() *m2Fake) func(*testing.T) m2ChildReport {
	return func(t *testing.T) m2ChildReport {
		f := m2InstallFake(t, tenant())
		env := m2FakeEnv(t, f, m2FakeSession)
		return m2ChildReport{Runs: []m2ChildRun{m2ChildSession(t, f, env, "T06", m2RunT06)}}
	}
}

func m2FakeT06DeleteRefused() *m2Fake {
	tenant := m2FakeT06Tenant(nil)
	tenant.refusePluginDeletes = true
	return tenant
}

func childT06(t *testing.T, scenario, want string, pluginDeletes, helperDeletes int) {
	t.Helper()
	rep := m2RunChild(t, scenario, 5*time.Minute)
	run := rep.Run(t, "T06")
	if run.Passed {
		t.Errorf("T06 passed in scenario %s", scenario)
	}
	for w, n := range map[string]int{
		"POST /compute/v1/instances (plugin)":        1,
		"DELETE /compute/v1/instances/{id} (helper)": helperDeletes,
	} {
		if got := m2CountWrites(run.Writes, w); got != n {
			t.Errorf("%d x %s, want %d", got, w, n)
		}
	}
	if got := m2CountWrites(run.Writes, "DELETE /compute/v1/instances/{id} (plugin)"); got < pluginDeletes {
		t.Errorf("%d plugin deletes, want at least %d", got, pluginDeletes)
	}
	if !strings.Contains(rep.Output, want) {
		t.Errorf("the child did not fail with %q", want)
	}
	if !slices.Contains(run.Summary, "T06 result: not confirmed") {
		t.Errorf("the summary does not say T06 is not confirmed: %q", run.Summary)
	}
	for _, p := range run.Problems {
		t.Error(p)
	}
}

func TestM2_FakeT06RunsFirst(t *testing.T) {
	childT06(t, "t06-runs-first", "not exercised: the VM reached running", 1, 0)
}

func TestM2_FakeT06DeleteRefused(t *testing.T) {
	childT06(t, "t06-delete-refused", "the VM is not confirmed gone (404)", 1, 1)
}

func TestM2_T06Helpers(t *testing.T) {
	r := &m2T06{env: &m2Env{halt: newM2Halt()}}
	for creates, want := range map[int]string{0: "", 1: "", 2: "the cap of 2 creates was reached", 3: "the cap of 2 creates was reached"} {
		if r.creates = creates; r.mayCreate() != want {
			t.Errorf("mayCreate() after %d creates = %q, want %q", creates, r.mayCreate(), want)
		}
	}
	r.creates = 0
	r.env.halt.Raise()
	if got := r.mayCreate(); got != "the watchdog fired" {
		t.Errorf("mayCreate() after the halt = %q", got)
	}

	if m2T06AttemptWait != 15*time.Minute+25*time.Second || m2T06WorstCase != 33*time.Minute+50*time.Second ||
		m2SuggestTimeout(m2T06WorstCase+m2T06Margin) != 50 {
		t.Errorf("T06 attempt bound %s, worst case %s, suggested -timeout %dm; want 15m25s, 33m50s and 50m",
			m2T06AttemptWait, m2T06WorstCase, m2SuggestTimeout(m2T06WorstCase+m2T06Margin))
	}
	if first, retry := m2T06Share(20*time.Second, m2T06FirstShare), m2T06Share(20*time.Second, m2T06RetryShare); first != 12*time.Second || retry != 17*time.Second {
		t.Errorf("creation timeouts of 20s = %s and %s, want 12s and 17s", first, retry)
	}
	for _, d := range []time.Duration{m2T06Share(m2T06DefaultReady, m2T06FirstShare), m2T06Share(m2T06DefaultReady, m2T06RetryShare)} {
		pc := m2PluginConfig(m2Config{Region: m2DefaultRegion, MachineType: m2DefaultMachineType, Image: m2DefaultImage, SSHKeyName: "k"},
			"m2t-s", 1, false)
		pc["creation_timeout"] = d.String()
		data, err := json.Marshal(pc)
		if err != nil {
			t.Fatal(err)
		}
		g := &InstanceGroup{}
		if err := json.Unmarshal(data, g); err != nil {
			t.Fatal(err)
		}
		r, err := g.Resolve(ResolveDeps{LookupEnv: func(k string) (string, bool) { return m2FixtureKey, k == APIKeyEnv }})
		if err != nil || r.CreationTimeout != d {
			t.Errorf("creation_timeout %s resolves to %v, %v", d, r, err)
		}
	}
	if got := fmt.Sprintf("%.4f", m2WorstVMCost(m2T06Attempts, m2T06AttemptWait)); got != "0.0246" {
		t.Errorf("T06 worst cost R$ %s, want 0.0246", got)
	}
	for v, want := range map[string]time.Duration{"45s": 45 * time.Second, "": 0} {
		cfg, err := m2LoadConfig(func(k string) (string, bool) { return v, k == "M2_T06_READY" }, t.TempDir(), m2FixtureTime)
		if err != nil || cfg.T06Ready != want {
			t.Errorf("M2_T06_READY %q: %s, %v; want %s", v, cfg.T06Ready, err, want)
		}
	}
	for _, v := range []string{"20", "-1s", "0s"} {
		if _, err := m2LoadConfig(func(k string) (string, bool) { return v, k == "M2_T06_READY" }, t.TempDir(), m2FixtureTime); err == nil {
			t.Errorf("M2_T06_READY %q was accepted", v)
		}
	}

	var buf strings.Builder
	lg := hclog.New(&hclog.LoggerOptions{Output: &buf, Level: hclog.Trace, JSONFormat: true}).With("group", "m2t-s")
	lg.Debug("instance created", "instance", m2FixtureVMID, "name", "m2t-s-0123abcd")
	lg.Error(m2TimeoutMessage, "instance", m2FixtureVMID, "state", "new", "status", "provisioning",
		"init_logs", strings.Join([]string{"a", redactedMarker, "b"}, "\n"))
	lg.Warn(m2BootLogFailMessage, "instance", m2FixtureOtherID, "err", `reading init logs: magalu api: status 404, slug "not_found": gone`)
	lg.Error(m2TimeoutMessage, "instance", m2FixtureOtherID, "state", "new", "status", "creating", "init_logs", "")
	logs := buf.String()
	if got := m2JSONCreated(logs); len(got) != 1 || got[0] != [2]string{m2FixtureVMID, "m2t-s-0123abcd"} {
		t.Errorf("m2JSONCreated() = %q", got)
	}
	e, ok := m2FindEntry(logs, m2TimeoutMessage, m2FixtureVMID)
	if !ok || m2EntryString(e, "@level") != "error" {
		t.Fatalf("m2FindEntry() = %v, %v", e, ok)
	}
	if got := m2ReadInitLogs(e, logs, m2FixtureVMID); got != (m2InitLogs{Lines: 3, Redacted: 1}) || got.String() != "3 lines, 1 of them redacted" {
		t.Errorf("m2ReadInitLogs(lines) = %+v %q", got, got)
	}
	e, _ = m2FindEntry(logs, m2TimeoutMessage, m2FixtureOtherID)
	if got := m2ReadInitLogs(e, logs, m2FixtureOtherID); got.String() != `an error, HTTP 404, slug "not_found"` {
		t.Errorf("m2ReadInitLogs(error) = %q", got)
	}
	if got := (m2InitLogs{}).String(); got != "empty" {
		t.Errorf("an empty boot log renders %q", got)
	}

	held := func() *m2T06Attempt {
		return &m2T06Attempt{Created: true, TimedOut: true, Level: "error", InitLogs: m2InitLogs{Lines: 50},
			AfterTimeout: []string{"deleting", "deleting", m2NotListed}, DeleteQueries: []string{"delete_public_ip=true"}, Gone: true}
	}
	if p := held().Problems(); len(p) != 0 {
		t.Errorf("a held attempt has problems: %q", p)
	}
	for _, tc := range []struct {
		name  string
		spoil func(*m2T06Attempt)
		want  string
	}{
		{"skipped", func(a *m2T06Attempt) { a.Skipped = "the cap" }, "not run: the cap"},
		{"no VM", func(a *m2T06Attempt) { a.Created = false }, "the create did not give one VM"},
		{"ran first", func(a *m2T06Attempt) { a.TimedOut, a.RanFirst = false, true }, "not exercised"},
		{"no timeout", func(a *m2T06Attempt) { a.TimedOut = false }, "did not time the VM out"},
		{"timeout state", func(a *m2T06Attempt) { a.SawTimeoutState = true }, "in the timeout state"},
		{"level", func(a *m2T06Attempt) { a.Level = "warn" }, `logged at level "warn"`},
		{"51 lines", func(a *m2T06Attempt) { a.InitLogs.Lines = 51 }, "51 boot log lines"},
		{"never deleting", func(a *m2T06Attempt) { a.AfterTimeout = []string{m2NotListed} }, "never reported the timed-out VM as deleting"},
		{"running after", func(a *m2T06Attempt) { a.AfterTimeout = append(a.AfterTimeout, "running") }, `["running"], not deleting`},
		{"keeps the IP", func(a *m2T06Attempt) { a.DeleteQueries = []string{"delete_public_ip=false"} }, "no delete of the VM with delete_public_ip=true"},
		{"no delete", func(a *m2T06Attempt) { a.DeleteQueries = nil }, "no delete of the VM with delete_public_ip=true"},
		{"another query", func(a *m2T06Attempt) { a.DeleteQueries = append(a.DeleteQueries, "") }, `with the query ""`},
		{"canary", func(a *m2T06Attempt) { a.CanaryLeak = true }, "user_data canary"},
		{"key", func(a *m2T06Attempt) { a.KeyLeak = true }, "shows the API key"},
		{"not gone", func(a *m2T06Attempt) { a.Gone = false }, "not confirmed gone"},
	} {
		a := held()
		tc.spoil(a)
		if p := a.Problems(); !slices.ContainsFunc(p, func(s string) bool { return strings.Contains(s, tc.want) }) {
			t.Errorf("%s: problems %q lack %q", tc.name, p, tc.want)
		}
		if a.Retry() {
			t.Errorf("%s: a failed attempt calls for a retry", tc.name)
		}
	}
	a := held()
	if a.Retry() {
		t.Error("an attempt that read boot log lines calls for a retry")
	}
	for _, l := range []m2InitLogs{{}, {Err: "HTTP 404"}} {
		a.InitLogs = l
		if !a.Retry() {
			t.Errorf("an attempt whose boot log read gave %q does not call for a retry", l)
		}
	}
}
