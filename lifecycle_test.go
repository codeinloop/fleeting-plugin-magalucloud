package magalucloud

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/hashicorp/go-hclog"
	"gitlab.com/gitlab-org/fleeting/fleeting"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"

	"gitlab.com/codeinloop/fleeting-plugin-magalucloud/internal/mgcclient"
	"gitlab.com/codeinloop/fleeting-plugin-magalucloud/internal/mgcclient/fake"
)

const (
	testPublicIP  = "198.51.100.20"
	testPublicIP2 = "198.51.100.21"
	otherPortID   = "00000000-0000-4000-9000-000000000999"
)

var t0 = time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)

var uuidRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func newLifecycleFake() *fake.API {
	return &fake.API{Now: func() time.Time { return t0 }}
}

func advance(g *InstanceGroup, d time.Duration) {
	at := g.clock().Add(d)
	g.now = func() time.Time { return at }
}

func initLifecycle(t *testing.T, f *fake.API, mutate func(*PluginConfig)) (*InstanceGroup, *syncBuffer) {
	t.Helper()
	cfg := validPluginConfig()
	if mutate != nil {
		mutate(&cfg)
	}
	buf := &syncBuffer{}
	g := newTestGroup(f, cfg)
	if _, err := g.Init(context.Background(), newLogger(buf), validSettings()); err != nil {
		t.Fatalf("Init() = %v", err)
	}
	g.now = func() time.Time { return t0 }
	return g, buf
}

func update(t *testing.T, g *InstanceGroup) map[string]provider.State {
	t.Helper()
	got := map[string]provider.State{}
	err := g.Update(context.Background(), func(id string, st provider.State) {
		if _, dup := got[id]; dup {
			t.Errorf("Update reported %s twice", id)
		}
		if !uuidRE.MatchString(id) {
			t.Errorf("Update reported %q, want a UUID", id)
		}
		if st == provider.StateTimeout {
			t.Errorf("Update reported %s as timeout, which must never be reported", id)
		}
		got[id] = st
	})
	if err != nil {
		t.Fatalf("Update() = %v", err)
	}
	return got
}

func deleteCalls(t *testing.T, f *fake.API) []string {
	t.Helper()
	var ids []string
	for _, c := range f.Calls() {
		if c.Method != fake.MethodDeleteInstance {
			continue
		}
		ids = append(ids, c.Args[0].(string))
		if c.Args[1] != true {
			t.Errorf("DeleteInstance(%v) without delete_public_ip", c.Args)
		}
	}
	return ids
}

func callIDs(f *fake.API, method string) []string {
	var ids []string
	for _, c := range f.Calls() {
		if c.Method == method {
			ids = append(ids, c.Args[0].(string))
		}
	}
	return ids
}

