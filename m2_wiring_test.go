//go:build integration

package magalucloud

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Targeted tests of the harness's safety wiring, against the fake tenant:
// each one fails when a guard is disconnected, such as the security group
// gate of T02, the abort of the later tests, the deadline check, the halt
// the watchdog raises, the cleanup of IDs whose ledger line failed, the
// ledger lines of the plugin's VMs, and T05's ledger check.
//
// Some guards act by failing the run, and a failed subtest fails its
// parent, so those scenarios run in a child test binary (TestM2_FakeChild)
// that reports to its parent what the run did. The child never sees the
// API key or M2_CONFIRM.

// The child's scenario and the file of its report.
const (
	m2ChildScenarioEnv = "M2_FAKE_CHILD"
	m2ChildReportEnv   = "M2_FAKE_CHILD_REPORT"
)

// m2ChildRun is what one entry test did in a child.
type m2ChildRun struct {
	Name   string
	Passed bool
	// Requests counts the requests the fake received during the run, and
	// Writes renders each non-GET one as "METHOD path-template (helper)".
	Requests int
	Writes   []string
	Summary  []string
	// Problems are the fake audit's findings after the run.
	Problems []string
}

// m2ChildReport is what a child hands its parent.
type m2ChildReport struct {
	Runs []m2ChildRun
	// Output is the child's test output, set by the parent.
	Output string `json:"-"`
}

// Run returns the run named name, failing the test without it.
func (r m2ChildReport) Run(t *testing.T, name string) m2ChildRun {
	t.Helper()
	i := slices.IndexFunc(r.Runs, func(run m2ChildRun) bool { return run.Name == name })
	if i < 0 {
		t.Fatalf("the child reported no run %q:\n%s", name, r.Output)
	}
	return r.Runs[i]
}

// m2ChildScenarios are the scenarios a child can run.
var m2ChildScenarios = map[string]func(*testing.T) m2ChildReport{
	"env-before-fake":   m2ChildEnvBeforeFake,
	"foreign-sg":        m2ChildForeignSG,
	"listing-blind":     m2ChildListingBlind,
	"short-deadline":    m2ChildShortDeadline,
	"t10-no-limit":      m2ChildT10NoLimit,
	"t10-lifetime":      m2ChildT10Lifetime,
	"t10-unstable":      m2ChildT10Unstable,
	"t10-moved":         m2ChildT10Moved,
	"t10-freed-fails":   m2ChildT10FreedFails,
	"t10-pending-fails": m2ChildT10PendingFails,
	"t10-other-fails":   m2ChildT10OtherFails,
	"t04b-stuck":        m2ChildT04bStuck,
	// Any label over 30 characters refuses the base labels; a third label is
	// refused in the other.
	"t04b-base-refused": m2ChildT04bRule(func(ls []string) bool {
		return slices.ContainsFunc(ls, func(l string) bool { return len(l) > 30 })
	}),
	"t04b-two-labels": m2ChildT04bRule(func(ls []string) bool { return len(ls) > 2 }),
}

// TestM2_FakeChild runs a scenario for a parent test and writes its report.
// It skips unless a parent started it.
func TestM2_FakeChild(t *testing.T) {
	scenario := os.Getenv(m2ChildScenarioEnv)
	if scenario == "" {
		t.Skip("runs only as the child of a wiring test")
	}
	run, ok := m2ChildScenarios[scenario]
	if !ok {
		t.Fatalf("unknown scenario %q", scenario)
	}
	data, err := json.Marshal(run(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(os.Getenv(m2ChildReportEnv), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// m2ChildEnviron is env without the M2 variables and the API key.
func m2ChildEnviron(env []string) []string {
	return slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		return strings.HasPrefix(kv, "M2_") || strings.HasPrefix(kv, APIKeyEnv+"=")
	})
}

// m2RunChild runs scenario in a child test binary with the given -timeout
// and returns its report. The child's output is logged if the test fails.
func m2RunChild(t *testing.T, scenario string, timeout time.Duration) m2ChildReport {
	t.Helper()
	path := filepath.Join(t.TempDir(), "report.json")
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestM2_FakeChild$", "-test.count=1", "-test.v",
		"-test.timeout="+timeout.String())
	cmd.Env = append(m2ChildEnviron(os.Environ()), m2ChildScenarioEnv+"="+scenario, m2ChildReportEnv+"="+path)
	out, runErr := cmd.CombinedOutput()
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("child output (%v):\n%s", runErr, out)
		}
	})
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("the child wrote no report: %v", err)
	}
	var rep m2ChildReport
	if err := json.Unmarshal(data, &rep); err != nil {
		t.Fatal(err)
	}
	rep.Output = string(out)
	return rep
}

