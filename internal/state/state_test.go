package state

import (
	"sort"
	"testing"
	"time"

	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
)

const testTimeout = 10 * time.Minute

var testCreatedAt = time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)

// within builds an Input whose creation timeout has not been exceeded.
func within(state, status string) Input {
	return Input{
		State:           state,
		Status:          status,
		CreatedAt:       testCreatedAt,
		Now:             testCreatedAt.Add(testTimeout / 2),
		CreationTimeout: testTimeout,
	}
}

// expired builds an Input whose creation timeout has been exceeded.
func expired(state, status string) Input {
	in := within(state, status)
	in.Now = testCreatedAt.Add(testTimeout + time.Minute)
	return in
}

func selfDeleted(in Input) Input {
	in.SelfDeleted = true
	return in
}

var (
	resRunning  = Result{State: provider.StateRunning}
	resCreating = Result{State: provider.StateCreating}
	resDeleting = Result{State: provider.StateDeleting}
	resDeleted  = Result{State: provider.StateDeleted}
	// D-058: rules 2, 3 and 5 report deleting, never timeout.
	resCreErr   = Result{State: provider.StateDeleting, Action: ActionDelete, CreationError: true}
	resTimedOut = Result{State: provider.StateDeleting, Action: ActionDelete, TimedOut: true}
	resSelfWait = Result{State: provider.StateDeleting}
	resReissue  = Result{State: provider.StateDeleting, Action: ActionReissueDelete}
)

type mapCase struct {
	name string
	in   Input
	want Result
}

func runMapCases(t *testing.T, cases []mapCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := Map(tc.in); got != tc.want {
				t.Errorf("Map(%+v) = %+v, want %+v", tc.in, got, tc.want)
			}
		})
	}
}

// statusCases holds one realistic case per known `status` literal (QST-001).
// TestStatusCasesCoverKnownStatuses keeps it in sync with knownStatuses.
var statusCases = []mapCase{
	// NIC operations: rule 7.
	{"attaching_nic", within("running", "attaching_nic"), resRunning},
	{"attaching_nic_error", within("running", "attaching_nic_error"), resRunning},
	{"detaching_nic", within("running", "detaching_nic"), resRunning},
	{"attach_nic_pending", within("running", "attach_nic_pending"), resRunning},
	{"detach_nic_pending", within("running", "detach_nic_pending"), resRunning},
	{"detaching_nic_error", within("running", "detaching_nic_error"), resRunning},

	// Creation in progress: rule 5.
	{"provisioning", within("new", "provisioning"), resCreating},
	{"creating", within("new", "creating"), resCreating},

	// Creation errors: rule 3.
	{"creating_error", within("error", "creating_error"), resCreErr},
	{"creating_error_gpu", within("error", "creating_error_gpu"), resCreErr},
	{"creating_network_error", within("error", "creating_network_error"), resCreErr},
	{"creating_error_quota", within("error", "creating_error_quota"), resCreErr},
	{"creating_error_quota_ram", within("error", "creating_error_quota_ram"), resCreErr},
	{"creating_error_quota_vcpu", within("error", "creating_error_quota_vcpu"), resCreErr},
	{"creating_error_quota_disk", within("error", "creating_error_quota_disk"), resCreErr},
	{"creating_error_quota_instance", within("error", "creating_error_quota_instance"), resCreErr},
	{"creating_error_quota_floating_ip", within("error", "creating_error_quota_floating_ip"), resCreErr},
	{"creating_error_quota_network", within("error", "creating_error_quota_network"), resCreErr},
	{"creating_error_capacity terraform only", within("error", "creating_error_capacity"), resCreErr},

	// Ready: rule 6.
	{"completed", within("running", "completed"), resRunning},

	// Retype: rule 7.
	{"retyping_pending", within("running", "retyping_pending"), resRunning},
	{"retyping", within("stopped", "retyping"), resRunning},
	{"retyping_confirmed", within("running", "retyping_confirmed"), resRunning},
	{"retyping_error", within("stopped", "retyping_error"), resRunning},
	{"retyping_error_quota_ram", within("stopped", "retyping_error_quota_ram"), resRunning},
	{"retyping_error_quota_vcpu", within("stopped", "retyping_error_quota_vcpu"), resRunning},
	{"retyping_error_quota", within("stopped", "retyping_error_quota"), resRunning},
	{"retyping_error_capacity docs only", within("stopped", "retyping_error_capacity"), resRunning},

	// Stop, suspend, reboot: rule 7.
	{"stopping_pending", within("running", "stopping_pending"), resRunning},
	{"stopping", within("running", "stopping"), resRunning},
	{"stopping_error", within("running", "stopping_error"), resRunning},
	{"suspending_pending", within("running", "suspending_pending"), resRunning},
	{"suspending", within("running", "suspending"), resRunning},
	{"suspending_error", within("running", "suspending_error"), resRunning},
	{"rebooting_pending", within("running", "rebooting_pending"), resRunning},
	{"rebooting", within("running", "rebooting"), resRunning},
	{"rebooting_error", within("running", "rebooting_error"), resRunning},

	// Start: rule 5 while in progress, rule 7 on error.
	{"starting_pending", within("stopped", "starting_pending"), resCreating},
	{"starting", within("stopped", "starting"), resCreating},
	{"starting_error", within("stopped", "starting_error"), resRunning},

	// Delete: rule 4 in progress, rule 7 on error (D-024), rule 1 when done.
	{"deleting_pending", within("running", "deleting_pending"), resDeleting},
	{"deleting", within("running", "deleting"), resDeleting},
	{"deleting_error", within("error", "deleting_error"), resRunning},
	{"deleting_network_error", within("error", "deleting_network_error"), resRunning},
	{"deleted", within("deleted", "deleted"), resDeleted},
}