func selfDeleted(g *InstanceGroup) []string {
	g.tracker.mu.Lock()
	defer g.tracker.mu.Unlock()
	ids := make([]string, 0, len(g.tracker.selfDeleted))
	for id := range g.tracker.selfDeleted {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func pendingIPs(g *InstanceGroup) map[string]string {
	g.tracker.mu.Lock()
	defer g.tracker.mu.Unlock()
	out := make(map[string]string, len(g.tracker.pendingIPs))
	for k, v := range g.tracker.pendingIPs {
		out[k] = v.address
	}
	return out
}

func requireLogs(t *testing.T, logs string, needles ...string) {
	t.Helper()
	for _, n := range needles {
		if !strings.Contains(logs, n) {
			t.Errorf("logs lack %q:\n%s", n, logs)
		}
	}
}

func logEntries(logs string) []string {
	var entries []string
	for line := range strings.SplitSeq(logs, "\n") {
		if len(entries) > 0 && (line == "" || line[0] == ' ') {
			entries[len(entries)-1] += "\n" + line
			continue
		}
		entries = append(entries, line)
	}
	return entries
}

func logLine(logs string, needles ...string) string {
	for _, line := range logEntries(logs) {
		ok := true
		for _, n := range needles {
			if !strings.Contains(line, n) {
				ok = false
				break
			}
		}
		if ok {
			return line
		}
	}
	return ""
}

func TestUpdateStateMapping(t *testing.T) {
	rows := []struct {
		state, status string
		age           time.Duration
		want          provider.State
		deleted       bool
	}{
		{"deleted", "deleted", 0, provider.StateDeleted, false},
		{"running", "deleted", 0, provider.StateDeleted, false},

		{"new", "creating_error_quota_vcpu", 0, provider.StateDeleting, true},
		{"new", "creating_network_error", time.Minute, provider.StateDeleting, true},
		{"new", "creating_error_capacity", 0, provider.StateDeleting, true},
		{"new", "creating_error", 0, provider.StateDeleting, true},

		{"running", "deleting_pending", 0, provider.StateDeleting, false},
		{"running", "deleting", 0, provider.StateDeleting, false},

		{"new", "provisioning", time.Minute, provider.StateCreating, false},
		{"new", "creating", 5 * time.Minute, provider.StateCreating, false},
		{"running", "starting_pending", time.Minute, provider.StateCreating, false},
		{"running", "starting", time.Minute, provider.StateCreating, false},
		{"new", "completed", time.Minute, provider.StateCreating, false},
		{"new", "provisioning", 5*time.Minute + time.Second, provider.StateDeleting, true},
		{"running", "starting", time.Hour, provider.StateDeleting, true},

		{"running", "completed", time.Hour, provider.StateRunning, false},

		{"stopped", "completed", time.Hour, provider.StateRunning, false},
		{"error", "completed", time.Hour, provider.StateRunning, false},
		{"suspended", "completed", time.Hour, provider.StateRunning, false},
		{"running", "stopping", 0, provider.StateRunning, false},
		{"running", "suspending_pending", 0, provider.StateRunning, false},
		{"running", "rebooting", 0, provider.StateRunning, false},
		{"running", "retyping", 0, provider.StateRunning, false},
		{"running", "deleting_error", 0, provider.StateRunning, false},
		{"running", "deleting_network_error", 0, provider.StateRunning, false},
		{"running", "attaching_nic", 0, provider.StateRunning, false},
		{"running", "starting_error", time.Hour, provider.StateRunning, false},
		{"running", "some_future_literal", 0, provider.StateRunning, false},
	}

	f := newLifecycleFake()
	ids := make([]string, len(rows))
	for i, r := range rows {
		ids[i] = f.AddInstance(mgcclient.Instance{
			Name: fmt.Sprintf("ci-%08x", i), State: r.state, Status: r.status,
			Labels: []string{groupLabel}, CreatedAt: t0.Add(-r.age),
		})
	}

	old := t0.Add(-time.Hour)
	foreign := []string{
		f.AddInstance(mgcclient.Instance{Name: "ci-f0000001", State: "new", Status: "creating_error_quota_vcpu", CreatedAt: old}),
		f.AddInstance(mgcclient.Instance{Name: "ci-f0000002", State: "new", Status: "provisioning", CreatedAt: old}),
		f.AddInstance(mgcclient.Instance{Name: "ci-arm-f0000003", State: "new", Status: "provisioning",
			Labels: []string{"fleeting-group-ci-arm"}, CreatedAt: old}),
		f.AddInstance(mgcclient.Instance{Name: "web-f0000004", State: "new", Status: "creating_error",
			Labels: []string{groupLabel}, CreatedAt: old}),
	}
	g, buf := initLifecycle(t, f, nil)

	got := update(t, g)
	if len(got) != len(rows) {
		t.Errorf("Update reported %d instances, want %d", len(got), len(rows))
	}
	var wantDeleted []string
	for i, r := range rows {
		if got[ids[i]] != r.want {
			t.Errorf("%s/%s age %s: state %q, want %q", r.state, r.status, r.age, got[ids[i]], r.want)
		}
		if r.deleted {
			wantDeleted = append(wantDeleted, ids[i])
		}
	}
	for _, id := range foreign {
		if _, ok := got[id]; ok {
			t.Errorf("non-member %s reported", id)
		}
	}

	gotDeleted := deleteCalls(t, f)
	slices.Sort(gotDeleted)
	slices.Sort(wantDeleted)
	if !slices.Equal(gotDeleted, wantDeleted) {
		t.Errorf("deleted %v, want %v", gotDeleted, wantDeleted)
	}
	if sd := selfDeleted(g); !slices.Equal(sd, wantDeleted) {
		t.Errorf("self-deletion set %v, want %v", sd, wantDeleted)
	}

	if line := logLine(buf.String(), "[WARN]", "unknown state or status", "some_future_literal"); line == "" {
		t.Errorf("no warn for the unknown literal:\n%s", buf.String())
	}
}

func TestUpdateSelfDeletionLifecycle(t *testing.T) {
	f := newLifecycleFake()
	f.SoftDelete = true
	id := f.AddInstanceIn(memberName, "new", "creating_error_quota_vcpu", groupLabel)
	f.SetError(id, "create_error_quota_vcpu", "vCPU quota exceeded")
	running := f.AddInstanceIn("ci-89abcdef", fake.StateRunning, fake.StatusCompleted, groupLabel)
	g, buf := initLifecycle(t, f, nil)

	if got := update(t, g); got[id] != provider.StateDeleting || got[running] != provider.StateRunning {
		t.Fatalf("update 1 = %v", got)
	}
	if d := deleteCalls(t, f); !slices.Equal(d, []string{id}) {
		t.Fatalf("update 1 deleted %v, want [%s]", d, id)
	}
	if line := logLine(buf.String(), "[ERROR]", "creation failed", "instance="+id); line == "" ||
		!strings.Contains(line, "error_slug=create_error_quota_vcpu") ||
		!strings.Contains(line, `error_message="vCPU quota exceeded"`) {
		t.Errorf("no creation error log with the slug:\n%s", buf.String())
	}
	if sd := selfDeleted(g); !slices.Equal(sd, []string{id}) {
		t.Fatalf("self-deletion set = %v", sd)
	}

	if got := update(t, g); got[id] != provider.StateDeleting {
		t.Fatalf("update 2 = %v", got)
	}
	if n := len(deleteCalls(t, f)); n != 1 {
		t.Fatalf("update 2 deleted again: %d deletes", n)
	}

	f.SetStatus(id, fake.StateRunning, "deleting_error")
	advance(g, reissueBackoff)
	if got := update(t, g); got[id] != provider.StateDeleting {
		t.Fatalf("update 3 = %v", got)
	}
	if d := deleteCalls(t, f); !slices.Equal(d, []string{id, id}) {
		t.Fatalf("update 3 deletes = %v, want a re-issue", d)
	}
	requireLogs(t, buf.String(), "re-issuing delete")

	f.SetStatus(id, fake.StateDeleted, "deleted")
	if got := update(t, g); got[id] != provider.StateDeleted {
		t.Fatalf("update 4 = %v", got)
	}

	f.Purge(id)
	if got := update(t, g); len(got) != 1 || got[running] != provider.StateRunning {
		t.Fatalf("update 5 = %v", got)
	}
	if sd := selfDeleted(g); len(sd) != 0 {
		t.Fatalf("self-deletion set not pruned: %v", sd)
	}
	if n := len(deleteCalls(t, f)); n != 2 {
		t.Fatalf("%d deletes in total, want 2", n)
	}
}

func TestUpdateSelfDeleteFailure(t *testing.T) {
	f := newLifecycleFake()
	failing := f.AddInstanceIn(memberName, "new", "creating_error", groupLabel)
	other := f.AddInstanceIn("ci-89abcdef", "new", "creating_error", groupLabel)
	gone := f.AddInstanceIn("ci-0badf00d", "new", "creating_error", groupLabel)
	f.FailFor(fake.MethodDeleteInstance, failing, fake.APIError(500, "internal"))
	f.FailFor(fake.MethodDeleteInstance, gone, fake.NotFound())
	g, buf := initLifecycle(t, f, nil)

	got := update(t, g)
	for _, id := range []string{failing, other, gone} {
		if got[id] != provider.StateDeleting {
			t.Errorf("%s = %q, want deleting", id, got[id])
		}
	}
	if sd := selfDeleted(g); len(sd) != 3 {
		t.Fatalf("self-deletion set = %v, want all three", sd)
	}
	if _, ok := f.Instance(other); ok {
		t.Error("the other VM was not deleted")
	}
	if line := logLine(buf.String(), "[ERROR]", "deleting instance failed", failing); line == "" {
		t.Errorf("no error log for the failed delete:\n%s", buf.String())
	}
	if line := logLine(buf.String(), "[ERROR]", "deleting instance failed", gone); line != "" {
		t.Errorf("a 404 was logged as a failure: %s", line)
	}

	f.FailFor(fake.MethodDeleteInstance, failing, nil)
	advance(g, reissueBackoff)
	if got := update(t, g); got[failing] != provider.StateDeleting {
		t.Fatalf("update 2 = %v", got)
	}
	if _, ok := f.Instance(failing); ok {
		t.Error("the delete was not re-issued")
	}
}

func TestUpdateTimeoutLogsRedactedInitLogs(t *testing.T) {
	f := newLifecycleFake()
	id := f.AddInstance(mgcclient.Instance{Name: memberName, State: "new", Status: "provisioning",
		Labels: []string{groupLabel}, CreatedAt: t0.Add(-10 * time.Minute)})
	f.SetInitLogs(id,
		"cloud-init v. 24.1 running 'init' at boot",
		"  runner_token: USERDATA-AC008-marker",
		"partial echo: token: USERD...",
		"header X-API-Key: "+providerAPIKey,
		"short: runner_t",
		"cloud-init finished at boot",
	)
	g, buf := initLifecycle(t, f, func(c *PluginConfig) { c.UserDataFile = providerUserDataFn })

	if got := update(t, g); got[id] != provider.StateDeleting {
		t.Fatalf("state = %v, want deleting", got)
	}
	if _, ok := f.Instance(id); ok {
		t.Error("timed out VM not deleted")
	}
	if c := f.Calls(); !slices.ContainsFunc(c, func(c fake.Call) bool {
		return c.Method == fake.MethodInitLogs && c.Args[1] == maxInitLogLines
	}) {
		t.Errorf("init logs not requested with %d lines: %+v", maxInitLogLines, c)
	}

	logs := buf.String()
	line := logLine(logs, "[ERROR]", "creation_timeout", "instance="+id)
	if line == "" {
		t.Fatalf("no timeout log:\n%s", logs)
	}
	for _, s := range []string{"cloud-init v. 24.1", "cloud-init finished at boot", redactedMarker} {
		if !strings.Contains(line, s) {
			t.Errorf("timeout log lacks %q: %s", s, line)
		}
	}
	if n := strings.Count(line, redactedMarker); n != 4 {
		t.Errorf("%d lines redacted, want 4 (echo, partial echo, API key, run of 8): %s", n, line)
	}
	if form := leakedSecret(logs, providerAPIKey, "USERDATA-AC008-marker"); form != "" {
		t.Errorf("logs leak %q:\n%s", form, logs)
	}
}

func TestRedactor(t *testing.T) {
	ud := base64.StdEncoding.EncodeToString([]byte("#cloud-config\n   write_files: secret-abc\nab\n" +
		"key:        value\n" +
		"tabbed:\t\t\t\t\t\t\t\tvalue2\n" +
		"mixed: \t \t \t \t \tvalue3\n" +
		"x: 1          # aligned YAML comment\n"))
	const key = "KEY-0123456789abcdefghij"
	r := newRedactor(key, ud)

	cases := []struct {
		line   string
		redact bool
	}{
		{"ok line", false},
		{"contains the key " + key + " here", true},
		{"key prefix " + key[:18], true},
		{"key prefix " + key[:12] + "!", true},
		{"key prefix " + key[:11] + "!", false},
		{"x secret-a y", true},
		{"xsecret-y", false},
		{"#cloud-config", true},
		{"ab ab ab ab ab", false},
		{"   write_", false},
		{"user_data b64 " + ud[4:22], true},
		{"user_data b64 " + ud[4:20] + "!", true},

		{"ci-info: |  eth0  |        True        |", false},
		{"ci-info: |\t\t\t\t\t\t\t\t|", false},
		{"ci-info: | \t \t \t \t \t|", false},
		{"zz          zz", false},

		{"key:        value", true},
		{"tabbed:\t\t\t\t\t\t\t\tvalue2", true},
		{"mixed: \t \t \t \t \tvalue3", true},
		{"# aligned YAML comment", true},
	}
	for _, tc := range cases {
		want := tc.line
		if tc.redact {
			want = redactedMarker
		}
		if got := r.redact(tc.line); got != want {
			t.Errorf("redact(%q) = %q, want %q", tc.line, got, want)
		}
	}

	if got := newRedactor("", "").initLogs([]string{"a", ""}); !slices.Equal(got, []string{"a", ""}) {
		t.Errorf("initLogs without secrets = %q", got)
	}

	if got := newRedactor("short", "").redact("has short in it"); got != redactedMarker {
		t.Errorf("short key not redacted: %q", got)
	}

	if got := newRedactor("", "!!!").redact("plain text line"); got != "plain text line" {
		t.Errorf("redact with bad base64 = %q", got)
	}

	many := make([]string, 60)
	for i := range many {
		many[i] = fmt.Sprintf("boot-line-%03d", i)
	}
	got := newRedactor("", "").initLogs(many)
	if len(got) != maxInitLogLines || got[0] != "boot-line-010" || got[49] != "boot-line-059" {
		t.Errorf("tail = %d lines from %q to %q", len(got), got[0], got[len(got)-1])
	}
}

func TestUpdateCreationErrorRedacted(t *testing.T) {
	f := newLifecycleFake()
	echo := f.AddInstanceIn(memberName, "new", "creating_error", groupLabel)
	f.SetError(echo, "create_error", "cloud-init rejected: runner_token: USERDATA-AC008-marker")
	keyEcho := f.AddInstanceIn("ci-89abcdef", "new", "creating_error", groupLabel)
	f.SetError(keyEcho, "slug-"+providerAPIKey[:14], "bad key "+providerAPIKey[:18])
	clean := f.AddInstanceIn("ci-0badf00d", "new", "creating_error", groupLabel)
	f.SetError(clean, "create_error_capacity", "no capacity left")
	g, buf := initLifecycle(t, f, func(c *PluginConfig) { c.UserDataFile = providerUserDataFn })

	update(t, g)
	logs := buf.String()
	if line := logLine(logs, "[ERROR]", "creation failed", echo); !strings.Contains(line, "error_message="+redactedMarker) ||
		!strings.Contains(line, "error_slug=create_error") {
		t.Errorf("user_data echo in the async message not redacted: %s", line)
	}
	if line := logLine(logs, "[ERROR]", "creation failed", keyEcho); strings.Count(line, redactedMarker) != 2 {
		t.Errorf("API key echo in the async slug and message not redacted: %s", line)
	}
	if line := logLine(logs, "[ERROR]", "creation failed", clean); !strings.Contains(line, "error_slug=create_error_capacity") ||
		!strings.Contains(line, `error_message="no capacity left"`) {
		t.Errorf("clean async error altered: %s", line)
	}
	if form := leakedSecret(logs, "USERDATA-AC008-marker", providerAPIKey[:12]); form != "" {
		t.Errorf("logs leak %q:\n%s", form, logs)
	}
}

func TestUpdateTimeoutInitLogsLimits(t *testing.T) {
	f := newLifecycleFake()
	old := t0.Add(-time.Hour)
	long := f.AddInstance(mgcclient.Instance{Name: memberName, State: "new", Status: "creating",
		Labels: []string{groupLabel}, CreatedAt: old})
	broken := f.AddInstance(mgcclient.Instance{Name: "ci-89abcdef", State: "new", Status: "creating",
		Labels: []string{groupLabel}, CreatedAt: old})
	f.InitLogsFunc = func(_ context.Context, id string, _ int) ([]string, error) {
		if id == broken {
			return nil, fake.APIError(503, "unavailable")
		}
		lines := make([]string, 60)
		for i := range lines {
			lines[i] = fmt.Sprintf("boot-line-%03d", i)
		}
		return lines, nil
	}
	g, buf := initLifecycle(t, f, nil)

	update(t, g)
	logs := buf.String()
	if strings.Contains(logs, "boot-line-009") || !strings.Contains(logs, "boot-line-010") || !strings.Contains(logs, "boot-line-059") {
		t.Errorf("init logs not cut to the last 50 lines:\n%s", logs)
	}
	if logLine(logs, "[ERROR]", "creation_timeout", long, "boot-line-059") == "" {
		t.Errorf("no timeout log for %s:\n%s", long, logs)
	}
	if logLine(logs, "[WARN]", "boot log", broken) == "" {
		t.Errorf("no warn for the unreadable boot log:\n%s", logs)
	}
	if d := deleteCalls(t, f); len(d) != 2 {
		t.Errorf("deleted %v, want both", d)
	}
}

func TestUpdateMissingCreatedAt(t *testing.T) {
	f := newLifecycleFake()
	g, buf := initLifecycle(t, f, nil)
	id := fake.ExampleID(77)
	f.ListInstancesFunc = func(context.Context) ([]mgcclient.Instance, error) {
		return []mgcclient.Instance{{ID: id, Name: memberName, Labels: []string{groupLabel},
			State: "new", Status: "provisioning"}}, nil
	}
	if got := update(t, g); got[id] != provider.StateCreating {
		t.Fatalf("state = %v, want creating", got)
	}
	if d := deleteCalls(t, f); len(d) != 0 {
		t.Errorf("deleted %v without evidence", d)
	}
	if logLine(buf.String(), "[WARN]", "no created_at", id) == "" {
		t.Errorf("no missing created_at warn:\n%s", buf.String())
	}
}

func TestUpdateListingError(t *testing.T) {
	f := newLifecycleFake()
	f.AddInstanceIn(memberName, "new", "creating_error", groupLabel)
	g, _ := initLifecycle(t, f, nil)
	g.tracker.recordIP(&mgcclient.Instance{ID: fake.ExampleID(99), PublicIPv4: testPublicIP, CreatedAt: t0})
	before := len(f.Calls())

	f.FailNext(fake.MethodListInstances, fake.APIError(503, "unavailable"))
	err := g.Update(context.Background(), func(id string, _ provider.State) {
		t.Errorf("fn called for %s after a listing error", id)
	})
	if err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("Update() = %v, want the listing error", err)
	}
	if calls := f.Calls()[before:]; len(calls) != 1 || calls[0].Method != fake.MethodListInstances {
		t.Fatalf("calls after the listing error: %+v", calls)
	}
}

func TestUpdateInventoryLog(t *testing.T) {
	f := newLifecycleFake()
	a := f.AddInstanceIn(memberName, fake.StateRunning, fake.StatusCompleted, groupLabel)
	b := f.AddInstanceIn("ci-89abcdef", "stopped", fake.StatusCompleted, groupLabel)
	foreign := f.AddInstanceIn("ci-11111111", fake.StateRunning, fake.StatusCompleted)
	g, buf := initLifecycle(t, f, nil)

	update(t, g)
	line := logLine(buf.String(), "[INFO]", "instance group inventory")
	if line == "" {
		t.Fatalf("no inventory log:\n%s", buf.String())
	}
	for _, s := range []string{"count=2", a, b} {
		if !strings.Contains(line, s) {
			t.Errorf("inventory log lacks %q: %s", s, line)
		}
	}
	if strings.Contains(line, foreign) {
		t.Errorf("inventory log lists a non-member: %s", line)
	}

	f.Purge(a)
	f.Purge(b)
	update(t, g)
	if logLine(buf.String(), "[INFO]", "instance group inventory", "count=0") == "" {
		t.Errorf("no inventory log for an empty group:\n%s", buf.String())
	}
}

func TestPublicIPCheck(t *testing.T) {
	triggers := []struct {
		name string

		status string

		run func(t *testing.T, g *InstanceGroup, f *fake.API, id string)
	}{
		{
			name:   "decrease",
			status: fake.StatusCompleted,
			run: func(t *testing.T, g *InstanceGroup, f *fake.API, id string) {
				t.Helper()
				if ok, err := g.Decrease(context.Background(), []string{id}); err != nil || len(ok) != 1 {
					t.Fatalf("Decrease() = %v, %v", ok, err)
				}
			},
		},
		{
			name:   "self-deletion",
			status: "creating_error_quota_ram",
			run: func(t *testing.T, g *InstanceGroup, f *fake.API, id string) {
				t.Helper()
				before := f.CallCount(fake.MethodListPublicIPs)
				if got := update(t, g); got[id] != provider.StateDeleting {
					t.Fatalf("self-deleting Update = %v", got)
				}

				if f.CallCount(fake.MethodListPublicIPs) != before {
					t.Fatal("public IPs listed while the VM was still listed")
				}
			},
		},
	}

	branches := []struct {
		name string

		seed func(f *fake.API) string

		wantDeleted bool

		wantPending bool

		wantLog []string
	}{
		{
			name:    "resolved",
			seed:    func(*fake.API) string { return "" },
			wantLog: nil,
		},
		{
			name: "leaked and deleted",
			seed: func(f *fake.API) string {
				return f.AddPublicIP(mgcclient.PublicIP{Address: testPublicIP, Status: fake.PublicIPDetached, CreatedAt: t0})
			},
			wantDeleted: true,
			wantLog:     []string{"[WARN]", "deleted leaked public IP"},
		},
		{
			name: "leaked, delete fails, kept pending",
			seed: func(f *fake.API) string {
				ipID := f.AddPublicIP(mgcclient.PublicIP{Address: testPublicIP, CreatedAt: t0})
				f.FailNext(fake.MethodDeletePublicIP, fake.APIError(500, "internal"))
				return ipID
			},
			wantPending: true,
			wantLog:     []string{"[WARN]", "could not delete leaked public IP"},
		},
		{
			name: "leaked, already gone on delete",
			seed: func(f *fake.API) string {
				ipID := f.AddPublicIP(mgcclient.PublicIP{Address: testPublicIP, CreatedAt: t0})
				f.FailNext(fake.MethodDeletePublicIP, fake.NotFound())
				return ipID
			},
			wantLog: []string{"[WARN]", "deleted leaked public IP"},
		},
		{
			name: "reused address untouched",
			seed: func(f *fake.API) string {
				return f.AddPublicIP(mgcclient.PublicIP{Address: testPublicIP, PortID: otherPortID, Status: fake.PublicIPAttached, CreatedAt: t0})
			},
			wantLog: []string{"[INFO]", "attached elsewhere"},
		},
		{
			name: "public IP API error",
			seed: func(f *fake.API) string {
				ipID := f.AddPublicIP(mgcclient.PublicIP{Address: testPublicIP, CreatedAt: t0})
				f.FailNext(fake.MethodListPublicIPs, fake.APIError(503, "unavailable"))
				return ipID
			},
			wantPending: true,
			wantLog:     []string{"[WARN]", "could not list public IPs"},
		},
	}

	for _, tr := range triggers {
		for _, br := range branches {
			t.Run(tr.name+"/"+br.name, func(t *testing.T) {
				f := newLifecycleFake()
				id := f.AddInstance(mgcclient.Instance{Name: memberName, State: fake.StateRunning,
					Status: tr.status, Labels: []string{groupLabel}, PublicIPv4: testPublicIP})

				unrelated := f.AddPublicIP(mgcclient.PublicIP{Address: testPublicIP2})
				g, buf := initLifecycle(t, f, nil)

				tr.run(t, g, f, id)
				if p := pendingIPs(g); p[id] != testPublicIP {
					t.Fatalf("pending = %v, want %s recorded", p, testPublicIP)
				}
				if _, ok := f.Instance(id); ok {
					t.Fatal("VM not deleted")
				}

				ipID := br.seed(f)
				before := f.CallCount(fake.MethodListPublicIPs)
				update(t, g)
				if n := f.CallCount(fake.MethodListPublicIPs) - before; n != 1 {
					t.Errorf("ListPublicIPs called %d times, want 1", n)
				}

				deletedIPs := callIDs(f, fake.MethodDeletePublicIP)
				if slices.Contains(deletedIPs, unrelated) {
					t.Errorf("unrelated public IP deleted")
				}
				ipStillThere := slices.ContainsFunc(f.PublicIPs(), func(ip mgcclient.PublicIP) bool { return ip.ID == ipID })
				switch {
				case br.wantDeleted && ipStillThere:
					t.Errorf("leaked public IP %s not deleted", ipID)
				case br.name == "reused address untouched" && (!ipStillThere || len(deletedIPs) != 0):
					t.Errorf("reused public IP touched: deletes %v", deletedIPs)
				}
				if _, pending := pendingIPs(g)[id]; pending != br.wantPending {
					t.Errorf("pending = %v, want %v", pending, br.wantPending)
				}
				if br.wantLog != nil && logLine(buf.String(), br.wantLog...) == "" {
					t.Errorf("no log %q:\n%s", br.wantLog, buf.String())
				}

				if br.wantPending {
					update(t, g)
					if len(pendingIPs(g)) != 0 {
						t.Errorf("still pending after retry: %v", pendingIPs(g))
					}
					if slices.ContainsFunc(f.PublicIPs(), func(ip mgcclient.PublicIP) bool { return ip.ID == ipID }) {
						t.Errorf("leaked public IP %s not deleted on retry", ipID)
					}
				}

				before = f.CallCount(fake.MethodListPublicIPs)
				update(t, g)
				if f.CallCount(fake.MethodListPublicIPs) != before {
					t.Error("public IPs listed with nothing pending")
				}
			})
		}
	}
}

func TestPublicIPCheckOneListing(t *testing.T) {
	f := newLifecycleFake()
	a := f.AddInstance(mgcclient.Instance{Name: memberName, State: fake.StateRunning, Status: fake.StatusCompleted,
		Labels: []string{groupLabel}, PublicIPv4: testPublicIP})
	b := f.AddInstance(mgcclient.Instance{Name: "ci-89abcdef", State: fake.StateRunning, Status: fake.StatusCompleted,
		Labels: []string{groupLabel}, PublicIPv4: testPublicIP2})
	c := f.AddInstanceIn("ci-0badf00d", fake.StateRunning, fake.StatusCompleted, groupLabel)
	g, _ := initLifecycle(t, f, nil)

	if ok, err := g.Decrease(context.Background(), []string{a, b, c}); err != nil || len(ok) != 3 {
		t.Fatalf("Decrease() = %v, %v", ok, err)
	}
	if p := pendingIPs(g); len(p) != 2 || p[a] != testPublicIP || p[b] != testPublicIP2 {
		t.Fatalf("pending = %v", p)
	}
	f.AddPublicIP(mgcclient.PublicIP{Address: testPublicIP, CreatedAt: t0.Add(time.Minute)})
	f.AddPublicIP(mgcclient.PublicIP{Address: testPublicIP2, CreatedAt: t0.Add(-time.Minute)})
	update(t, g)
	if n := f.CallCount(fake.MethodListPublicIPs); n != 1 {
		t.Errorf("ListPublicIPs called %d times, want 1", n)
	}
	if n := f.CallCount(fake.MethodDeletePublicIP); n != 2 || len(f.PublicIPs()) != 0 {
		t.Errorf("%d public IP deletes, %d left", n, len(f.PublicIPs()))
	}
}

func TestIncreaseSuccess(t *testing.T) {
	f := newLifecycleFake()
	g, buf := initLifecycle(t, f, func(c *PluginConfig) {
		c.UserDataFile = providerUserDataFn
		c.Labels = []string{"team-ci", "cost-center-42"}
		c.AvailabilityZone = "br-se1-a"
		c.VPCID = "00000000-0000-4000-b000-000000000001"
		c.SubnetID = "00000000-0000-4000-b000-000000000002"
		c.SecurityGroupIDs = []string{"00000000-0000-4000-b000-000000000003"}
		c.AssociatePublicIP = true
	})

	n, err := g.Increase(context.Background(), 3)
	if n != 3 || err != nil {
		t.Fatalf("Increase(3) = %d, %v", n, err)
	}

	var names []string
	for _, c := range f.Calls() {
		if c.Method != fake.MethodCreateInstance {
			continue
		}
		req := c.Args[0].(mgcclient.CreateRequest)
		names = append(names, req.Name)
		if !g.cfg.MatchesInstanceName(req.Name) {
			t.Errorf("name %q does not match the group pattern", req.Name)
		}
		if want := []string{groupLabel, "team-ci", "cost-center-42"}; !slices.Equal(req.Labels, want) {
			t.Errorf("labels = %v, want %v", req.Labels, want)
		}
		if req.UserDataBase64 != base64.StdEncoding.EncodeToString([]byte(providerUserData)) {
			t.Error("user_data not sent base64 encoded")
		}
		if req.MachineType != testMachineType || req.Image != testImage || req.SSHKeyName != testSSHKey ||
			req.AvailabilityZone != "br-se1-a" || req.VPCID != "00000000-0000-4000-b000-000000000001" ||
			req.SubnetID != "00000000-0000-4000-b000-000000000002" ||
			!slices.Equal(req.SecurityGroupIDs, []string{"00000000-0000-4000-b000-000000000003"}) ||
			!req.AssociatePublicIP {
			t.Errorf("request = %+v", req)
		}
	}
	if len(names) != 3 || len(slices.Compact(slices.Sorted(slices.Values(names)))) != 3 {
		t.Errorf("names = %v, want 3 distinct", names)
	}

	got := update(t, g)
	if len(got) != 3 {
		t.Fatalf("Update after Increase = %v, want the 3 new VMs", got)
	}
	line := logLine(buf.String(), "[INFO]", "increase done", "created=3")
	if line == "" {
		t.Fatalf("no increase log:\n%s", buf.String())
	}
	for id := range got {
		if !strings.Contains(line, id) {
			t.Errorf("increase log lacks %s: %s", id, line)
		}
	}

	if n, err := g.Increase(context.Background(), 0); n != 0 || err != nil {
		t.Errorf("Increase(0) = %d, %v", n, err)
	}
}

func TestIncreasePartialFailure(t *testing.T) {
	f := newLifecycleFake()
	f.FailNext(fake.MethodCreateInstance, fake.APIError(500, "internal_error"))
	g, buf := initLifecycle(t, f, nil)

	n, err := g.Increase(context.Background(), 3)
	if n != 0 || err == nil || !strings.Contains(err.Error(), "internal_error") || !errors.Is(err, errCreationsPaused) {
		t.Fatalf("Increase(3) = %d, %v; want 0, the error and the pause", n, err)
	}
	if c := f.CallCount(fake.MethodCreateInstance); c != 1 {
		t.Errorf("%d creations attempted, want 1", c)
	}
	if logLine(buf.String(), "[ERROR]", "creating instance failed", "slug=internal_error") == "" {
		t.Errorf("no error log with the slug:\n%s", buf.String())
	}
}

func TestIncreaseQuotaStops(t *testing.T) {
	for _, slug := range []string{"create_error_quota_vcpu", "creating_error_capacity", "quota_exceeded"} {
		t.Run(slug, func(t *testing.T) {
			f := newLifecycleFake()
			calls := 0
			f.CreateInstanceFunc = func(_ context.Context, req mgcclient.CreateRequest) (string, error) {
				calls++
				if calls == 2 {
					return "", fmt.Errorf("creating instance %s: %w", req.Name, fake.APIError(403, slug))
				}
				return fake.ExampleID(100 + calls), nil
			}
			g, buf := initLifecycle(t, f, nil)

			n, err := g.Increase(context.Background(), 5)
			if n != 1 || err == nil || !strings.Contains(err.Error(), slug) {
				t.Fatalf("Increase(5) = %d, %v; want 1 and the %s error", n, err, slug)
			}
			if calls != 2 {
				t.Errorf("%d creations attempted, want 2", calls)
			}
			logs := buf.String()
			if logLine(logs, "[ERROR]", "creating instance failed", "slug="+slug) == "" {
				t.Errorf("no error log with the slug:\n%s", logs)
			}
			if logLine(logs, "[WARN]", "quota or capacity exhausted, stopping the remaining creations") == "" {
				t.Errorf("no stop warn:\n%s", logs)
			}
		})
	}
}

func TestCreationPauseAfterFailedCreate(t *testing.T) {
	f := newLifecycleFake()
	f.FailNext(fake.MethodCreateInstance, fake.APIError(500, "create_instance.error"))
	g, buf := initLifecycle(t, f, nil)
	ctx := context.Background()

	if n, err := g.Increase(ctx, 3); n != 0 || !strings.Contains(fmt.Sprint(err), "create_instance.error") || !errors.Is(err, errCreationsPaused) {
		t.Fatalf("Increase(3) = %d, %v; want 0, the error and the pause", n, err)
	}
	if line := logLine(buf.String(), "[WARN]", "pausing new creations", "http_status=500", "slug=create_instance.error"); line == "" {
		t.Errorf("no pause warning with the failure:\n%s", buf.String())
	}

	advance(g, creationPause-time.Second)
	n, err := g.Increase(ctx, 2)
	if n != 0 || !errors.Is(err, errCreationsPaused) || !strings.Contains(err.Error(), "for 1s more after a creation failure") ||
		!strings.Contains(err.Error(), "the tenant quota may be exhausted") {
		t.Errorf("Increase during the pause = %d, %v", n, err)
	}
	if c := f.CallCount(fake.MethodCreateInstance); c != 1 {
		t.Errorf("%d creates sent, want only the failed one", c)
	}

	advance(g, time.Second)
	if n, err := g.Increase(ctx, 2); n != 2 || err != nil {
		t.Errorf("Increase after the pause = %d, %v; want 2", n, err)
	}
	if c := strings.Count(buf.String(), "pausing new creations"); c != 1 {
		t.Errorf("%d pause warnings, want 1", c)
	}
}

func TestCreationPauseAfterCreationError(t *testing.T) {
	f := newLifecycleFake()
	failed := f.AddInstanceIn(memberName, "new", "creating_error", groupLabel)
	f.SetError(failed, "create_instance.error", "An error occurred while creating your instance.")
	g, buf := initLifecycle(t, f, nil)
	ctx := context.Background()

	update(t, g)
	if logLine(buf.String(), "[WARN]", "pausing new creations", failed, "status=creating_error", "error_slug=create_instance.error") == "" {
		t.Errorf("no pause warning with the VM:\n%s", buf.String())
	}
	if n, err := g.Increase(ctx, 1); n != 0 || !errors.Is(err, errCreationsPaused) {
		t.Errorf("Increase during the pause = %d, %v", n, err)
	}
	if c := f.CallCount(fake.MethodCreateInstance); c != 0 {
		t.Errorf("%d creates sent during the pause", c)
	}
	advance(g, creationPause)
	if n, err := g.Increase(ctx, 1); n != 1 || err != nil {
		t.Errorf("Increase after the pause = %d, %v; want 1", n, err)
	}
}

func TestCreationPauseRestarts(t *testing.T) {
	f := newLifecycleFake()
	failed := f.AddInstanceIn(memberName, "new", "creating_error", groupLabel)
	f.FailFor(fake.MethodDeleteInstance, failed, fake.APIError(500, "internal"))
	g, buf := initLifecycle(t, f, nil)
	ctx := context.Background()

	update(t, g)
	advance(g, 30*time.Second)
	update(t, g)
	if c := strings.Count(buf.String(), "pausing new creations"); c != 1 {
		t.Errorf("%d pause warnings after seeing the same VM twice, want 1", c)
	}
	advance(g, 30*time.Second)
	if n, err := g.Increase(ctx, 1); n != 1 || err != nil {
		t.Fatalf("Increase 1m after the only failure = %d, %v; want 1", n, err)
	}

	f.FailNext(fake.MethodCreateInstance, fake.APIError(403, "create_error_quota_instance"))
	if n, _ := g.Increase(ctx, 1); n != 0 {
		t.Fatalf("a failing create was accepted")
	}
	advance(g, 40*time.Second)
	f.AddInstanceIn("ci-0badf00d", "new", "creating_error", groupLabel)
	update(t, g)
	advance(g, 59*time.Second)
	if n, err := g.Increase(ctx, 1); n != 0 || !errors.Is(err, errCreationsPaused) {
		t.Errorf("Increase 59s after the restart = %d, %v; want the pause", n, err)
	}
	advance(g, time.Second)
	if n, err := g.Increase(ctx, 1); n != 1 || err != nil {
		t.Errorf("Increase 1m after the restart = %d, %v; want 1", n, err)
	}
	if c := strings.Count(buf.String(), "pausing new creations"); c != 3 {
		t.Errorf("%d pause warnings, want 3: one per failure", c)
	}
}

func TestCreationPauseRestartNeverShortens(t *testing.T) {
	f := newLifecycleFake()
	f.FailNext(fake.MethodCreateInstance, fake.APIError(500, "create_instance.error"))
	g, _ := initLifecycle(t, f, nil)
	ctx := context.Background()

	advance(g, 30*time.Second)
	if n, _ := g.Increase(ctx, 1); n != 0 {
		t.Fatal("a failing create was accepted")
	}
	g.now = func() time.Time { return t0 }
	f.AddInstanceIn(memberName, "new", "creating_error", groupLabel)
	update(t, g)
	g.now = func() time.Time { return t0.Add(80 * time.Second) }
	if n, err := g.Increase(ctx, 1); n != 0 || !errors.Is(err, errCreationsPaused) {
		t.Errorf("Increase at t0+80s = %d, %v; want the pause that ends at t0+90s", n, err)
	}
	g.now = func() time.Time { return t0.Add(90 * time.Second) }
	if n, err := g.Increase(ctx, 1); n != 1 || err != nil {
		t.Errorf("Increase at t0+90s = %d, %v; want 1", n, err)
	}
}

func TestCreationPauseNotOnCancel(t *testing.T) {
	f := newLifecycleFake()
	ctx, cancel := context.WithCancel(context.Background())
	f.CreateInstanceFunc = func(_ context.Context, req mgcclient.CreateRequest) (string, error) {
		cancel()
		return "", fmt.Errorf("creating instance %s: %w", req.Name, context.Canceled)
	}
	g, buf := initLifecycle(t, f, nil)

	if n, err := g.Increase(ctx, 2); n != 0 || !errors.Is(err, context.Canceled) || errors.Is(err, errCreationsPaused) {
		t.Fatalf("Increase with a cancelled context = %d, %v", n, err)
	}
	if left := g.tracker.creationPauseLeft(g.clock()); left != 0 || strings.Contains(buf.String(), "pausing new creations") {
		t.Errorf("a cancelled create paused creations for %s", left)
	}
	f.CreateInstanceFunc = nil
	if n, err := g.Increase(context.Background(), 1); n != 1 || err != nil {
		t.Errorf("Increase after the cancellation = %d, %v; want 1", n, err)
	}
}

func TestCreationPauseConcurrent(t *testing.T) {
	f := newLifecycleFake()
	f.AddInstanceIn(memberName, "new", "creating_error", groupLabel)
	g, _ := initLifecycle(t, f, nil)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 20 {
				_ = g.Update(context.Background(), func(string, provider.State) {})
				_, _ = g.Increase(context.Background(), 1)
			}
		})
	}
	wg.Wait()
	if c := f.CallCount(fake.MethodCreateInstance); c != 0 {
		t.Errorf("%d creates sent while creations were paused", c)
	}
}

