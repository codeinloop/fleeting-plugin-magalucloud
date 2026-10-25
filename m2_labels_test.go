//go:build integration

package magalucloud

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// T04b: the label formats the API accepts on a VM, one probe label per
// create. Session 1's T04 sent every format in one create and got a 422
// with slug "generic", for the whole set and for each set with one format
// left out: at least two formats are refused, and it cannot tell which.
//
// It matters for the plugin: a group name may have 48 characters, so the
// group label fleeting-group-<name> may have 63. If the API refused that,
// the plugin would fail at create time instead of at Init.
//
// Every probe sends the base labels (the session group label and m2-test)
// and one probe label. A refusal says something about the probe label only
// if the base labels, and the base labels with one more plain label, are
// accepted: two control creates check that first, and the run stops,
// inconclusive, if either is refused.

// The probe labels: formats, then lowercase [a-z0-9-] labels of these
// lengths. The exact maximum length is then searched between the longest
// accepted and the shortest refused one.
var (
	m2T04bFormats = [...]string{"k=v", "a:b", "x/y", "a.b", "a_b", "M2-Case", "ação"}
	m2T04bLengths = [...]int{32, 48, 56, 60, 63, 64}
)

// m2T04bPlainLabel is the short plain label of the second control.
const m2T04bPlainLabel = "plain"

// T04b bounds. Each create waits for its answer, then for its VM to run,
// then for its delete to answer 404, so that at most one probe VM is alive
// at a time.
const (
	// m2T04bControls are the control creates made before any probe.
	m2T04bControls = 2
	// m2T04bMaxSearch bounds the creates of the length search: the widest
	// gap, below 32, takes 5.
	m2T04bMaxSearch = 5
	// m2T04bCreates caps the creates of a run, controls included.
	m2T04bCreates     = m2T04bControls + len(m2T04bFormats) + len(m2T04bLengths) + m2T04bMaxSearch
	m2T04bSetupWait   = 3 * time.Minute
	m2T04bCreateWait  = 2 * time.Minute
	m2T04bRunningWait = 2 * time.Minute
	m2T04bDeleteWait  = 5 * time.Minute
	m2T04bMargin      = 15 * time.Minute
)

// m2T04bWorstCase is the setup plus every create at its bounds.
const m2T04bWorstCase = m2T04bSetupWait + time.Duration(m2T04bCreates)*(m2T04bCreateWait+m2T04bRunningWait+m2T04bDeleteWait)

// m2T04bNeed is the least time to the -timeout deadline that T04b starts
// with; m2T04bRunningFor and m2T04bDeleteFor bound its waits. The fake
// tenant changes them.
var (
	m2T04bNeed       = m2T04bWorstCase + m2T04bMargin
	m2T04bRunningFor = m2T04bRunningWait
	m2T04bDeleteFor  = m2T04bDeleteWait
)

// m2GroupLabelMax is the longest group label the plugin builds:
// fleeting-group- and a 48-character name.
const m2GroupLabelMax = len(GroupLabelPrefix) + 48

// TestM2_T04b_LabelFormats runs T04b on the real API, with its own
// session claim, ledger, armed cleanup and halt:
//
//	M2_CONFIRM=yes M2_SSH_KEY_NAME=<key> go test -tags integration \
//	  -run '^TestM2_T04b_LabelFormats$' -count=1 -p 1 -timeout 200m -v .
//
// with MGC_API_KEY in the environment and M2_SESSION unset.
func TestM2_T04b_LabelFormats(t *testing.T) {
	m2RunT04b(t, m2Setup(t))
}

// m2LabelProbe is the outcome of one probe label.
type m2LabelProbe struct {
	// Display names the label in the summary.
	Display string
	// Length is set for the length probes.
	Length int
	// Verdict is accepted, refused, or why it is neither.
	Verdict string
	// Status and Slug are the refusal's.
	Status int
	Slug   string
	// AsSent reports the labels read back equal to the ones sent; Returned
	// says how they came back.
	AsSent   bool
	Returned string
	// Final is the VM's state/status when its labels were read.
	Final string
}

