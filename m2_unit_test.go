//go:build integration

package magalucloud

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdkclient "github.com/MagaluCloud/mgc-sdk-go/client"

	"gitlab.com/codeinloop/fleeting-plugin-magalucloud/internal/mgcclient"
)

// The tests of this file check the harness itself. They need neither the
// API key nor M2_CONFIRM and never touch ~/.m2t or the network.
// Fixtures: example UUIDs, RFC 5737 and RFC 3849 addresses only.

const (
	m2FixtureVMID    = "00000000-0000-4000-8000-000000000001"
	m2FixtureIPID    = "00000000-0000-4000-8000-000000000002"
	m2FixtureSnapID  = "00000000-0000-4000-8000-000000000003"
	m2FixtureImageID = "00000000-0000-4000-8000-000000000004"
	m2FixtureSGID    = "00000000-0000-4000-8000-000000000005"
	m2FixtureOtherID = "00000000-0000-4000-8000-000000000099"
	m2FixtureIP      = "203.0.113.9"
	m2FixtureKey     = "fake-m2-api-key-value"
)

var m2FixtureTime = time.Date(2026, 10, 25, 12, 30, 0, 0, time.UTC)

func m2NoEnv(string) (string, bool) { return "", false }

func TestM2_Guards(t *testing.T) {
	skipped := func(name string) bool {
		var got bool
		t.Run(name, func(st *testing.T) {
			defer func() { got = st.Skipped() }()
			m2Require(st)
		})
		return got
	}

	// A key alone must not be enough. m2Require makes no API call, so a fake
	// key is harmless here.
	t.Setenv(APIKeyEnv, m2FixtureKey)
	t.Setenv("M2_CONFIRM", "")
	if !skipped("no confirmation") {
		t.Error("m2Require ran without M2_CONFIRM=yes")
	}
	t.Setenv("M2_CONFIRM", "true")
	if !skipped("wrong confirmation") {
		t.Error("m2Require accepted M2_CONFIRM=true")
	}
	t.Setenv("M2_CONFIRM", "yes")
	t.Setenv(APIKeyEnv, "")
	if !skipped("no key") {
		t.Errorf("m2Require ran with an empty %s", APIKeyEnv)
	}
}

func TestM2_LoadConfig(t *testing.T) {
	home := t.TempDir()
	cfg, err := m2LoadConfig(m2NoEnv, home, m2FixtureTime)
	if err != nil {
		t.Fatalf("m2LoadConfig() = %v", err)
	}
	want := m2Config{
		Region:      "br-se1",
		MachineType: "BV1-1-10",
		Image:       "cloud-ubuntu-24.04 LTS",
		SSHKeyPath:  filepath.Join(home, ".m2t", "id_ed25519"),
		Username:    "ubuntu",
		Session:     "202610251230",
		Dir:         filepath.Join(home, ".m2t"),
	}
	if cfg != want {
		t.Errorf("defaults = %+v, want %+v", cfg, want)
	}
	if !groupNameRE.MatchString(cfg.GroupName()) {
		t.Errorf("group name %q does not match %s", cfg.GroupName(), groupNameRE)
	}
	if got := cfg.LedgerPath(); got != filepath.Join(home, ".m2t", "ledger-202610251230.jsonl") {
		t.Errorf("LedgerPath() = %q", got)
	}

	env := map[string]string{"M2_REGION": "br-ne1", "M2_CLEANUP_APPLY": "yes", "M2_SESSION": "t00-a"}
	cfg, err = m2LoadConfig(func(k string) (string, bool) { v, ok := env[k]; return v, ok }, home, m2FixtureTime)
	if err != nil || cfg.Region != "br-ne1" || !cfg.CleanupApply || cfg.Session != "t00-a" {
		t.Errorf("m2LoadConfig(%v) = %+v, %v", env, cfg, err)
	}

	for _, bad := range []map[string]string{
		{"M2_REGION": "us-east-1"},
		{"M2_SESSION": "../x"},
		{"M2_SESSION": "Upper"},
		{"M2_SESSION": strings.Repeat("a", 40)},
	} {
		if _, err := m2LoadConfig(func(k string) (string, bool) { v, ok := bad[k]; return v, ok }, home, m2FixtureTime); err == nil {
			t.Errorf("m2LoadConfig(%v) accepted it", bad)
		}
	}
	apply := map[string]string{"M2_CLEANUP_APPLY": "true"}
	if cfg, _ := m2LoadConfig(func(k string) (string, bool) { v, ok := apply[k]; return v, ok }, home, m2FixtureTime); cfg.CleanupApply {
		t.Error("M2_CLEANUP_APPLY=true enabled deletion, only yes may")
	}
}