func TestMapEveryStatus(t *testing.T) {
	t.Parallel()
	runMapCases(t, statusCases)
}

// oasStatuses is the InstanceV1Status enum copied from QST-001 evidence (b),
// kept here as an independent audit copy of the production table.
var oasStatuses = []string{
	"attaching_nic", "attaching_nic_error", "detaching_nic", "attach_nic_pending",
	"detach_nic_pending", "detaching_nic_error", "provisioning", "creating",
	"creating_error", "creating_error_gpu", "creating_network_error", "creating_error_quota",
	"creating_error_quota_ram", "creating_error_quota_vcpu", "creating_error_quota_disk",
	"creating_error_quota_instance", "creating_error_quota_floating_ip",
	"creating_error_quota_network", "completed", "retyping_pending", "retyping",
	"retyping_confirmed", "retyping_error", "retyping_error_quota_ram",
	"retyping_error_quota_vcpu", "retyping_error_quota", "stopping_pending", "stopping",
	"stopping_error", "suspending_pending", "suspending", "suspending_error",
	"rebooting_pending", "rebooting", "rebooting_error", "starting_pending", "starting",
	"starting_error", "deleting_pending", "deleting", "deleting_error",
	"deleting_network_error", "deleted",
}

// extraStatuses are the literals outside the OpenAPI enum (QST-001 evidence
// (f) and (j)).
var extraStatuses = []string{"creating_error_capacity", "retyping_error_capacity"}

func TestKnownStatusesMatchDiscovery(t *testing.T) {
	t.Parallel()
	if len(oasStatuses) != 43 {
		t.Fatalf("audit copy has %d OpenAPI statuses, want 43", len(oasStatuses))
	}
	want := append(append([]string{}, oasStatuses...), extraStatuses...)
	got := make([]string, 0, len(knownStatuses))
	for s := range knownStatuses {
		got = append(got, s)
	}
	sort.Strings(want)
	sort.Strings(got)
	if len(got) != len(want) {
		t.Fatalf("knownStatuses has %d literals, want %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("knownStatuses = %v, want %v", got, want)
		}
	}
}

func TestStatusCasesCoverKnownStatuses(t *testing.T) {
	t.Parallel()
	covered := make(map[string]bool, len(statusCases))
	for _, tc := range statusCases {
		covered[tc.in.Status] = true
	}
	for s := range knownStatuses {
		if !covered[s] {
			t.Errorf("status %q has no case in statusCases", s)
		}
	}
}

func TestKnownStatesMatchDiscovery(t *testing.T) {
	t.Parallel()
	want := []string{"new", "error", "running", "stopped", "suspended", "deleted"}
	if len(knownStates) != len(want) {
		t.Fatalf("knownStates has %d literals, want %d", len(knownStates), len(want))
	}
	for _, s := range want {
		if _, ok := knownStates[s]; !ok {
			t.Errorf("state %q missing from knownStates", s)
		}
	}
}