func TestIncreaseAmbiguousError(t *testing.T) {
	f := newLifecycleFake()
	f.CreateInstanceFunc = func(_ context.Context, req mgcclient.CreateRequest) (string, error) {
		f.AddInstanceIn(req.Name, "new", "provisioning", req.Labels...)
		return "", fmt.Errorf("creating instance %s: %w", req.Name, mgcclient.ErrEmptyResponse)
	}
	g, _ := initLifecycle(t, f, nil)

	n, err := g.Increase(context.Background(), 1)
	if n != 0 || !errors.Is(err, mgcclient.ErrEmptyResponse) {
		t.Fatalf("Increase(1) = %d, %v; want 0 and the ambiguous error", n, err)
	}
	got := update(t, g)
	if len(got) != 1 {
		t.Fatalf("Update = %v, want the VM created anyway", got)
	}
	for _, st := range got {
		if st != provider.StateCreating {
			t.Errorf("state = %q, want creating", st)
		}
	}
}

func TestIncreaseErrors(t *testing.T) {
	t.Run("cancelled context", func(t *testing.T) {
		f := newLifecycleFake()
		g, _ := initLifecycle(t, f, nil)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		n, err := g.Increase(ctx, 3)
		if n != 0 || !errors.Is(err, context.Canceled) {
			t.Fatalf("Increase = %d, %v; want 0, context.Canceled", n, err)
		}
		if c := f.CallCount(fake.MethodCreateInstance); c != 0 {
			t.Errorf("%d creations after cancellation", c)
		}
	})

	t.Run("name source fails", func(t *testing.T) {
		f := newLifecycleFake()
		g := newTestGroup(f, validPluginConfig())
		g.resolveDeps.Rand = iotest.ErrReader(errors.New("entropy exhausted"))
		if _, err := g.Init(context.Background(), hclog.NewNullLogger(), validSettings()); err != nil {
			t.Fatalf("Init() = %v", err)
		}
		n, err := g.Increase(context.Background(), 2)
		if n != 0 || err == nil || !strings.Contains(err.Error(), "entropy exhausted") {
			t.Fatalf("Increase = %d, %v", n, err)
		}
		if c := f.CallCount(fake.MethodCreateInstance); c != 0 {
			t.Errorf("%d creations without a name", c)
		}
	})
}