// m2ChildSession runs an entry test against f in a subtest and reports it.
func m2ChildSession(t *testing.T, f *m2Fake, env *m2Env, name string, run func(*testing.T, *m2Env)) m2ChildRun {
	before := len(f.Requests())
	passed := t.Run(name, func(t *testing.T) { run(t, env) })
	reqs := f.Requests()[before:]
	return m2ChildRun{Name: name, Passed: passed, Requests: len(reqs), Writes: m2FakeWrites(reqs),
		Summary: env.sum.Lines(), Problems: m2FakeAuditProblems(f, env)}
}

// m2FakeWrites renders the non-GET requests as "METHOD path-template
// (helper|plugin)", with " delete_public_ip=false" when the query says so.
func m2FakeWrites(reqs []m2FakeReq) []string {
	var out []string
	for _, r := range reqs {
		if r.Method == http.MethodGet {
			continue
		}
		who := "plugin"
		if strings.Contains(r.UA, "m2-tests") {
			who = "helper"
		}
		w := fmt.Sprintf("%s %s (%s)", r.Method, m2PathTemplate(strings.TrimPrefix(r.Path, "/"+RegionBRSE1)), who)
		if strings.Contains(r.Query, "delete_public_ip=false") {
			w += " delete_public_ip=false"
		}
		out = append(out, w)
	}
	return out
}

// m2CountWrites counts the writes equal to want.
func m2CountWrites(writes []string, want string) int {
	n := 0
	for _, w := range writes {
		if w == want {
			n++
		}
	}
	return n
}

// m2ChildEnvBeforeFake builds a fake run's environment before the fake is
// installed, with a counting transport standing for the network.
func m2ChildEnvBeforeFake(t *testing.T) m2ChildReport {
	network := &m2CountingTransport{}
	prev := http.DefaultTransport
	http.DefaultTransport = network
	t.Cleanup(func() { http.DefaultTransport = prev })
	passed := t.Run("env", func(t *testing.T) { m2FakeEnv(t, m2FakeTenant(), m2FakeSession) })
	return m2ChildReport{Runs: []m2ChildRun{{Name: "env", Passed: passed, Requests: int(network.n.Load())}}}
}

// m2ChildForeignSG runs session 1 on a tenant that adds a default security
// group to every new VM.
func m2ChildForeignSG(t *testing.T) m2ChildReport {
	tenant := m2FakeTenant()
	tenant.extraSG = m2FakeDefaultSG
	f := m2InstallFake(t, tenant)
	env := m2FakeEnv(t, f, m2FakeSession)
	return m2ChildReport{Runs: []m2ChildRun{m2ChildSession(t, f, env, "session1", m2RunSession1)}}
}

// m2ChildListingBlind runs session 1 on a tenant whose listing never shows
// the VMs the plugin creates.
func m2ChildListingBlind(t *testing.T) m2ChildReport {
	tenant := m2FakeTenant()
	tenant.hidePluginVMs = true
	f := m2InstallFake(t, tenant)
	env := m2FakeEnv(t, f, m2FakeSession)
	return m2ChildReport{Runs: []m2ChildRun{m2ChildSession(t, f, env, "session1", m2RunSession1)}}
}