func TestM2_PluginConfigOmitsAPIKey(t *testing.T) {
	cfg, err := m2LoadConfig(m2NoEnv, t.TempDir(), m2FixtureTime)
	if err != nil {
		t.Fatal(err)
	}
	cfg.SSHKeyName = "m2t-key-20261025"
	data, err := json.Marshal(m2PluginConfig(cfg, cfg.GroupName(), 3, true))
	if err != nil {
		t.Fatal(err)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		t.Fatal(err)
	}
	if _, ok := keys["api_key"]; ok {
		t.Errorf("plugin config JSON has api_key: %s", data)
	}
	if bytes.Contains(data, []byte(redactedMarker)) {
		t.Errorf("plugin config JSON has the redaction marker: %s", data)
	}

	// What the plugin does with it: fleeting decodes it into the group, and
	// Resolve falls back to MGC_API_KEY.
	g := &InstanceGroup{}
	if err := json.Unmarshal(data, g); err != nil {
		t.Fatal(err)
	}
	r, err := g.Resolve(ResolveDeps{LookupEnv: func(k string) (string, bool) {
		if k == APIKeyEnv {
			return m2FixtureKey, true
		}
		return "", false
	}})
	if err != nil {
		t.Fatalf("Resolve() = %v", err)
	}
	if r.APIKey.Value() != m2FixtureKey {
		t.Error("Resolve() did not take the key from MGC_API_KEY")
	}
	if r.Name() != "m2t-202610251230" || r.MaxSize != 3 || !r.AssociatePublicIP || r.Region != "br-se1" ||
		r.MachineType != "BV1-1-10" || r.Image != "cloud-ubuntu-24.04 LTS" || r.SSHKeyName != "m2t-key-20261025" {
		t.Errorf("resolved config = %+v", r)
	}
	if got, want := r.Labels(), []string{"fleeting-group-m2t-202610251230", "m2-test"}; !slices.Equal(got, want) {
		t.Errorf("Labels() = %q, want %q", got, want)
	}

	// The trap the map avoids: through the struct the plugin would get the
	// marker as its key.
	data, err = json.Marshal(PluginConfig{Name: "m2t-x", APIKey: NewSecret(m2FixtureKey)})
	if err != nil {
		t.Fatal(err)
	}
	var back PluginConfig
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if back.APIKey.Value() != redactedMarker {
		t.Errorf("a marshalled PluginConfig carries %q as api_key, want the marker this helper works around", back.APIKey.Value())
	}
}