// m2T04b is the state of one T04b run.
type m2T04b struct {
	env *m2Env
	// base are the labels of every probe: the session group label and
	// m2-test.
	base []string
	// controls are the outcomes of the control creates, results the ones of
	// the probe labels.
	controls []*m2LabelProbe
	results  []*m2LabelProbe
	creates  int
	deleted  int
	// controlFailed names the control that was not accepted, if one was not.
	controlFailed string
	// searchNote says why the length search did not run, if it did not.
	searchNote string
}

// m2LengthLabel is a lowercase [a-z0-9-] label of exactly n characters,
// for any n from 1, that neither starts nor ends with a hyphen: x's, after
// an m2- prefix once there is room for one.
func m2LengthLabel(n int) string {
	if n < 4 {
		return strings.Repeat("x", max(n, 0))
	}
	return m2Label[:3] + strings.Repeat("x", n-3)
}

// m2RunT04b is TestM2_T04b_LabelFormats after its guards, so that tests can
// drive it against a fake tenant. Before anything is armed or created it
// checks the deadline and the machine type, and claims the session.
func m2RunT04b(t *testing.T, env *m2Env) {
	deadline, hasDeadline := t.Deadline()
	if err := m2CheckDeadline(time.Now(), deadline, hasDeadline, m2T04bNeed, "T04b"); err != nil {
		t.Fatal(err)
	}
	if env.cfg.MachineType != m2DefaultMachineType {
		t.Fatalf("T04b runs only with M2_MACHINE_TYPE %s, which its cost is priced for", m2DefaultMachineType)
	}
	if env.cfg.SSHKeyName == "" {
		t.Fatal("M2_SSH_KEY_NAME is empty: set it to the name of the SSH key registered in the console")
	}
	ctx, cancel := context.WithTimeout(t.Context(), m2T04bSetupWait)
	err := m2ClaimSession(ctx, env)
	cancel()
	if err != nil {
		m2Fatalf(t, "claiming the session, nothing armed or created: %v", err)
	}
	p := &m2T04b{env: env, base: []string{m2SessionGroupLabel(env.cfg.Session), m2Label}}
	// Registered before the cleanup, so it runs after it and counts its
	// deletions too.
	t.Cleanup(p.reportUsage)
	m2ArmCleanup(t, env)
	t.Run("Probes", p.run)
}

// run checks the controls, then probes the formats and the lengths, then
// searches the maximum length, one create at a time, and reports.
func (p *m2T04b) run(t *testing.T) {
	defer p.report()
	if !p.checkControls(t) {
		return
	}
	for _, l := range m2T04bFormats {
		if _, ok := p.probe(t, l, fmt.Sprintf("%q", l), 0); !ok {
			return
		}
	}
	for _, n := range m2T04bLengths {
		if _, ok := p.probe(t, m2LengthLabel(n), fmt.Sprintf("length %d", n), n); !ok {
			return
		}
	}
	p.search(t)
}

// bounds returns the longest accepted and the shortest refused label
// length (0 when none was refused), counting the group label of every
// accepted create, controls included, as accepted. It reports false when a
// length is refused that is not longer than an accepted one: then length is
// not what the API refuses, and there is nothing to search.
func (p *m2T04b) bounds() (lo, hi int, ok bool) {
	if slices.ContainsFunc(p.controls, func(r *m2LabelProbe) bool { return r.Verdict == "accepted" }) {
		lo = len(p.base[0])
	}
	for _, r := range p.results {
		switch {
		case r.Verdict != "accepted" && r.Verdict != "refused":
		case r.Verdict == "accepted":
			lo = max(lo, len(p.base[0]), r.Length)
		case r.Length > 0 && (hi == 0 || r.Length < hi):
			hi = r.Length
		}
	}
	return lo, hi, hi == 0 || lo < hi
}