// m2ChildShortDeadline runs each entry test with its real need against a
// -timeout shorter than it.
func m2ChildShortDeadline(t *testing.T) m2ChildReport {
	f := m2InstallFake(t, m2FakeTenant())
	// The fake zeroes the needs; m2InstallFake restores them when the test
	// ends.
	m2Session1Need = m2Session1WorstCase + m2Session1Margin
	m2T10Need = m2T10WorstCase + m2T10Margin
	m2T04bNeed = m2T04bWorstCase + m2T04bMargin
	s1 := m2FakeEnv(t, f, m2FakeSession)
	t10 := m2FakeEnv(t, f, "20261025123046-beef")
	t04b := m2FakeEnv(t, f, "20261025123047-cafe")
	return m2ChildReport{Runs: []m2ChildRun{
		m2ChildSession(t, f, s1, "session1", m2RunSession1),
		m2ChildSession(t, f, t10, "T10", m2RunT10),
		m2ChildSession(t, f, t04b, "T04b", m2RunT04b),
	}}
}

// A fake run's environment cannot be built before the fake is installed in
// http.DefaultTransport, where the plugin's client would otherwise take the
// network at Init.
func TestM2_FakeEnvNeedsInstalledFake(t *testing.T) {
	run := m2RunChild(t, "env-before-fake", time.Minute).Run(t, "env")
	if run.Passed || run.Requests != 0 {
		t.Errorf("m2FakeEnv before m2InstallFake: passed %v, %d requests to the network; want a refusal", run.Passed, run.Requests)
	}
}

// T02 finds a security group other than the session's on its VMs with a
// public IP: it deletes them at once and fails, and no later test of the
// session creates anything.
func TestM2_FakeForeignSGStopsSession1(t *testing.T) {
	run := m2RunChild(t, "foreign-sg", 5*time.Minute).Run(t, "session1")
	if run.Passed {
		t.Error("session 1 passed with a foreign security group on its public-IP VMs")
	}
	if !slices.ContainsFunc(run.Summary, func(l string) bool {
		return strings.Contains(l, "T02 finding: a VM with a public IP has a security group other than the session's")
	}) {
		t.Error("T02 did not report the foreign security group")
	}
	if n := m2CountWrites(run.Writes, "DELETE /compute/v1/instances/{id} (helper)"); n != 2 {
		t.Errorf("the helper deleted %d VMs, want the 2 exposed ones", n)
	}
	for _, create := range []string{"POST /compute/v1/instances (helper)", "POST /compute/v1/snapshots (helper)"} {
		if n := m2CountWrites(run.Writes, create); n != 0 {
			t.Errorf("after T02 failed, the session still sent %d x %s", n, create)
		}
	}
	for _, p := range run.Problems {
		t.Error(p)
	}
}

// The listing never shows the VMs the plugin creates, so T02 fails. Only
// their ledger lines, written from the plugin's own log, let the session
// cleanup find them by ID and delete them.
func TestM2_FakeListingBlindSession1(t *testing.T) {
	run := m2RunChild(t, "listing-blind", 5*time.Minute).Run(t, "session1")
	if run.Passed {
		t.Error("session 1 passed while the listing never showed its VMs")
	}
	if !slices.ContainsFunc(run.Summary, func(l string) bool {
		return strings.Contains(l, "cleanup: vm:") && strings.Contains(l, "ledger records read by ID 2, gone 0, not confirmed deleted 0")
	}) {
		t.Errorf("the cleanup did not read the 2 plugin VMs by ID: %q", run.Summary)
	}
	if n := m2CountWrites(run.Writes, "DELETE /compute/v1/instances/{id} (helper)"); n != 2 {
		t.Errorf("the cleanup deleted %d VMs, want the 2 the plugin created", n)
	}
	for _, p := range run.Problems {
		t.Error(p)
	}
}

// Each entry test refuses a -timeout shorter than its worst case plus its
// margin, before any request, and names the -timeout it needs.
func TestM2_FakeShortDeadlineRefused(t *testing.T) {
	rep := m2RunChild(t, "short-deadline", 10*time.Minute)
	for _, tc := range []struct{ name, timeout string }{
		{"session1", "-timeout 160m"},
		{"T10", "-timeout 60m"},
		{"T04b", "-timeout 200m"},
	} {
		run := rep.Run(t, tc.name)
		if run.Passed || run.Requests != 0 {
			t.Errorf("%s with a 10m -timeout: passed %v after %d requests; want a refusal before any", tc.name, run.Passed, run.Requests)
		}
		if !strings.Contains(rep.Output, tc.timeout) {
			t.Errorf("%s did not ask for %s", tc.name, tc.timeout)
		}
	}
}