func TestDecrease(t *testing.T) {
	f := newLifecycleFake()
	withIP := f.AddInstance(mgcclient.Instance{Name: memberName, State: fake.StateRunning, Status: fake.StatusCompleted,
		Labels: []string{groupLabel}, PublicIPv4: testPublicIP})
	plain := f.AddInstanceIn("ci-89abcdef", "stopped", fake.StatusCompleted, groupLabel)
	failing := f.AddInstanceIn("ci-0badf00d", fake.StateRunning, fake.StatusCompleted, groupLabel)
	gone404 := f.AddInstanceIn("ci-0000f404", fake.StateRunning, fake.StatusCompleted, groupLabel)
	readErr := f.AddInstanceIn("ci-0000e500", fake.StateRunning, fake.StatusCompleted, groupLabel)
	noLabel := f.AddInstanceIn("ci-11111111", fake.StateRunning, fake.StatusCompleted)
	otherGroup := f.AddInstanceIn("ci-arm-22222222", fake.StateRunning, fake.StatusCompleted, "fleeting-group-ci-arm")
	missing := fake.ExampleID(404)
	f.FailFor(fake.MethodDeleteInstance, failing, fake.APIError(500, "internal"))
	f.FailFor(fake.MethodDeleteInstance, gone404, fake.NotFound())
	f.FailFor(fake.MethodGetInstance, readErr, fake.APIError(503, "unavailable"))
	g, buf := initLifecycle(t, f, nil)

	req := []string{withIP, noLabel, failing, plain, missing, otherGroup, gone404, readErr}
	ok, err := g.Decrease(context.Background(), req)
	if want := []string{withIP, plain, missing, gone404}; !slices.Equal(ok, want) {
		t.Errorf("succeeded = %v, want %v", ok, want)
	}
	if err == nil {
		t.Fatal("Decrease() error = nil, want the failures")
	}
	for _, s := range []string{failing, noLabel, otherGroup, readErr, "not a member", "internal", "503"} {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("error lacks %q: %v", s, err)
		}
	}

	deleted := deleteCalls(t, f)
	for _, id := range []string{noLabel, otherGroup, missing, readErr} {
		if slices.Contains(deleted, id) {
			t.Errorf("DeleteInstance called for %s", id)
		}
	}
	for _, id := range []string{noLabel, otherGroup} {
		if _, exists := f.Instance(id); !exists {
			t.Errorf("non-member %s deleted", id)
		}
		if logLine(buf.String(), "[WARN]", "outside the group", id) == "" {
			t.Errorf("no warn for non-member %s:\n%s", id, buf.String())
		}
	}
	if logLine(buf.String(), "[ERROR]", "deleting instance failed", failing) == "" {
		t.Errorf("no error log for the failed delete:\n%s", buf.String())
	}

	if p := pendingIPs(g); len(p) != 1 || p[withIP] != testPublicIP {
		t.Errorf("pending = %v, want %s of %s", p, testPublicIP, withIP)
	}
	if line := logLine(buf.String(), "[INFO]", "decrease done", "deleted=4"); line == "" || !strings.Contains(line, withIP) {
		t.Errorf("no decrease log:\n%s", buf.String())
	}

	if ok, err := g.Decrease(context.Background(), nil); len(ok) != 0 || err != nil {
		t.Errorf("Decrease(nil) = %v, %v", ok, err)
	}
}