func TestM2_Sanitize(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"vm " + m2FixtureVMID + " gone", "vm <uuid> gone"},
		{"vm 3F2B6C1E-8A4D-4C2B-9E7F-0123456789AB", "vm <uuid>"},
		{"ips 203.0.113.7 and 198.51.100.20/32", "ips <ipv4> and <ipv4>/32"},
		{"v6 2001:db8::1 and 2001:db8:0:0:0:0:0:2", "v6 <ipv6> and <ipv6>"},
		{"mac fa:16:3e:12:34:56", "mac <mac>"},
		{"owner someone@example.com", "owner <email>"},
		{"key -----BEGIN OPENSSH PRIVATE KEY-----\nAAAA\n-----END OPENSSH PRIVATE KEY----- end", "key <private-key> end"},
		{"token AbCdEf0123456789AbCdEf0123456789xyz!", "token <token>!"},
		{"pub ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOb3Vx2hZf9VbW5TqQ4c m2t", "pub ssh-ed25519 <token> m2t"},
		{"the key is " + m2FixtureKey, "the key is <redacted>"},
		// Literals survive.
		{
			"type BV1-1-10, image cloud-ubuntu-24.04 LTS, region br-se1, go1.26.0, status 404, " +
				"slug creating_error_quota_floating_ip, header X-Request-Id, took 1m30.5s, " +
				"group m2t-202610251230-0123abcd, sg m2t-sg, at 12:50:33, url /v0/public_ips",
			"type BV1-1-10, image cloud-ubuntu-24.04 LTS, region br-se1, go1.26.0, status 404, " +
				"slug creating_error_quota_floating_ip, header X-Request-Id, took 1m30.5s, " +
				"group m2t-202610251230-0123abcd, sg m2t-sg, at 12:50:33, url /v0/public_ips",
		},
	} {
		if got := m2SanitizeWith(tc.in, m2FixtureKey); got != tc.want {
			t.Errorf("m2SanitizeWith(%q)\n got %q\nwant %q", tc.in, got, tc.want)
		}
	}

	t.Setenv(APIKeyEnv, m2FixtureKey)
	if got := m2Sanitize("x " + m2FixtureKey); got != "x <redacted>" {
		t.Errorf("m2Sanitize() did not redact MGC_API_KEY: %q", got)
	}

	var buf bytes.Buffer
	w := &m2RawWriter{w: &buf, secret: func() string { return m2FixtureKey }}
	if _, err := fmt.Fprintf(w, "header %s id %s\n", m2FixtureKey, m2FixtureVMID); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), m2FixtureKey) || !strings.Contains(buf.String(), m2FixtureVMID) {
		t.Errorf("raw log line = %q, want the key redacted and the ID kept", buf.String())
	}
	if got := fmt.Sprintf("%v %+v", w, w); strings.Contains(got, m2FixtureKey) {
		t.Errorf("printing the raw writer shows the key: %q", got)
	}

	if got := m2PathTemplate("/br-se1/compute/v1/instances/" + m2FixtureVMID); got != "/br-se1/compute/v1/instances/{id}" {
		t.Errorf("m2PathTemplate() = %q", got)
	}
}

func TestM2_HTTPStats(t *testing.T) {
	s := newM2HTTPStats()
	s.record("GET /br-se1/compute/v1/instances/{id}", http.StatusNotFound, 30*time.Millisecond, []string{"X-Request-Id", "Content-Type"})
	s.record("GET /br-se1/compute/v1/instances/{id}", http.StatusOK, 80*time.Millisecond, []string{"Content-Type"})
	s.transportFailure("DELETE /br-se1/network/v0/public_ips/{id}")
	want := []string{
		"http GET /br-se1/compute/v1/instances/{id}: 200 x1, 404 x1 (slowest 80ms)",
		"http DELETE /br-se1/network/v0/public_ips/{id}: no answer x1 (slowest 0s)",
		"response header names: Content-Type, X-Request-Id",
	}
	if got := s.Lines(); !slices.Equal(got, want) {
		t.Errorf("Lines() =\n%q\nwant\n%q", got, want)
	}
}

func TestM2_ErrorsCarryNoBody(t *testing.T) {
	body := []byte(`{"slug":"quota_exceeded","message":"tenant acme-corp, ip ` + m2FixtureIP + `"}`)
	err := m2Wrap("creating vm m2t-x", &sdkclient.RetryError{
		Retries:   3,
		LastError: &sdkclient.HTTPError{StatusCode: http.StatusForbidden, Status: "403 Forbidden", Body: body},
	})
	if m2Status(err) != http.StatusForbidden {
		t.Errorf("m2Status(%v) = %d, want 403", err, m2Status(err))
	}
	if msg := err.Error(); strings.Contains(msg, "acme") || strings.Contains(msg, m2FixtureIP) || !strings.Contains(msg, "quota_exceeded") {
		t.Errorf("error = %q, want the slug and no body", msg)
	}
	if !m2IsNotFound(m2Wrap("x", &sdkclient.HTTPError{StatusCode: http.StatusNotFound})) {
		t.Error("a 404 is not reported as not found")
	}
	if m2Wrap("x", nil) != nil {
		t.Error("m2Wrap(nil) is not nil")
	}

	// The plugin's own API errors keep a body excerpt; the test output drops
	// it and keeps the context, the status and the slug.
	pluginErr := fmt.Errorf("validating api_key: %w",
		&mgcclient.APIError{StatusCode: http.StatusForbidden, Slug: "forbidden", Message: "tenant acme-corp has no access"})
	if got, want := m2PluginError(pluginErr), `validating api_key: magalu api: status 403, slug "forbidden"`; got != want {
		t.Errorf("m2PluginError() = %q, want %q", got, want)
	}
	if got := m2PluginError(fmt.Errorf("image %q not found in region br-se1", "x")); got != `image "x" not found in region br-se1` {
		t.Errorf("m2PluginError() changed a plugin message: %q", got)
	}

	for status, want := range map[int]bool{0: true, 200: true, 201: true, 400: false, 403: false, 409: false, 429: false, 500: true, 503: true} {
		if got := m2Ambiguous(status); got != want {
			t.Errorf("m2Ambiguous(%d) = %v, want %v", status, got, want)
		}
	}
}