// m2FakeS1 is session 1's state after Setup, against the fake: the plugin
// group initialized, nothing claimed, armed or created.
func m2FakeS1(t *testing.T, env *m2Env) *m2S1 {
	t.Helper()
	s := &m2S1{env: env, plog: &m2LogBuffer{}, group: env.cfg.GroupName(),
		label: m2SessionGroupLabel(env.cfg.Session), roles: map[string]string{}}
	data, err := json.Marshal(m2PluginConfig(env.cfg, s.group, 3, true))
	if err != nil {
		t.Fatal(err)
	}
	s.g = &InstanceGroup{}
	if err := json.Unmarshal(data, s.g); err != nil {
		t.Fatal(err)
	}
	if _, err := s.g.Init(t.Context(), s.pluginLogger(), m2FakeSettings()); err != nil {
		t.Fatalf("plugin Init: %v", err)
	}
	return s
}

// m2FakeS1VM adds a running member of the session group with a public IP,
// as T02 leaves A1 and A2, recorded in the ledger with its IP.
func m2FakeS1VM(t *testing.T, f *m2Fake, s *m2S1, role, suffix string) *m2S1VM {
	t.Helper()
	f.mu.Lock()
	vm := f.newVM(m2FakeCreate{Name: s.group + "-" + suffix}, []string{s.label, m2Label})
	ip := f.ipOfPort(vm.PortID)
	f.mu.Unlock()
	if err := errors.Join(
		s.env.ledger.CreatedAt(m2TypeVM, vm.Name, vm.ID, 0, vm.CreatedAt),
		s.env.ledger.AddressAt(vm.Name, ip.ID, ip.IP, vm.CreatedAt),
	); err != nil {
		t.Fatal(err)
	}
	return &m2S1VM{Role: role, ID: vm.ID, Name: vm.Name, CreatedAt: vm.CreatedAt, Labels: vm.Labels,
		PublicIPv4: ip.IP, PortID: vm.PortID, PublicIPID: ip.ID, IPInLedger: true, State: "running/completed"}
}

// m2FakeSessionCleanup runs the session cleanup and fails the test on
// anything left.
func m2FakeSessionCleanup(t *testing.T, env *m2Env) {
	t.Helper()
	rep := m2RunCleanup(t.Context(), env.client, env.ledger, env.cfg.Dir,
		m2CleanupOptions{Apply: true, Session: env.cfg.Session, VMWait: time.Second, Poll: 10 * time.Millisecond}, func(string, ...any) {})
	if rep.Left() != 0 || len(rep.Errs) > 0 {
		t.Errorf("session cleanup: left %d, errors %v, unconfirmed %q", rep.Left(), rep.Errs, rep.UnconfirmedNames)
	}
}

// Once session 1 is aborted, or the watchdog has fired, the tests that
// would create or leak something skip before sending anything.
func TestM2_FakeStoppedSession1CreatesNothing(t *testing.T) {
	for _, stop := range []string{"abort", "halt"} {
		t.Run(stop, func(t *testing.T) {
			f := m2InstallFake(t, m2FakeTenant())
			env := m2FakeEnv(t, f, m2FakeSession)
			s := m2FakeS1(t, env)
			s.a1, s.a2 = m2FakeS1VM(t, f, s, "A1", "0a0a0a0a"), m2FakeS1VM(t, f, s, "A2", "0b0b0b0b")
			if stop == "abort" {
				s.abort("T02 failed")
			} else {
				env.halt.Raise()
			}
			before := len(f.Requests())
			for _, step := range []struct {
				name string
				run  func(*testing.T)
			}{{"T05", s.t05LeakedIP}, {"T03", s.t03SnapshotLabels}, {"T04", s.t04GroupIsolation}} {
				skipped := false
				t.Run(step.name, func(t *testing.T) {
					defer func() { skipped = t.Skipped() }()
					step.run(t)
				})
				if !skipped {
					t.Errorf("%s ran after the %s", step.name, stop)
				}
			}
			if reqs := f.Requests()[before:]; len(reqs) != 0 {
				t.Errorf("the stopped session sent %d requests: %q", len(reqs), m2FakeWrites(reqs))
			}
			m2FakeSessionCleanup(t, env)
			m2FakeAudit(t, f, env)
		})
	}
}