func TestNonMembersNeverDeleted(t *testing.T) {
	f := newLifecycleFake()
	old := t0.Add(-time.Hour)
	foreign := make([]string, 0, 6)
	for i, inst := range []mgcclient.Instance{
		{Name: "ci-c0000001", State: "new", Status: "creating_error_quota_vcpu"},
		{Name: "ci-c0000002", State: "new", Status: "provisioning"},
		{Name: "ci-c0000003", State: "running", Status: "completed", Labels: []string{"fleeting-group-cix"}},
		{Name: "ci-arm-c0000004", State: "new", Status: "creating_error", Labels: []string{groupLabel}},
		{Name: "ci-C0000005", State: "new", Status: "provisioning", Labels: []string{groupLabel}},
		{Name: "ci-c0000006", State: "running", Status: "deleting_error", Labels: []string{"Fleeting-Group-ci"}},
	} {
		inst.CreatedAt = old
		inst.PublicIPv4 = fmt.Sprintf("203.0.113.%d", i+1)
		foreign = append(foreign, f.AddInstance(inst))
	}
	member := f.AddInstanceIn(memberName, "new", "creating_error", groupLabel)
	g, _ := initLifecycle(t, f, nil)

	got := update(t, g)
	update(t, g)
	advance(g, creationPause)
	if _, err := g.Increase(context.Background(), 1); err != nil {
		t.Fatalf("Increase() = %v", err)
	}
	_, _ = g.Decrease(context.Background(), foreign)
	update(t, g)

	for _, id := range foreign {
		if _, ok := got[id]; ok {
			t.Errorf("non-member %s reported", id)
		}
		if slices.Contains(deleteCalls(t, f), id) {
			t.Errorf("non-member %s deleted", id)
		}
		if _, ok := f.Instance(id); !ok {
			t.Errorf("non-member %s gone", id)
		}
		if _, ok := pendingIPs(g)[id]; ok {
			t.Errorf("public IP of non-member %s recorded", id)
		}
	}
	if !slices.Contains(deleteCalls(t, f), member) {
		t.Error("the member was not deleted")
	}
}