// search narrows the maximum accepted length by bisection, within
// m2T04bMaxSearch creates.
func (p *m2T04b) search(t *testing.T) {
	lo, hi, ok := p.bounds()
	if !ok {
		p.searchNote = fmt.Sprintf("no search: a length of %d was refused while %d was accepted, so length is not what the API refuses", hi, lo)
		return
	}
	for range m2T04bMaxSearch {
		if hi == 0 || hi-lo <= 1 {
			return
		}
		mid := (lo + hi) / 2
		r, cont := p.probe(t, m2LengthLabel(mid), fmt.Sprintf("length %d (search)", mid), mid)
		switch r.Verdict {
		case "accepted":
			lo = mid
		case "refused":
			hi = mid
		default:
			p.searchNote = "the search stopped on a probe that was neither accepted nor refused"
			return
		}
		if !cont {
			return
		}
	}
}

// checkControls makes the two control creates: the base labels alone, then
// the base labels and a short plain label. If either is not accepted, a
// refusal of a probe would say nothing about its probe label: the run stops
// there, inconclusive, and fails. An accepted control VM is deleted like a
// probe's.
func (p *m2T04b) checkControls(t *testing.T) bool {
	for _, c := range []struct {
		display string
		extra   []string
	}{
		{"base labels alone", nil},
		{fmt.Sprintf("base labels and %q", m2T04bPlainLabel), []string{m2T04bPlainLabel}},
	} {
		r, cont := p.create(t, c.extra, c.display, 0, &p.controls)
		if r.Verdict != "accepted" {
			p.controlFailed = "control " + c.display + ": " + r.outcome()
			m2Errorf(t, "T04b inconclusive: %s; no probe label can be told apart, so none is sent", p.controlFailed)
			return false
		}
		if !cont {
			return false
		}
	}
	return true
}

// probe makes one create with the base labels and label, recorded among the
// results.
func (p *m2T04b) probe(t *testing.T, label, display string, length int) (*m2LabelProbe, bool) {
	return p.create(t, []string{label}, display, length, &p.results)
}

// create makes one VM with the base labels and extra, and records its
// outcome in into. A synchronous 4xx is a refusal, which creates nothing;
// a 429 is neither a refusal nor an acceptance. An accepted VM is read once
// running, or after m2T04bRunningFor, then deleted and waited for until
// 404. It returns false when probing must stop.
func (p *m2T04b) create(t *testing.T, extra []string, display string, length int, into *[]*m2LabelProbe) (*m2LabelProbe, bool) {
	env := p.env
	r := &m2LabelProbe{Display: display, Length: length}
	*into = append(*into, r)
	switch {
	case env.halt.Raised():
		r.Verdict = "not probed: the watchdog fired"
		return r, false
	case p.creates >= m2T04bCreates:
		r.Verdict = fmt.Sprintf("not probed: the cap of %d creates was reached", m2T04bCreates)
		return r, false
	}
	sent := append(slices.Clone(p.base), extra...)
	name := m2Prefix + "probe-" + m2RandomHex(4)
	ctx, cancel := context.WithTimeout(t.Context(), m2T04bCreateWait)
	id, err := m2CreateVM(ctx, env, m2VMSpec{Name: name, Labels: sent})
	cancel()
	if errors.Is(err, errM2Halted) {
		r.Verdict = "not probed: the watchdog fired"
		return r, false
	}
	p.creates++
	if id == "" {
		r.Status = m2Status(err)
		var apiErr *m2APIError
		if errors.As(err, &apiErr) {
			r.Slug = apiErr.Slug
		}
		switch {
		case r.Status == http.StatusTooManyRequests:
			r.Verdict = "inconclusive: rate limited"
			return r, true
		case r.Status >= http.StatusBadRequest && r.Status < http.StatusInternalServerError:
			r.Verdict = "refused"
			return r, true
		}
		// No answer, or a 5xx: a VM may exist without an ID. The session
		// cleanup finds it by its group label; no other probe may start.
		r.Verdict = "inconclusive: no usable answer"
		m2Errorf(t, "probe %s: %v; stopping the probes", display, err)
		return r, false
	}
	if err != nil {
		// Its ledger line could not be written: it is still deleted below.
		m2Errorf(t, "probe %s: %v", display, err)
	}
	r.Verdict = "accepted"
	return r, p.inspectAndDelete(t, r, id, name, sent)
}