func TestMapEveryState(t *testing.T) {
	t.Parallel()
	runMapCases(t, []mapCase{
		{"new", within("new", "provisioning"), resCreating},
		{"error", within("error", "completed"), resRunning},
		{"running", within("running", "completed"), resRunning},
		{"stopped", within("stopped", "completed"), resRunning},
		{"suspended", within("suspended", "completed"), resRunning},
		{"deleted", within("deleted", "completed"), resDeleted},
	})
}

func TestMapPrecedence(t *testing.T) {
	t.Parallel()
	runMapCases(t, []mapCase{
		// Rule 1 beats everything.
		{"deleted state beats self-deleted", selfDeleted(within("deleted", "deleting")), resDeleted},
		{"deleted status beats self-deleted", selfDeleted(within("running", "deleted")), resDeleted},
		{"deleted state beats creation error", within("deleted", "creating_error"), resDeleted},
		{"deleted state beats creating timeout", expired("deleted", "creating"), resDeleted},

		// Rule 2.
		{"self-deleted beats creation error", selfDeleted(within("error", "creating_error_quota_vcpu")), resReissue},
		{"self-deleted beats deleting", selfDeleted(within("running", "deleting")), resSelfWait},
		{"self-deleted deleting_pending waits", selfDeleted(within("running", "deleting_pending")), resSelfWait},
		{"self-deleted completed reissues", selfDeleted(within("running", "completed")), resReissue},
		{"self-deleted deleting_error reissues", selfDeleted(within("error", "deleting_error")), resReissue},
		{"self-deleted deleting_network_error reissues", selfDeleted(within("error", "deleting_network_error")), resReissue},
		{"self-deleted creating beats timeout", selfDeleted(expired("new", "creating")), resReissue},

		// Rule 3.
		{"creation error beats creating with state new", within("new", "creating_error"), resCreErr},
		{"creation error is not a timeout", expired("new", "creating_error_quota_ram"), resCreErr},
		{"creating is not a creation error", within("running", "creating"), resCreating},
		{"error outside creating_ is not a creation error", within("error", "stopping_error"), resRunning},

		// Rule 4.
		{"deleting beats state new", expired("new", "deleting"), resDeleting},
		{"deleting_pending beats state new", within("new", "deleting_pending"), resDeleting},

		// Rule 5.
		{"state new any status within timeout", within("new", "completed"), resCreating},
		{"state new any status timeout exceeded", expired("new", "completed"), resTimedOut},
		{"provisioning timeout exceeded", expired("new", "provisioning"), resTimedOut},
		{"stopped starting is creating", within("stopped", "starting"), resCreating},
		{"stopped starting timeout exceeded", expired("stopped", "starting"), resTimedOut},
		{"running starting_pending timeout exceeded", expired("running", "starting_pending"), resTimedOut},

		// Rule 6 and 7 ignore the timeout.
		{"running completed after timeout", expired("running", "completed"), resRunning},
		{"running rebooting is unhealthy running", within("running", "rebooting"), resRunning},
		{"stopped completed after timeout", expired("stopped", "completed"), resRunning},
	})
}

func TestMapTimeoutBoundary(t *testing.T) {
	t.Parallel()
	at := within("new", "creating")
	at.Now = testCreatedAt.Add(testTimeout)
	past := at
	past.Now = at.Now.Add(time.Nanosecond)
	runMapCases(t, []mapCase{
		{"exactly at timeout is creating", at, resCreating},
		{"one nanosecond past timeout times out", past, resTimedOut},
	})
}

func TestMapUnknownLiterals(t *testing.T) {
	t.Parallel()
	unknown := func(r Result) Result {
		r.Unknown = true
		return r
	}
	runMapCases(t, []mapCase{
		{"unknown status", within("running", "warming_up"), unknown(resRunning)},
		{"unknown state", within("hibernated", "completed"), unknown(resRunning)},
		{"empty literals", within("", ""), unknown(resRunning)},
		{"upper case is unknown", within("RUNNING", "COMPLETED"), unknown(resRunning)},
		{"unknown creation error still deletes", within("error", "creating_error_quota_gpu"), unknown(resCreErr)},
		{"unknown creating_ without error", within("running", "creating_slowly"), unknown(resRunning)},
		{"unknown status with state new", within("new", "warming_up"), unknown(resCreating)},
		{"unknown status with state new timed out", expired("new", "warming_up"), unknown(resTimedOut)},
		{"unknown state with deleting", within("hibernated", "deleting"), unknown(resDeleting)},
		{"unknown state with deleted status", within("hibernated", "deleted"), unknown(resDeleted)},
		{"unknown status self-deleted", selfDeleted(within("running", "warming_up")), unknown(resReissue)},
	})
}