func TestNeverSuspendsOrStops(t *testing.T) {
	f := newLifecycleFake()
	f.SoftDelete = true
	stopped := f.AddInstanceIn(memberName, "stopped", fake.StatusCompleted, groupLabel)
	suspended := f.AddInstanceIn("ci-89abcdef", "suspended", fake.StatusCompleted, groupLabel)
	f.AddInstance(mgcclient.Instance{Name: "ci-0badf00d", State: "new", Status: "provisioning",
		Labels: []string{groupLabel}, CreatedAt: t0.Add(-time.Hour), PublicIPv4: testPublicIP})
	f.AddInstanceIn("ci-0000e001", "new", "creating_error", groupLabel)
	g, _ := initLifecycle(t, f, nil)
	ctx := context.Background()

	update(t, g)
	_ = g.Heartbeat(ctx, stopped)
	_, _ = g.ConnectInfo(ctx, suspended)
	_, _ = g.Increase(ctx, 2)
	_, _ = g.Decrease(ctx, []string{stopped, suspended})
	_, _ = g.Suspend(ctx, []string{stopped})
	_, _ = g.Resume(ctx, []string{stopped})
	for _, id := range f.InstanceIDs() {
		f.Purge(id)
	}
	f.AddPublicIP(mgcclient.PublicIP{Address: testPublicIP, CreatedAt: t0.Add(-time.Hour)})
	update(t, g)
	_ = g.Shutdown(ctx)

	allowed := []string{
		fake.MethodListInstances, fake.MethodGetInstance, fake.MethodCreateInstance, fake.MethodDeleteInstance,
		fake.MethodInitLogs, fake.MethodListPublicIPs, fake.MethodDeletePublicIP, fake.MethodCheckCredentials,
		fake.MethodMachineTypeExists, fake.MethodImageExists, fake.MethodSSHKeyExists,
	}
	calls := f.Calls()
	if len(calls) == 0 {
		t.Fatal("no calls recorded")
	}
	for _, c := range calls {
		m := strings.ToLower(c.Method)
		if !slices.Contains(allowed, c.Method) || strings.Contains(m, "suspend") ||
			strings.Contains(m, "stop") || strings.Contains(m, "start") {
			t.Errorf("unexpected call %s(%v)", c.Method, c.Args)
		}
	}
}