// inspectAndDelete reads the labels of an accepted probe VM, deletes it and
// waits for its 404. It returns false when the VM is not confirmed gone.
func (p *m2T04b) inspectAndDelete(t *testing.T, r *m2LabelProbe, id, name string, sent []string) bool {
	env := p.env
	var got []string
	read := func(ctx context.Context) (string, error) {
		inst, err := env.client.GetInstance(ctx, id)
		if m2IsNotFound(err) {
			return m2Gone, nil
		}
		if err != nil {
			return "", err
		}
		got = m2Deref(inst.Labels)
		return inst.State + "/" + inst.Status, nil
	}
	trans, _ := m2Watch(t.Context(), m2StatePoll, m2T04bRunningFor, read, m2CreateDone)
	if len(trans) > 0 {
		r.Final = trans[len(trans)-1].State
	}
	r.AsSent = slices.Equal(got, sent)
	r.Returned = "as sent"
	if !r.AsSent {
		r.Returned = fmt.Sprintf("as %q", got)
	}

	ctx, cancel := context.WithTimeout(t.Context(), m2T04bDeleteFor)
	defer cancel()
	if err := env.client.DeleteInstance(ctx, id); err != nil && !m2IsNotFound(err) {
		m2Errorf(t, "deleting probe %s: %v", r.Display, err)
	}
	_, gone := m2Watch(ctx, m2StatePoll, m2T04bDeleteFor, read, m2IsGone)
	if !gone {
		m2Errorf(t, "the VM of probe %s still exists after %s: stopping the probes, the session cleanup takes over", r.Display, m2T04bDeleteFor)
		return false
	}
	p.deleted++
	if err := env.ledger.Deleted(m2TypeVM, name, id); err != nil {
		m2Errorf(t, "recording the deletion of probe %s: %v", r.Display, err)
	}
	return true
}

// outcome renders a create's outcome for the summary.
func (r *m2LabelProbe) outcome() string {
	switch {
	case r.Verdict == "accepted":
		return fmt.Sprintf("accepted, VM %s, labels returned %s", r.Final, r.Returned)
	case r.Status != 0:
		return fmt.Sprintf("%s, HTTP %d, slug %q", r.Verdict, r.Status, r.Slug)
	}
	return r.Verdict
}

// report adds the controls, the table and the findings to the summary.
func (p *m2T04b) report() {
	sum := p.env.sum
	for _, c := range p.controls {
		sum.Addf("T04b control %s: %s", c.Display, c.outcome())
	}
	counts := map[string]int{}
	for _, r := range p.results {
		verdict := r.Verdict
		if verdict != "accepted" && verdict != "refused" {
			verdict = "inconclusive"
		}
		counts[verdict]++
		sum.Addf("T04b label %s: %s", r.Display, r.outcome())
	}
	defer func() {
		sum.Addf("T04b creates: %d, %d of them controls; probe labels %d accepted, %d refused, %d inconclusive; %d VMs deleted and confirmed gone, one at a time",
			p.creates, len(p.controls), counts["accepted"], counts["refused"], counts["inconclusive"], p.deleted)
	}()
	if p.controlFailed != "" {
		sum.Addf("T04b inconclusive: %s; no probe label was sent", p.controlFailed)
		return
	}

	lo, hi, _ := p.bounds()
	switch {
	case p.searchNote != "":
		sum.Addf("T04b maximum label length: %s", p.searchNote)
	case hi == 0 && lo > 0:
		sum.Addf("T04b maximum accepted label length: at least %d, none refused", lo)
	case hi-lo == 1:
		sum.Addf("T04b maximum accepted label length: %d (shortest refused %d)", lo, hi)
	case hi > 0:
		sum.Addf("T04b maximum accepted label length: between %d and %d, the search did not finish", lo, hi-1)
	default:
		sum.Addf("T04b maximum accepted label length: unknown, no length was accepted")
	}

	fits := "unknown"
	if i := slices.IndexFunc(p.results, func(r *m2LabelProbe) bool { return r.Length == m2GroupLabelMax }); i >= 0 {
		switch p.results[i].Verdict {
		case "accepted":
			fits = "true"
		case "refused":
			fits = "false"
		}
	}
	sum.Addf("T04b fleeting-group- plus a 48-character group name (%d characters) fits: %s", m2GroupLabelMax, fits)
}