// noCreatedAt builds an Input with a zero CreatedAt and a Now far past any
// creation timeout (D-039).
func noCreatedAt(state, status string) Input {
	in := expired(state, status)
	in.CreatedAt = time.Time{}
	return in
}

func TestMapMissingCreatedAt(t *testing.T) {
	t.Parallel()
	missing := Result{State: provider.StateCreating, MissingCreatedAt: true}
	runMapCases(t, []mapCase{
		// Rule 5 never times out without created_at.
		{"state new", noCreatedAt("new", "completed"), missing},
		{"provisioning", noCreatedAt("new", "provisioning"), missing},
		{"creating", noCreatedAt("new", "creating"), missing},
		{"starting_pending", noCreatedAt("stopped", "starting_pending"), missing},
		{"starting", noCreatedAt("stopped", "starting"), missing},
		{"state new unknown status", noCreatedAt("new", "warming_up"), Result{
			State: provider.StateCreating, MissingCreatedAt: true, Unknown: true,
		}},

		// Other rules ignore created_at.
		{"creation error still deletes", noCreatedAt("error", "creating_error_quota_vcpu"), resCreErr},
		{"creation error with state new still deletes", noCreatedAt("new", "creating_network_error"), resCreErr},
		{"deleted", noCreatedAt("deleted", "deleted"), resDeleted},
		{"self-deleted", selfDeleted(noCreatedAt("new", "creating")), resReissue},
		{"deleting", noCreatedAt("new", "deleting"), resDeleting},
		{"running completed", noCreatedAt("running", "completed"), resRunning},
		{"stopped", noCreatedAt("stopped", "completed"), resRunning},

		// Non-zero created_at behaves as before.
		{"non-zero within timeout", within("new", "creating"), resCreating},
		{"non-zero timeout exceeded", expired("new", "creating"), resTimedOut},
	})
}

// D-058: no combination of literals, age, created_at or self-deletion ever
// maps to timeout.
func TestMapNeverTimeout(t *testing.T) {
	t.Parallel()
	states := append(make([]string, 0, 2+len(knownStates)), "", "warming_up")
	for st := range knownStates {
		states = append(states, st)
	}
	statuses := append(make([]string, 0, 3+len(knownStatuses)), "", "warming_up", "creating_slowly")
	for st := range knownStatuses {
		statuses = append(statuses, st)
	}
	for _, st := range states {
		for _, status := range statuses {
			for _, in := range []Input{within(st, status), expired(st, status), noCreatedAt(st, status),
				selfDeleted(within(st, status)), selfDeleted(expired(st, status))} {
				if got := Map(in); got.State == provider.StateTimeout {
					t.Errorf("Map(%+v) = timeout, D-058 forbids it", in)
				}
			}
		}
	}
}

func TestHealthy(t *testing.T) {
	t.Parallel()
	cases := []struct {
		state, status string
		want          bool
	}{
		{"running", "completed", true},
		{"running", "rebooting", false},
		{"running", "deleting", false},
		{"running", "deleting_error", false},
		{"running", "starting", false},
		{"new", "completed", false},
		{"error", "completed", false},
		{"stopped", "completed", false},
		{"suspended", "completed", false},
		{"deleted", "deleted", false},
		{"RUNNING", "COMPLETED", false},
		{"", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.state+"/"+tc.status, func(t *testing.T) {
			t.Parallel()
			if got := Healthy(tc.state, tc.status); got != tc.want {
				t.Errorf("Healthy(%q, %q) = %v, want %v", tc.state, tc.status, got, tc.want)
			}
		})
	}
}

func TestHealthyOnlyRunningCompleted(t *testing.T) {
	t.Parallel()
	for state := range knownStates {
		for status := range knownStatuses {
			want := state == "running" && status == "completed"
			if got := Healthy(state, status); got != want {
				t.Errorf("Healthy(%q, %q) = %v, want %v", state, status, got, want)
			}
		}
	}
}

func TestActionString(t *testing.T) {
	t.Parallel()
	cases := map[Action]string{
		ActionNone:          "none",
		ActionDelete:        "delete",
		ActionReissueDelete: "reissue_delete",
		Action(99):          "unknown",
	}
	for a, want := range cases {
		if got := a.String(); got != want {
			t.Errorf("Action(%d).String() = %q, want %q", int(a), got, want)
		}
	}
}
