//go:build integration

package magalucloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdkclient "github.com/MagaluCloud/mgc-sdk-go/client"
	"github.com/hashicorp/go-hclog"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"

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
	// The default session is the time to the second and a random suffix.
	if !regexp.MustCompile(`^20261025123000-[0-9a-f]{4}$`).MatchString(cfg.Session) {
		t.Errorf("default session = %q, want 20261025123000-<4 hex>", cfg.Session)
	}
	want := m2Config{
		Region:      "br-se1",
		MachineType: "BV1-1-10",
		Image:       "cloud-ubuntu-24.04 LTS",
		SSHKeyPath:  filepath.Join(home, ".m2t", "id_ed25519"),
		Username:    "ubuntu",
		Session:     cfg.Session,
		Dir:         filepath.Join(home, ".m2t"),
	}
	if cfg != want {
		t.Errorf("defaults = %+v, want %+v", cfg, want)
	}
	if !groupNameRE.MatchString(cfg.GroupName()) || !m2SessionRE.MatchString(cfg.Session) {
		t.Errorf("group name %q does not match %s", cfg.GroupName(), groupNameRE)
	}
	if got := cfg.LedgerPath(); got != filepath.Join(home, ".m2t", "ledger-"+cfg.Session+".jsonl") {
		t.Errorf("LedgerPath() = %q", got)
	}
	seen := map[string]bool{}
	for range 50 {
		seen[m2NewSession(m2FixtureTime)] = true
	}
	if len(seen) < 45 {
		t.Errorf("50 sessions in the same second gave only %d distinct IDs", len(seen))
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
	cfg.SSHKeyName, cfg.Session = "m2t-key-20261025", "202610251230"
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

// m2RecordingTB stands in for the testing.TB of a test whose failure is the
// expected outcome: it records errors and cleanups instead of acting on
// them.
type m2RecordingTB struct {
	testing.TB
	mu       sync.Mutex
	errs     []string
	cleanups []func()
}

func (r *m2RecordingTB) Helper()    {}
func (r *m2RecordingTB) Log(...any) {}
func (r *m2RecordingTB) Cleanup(f func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cleanups = append(r.cleanups, f)
}

func (r *m2RecordingTB) Error(args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.errs = append(r.errs, fmt.Sprint(args...))
}

// finish runs the recorded cleanups, last first, and returns the errors.
func (r *m2RecordingTB) finish() []string {
	r.mu.Lock()
	fs := slices.Clone(r.cleanups)
	r.mu.Unlock()
	for i := len(fs) - 1; i >= 0; i-- {
		fs[i]()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.errs)
}

func TestM2_ArmCleanup(t *testing.T) {
	var calls, halts atomic.Int32
	watchdog := make(chan struct{}, 1)
	left := 0
	run := func(context.Context, time.Duration, func(string, ...any)) *m2CleanupReport {
		if calls.Add(1) == 1 {
			watchdog <- struct{}{}
		}
		rep := &m2CleanupReport{Apply: true, Scoped: true, Counts: map[string]*m2CleanupCounts{}}
		rep.count(m2TypeVM).Left = left
		return rep
	}
	halt := func() { halts.Add(1) }

	// The watchdog fires: it raises the halt before cleaning, and the test
	// then fails, since it ran out of time.
	tb := &m2RecordingTB{TB: t}
	sum := &m2Summary{}
	m2ArmCleanupWith(tb, sum, time.Now().Add(2*time.Second), true, halt, run)
	select {
	case <-watchdog:
	case <-time.After(10 * time.Second):
		t.Fatal("the watchdog did not run the cleaner before the deadline")
	}
	errs := tb.finish()
	if got := calls.Load(); got != 2 {
		t.Errorf("cleaner ran %d times, want 2: once by the watchdog, once by t.Cleanup", got)
	}
	if halts.Load() != 1 {
		t.Errorf("the watchdog raised the halt %d times, want 1", halts.Load())
	}
	if len(errs) != 1 || !strings.Contains(errs[0], "watchdog fired") {
		t.Errorf("errors after the watchdog = %q, want the watchdog failure", errs)
	}
	if lines := sum.Lines(); len(lines) == 0 || !strings.HasPrefix(lines[0], "cleanup: cleanup mode apply, scope this session") {
		t.Errorf("summary = %q", lines)
	}

	// No deadline: no watchdog, no halt, one run, no failure.
	calls.Store(0)
	tb = &m2RecordingTB{TB: t}
	m2ArmCleanupWith(tb, &m2Summary{}, time.Time{}, false, halt, run)
	if errs := tb.finish(); len(errs) != 0 || calls.Load() != 1 || halts.Load() != 1 {
		t.Errorf("without a deadline: %d runs, %d halts, errors %q; want 1 run and no new halt or error", calls.Load(), halts.Load(), errs)
	}

	// Something left: the test fails.
	left = 2
	tb = &m2RecordingTB{TB: t}
	m2ArmCleanupWith(tb, &m2Summary{}, time.Time{}, false, halt, run)
	if errs := tb.finish(); len(errs) != 1 || !strings.Contains(errs[0], "left 2 resources") {
		t.Errorf("with leftovers: errors %q", errs)
	}

	for _, tc := range []struct{ left, reserve, want time.Duration }{
		{10 * time.Minute, time.Minute, 9 * time.Minute},
		{90 * time.Second, time.Minute, 67500 * time.Millisecond},
		{-time.Minute, time.Minute, time.Second},
	} {
		if got := m2CleanupBudget(tc.left, tc.reserve); got != tc.want {
			t.Errorf("m2CleanupBudget(%s, %s) = %s, want %s", tc.left, tc.reserve, got, tc.want)
		}
	}
}

func TestM2_SecurityGroupSource(t *testing.T) {
	for in, want := range map[string]string{"203.0.113.7": "203.0.113.7/32", "203.0.113.7/32": "203.0.113.7/32"} {
		if got, err := m2SSHSource(in); err != nil || got != want {
			t.Errorf("m2SSHSource(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := m2SSHSource(""); err == nil {
		t.Error(`m2SSHSource("") accepted it`)
	}
	// The checks come before any API call or ledger line: the nil client,
	// ledger and env would panic otherwise. An empty source is valid for
	// the security group: it means no ingress rule.
	ctx := context.Background()
	for _, bad := range []string{"203.0.113.0/24", "0.0.0.0/0", "2001:db8::1", "2001:db8::1/128", "not-an-ip"} {
		if _, err := m2SSHSource(bad); err == nil {
			t.Errorf("m2SSHSource(%q) accepted it", bad)
		}
		if _, err := m2CreateSecurityGroup(ctx, nil, nil, m2SecurityGroupName, bad); err == nil {
			t.Errorf("m2CreateSecurityGroup(%q) accepted it", bad)
		}
	}
	if _, err := m2CreateSecurityGroup(ctx, nil, nil, "default", ""); err == nil {
		t.Error("m2CreateSecurityGroup accepted a name without the m2t- prefix")
	}
	if _, err := m2CreateVM(ctx, nil, m2VMSpec{Name: "web-1"}); err == nil {
		t.Error("m2CreateVM accepted a name without the m2t- prefix")
	}
	if _, err := m2CreateSnapshot(ctx, nil, "nightly", m2FixtureVMID); err == nil {
		t.Error("m2CreateSnapshot accepted a name without the m2t- prefix")
	}
	if _, err := m2RestoreSnapshot(ctx, nil, m2FixtureSnapID, "web-1", ""); err == nil {
		t.Error("m2RestoreSnapshot accepted a name without the m2t- prefix")
	}
}

func TestM2_Session1Helpers(t *testing.T) {
	for in, want := range map[string]string{
		"2026-10-25T13:04:05.123456":       "none",
		"2026-10-25T13:04:05":              "none",
		"2026-10-25T13:04:05Z":             "Z",
		"2026-10-25T13:04:05.123456-03:00": "-03:00",
		"2026-10-25T13:04:05+0000":         "+0000",
		"":                                 "empty",
		"20261025":                         "unparsed",
	} {
		if got := m2TimestampZone(in); got != want {
			t.Errorf("m2TimestampZone(%q) = %q, want %q", in, got, want)
		}
	}

	noZone, err := m2ParseTimestamp("2026-10-25T13:04:05.123456")
	if err != nil || !noZone.Equal(time.Date(2026, 10, 25, 13, 4, 5, 123456000, time.UTC)) {
		t.Errorf("m2ParseTimestamp(no zone) = %v, %v; want it read as UTC", noZone, err)
	}
	offset, err := m2ParseTimestamp("2026-10-25T13:04:05-03:00")
	if err != nil || !offset.Equal(time.Date(2026, 10, 25, 16, 4, 5, 0, time.UTC)) {
		t.Errorf("m2ParseTimestamp(offset) = %v, %v", offset, err)
	}
	if _, err := m2ParseTimestamp("yesterday"); err == nil {
		t.Error("m2ParseTimestamp accepted a word")
	}

	for d, want := range map[time.Duration]string{
		40 * time.Second:                 "consistent with UTC",
		-9 * time.Minute:                 "consistent with UTC",
		-3*time.Hour + 30*time.Second:    "consistent with UTC-3 (Brasilia time) written without a zone",
		-3*time.Hour - 5*time.Minute:     "consistent with UTC-3 (Brasilia time) written without a zone",
		2 * time.Hour:                    "inconclusive",
		-90 * time.Minute:                "inconclusive",
		3*time.Hour + 30*time.Second:     "inconclusive",
		-3*time.Hour - 11*time.Minute:    "inconclusive",
		m2ClockWindow + time.Millisecond: "inconclusive",
	} {
		if got := m2ClassifyClock(d); got != want {
			t.Errorf("m2ClassifyClock(%s) = %q, want %q", d, got, want)
		}
	}
	if got := m2Signed(41500 * time.Millisecond); got != "+42s" {
		t.Errorf("m2Signed(41.5s) = %q", got)
	}
	if got := m2Signed(-3 * time.Hour); got != "-3h0m0s" {
		t.Errorf("m2Signed(-3h) = %q", got)
	}

	body := []byte(`{"public_ips":[
		{"id":"ip-null","port_id":null,"created_at":"2026-10-25T13:04:05.123456","status":"created","description":"x"},
		{"id":"ip-set","port_id":"p-1","created_at":"2026-10-25T13:04:05Z"},
		{"id":"ip-empty","port_id":""},
		{"id":"ip-absent"}]}`)
	raw, err := m2ParseRawPublicIPs(body)
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"ip-null": "null", "ip-set": "set", "ip-empty": "empty string", "ip-absent": "absent"} {
		if got := m2JSONForm(raw[id].PortID); got != want {
			t.Errorf("port_id form of %s = %q, want %q", id, got, want)
		}
	}
	if r := raw["ip-null"]; r.Status != "created" || m2Deref(r.Description) != "x" || r.ExternalID != nil {
		t.Errorf("ip-null = %+v", r)
	}
	if _, err := m2ParseRawPublicIPs([]byte("not json")); err == nil {
		t.Error("m2ParseRawPublicIPs accepted garbage")
	}

	for logs, want := range map[string]string{
		"[WARN] plugin: deleted leaked public IP of a deleted instance: instance=x":                              "deleted the leaked IP",
		"[WARN] plugin: could not delete leaked public IP, will retry: instance=x":                               "delete failed, will retry",
		"[WARN] plugin: unattached public IP with the address of a deleted instance was created at another time": "left it: created at another time",
		"[WARN] plugin: unattached public IP of deleted instance has no comparable created_at, leaving it":       "left it: no comparable created_at",
		"[INFO] plugin: public IP of deleted instance is now attached elsewhere, leaving it":                     "left it: attached elsewhere",
		"[DEBUG] plugin: public IP of deleted instance released: instance=x":                                     "released by the API",
		"[WARN] plugin: could not list public IPs to check the ones of deleted instances":                        "public IP listing failed",
		"[INFO] plugin: instance group inventory: count=1":                                                       "no check logged",
	} {
		if got := m2LeakedIPOutcome(logs); got != want {
			t.Errorf("m2LeakedIPOutcome(%q) = %q, want %q", logs, got, want)
		}
	}

	// Real hclog output, with the implied args the plugin's Init adds.
	var buf bytes.Buffer
	lg := hclog.New(&hclog.LoggerOptions{Name: "plugin", Output: &buf, Level: hclog.Trace}).
		With("group", "m2t-s", "region", "br-se1")
	lg.Info("instance group inventory", "count", 2, "instances", []string{"a", "b"})
	lg.Debug("instance created", "instance", m2FixtureVMID, "name", "m2t-s-0123abcd")
	lg.Info("instance group inventory", "count", 0, "instances", []string{})
	if got := m2InventoryCount(buf.String()); got != 0 {
		t.Errorf("m2InventoryCount() = %d, want the last count, 0, in:\n%s", got, buf.String())
	}
	if got := m2InventoryCount("nothing"); got != -1 {
		t.Errorf("m2InventoryCount(nothing) = %d, want -1", got)
	}
	if got := m2PluginCreated(buf.String()); len(got) != 1 || got[0] != [2]string{m2FixtureVMID, "m2t-s-0123abcd"} {
		t.Errorf("m2PluginCreated() = %q", got)
	}

	states := map[string]provider.State{"a": provider.StateCreating, "b": provider.StateCreating, "c": provider.StateRunning}
	if got := m2StateCounts(states); got != "creating x2, running x1" {
		t.Errorf("m2StateCounts() = %q", got)
	}
	if got := m2StateCounts(nil); got != "none" {
		t.Errorf("m2StateCounts(nil) = %q", got)
	}

	ts := []m2Transition{
		{State: "running/completed", At: 0},
		{State: "deleting/deleting", At: 2 * time.Second},
		{State: "deleted/deleted", At: 8 * time.Second},
		{State: m2Gone, At: 38 * time.Second},
	}
	if got := m2Transitions(ts); got != "[running/completed@0s deleting/deleting@2s deleted/deleted@8s 404@38s]" {
		t.Errorf("m2Transitions() = %q", got)
	}
	if got := m2TimeIn(ts, "deleted/"); got != "30s" {
		t.Errorf("m2TimeIn(deleted) = %q, want 30s", got)
	}
	if got := m2TimeIn(ts, "stopped/"); got != "0s (never seen)" {
		t.Errorf("m2TimeIn(stopped) = %q", got)
	}
}

func TestM2_Watch(t *testing.T) {
	seq := []string{"creating/provisioning", "creating/provisioning", "running/completed"}
	i := 0
	read := func(context.Context) (string, error) {
		st := seq[min(i, len(seq)-1)]
		i++
		return st, nil
	}
	ts, ok := m2Watch(context.Background(), time.Millisecond, time.Second, read, m2Running)
	if !ok || len(ts) != 2 || ts[0].State != "creating/provisioning" || ts[1].State != "running/completed" {
		t.Errorf("m2Watch() = %v, %v; want two transitions ending running", ts, ok)
	}

	failing := func(context.Context) (string, error) { return "", fmt.Errorf("no answer") }
	ts, ok = m2Watch(context.Background(), time.Millisecond, 20*time.Millisecond, failing, m2Running)
	if ok || len(ts) != 0 {
		t.Errorf("m2Watch(failing) = %v, %v; want a timeout with no state", ts, ok)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if _, ok := m2Watch(ctx, time.Hour, time.Hour, failing, m2Running); ok || time.Since(start) > time.Second {
		t.Error("m2Watch ignored a cancelled context")
	}

	for st, want := range map[string]bool{"running/completed": true, "creating/creating_error_quota": true, m2Gone: true, "creating/provisioning": false} {
		if got := m2CreateDone(st); got != want {
			t.Errorf("m2CreateDone(%q) = %v", st, got)
		}
	}
}

func TestM2_Usage(t *testing.T) {
	dir := t.TempDir()
	l, err := m2OpenLedger(dir, "use", RegionBRSE1)
	if err != nil {
		t.Fatal(err)
	}
	base := m2FixtureTime
	l.now = func() time.Time { return base.Add(time.Hour) }
	for _, step := range []func() error{
		func() error { return l.CreatedAt(m2TypeVM, "m2t-a", m2FixtureVMID, 0, base) },
		func() error { return l.Deleted(m2TypeVM, "m2t-a", m2FixtureVMID) },
		func() error { return l.CreatedAt(m2TypeVM, "m2t-b", m2FixtureOtherID, 0, base.Add(30*time.Minute)) },
		func() error { return l.Deleted(m2TypeVM, "m2t-c", m2FixtureSnapID) },
		func() error { return l.Created(m2TypeSnapshot, "m2t-snap", m2FixtureImageID, http.StatusCreated) },
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	idx, err := m2ReadLedgerFiles(filepath.Join(dir, "ledger-use.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	u := m2VMUsageOf(idx, base.Add(2*time.Hour))
	if u.VMs != 2 || u.Open != 1 || u.Unknown != 1 || u.Seconds != 3600+5400 {
		t.Errorf("usage = %+v; want 2 VMs, 1 open, 1 unknown, 9000 s", u)
	}
	if got, want := fmt.Sprintf("%.6f", u.Cost()), fmt.Sprintf("%.6f", 2.5*m2BV1PricePerHour); got != want {
		t.Errorf("Cost() = %s, want %s", got, want)
	}
	if r, _ := idx.Lookup(m2TypeVM, m2FixtureVMID); !r.CreatedAt.Equal(base) || !r.DeletedAt.Equal(base.Add(time.Hour)) {
		t.Errorf("record times = %v, %v", r.CreatedAt, r.DeletedAt)
	}
}

func TestM2_SafetyHelpers(t *testing.T) {
	// Increase joins one error per failed create: every API message goes.
	apiErr := func(name string) error {
		return fmt.Errorf("creating instance %s: %w", name, &mgcclient.APIError{
			StatusCode: http.StatusBadRequest, Slug: "bad_request", Message: "tenant acme-corp: invalid image"})
	}
	joined := fmt.Errorf("increase: %w", errors.Join(apiErr("m2t-s-0000000a"), apiErr("m2t-s-0000000b")))
	out := m2ErrString(joined)
	if strings.Contains(out, "acme-corp") || strings.Count(out, `slug "bad_request"`) != 2 || !strings.Contains(out, "m2t-s-0000000b") {
		t.Errorf("m2ErrString(joined) = %q, want both errors reduced to status and slug", out)
	}

	// The home directory names the user.
	home := filepath.Join(t.TempDir(), "someuser")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if got := m2Sanitize("open " + filepath.Join(home, ".m2t", "ledger-x.jsonl") + ": denied"); strings.Contains(got, "someuser") {
		t.Errorf("m2Sanitize kept the home directory: %q", got)
	}

	sg, sgName := m2FixtureSGID, "m2t-sg-s"
	for _, tc := range []struct {
		entries []string
		want    bool
	}{
		{[]string{sg}, true},
		{[]string{sgName}, true},
		{[]string{sg, sgName}, true},
		{[]string{sg, m2FixtureOtherID}, false},
		{[]string{"default"}, false},
		{nil, false},
	} {
		if got := m2OnlySessionSG(tc.entries, sg, sgName); got != tc.want {
			t.Errorf("m2OnlySessionSG(%q) = %v, want %v", tc.entries, got, tc.want)
		}
	}

	if m2Session1WorstCase != 139*time.Minute {
		t.Errorf("session 1 worst case = %s, want 2h19m", m2Session1WorstCase)
	}
	now := m2FixtureTime
	need := m2Session1WorstCase + m2Session1Margin
	if err := m2CheckDeadline(now, now.Add(150*time.Minute), true, need, "session 1"); err == nil ||
		!strings.Contains(err.Error(), "-timeout 160m") || !strings.Contains(err.Error(), "session 1 needs") {
		t.Errorf("m2CheckDeadline(150m) = %v, want a refusal asking for 160m", err)
	}
	if err := m2CheckDeadline(now, now.Add(160*time.Minute), true, need, "session 1"); err != nil {
		t.Errorf("m2CheckDeadline(160m) = %v", err)
	}
	if err := m2CheckDeadline(now, time.Time{}, false, need, "session 1"); err != nil {
		t.Errorf("m2CheckDeadline(no deadline) = %v", err)
	}

	// The halt: raised before Bind cancels at once; Raised on nil is false.
	h := newM2Halt()
	h.Raise()
	ctx, cancel := h.Bind(context.Background())
	defer cancel()
	if ctx.Err() == nil || !h.Raised() || (*m2Halt)(nil).Raised() {
		t.Error("a raised halt does not cancel a context bound afterwards")
	}
}