// reportUsage adds the VM time and cost from the ledger.
func (p *m2T04b) reportUsage() {
	idx, err := m2SessionLedger(p.env)
	if err != nil {
		p.env.sum.Addf("usage: reading the ledger: %v", err)
		return
	}
	m2SummarizeUsage(p.env, idx, time.Now())
}

// m2FakeLabelRule refuses, like the API might, a label set with a label
// that has ':' or '/', is not ASCII, or is longer than 60 bytes.
func m2FakeLabelRule(labels []string) bool {
	return slices.ContainsFunc(labels, func(l string) bool {
		return strings.ContainsAny(l, ":/") || len(l) > 60 || strings.ContainsFunc(l, func(r rune) bool { return r > 127 })
	})
}

// T04b against a tenant that refuses some formats and lengths over 60, and
// lowercases labels: each format is told apart, the maximum length is found
// by search, and no two probe VMs are ever alive together.
func TestM2_FakeT04bLabelFormats(t *testing.T) {
	tenant := m2FakeTenant()
	tenant.labelRule, tenant.foldLabels = m2FakeLabelRule, true
	f := m2InstallFake(t, tenant)
	env := m2FakeEnv(t, f, m2FakeSession)
	if !t.Run("T04b", func(t *testing.T) { m2RunT04b(t, env) }) {
		t.Error("T04b failed against the fake tenant")
	}
	m2WantLines(t, env,
		`T04b label "k=v": accepted, VM running/completed, labels returned as sent`,
		`T04b label "a:b": refused, HTTP 422, slug "generic"`,
		`T04b label "x/y": refused, HTTP 422, slug "generic"`,
		`T04b label "a.b": accepted`,
		`T04b label "a_b": accepted`,
		`T04b label "M2-Case": accepted, VM running/completed, labels returned as ["fleeting-group-m2t-`+m2FakeSession+`" "m2-test" "m2-case"]`,
		`T04b label "ação": refused, HTTP 422`,
		"T04b label length 60: accepted, VM running/completed, labels returned as sent",
		"T04b label length 63: refused, HTTP 422",
		"T04b label length 64: refused, HTTP 422",
		"T04b label length 61 (search): refused, HTTP 422",
		"T04b maximum accepted label length: 60 (shortest refused 61)",
		"T04b fleeting-group- plus a 48-character group name (63 characters) fits: false",
		"T04b control base labels alone: accepted, VM running/completed, labels returned as sent",
		`T04b control base labels and "plain": accepted, VM running/completed, labels returned as sent`,
		"T04b creates: 16, 2 of them controls; probe labels 8 accepted, 6 refused, 0 inconclusive; 10 VMs deleted and confirmed gone, one at a time",
	)
	f.mu.Lock()
	most := f.maxProbeVMs
	f.mu.Unlock()
	if most != 1 {
		t.Errorf("%d probe VMs were alive at once, want 1", most)
	}
	if n := m2CountWrites(m2FakeWrites(f.Requests()), "POST /compute/v1/instances (helper)"); n != 16 {
		t.Errorf("%d creates, want 16: 2 controls, 13 probes and 1 search step", n)
	}
	m2FakeAudit(t, f, env)
}