func TestM2_Ledger(t *testing.T) {
	dir := t.TempDir()
	l, err := m2OpenLedger(dir, "s1", RegionBRSE1)
	if err != nil {
		t.Fatal(err)
	}
	idOf := func(i int) string { return fmt.Sprintf("00000000-0000-4000-9000-%012d", i) }

	const writers = 20
	var wg sync.WaitGroup
	for i := range writers {
		wg.Go(func() {
			name := fmt.Sprintf("m2t-snap-%02d", i)
			if err := l.Intent(m2TypeSnapshot, name); err != nil {
				t.Error(err)
			}
			if err := l.Created(m2TypeSnapshot, name, idOf(i), http.StatusCreated); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()

	steps := []func() error{
		func() error { return l.Intent(m2TypeSnapshot, "m2t-snap-ambiguous") },
		func() error { return l.CreateFailed(m2TypeSnapshot, "m2t-snap-ambiguous", 0, true) },
		func() error { return l.Intent(m2TypeSnapshot, "m2t-snap-refused") },
		func() error { return l.CreateFailed(m2TypeSnapshot, "m2t-snap-refused", http.StatusBadRequest, false) },
		func() error { return l.Intent(m2TypeImage, "m2t-img-crashed") },
		func() error { return l.Deleted(m2TypeSnapshot, "m2t-snap-00", idOf(0)) },
		func() error { return l.Address("m2t-vm-a", m2FixtureIPID, m2FixtureIP) },
	}
	for _, step := range steps {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.Created(m2TypeSnapshot, "m2t-snap-x", "", http.StatusCreated); err == nil {
		t.Error("Created() accepted an empty ID")
	}

	// An earlier session, whose last line was torn by a crash.
	old := `{"event":"created","type":"vm","name":"m2t-old-0123abcd","id":"` + m2FixtureVMID + `","session":"s0"}` + "\n" + `{"event":"crea`
	if err := os.WriteFile(filepath.Join(dir, "ledger-s0.jsonl"), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "ledger-s1.jsonl")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if want := 2*writers + len(steps); len(lines) != want {
		t.Errorf("ledger has %d lines, want %d", len(lines), want)
	}
	for _, line := range lines {
		var e m2LedgerEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil || e.Session != "s1" || e.At.IsZero() || e.Region != "br-se1" {
			t.Errorf("ledger line %q: %+v, %v", line, e, err)
		}
		if (e.Event == m2EventCreated && e.CreatedAt == nil) || (e.Event == m2EventDeleted && e.DeletedAt == nil) {
			t.Errorf("ledger line %q lacks its timestamp", line)
		}
	}
	if fi, err := os.Stat(path); err != nil || (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600) {
		t.Errorf("ledger file mode: %v, %v", fi, err)
	}

	idx, err := m2ReadLedgers(dir)
	if err != nil {
		t.Fatal(err)
	}
	if idx.Files != 2 || idx.BadLines != 1 || idx.OpenIntents() != 2 {
		t.Errorf("index: %d files, %d bad lines, %d open intents; want 2, 1, 2", idx.Files, idx.BadLines, idx.OpenIntents())
	}
	if r, ok := idx.Lookup(m2TypeSnapshot, idOf(0)); !ok || !r.Deleted || r.Name != "m2t-snap-00" {
		t.Errorf("snapshot 0 = %+v, %v; want deleted", r, ok)
	}
	if r, ok := idx.Lookup(m2TypeSnapshot, idOf(writers-1)); !ok || r.Deleted || r.Region != "br-se1" {
		t.Errorf("snapshot %d = %+v, %v", writers-1, r, ok)
	}
	if _, ok := idx.Lookup(m2TypeVM, m2FixtureVMID); !ok {
		t.Error("the VM of the earlier session is missing")
	}
	if r, ok := idx.Lookup(m2TypePublicIP, m2FixtureIPID); !ok || r.Address != m2FixtureIP || r.Name != "m2t-vm-a" {
		t.Errorf("public ip = %+v, %v", r, ok)
	}
	if _, ok := idx.Lookup(m2TypeImage, idOf(1)); ok {
		t.Error("Lookup() matched an ID under another type")
	}
	if _, ok := idx.Lookup(m2TypeSnapshot, ""); ok {
		t.Error("Lookup() matched an empty ID")
	}
	if got := len(idx.Records(m2TypeSnapshot)); got != writers {
		t.Errorf("Records(snapshot) = %d, want %d", got, writers)
	}

	empty, err := m2ReadLedgers(filepath.Join(dir, "missing"))
	if err != nil || empty.Files != 0 {
		t.Errorf("m2ReadLedgers(missing) = %+v, %v", empty, err)
	}

	// A session-scoped read sees its own ledger only.
	own, err := m2ReadLedgerFiles(path)
	if err != nil || own.Files != 1 {
		t.Fatalf("m2ReadLedgerFiles(s1) = %+v, %v", own, err)
	}
	if _, ok := own.Lookup(m2TypeVM, m2FixtureVMID); ok {
		t.Error("the ledger of session s1 shows a VM of session s0")
	}
	none, err := m2ReadLedgerFiles(filepath.Join(dir, "ledger-never.jsonl"))
	if err != nil || none.Files != 0 {
		t.Errorf("m2ReadLedgerFiles(missing) = %+v, %v", none, err)
	}
}

// m2SelectionIndex is a ledger with one resource of each type.
func m2SelectionIndex(t *testing.T) *m2LedgerIndex {
	t.Helper()
	dir := t.TempDir()
	l, err := m2OpenLedger(dir, "sel", RegionBRSE1)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []func() error{
		func() error { return l.Created(m2TypeVM, "m2t-probe-1", m2FixtureVMID, http.StatusCreated) },
		func() error { return l.Created(m2TypeSnapshot, "m2t-snap-1", m2FixtureSnapID, http.StatusCreated) },
		func() error { return l.Created(m2TypeImage, "m2t-img-1", m2FixtureImageID, http.StatusCreated) },
		func() error { return l.Created(m2TypeSecurityGroup, "m2t-sg", m2FixtureSGID, http.StatusOK) },
		func() error { return l.Address("m2t-probe-1", m2FixtureIPID, m2FixtureIP) },
		func() error { return l.Address("prod-web-1", m2FixtureOtherID, "203.0.113.50") },
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	idx, err := m2ReadLedgers(dir)
	if err != nil {
		t.Fatal(err)
	}
	return idx
}

func TestM2_CleanupSelection(t *testing.T) {
	idx := m2SelectionIndex(t)

	for _, tc := range []struct {
		desc   string
		name   string
		id     string
		labels []string
		want   bool
	}{
		{"m2t- name and m2-test label", "m2t-probe-9", m2FixtureOtherID, []string{"m2-test"}, true},
		{"m2t- name and group label", "m2t-202610251230-0123abcd", m2FixtureOtherID, []string{"fleeting-group-m2t-202610251230"}, true},
		{"m2t- name and ledger ID", "m2t-probe-1", m2FixtureVMID, nil, true},
		{"m2t- name only", "m2t-probe-9", m2FixtureOtherID, []string{"team-a"}, false},
		{"m2t- name and another group", "m2t-x-0123abcd", m2FixtureOtherID, []string{"fleeting-group-ci"}, false},
		{"live VM with the m2-test label", "web-1", m2FixtureOtherID, []string{"m2-test"}, false},
		{"live VM with an M2 group label", "web-1", m2FixtureOtherID, []string{"fleeting-group-m2t-202610251230"}, false},
		{"live VM whose ID is in the ledger", "web-1", m2FixtureVMID, []string{"m2-test"}, false},
		{"prefix in upper case", "M2T-probe-9", m2FixtureOtherID, []string{"m2-test"}, false},
		{"prefix not at the start", "x-m2t-probe", m2FixtureOtherID, []string{"m2-test"}, false},
	} {
		if got, why := m2SelectVM(tc.name, tc.id, tc.labels, idx, ""); got != tc.want {
			t.Errorf("vm %s: selected %v (%s), want %v", tc.desc, got, why, tc.want)
		}
	}

	// Scoped to session s1: only its exact group label, or its ledger.
	session := m2SessionGroupLabel("s1")
	for _, tc := range []struct {
		desc   string
		name   string
		id     string
		labels []string
		want   bool
	}{
		{"this session's group label", "m2t-s1-0123abcd", m2FixtureOtherID, []string{"fleeting-group-m2t-s1", "m2-test"}, true},
		{"this session's ledger ID", "m2t-probe-1", m2FixtureVMID, nil, true},
		{"m2-test label only", "m2t-probe-9", m2FixtureOtherID, []string{"m2-test"}, false},
		{"another session's group label", "m2t-s2-0123abcd", m2FixtureOtherID, []string{"fleeting-group-m2t-s2", "m2-test"}, false},
		{"a longer session sharing the prefix", "m2t-s10-0123abcd", m2FixtureOtherID, []string{"fleeting-group-m2t-s10"}, false},
		{"this session's label without the prefix", "web-1", m2FixtureOtherID, []string{"fleeting-group-m2t-s1"}, false},
	} {
		if got, why := m2SelectVM(tc.name, tc.id, tc.labels, idx, session); got != tc.want {
			t.Errorf("session-scoped vm %s: selected %v (%s), want %v", tc.desc, got, why, tc.want)
		}
	}

	for _, tc := range []struct {
		desc, typ, name, id string
		want                bool
	}{
		{"snapshot in the ledger", m2TypeSnapshot, "m2t-snap-1", m2FixtureSnapID, true},
		{"image in the ledger", m2TypeImage, "m2t-img-1", m2FixtureImageID, true},
		{"security group in the ledger", m2TypeSecurityGroup, "m2t-sg", m2FixtureSGID, true},
		{"m2t- snapshot not in the ledger", m2TypeSnapshot, "m2t-snap-2", m2FixtureOtherID, false},
		{"m2t- security group not in the ledger", m2TypeSecurityGroup, "m2t-sg", m2FixtureOtherID, false},
		{"ledger ID under another name", m2TypeSnapshot, "m2t-snap-renamed", m2FixtureSnapID, false},
		{"ledger ID without the prefix", m2TypeImage, "golden-image", m2FixtureImageID, false},
		{"ID of another type", m2TypeSnapshot, "m2t-img-1", m2FixtureImageID, false},
		{"empty ID", m2TypeSnapshot, "m2t-snap-1", "", false},
	} {
		if got, why := m2SelectByLedger(tc.typ, tc.name, tc.id, idx); got != tc.want {
			t.Errorf("%s: selected %v (%s), want %v", tc.desc, got, why, tc.want)
		}
	}

	for _, tc := range []struct {
		desc, id, address, port string
		want                    bool
	}{
		{"ledger IP, detached", m2FixtureIPID, m2FixtureIP, "", true},
		{"ledger IP, attached", m2FixtureIPID, m2FixtureIP, m2FixtureOtherID, false},
		{"ledger ID at another address", m2FixtureIPID, "203.0.113.10", "", false},
		{"detached IP not in the ledger", m2FixtureVMID, m2FixtureIP, "", false},
		{"ledger IP owned by a VM without the prefix", m2FixtureOtherID, "203.0.113.50", "", false},
	} {
		if got, why := m2SelectPublicIP(tc.id, tc.address, tc.port, idx); got != tc.want {
			t.Errorf("public ip %s: selected %v (%s), want %v", tc.desc, got, why, tc.want)
		}
	}
}

func TestM2_CleanupReport(t *testing.T) {
	idx := m2SelectionIndex(t)
	inv := &m2Inventory{Resources: []m2Resource{
		{Type: m2TypeVM, Name: "m2t-probe-1", State: "running/completed", Selected: true},
		{Type: m2TypeVM, Name: "m2t-probe-2", State: "deleted/deleted", Selected: true},
		{Type: m2TypeVM, Name: "m2t-probe-3", State: "running/completed"},
		{Type: m2TypeSnapshot, Name: "m2t-snap-1", State: "deleting/", Selected: true},
		{Type: m2TypeImage, Name: "m2t-img-1", State: "deleting_error", Selected: true},
	}}
	rep := &m2CleanupReport{Counts: map[string]*m2CleanupCounts{}}
	m2TallyLeft(rep, idx, inv)
	if c := rep.count(m2TypeVM); c.Left != 1 || c.Deleting != 1 || c.Unselected != 1 {
		t.Errorf("vm counts = %+v", *c)
	}
	if c := rep.count(m2TypeSnapshot); c.Deleting != 1 || c.Left != 0 {
		t.Errorf("snapshot counts = %+v", *c)
	}
	if c := rep.count(m2TypeImage); c.Left != 1 {
		t.Errorf("image in deleting_error counts = %+v, want it left", *c)
	}
	if rep.Left() != 2 || rep.Ledgers != 1 {
		t.Errorf("Left() = %d, ledgers %d; want 2, 1", rep.Left(), rep.Ledgers)
	}
	for _, line := range rep.Lines() {
		if m2UUIDRE.MatchString(line) {
			t.Errorf("report line has an ID: %q", line)
		}
	}
}

func TestM2_WatchdogDelay(t *testing.T) {
	now := m2FixtureTime
	for _, tc := range []struct {
		left      time.Duration
		has       bool
		want      time.Duration
		wantArmed bool
	}{
		{0, false, 0, false},
		{90 * time.Minute, true, 80 * time.Minute, true},
		{20 * time.Minute, true, 10 * time.Minute, true},
		{15 * time.Minute, true, 7*time.Minute + 30*time.Second, true},
		{-time.Minute, true, 0, true},
	} {
		got, armed := m2WatchdogDelay(now, now.Add(tc.left), tc.has)
		if got != tc.want || armed != tc.wantArmed {
			t.Errorf("m2WatchdogDelay(%s left, %v) = %s, %v; want %s, %v", tc.left, tc.has, got, armed, tc.want, tc.wantArmed)
		}
	}
}

func TestM2_ArmCleanup(t *testing.T) {
	var calls atomic.Int32
	watchdog := make(chan struct{}, 1)
	run := func(context.Context, time.Duration, func(string, ...any)) *m2CleanupReport {
		if calls.Add(1) == 1 {
			watchdog <- struct{}{}
		}
		return &m2CleanupReport{Apply: true, Counts: map[string]*m2CleanupCounts{}}
	}

	sum := &m2Summary{}
	t.Run("deadline in 2s", func(st *testing.T) {
		m2ArmCleanupWith(st, sum, time.Now().Add(2*time.Second), true, run)
		select {
		case <-watchdog:
		case <-time.After(10 * time.Second):
			st.Fatal("the watchdog did not run the cleaner before the deadline")
		}
	})
	if got := calls.Load(); got != 2 {
		t.Errorf("cleaner ran %d times, want 2: once by the watchdog, once by t.Cleanup", got)
	}
	if lines := sum.Lines(); len(lines) == 0 || !strings.HasPrefix(lines[0], "cleanup: cleanup mode apply") {
		t.Errorf("summary = %q", lines)
	}

	calls.Store(0)
	t.Run("no deadline", func(st *testing.T) {
		m2ArmCleanupWith(st, &m2Summary{}, time.Time{}, false, run)
	})
	if got := calls.Load(); got != 1 {
		t.Errorf("without a deadline the cleaner ran %d times, want 1 (t.Cleanup only)", got)
	}
}

func TestM2_SecurityGroupSource(t *testing.T) {
	for in, want := range map[string]string{"203.0.113.7": "203.0.113.7/32", "203.0.113.7/32": "203.0.113.7/32"} {
		if got, err := m2SSHSource(in); err != nil || got != want {
			t.Errorf("m2SSHSource(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"203.0.113.0/24", "0.0.0.0/0", "2001:db8::1", "2001:db8::1/128", "not-an-ip", ""} {
		if _, err := m2SSHSource(bad); err == nil {
			t.Errorf("m2SSHSource(%q) accepted it", bad)
		}
		// The check comes before any API call or ledger line: nil client and
		// ledger would panic otherwise.
		if _, err := m2CreateSecurityGroup(context.Background(), nil, nil, bad); err == nil {
			t.Errorf("m2CreateSecurityGroup(%q) accepted it", bad)
		}
	}
}