// T05 leaks A2's public IP on purpose only when that IP is in the ledger,
// where the cleanup finds it: otherwise it skips and sends nothing.
func TestM2_FakeT05NeedsLedgeredIP(t *testing.T) {
	f := m2InstallFake(t, m2FakeTenant())
	env := m2FakeEnv(t, f, m2FakeSession)
	s := m2FakeS1(t, env)
	s.a2 = m2FakeS1VM(t, f, s, "A2", "0b0b0b0b")
	s.a2.IPInLedger = false

	before := len(f.Requests())
	skipped := false
	t.Run("T05", func(t *testing.T) {
		defer func() { skipped = t.Skipped() }()
		s.t05LeakedIP(t)
	})
	if !skipped {
		t.Error("T05 ran with A2's public IP outside the ledger")
	}
	if reqs := f.Requests()[before:]; len(reqs) != 0 {
		t.Errorf("T05 sent %d requests: %q", len(reqs), m2FakeWrites(reqs))
	}
	m2FakeSessionCleanup(t, env)
	m2FakeAudit(t, f, env)
}

// The watchdog of an armed session cleanup raises the halt before it
// cleans: from then on no create starts, and the test fails.
func TestM2_FakeWatchdogRaisesHalt(t *testing.T) {
	f := m2InstallFake(t, m2FakeTenant())
	env := m2FakeEnv(t, f, m2FakeSession)
	if err := m2ClaimSession(t.Context(), env); err != nil {
		t.Fatal(err)
	}
	tb := &m2RecordingTB{TB: t}
	m2ArmCleanupUntil(tb, env, time.Now().Add(2*time.Second), true)
	for end := time.Now().Add(10 * time.Second); !env.halt.Raised() && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
	if !env.halt.Raised() {
		t.Error("the watchdog fired without raising the halt")
	}
	if _, err := m2CreateVM(t.Context(), env, m2VMSpec{Name: "m2t-probe-" + m2RandomHex(4)}); !errors.Is(err, errM2Halted) {
		t.Errorf("a create after the watchdog = %v, want it refused", err)
	}
	if errs := tb.finish(); !slices.ContainsFunc(errs, func(e string) bool { return strings.Contains(e, "watchdog fired") }) {
		t.Errorf("errors after the watchdog = %q, want the watchdog failure", errs)
	}
	m2FakeAudit(t, f, env)
}

// A VM whose created line could not be written stays in this process's
// memory, and the session cleanup still finds and deletes it.
func TestM2_FakeUnrecordedIsCleaned(t *testing.T) {
	f := m2InstallFake(t, m2FakeTenant())
	env := m2FakeEnv(t, f, m2FakeSession)
	good, broken := env.cfg.LedgerPath(), filepath.Join(t.TempDir(), "missing", "ledger.jsonl")
	setPath := func(p string) {
		env.ledger.mu.Lock()
		env.ledger.path = p
		env.ledger.mu.Unlock()
	}
	f.mu.Lock()
	f.onHelperCreate = func(string, string) { setPath(broken) }
	f.mu.Unlock()

	// Neither the session group label nor a written ledger line selects it.
	name := "m2t-" + m2FakeSession + "-" + m2RandomHex(4)
	id, err := m2CreateVM(t.Context(), env, m2VMSpec{Name: name, Labels: []string{m2Label}})
	f.mu.Lock()
	f.onHelperCreate = nil
	f.mu.Unlock()
	setPath(good)
	if id == "" || err == nil {
		t.Fatalf("create with an unwritable ledger = %q, %v; want the ID and an error", id, err)
	}
	if idx, err := m2ReadLedgerFiles(good); err != nil || len(idx.Records(m2TypeVM)) != 0 || len(env.ledger.Unrecorded()) != 1 {
		t.Fatalf("ledger file %v (err %v), in memory %d; want the VM only in memory", idx, err, len(env.ledger.Unrecorded()))
	}

	m2FakeSessionCleanup(t, env)
	m2FakeAudit(t, f, env)
}