// A 429 on a probe is not a verdict on its label: the probe is reported
// inconclusive, not refused, and the probes go on.
func TestM2_FakeT04bRateLimited(t *testing.T) {
	tenant := m2FakeTenant()
	tenant.labelRule, tenant.foldLabels, tenant.rateLimitLabel = m2FakeLabelRule, true, "a.b"
	f := m2InstallFake(t, tenant)
	env := m2FakeEnv(t, f, m2FakeSession)
	if !t.Run("T04b", func(t *testing.T) { m2RunT04b(t, env) }) {
		t.Error("T04b failed on a rate-limited probe")
	}
	m2WantLines(t, env,
		`T04b label "a.b": inconclusive: rate limited, HTTP 429, slug "too_many_requests"`,
		`T04b label "a_b": accepted`,
		"T04b label length 64: refused, HTTP 422",
		"T04b maximum accepted label length: 60 (shortest refused 61)",
		"T04b creates: 16, 2 of them controls; probe labels 7 accepted, 6 refused, 1 inconclusive; 9 VMs deleted and confirmed gone, one at a time",
	)
	m2FakeAudit(t, f, env)
}

// m2ChildT04bStuck runs T04b on a tenant that refuses the first delete of a
// probe VM.
func m2ChildT04bStuck(t *testing.T) m2ChildReport {
	tenant := m2FakeTenant()
	tenant.stuckProbeDeletes = 1
	f := m2InstallFake(t, tenant)
	env := m2FakeEnv(t, f, m2FakeSession)
	return m2ChildReport{Runs: []m2ChildRun{m2ChildSession(t, f, env, "T04b", m2RunT04b)}}
}

// A probe VM that is not confirmed gone, here the first control's, stops
// the probes, so that two are never alive together, and fails T04b; the
// session cleanup deletes it.
func TestM2_FakeT04bStopsOnAProbeLeft(t *testing.T) {
	run := m2RunChild(t, "t04b-stuck", 5*time.Minute).Run(t, "T04b")
	if run.Passed {
		t.Error("T04b passed with a probe VM it could not delete")
	}
	if n := m2CountWrites(run.Writes, "POST /compute/v1/instances (helper)"); n != 1 {
		t.Errorf("%d VMs were created, want 1: the probes stop at the first VM not confirmed gone", n)
	}
	if !slices.ContainsFunc(run.Summary, func(l string) bool { return strings.Contains(l, "T04b creates: 1, 1 of them controls") }) {
		t.Errorf("the summary does not report the single create: %q", run.Summary)
	}
	for _, p := range run.Problems {
		t.Error(p)
	}
}

// m2ChildT04bRule runs T04b on a tenant that refuses every create whose
// labels rule matches.
func m2ChildT04bRule(rule func([]string) bool) func(*testing.T) m2ChildReport {
	return func(t *testing.T) m2ChildReport {
		tenant := m2FakeTenant()
		tenant.labelRule = rule
		f := m2InstallFake(t, tenant)
		env := m2FakeEnv(t, f, m2FakeSession)
		return m2ChildReport{Runs: []m2ChildRun{m2ChildSession(t, f, env, "T04b", m2RunT04b)}}
	}
}