func TestNoSecretsInLifecycleLogs(t *testing.T) {
	f := newLifecycleFake()
	timedOut := f.AddInstance(mgcclient.Instance{Name: memberName, State: "new", Status: "provisioning",
		Labels: []string{groupLabel}, CreatedAt: t0.Add(-time.Hour), PublicIPv4: testPublicIP})
	f.SetInitLogs(timedOut,
		"#cloud-config",
		"runner_token: USERDATA-AC008-marker",
		"Authorization: "+providerAPIKey,
		"cloud-init done",
	)
	failed := f.AddInstanceIn("ci-89abcdef", "new", "creating_error_quota_ram", groupLabel)
	f.SetError(failed, "create_error_quota_ram", "RAM quota exceeded")
	running := f.AddInstanceIn("ci-0badf00d", fake.StateRunning, fake.StatusCompleted, groupLabel)
	f.AddPublicIP(mgcclient.PublicIP{Address: testPublicIP, CreatedAt: t0.Add(-time.Hour)})
	f.FailFor(fake.MethodDeleteInstance, running, fake.APIError(500, "internal"))
	f.FailNext(fake.MethodCreateInstance, fake.APIError(400, "bad_request"))
	f.FailNext(fake.MethodCreateInstance, fake.APIError(403, "create_error_quota_vcpu"))

	g, buf := initLifecycle(t, f, func(c *PluginConfig) { c.UserDataFile = providerUserDataFn })
	ctx := context.Background()
	errs := make([]error, 0, 8)

	update(t, g)

	advance(g, creationPause)
	_, err := g.Increase(ctx, 3)
	errs = append(errs, err)
	advance(g, creationPause)
	_, err = g.Increase(ctx, 3)
	errs = append(errs, err)
	_, err = g.Decrease(ctx, []string{running, fake.ExampleID(404)})
	errs = append(errs, err)
	update(t, g)
	f.FailNext(fake.MethodListInstances, fake.APIError(503, "unavailable"))
	errs = append(errs, g.Update(ctx, func(string, provider.State) {}))

	logs := buf.String()
	requireLogs(t, logs, "instance group inventory", "creation_timeout", "create_error_quota_ram",
		"create_error_quota_vcpu", "decrease done", "deleted leaked public IP", "cloud-init done",
		"pausing new creations")
	secrets := []string{providerAPIKey, "USERDATA-AC008-marker", providerUserData, privateKeyMarker, testPassword}
	if form := leakedSecret(logs, secrets...); form != "" {
		t.Errorf("logs contain secret form %q:\n%s", form, logs)
	}
	for _, e := range errs {
		if e == nil {
			continue
		}
		if form := leakedSecret(e.Error(), secrets...); form != "" {
			t.Errorf("error contains secret form %q: %q", form, e)
		}
	}
}

func TestClockDefault(t *testing.T) {
	g := &InstanceGroup{}
	if d := time.Since(g.clock()); d < 0 || d > time.Minute {
		t.Errorf("clock() is %s away from now", d)
	}
}

func TestIncreaseAssociatePublicIP(t *testing.T) {
	for _, want := range []bool{false, true} {
		t.Run(fmt.Sprint(want), func(t *testing.T) {
			f := newLifecycleFake()
			g, _ := initLifecycle(t, f, func(c *PluginConfig) { c.AssociatePublicIP = want })
			if n, err := g.Increase(context.Background(), 2); n != 2 || err != nil {
				t.Fatalf("Increase(2) = %d, %v", n, err)
			}
			for _, c := range f.Calls() {
				if c.Method != fake.MethodCreateInstance {
					continue
				}
				if got := c.Args[0].(mgcclient.CreateRequest).AssociatePublicIP; got != want {
					t.Errorf("AssociatePublicIP = %v, want %v", got, want)
				}
			}
			if wantIPs := map[bool]int{false: 0, true: 2}[want]; len(f.PublicIPs()) != wantIPs {
				t.Errorf("%d public IPs created, want %d", len(f.PublicIPs()), wantIPs)
			}
		})
	}
}

type failOnceReader struct {
	failed bool
	r      io.Reader
}

func (f *failOnceReader) Read(p []byte) (int, error) {
	if !f.failed {
		f.failed = true
		return 0, errors.New("entropy hiccup")
	}
	return f.r.Read(p)
}

func TestIncreaseNameFailureContinues(t *testing.T) {
	f := newLifecycleFake()
	g := newTestGroup(f, validPluginConfig())
	g.resolveDeps.Rand = &failOnceReader{r: rand.Reader}
	if _, err := g.Init(context.Background(), hclog.NewNullLogger(), validSettings()); err != nil {
		t.Fatalf("Init() = %v", err)
	}
	n, err := g.Increase(context.Background(), 3)
	if n != 2 || err == nil || !strings.Contains(err.Error(), "entropy hiccup") {
		t.Fatalf("Increase(3) = %d, %v; want 2 and the naming error", n, err)
	}
	if c := f.CallCount(fake.MethodCreateInstance); c != 2 {
		t.Errorf("%d creations after the naming failure, want 2", c)
	}
}

func TestUpdateReissueRecordsPublicIP(t *testing.T) {
	f := newLifecycleFake()
	created := t0.Add(-2 * time.Minute)
	id := f.AddInstance(mgcclient.Instance{Name: memberName, State: "new", Status: "creating_error",
		Labels: []string{groupLabel}, PublicIPv4: testPublicIP, CreatedAt: created})
	f.FailFor(fake.MethodDeleteInstance, id, fake.APIError(500, "internal"))
	g, _ := initLifecycle(t, f, nil)

	update(t, g)
	g.tracker.dropIP(id)
	advance(g, reissueBackoff)
	update(t, g)
	g.tracker.mu.Lock()
	p, ok := g.tracker.pendingIPs[id]
	g.tracker.mu.Unlock()
	if !ok || p.address != testPublicIP || !p.vmCreatedAt.Equal(created) {
		t.Fatalf("pending after re-issue = %+v, %v; want %s created %s", p, ok, testPublicIP, created)
	}
	if n := f.CallCount(fake.MethodDeleteInstance); n != 2 {
		t.Errorf("%d deletes, want 2", n)
	}
}