// The tenant refuses the base labels themselves (any label over 30
// characters, and the group label has 38), or any third label. Either way
// every probe would look refused: T04b stops at the control that fails,
// names it, and fails inconclusive; the first control's VM, when accepted,
// is deleted.
func TestM2_FakeT04bControlsRefused(t *testing.T) {
	for _, tc := range []struct {
		scenario, control string
		creates           int
	}{
		{"t04b-base-refused", "base labels alone", 1},
		{"t04b-two-labels", `base labels and "plain"`, 2},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			rep := m2RunChild(t, tc.scenario, 5*time.Minute)
			run := rep.Run(t, "T04b")
			if run.Passed {
				t.Error("T04b passed with a control refused")
			}
			if n := m2CountWrites(run.Writes, "POST /compute/v1/instances (helper)"); n != tc.creates {
				t.Errorf("%d creates, want %d: the controls only", n, tc.creates)
			}
			want := "T04b inconclusive: control " + tc.control + `: refused, HTTP 422, slug "generic"`
			if !slices.ContainsFunc(run.Summary, func(l string) bool { return strings.HasPrefix(l, want) }) {
				t.Errorf("the summary does not name the refused control: %q", run.Summary)
			}
			if !strings.Contains(rep.Output, "T04b inconclusive: control "+tc.control) {
				t.Error("the test did not fail naming the refused control")
			}
			if slices.ContainsFunc(run.Summary, func(l string) bool { return strings.HasPrefix(l, "T04b label ") }) {
				t.Errorf("a probe label was sent after a control was refused: %q", run.Summary)
			}
			for _, p := range run.Problems {
				t.Error(p)
			}
		})
	}
}

func TestM2_T04bHelpers(t *testing.T) {
	// Every length the probes or the search can ask for: 1 up to the
	// longest probe length.
	for n := 1; n <= slices.Max(m2T04bLengths[:]); n++ {
		l := m2LengthLabel(n)
		if len(l) != n || strings.Trim(l, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" ||
			strings.HasPrefix(l, "-") || strings.HasSuffix(l, "-") {
			t.Errorf("m2LengthLabel(%d) = %q, want %d characters of [a-z0-9-], no hyphen at either end", n, l, n)
		}
	}
	if m2GroupLabelMax != 63 {
		t.Errorf("the longest group label has %d characters, want 63", m2GroupLabelMax)
	}
	if got := m2SuggestTimeout(m2T04bWorstCase + m2T04bMargin); m2T04bCreates != 20 || m2T04bWorstCase != 183*time.Minute || got != 200 {
		t.Errorf("T04b %d creates, worst case %s, suggested -timeout %dm; want 20, 3h3m and 200m", m2T04bCreates, m2T04bWorstCase, got)
	}

	base := []string{"fleeting-group-m2t-" + m2FakeSession, m2Label}
	accepted := []*m2LabelProbe{{Verdict: "accepted"}}
	for _, tc := range []struct {
		controls   []*m2LabelProbe
		results    []*m2LabelProbe
		lo, hi     int
		consistent bool
	}{
		{accepted, []*m2LabelProbe{{Length: 60, Verdict: "accepted"}, {Length: 63, Verdict: "refused"}, {Length: 64, Verdict: "refused"}}, 60, 63, true},
		{accepted, []*m2LabelProbe{{Length: 48, Verdict: "refused"}}, len(base[0]), 48, true},
		{accepted, []*m2LabelProbe{{Length: 32, Verdict: "refused"}}, len(base[0]), 32, false},
		{nil, []*m2LabelProbe{{Verdict: "accepted"}, {Length: 32, Verdict: "refused"}}, len(base[0]), 32, false},
		{nil, []*m2LabelProbe{{Length: 64, Verdict: "accepted"}}, 64, 0, true},
		{nil, []*m2LabelProbe{{Length: 48, Verdict: "inconclusive: rate limited"}, {Length: 56, Verdict: "refused"}}, 0, 56, true},
	} {
		p := &m2T04b{base: base, controls: tc.controls, results: tc.results}
		if lo, hi, ok := p.bounds(); lo != tc.lo || hi != tc.hi || ok != tc.consistent {
			t.Errorf("bounds() = %d, %d, %v; want %d, %d, %v", lo, hi, ok, tc.lo, tc.hi, tc.consistent)
		}
	}
}