func TestPublicIPCheckCreatedAtWindow(t *testing.T) {
	cases := []struct {
		name          string
		vmCreatedAt   time.Time
		ipCreatedAt   time.Time
		portID        string
		wantDeleted   bool
		wantLogLevel  string
		wantLogNeedle string
	}{
		{"same time", t0, t0, "", true, "[WARN]", "deleted leaked public IP"},
		{"10 minutes after", t0, t0.Add(10 * time.Minute), "", true, "[WARN]", "deleted leaked public IP"},
		{"9 minutes before", t0, t0.Add(-9 * time.Minute), "", true, "[WARN]", "deleted leaked public IP"},
		{"recycled after the window", t0, t0.Add(10*time.Minute + time.Second), "", false, "[WARN]", "created at another time"},
		{"recycled hours later", t0, t0.Add(3 * time.Hour), "", false, "[WARN]", "created at another time"},
		{"older than the window", t0, t0.Add(-time.Hour), "", false, "[WARN]", "created at another time"},
		{"public IP without created_at", t0, time.Time{}, "", false, "[WARN]", "no comparable created_at"},
		{"VM without created_at", time.Time{}, t0, "", false, "[WARN]", "no comparable created_at"},
		{"both without created_at", time.Time{}, time.Time{}, "", false, "[WARN]", "no comparable created_at"},
		{"reused with a port_id", t0, t0, otherPortID, false, "[INFO]", "attached elsewhere"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newLifecycleFake()
			ipID := f.AddPublicIP(mgcclient.PublicIP{Address: testPublicIP, PortID: tc.portID, CreatedAt: tc.ipCreatedAt})
			g, buf := initLifecycle(t, f, nil)
			vm := fake.ExampleID(500)
			g.tracker.recordIP(&mgcclient.Instance{ID: vm, PublicIPv4: testPublicIP, CreatedAt: tc.vmCreatedAt})

			update(t, g)
			deleted := !slices.ContainsFunc(f.PublicIPs(), func(ip mgcclient.PublicIP) bool { return ip.ID == ipID })
			if deleted != tc.wantDeleted {
				t.Errorf("deleted = %v, want %v", deleted, tc.wantDeleted)
			}
			if !tc.wantDeleted && f.CallCount(fake.MethodDeletePublicIP) != 0 {
				t.Error("DeletePublicIP called for an IP that must not be touched")
			}
			if len(pendingIPs(g)) != 0 {
				t.Errorf("pending not dropped: %v", pendingIPs(g))
			}
			if logLine(buf.String(), tc.wantLogLevel, tc.wantLogNeedle, testPublicIP) == "" {
				t.Errorf("no %s %q log:\n%s", tc.wantLogLevel, tc.wantLogNeedle, buf.String())
			}
		})
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestProvisionerCreationErrorConsumesPending(t *testing.T) {
	f := newLifecycleFake()
	f.CreateInstanceFunc = func(_ context.Context, req mgcclient.CreateRequest) (string, error) {
		id := f.AddInstance(mgcclient.Instance{Name: req.Name, Labels: req.Labels,
			State: "new", Status: "creating_error_quota_vcpu"})
		f.SetError(id, "create_error_quota_vcpu", "vCPU quota exceeded")
		return id, nil
	}
	cfg := validPluginConfig()
	cfg.MaxSize = 3
	g := newTestGroup(f, cfg)

	var elapsed atomic.Int64
	g.now = func() time.Time { return t0.Add(time.Duration(elapsed.Load())) }
	p, err := fleeting.Init(context.Background(), hclog.NewNullLogger(), g,
		fleeting.WithInstanceGroupSettings(validSettings()),
		fleeting.WithUpdateInterval(10*time.Millisecond),
		fleeting.WithUpdateIntervalWhenExpecting(10*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("fleeting.Init() = %v", err)
	}
	defer p.Shutdown(context.Background())

	const rounds = 5
	for round := 1; round <= rounds; round++ {
		elapsed.Add(int64(creationPause))
		p.Request(1)
		waitFor(t, fmt.Sprintf("creation %d", round), func() bool {
			return f.CallCount(fake.MethodCreateInstance) >= round
		})
		waitFor(t, fmt.Sprintf("round %d to settle", round), func() bool {
			c := p.Capacity()
			return c.Pending == 0 && c.Requested == 0 && len(p.Instances()) == 0 && len(f.InstanceIDs()) == 0
		})
	}
	if n := f.CallCount(fake.MethodCreateInstance); n != rounds {
		t.Errorf("%d creations, want %d", n, rounds)
	}
	if n := len(deleteCalls(t, f)); n != rounds {
		t.Errorf("%d self-deletions, want %d", n, rounds)
	}
	if c := p.Capacity(); c.Pending != 0 || c.Max != cfg.MaxSize {
		t.Errorf("capacity = %+v, want no pending request", c)
	}
}

func TestUpdateReissueBackoff(t *testing.T) {
	f := newLifecycleFake()
	id := f.AddInstanceIn(memberName, "new", "creating_error", groupLabel)
	f.FailFor(fake.MethodDeleteInstance, id, fake.APIError(500, "internal"))
	g, _ := initLifecycle(t, f, nil)
	deletes := func() int { return len(deleteCalls(t, f)) }

	if got := update(t, g); got[id] != provider.StateDeleting || deletes() != 1 {
		t.Fatalf("first update = %v with %d deletes, want deleting and the first delete", got, deletes())
	}
	f.SetStatus(id, fake.StateRunning, "deleting_error")

	for elapsed := 2 * time.Second; elapsed < reissueBackoff; elapsed += 2 * time.Second {
		advance(g, 2*time.Second)
		if got := update(t, g); got[id] != provider.StateDeleting {
			t.Fatalf("at %s: state %q, want deleting", elapsed, got[id])
		}
		if deletes() != 1 {
			t.Fatalf("at %s: %d deletes, want no re-issue within %s of the first delete", elapsed, deletes(), reissueBackoff)
		}
	}

	advance(g, 2*time.Second)
	update(t, g)
	if deletes() != 2 {
		t.Fatalf("at 60s: %d deletes, want one re-issue", deletes())
	}

	for range 29 {
		advance(g, 2*time.Second)
		update(t, g)
	}
	if deletes() != 2 {
		t.Fatalf("%d deletes within 58s of the re-issue, want 2", deletes())
	}
	advance(g, 2*time.Second)
	update(t, g)
	if deletes() != 3 {
		t.Fatalf("%d deletes 60s after the re-issue, want 3", deletes())
	}

	f.Purge(id)
	update(t, g)
	g.tracker.mu.Lock()
	_, ok := g.tracker.selfDeleted[id]
	n := len(g.tracker.selfDeleted)
	g.tracker.mu.Unlock()
	if ok || n != 0 {
		t.Fatalf("self-deletion entry not pruned: %d entries", n)
	}

	if g.tracker.reissueDue(id, t0.Add(time.Hour)) {
		t.Error("reissueDue true for a VM outside the set")
	}
}

func TestRedactorRenderingRedacted(t *testing.T) {
	ud := base64.StdEncoding.EncodeToString([]byte(providerUserData))
	r := newRedactor(providerAPIKey, ud)

	verbs := []string{"%s", "%q", "%v", "%+v", "%d", "%#v", "%x", "%X", "% x"}
	rendered := make([]string, 0, 2*len(verbs)+6)
	for _, verb := range verbs {
		rendered = append(rendered, fmt.Sprintf(verb, r), fmt.Sprintf(verb, *r))
	}
	rendered = append(rendered, r.String(), r.GoString(), fmt.Sprint(r), fmt.Sprint(*r))
	for _, jsonFormat := range []bool{false, true} {
		buf := &syncBuffer{}
		l := hclog.New(&hclog.LoggerOptions{Output: buf, Level: hclog.Trace, JSONFormat: jsonFormat})
		l.Info("redactor", "redactor", r, "redactor_value", *r)
		rendered = append(rendered, buf.String())
	}

	for _, out := range rendered {
		if form := leakedSecret(out, providerAPIKey, providerAPIKey[:minAPIKeyFragment],
			"USERDATA-AC008-marker", ud[:minUserDataBase64Fragment]); form != "" {
			t.Errorf("rendering leaks %q: %s", form, out)
		}
		if !strings.Contains(out, redactedRedactor) {
			t.Errorf("rendering lacks the marker: %s", out)
		}
	}
	if got := fmt.Sprintf("%q", r); got != `"`+redactedRedactor+`"` {
		t.Errorf("%%q = %s", got)
	}

	if got := r.redact("x " + providerAPIKey[:14]); got != redactedMarker {
		t.Errorf("redact = %q", got)
	}
}
