package magalucloud

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"

	"gitlab.com/codeinloop/fleeting-plugin-magalucloud/internal/mgcclient"
	"gitlab.com/codeinloop/fleeting-plugin-magalucloud/internal/mgcclient/fake"
)

// Fixtures: example values only (SEC-007).
const (
	providerAPIKey     = "test-api-key-AC008-marker-0000" //nolint:gosec // G101 false positive: fake fixture.
	testMachineType    = "BV1-1-10"
	testImage          = "cloud-ubuntu-24.04 LTS"
	testSSHKey         = "runner-key"
	providerUserData   = "#cloud-config\nrunner_token: USERDATA-AC008-marker\n"
	providerUserDataFn = "/etc/runner/user-data.yaml"
	testPrivateKey     = "-----BEGIN OPENSSH PRIVATE KEY-----\nPRIVKEY-AC008-marker\n-----END OPENSSH PRIVATE KEY-----\n"
	privateKeyMarker   = "PRIVKEY-AC008-marker"
	testPassword       = "PASSWORD-AC008-marker" //nolint:gosec // G101 false positive: fake fixture.
	memberName         = "ci-0123abcd"
	groupLabel         = "fleeting-group-ci"
)

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func validPluginConfig() PluginConfig {
	return PluginConfig{
		Name:        "ci",
		APIKey:      NewSecret(providerAPIKey),
		MachineType: testMachineType,
		Image:       testImage,
		SSHKeyName:  testSSHKey,
		MaxSize:     7,
	}
}

func validSettings() provider.Settings {
	return provider.Settings{ConnectorConfig: provider.ConnectorConfig{
		Username:             "ubuntu",
		Key:                  []byte(testPrivateKey),
		Password:             testPassword,
		UseStaticCredentials: true,
	}}
}

// hermeticDeps keeps Resolve away from the real environment and filesystem.
func hermeticDeps() ResolveDeps {
	return ResolveDeps{
		LookupEnv: func(string) (string, bool) { return "", false },
		ReadFile: func(name string) ([]byte, error) {
			if name == providerUserDataFn {
				return []byte(providerUserData), nil
			}
			return nil, fs.ErrNotExist
		},
	}
}

func newTestGroup(f *fake.API, cfg PluginConfig) *InstanceGroup {
	return &InstanceGroup{PluginConfig: cfg, testClient: f, resolveDeps: hermeticDeps()}
}

func newLogger(buf *syncBuffer) hclog.Logger {
	return hclog.New(&hclog.LoggerOptions{Output: buf, Level: hclog.Trace})
}

// initGroup returns an initialized group backed by f.
func initGroup(t *testing.T, f *fake.API) *InstanceGroup {
	t.Helper()
	g, _ := initGroupLogged(t, f)
	return g
}

// initGroupLogged returns an initialized group backed by f and its log sink.
func initGroupLogged(t *testing.T, f *fake.API) (*InstanceGroup, *syncBuffer) {
	t.Helper()
	buf := &syncBuffer{}
	g := newTestGroup(f, validPluginConfig())
	if _, err := g.Init(context.Background(), newLogger(buf), validSettings()); err != nil {
		t.Fatalf("Init() = %v", err)
	}
	return g, buf
}

// secretForms returns the renderings of a secret that fmt and hclog can
// produce: the raw string, its bytes as a decimal list (%v, %d), as Go hex
// literals (%#v), as plain hex (%x, %X, % x) and as base64 (JSON []byte).
func secretForms(secret string) []string {
	b := []byte(secret)
	return []string{
		secret,
		strings.Trim(fmt.Sprintf("%d", b), "[]"),
		fmt.Sprintf("%x", b),
		fmt.Sprintf("%X", b),
		fmt.Sprintf("% x", b),
		strings.TrimSuffix(strings.TrimPrefix(fmt.Sprintf("%#v", b), "[]byte{"), "}"),
		base64.StdEncoding.EncodeToString(b),
	}
}

// leakedSecret returns the first secret form found in text, or "".
func leakedSecret(text string, secrets ...string) string {
	for _, sec := range secrets {
		for _, form := range secretForms(sec) {
			if strings.Contains(text, form) {
				return form
			}
		}
	}
	return ""
}

func TestInitSuccess(t *testing.T) {
	f := &fake.API{}
	// Members (REQ-003, D-027): exact name and group label.
	f.AddInstanceIn(memberName, fake.StateRunning, fake.StatusCompleted, groupLabel)
	f.AddInstanceIn("ci-89abcdef", fake.StateNew, fake.StatusProvisioning, "team-x", groupLabel)
	// Non-members (SEC-003, AC-004).
	f.AddInstanceIn("ci-11111111", fake.StateRunning, fake.StatusCompleted)                     // same prefix, no label
	f.AddInstanceIn("ci-22222222", fake.StateRunning, fake.StatusCompleted, "fleeting-group-c") // other label
	f.AddInstanceIn("web-33333333", fake.StateRunning, fake.StatusCompleted, groupLabel)        // label, wrong name
	f.AddInstanceIn("ci-arm-44444444", fake.StateRunning, fake.StatusCompleted, "fleeting-group-ci-arm")
	f.AddInstanceIn("ci-arm-55555555", fake.StateRunning, fake.StatusCompleted, groupLabel) // group ci-arm name
	f.AddInstanceIn("ci-0123ABCD", fake.StateRunning, fake.StatusCompleted, groupLabel)     // uppercase hex
	f.AddInstanceIn("ci-0123abcd0", fake.StateRunning, fake.StatusCompleted, groupLabel)    // too long
	// Valid name, label close to but not equal to the group label: exact
	// equality, no prefix, case or whitespace leniency (REQ-003, SEC-003).
	f.AddInstanceIn("ci-a0000001", fake.StateRunning, fake.StatusCompleted, "fleeting-group-ci-arm")
	f.AddInstanceIn("ci-a0000002", fake.StateRunning, fake.StatusCompleted, "Fleeting-Group-ci")
	f.AddInstanceIn("ci-a0000003", fake.StateRunning, fake.StatusCompleted, "fleeting-group-ci ")
	f.AddInstanceIn("ci-a0000004", fake.StateRunning, fake.StatusCompleted, "fleeting-group-cix")
	f.AddInstanceIn("ci-a0000005", fake.StateRunning, fake.StatusCompleted, " fleeting-group-ci")

	buf := &syncBuffer{}
	cfg := validPluginConfig()
	cfg.Region = RegionBRNE1
	g := newTestGroup(f, cfg)
	info, err := g.Init(context.Background(), newLogger(buf), validSettings())
	if err != nil {
		t.Fatalf("Init() = %v", err)
	}

	want := provider.ProviderInfo{
		ID:        "magalucloud/br-ne1/ci",
		MaxSize:   7,
		Version:   Version.Version,
		BuildInfo: Version.BuildInfo(),
	}
	if info.ID != want.ID || info.MaxSize != want.MaxSize || info.Version != want.Version || info.BuildInfo != want.BuildInfo {
		t.Fatalf("ProviderInfo = %+v, want %+v", info, want)
	}
	if len(info.Capabilities) != 0 {
		t.Fatalf("Capabilities = %v, want empty", info.Capabilities)
	}

	for _, m := range []string{
		fake.MethodCheckCredentials, fake.MethodMachineTypeExists, fake.MethodImageExists,
		fake.MethodSSHKeyExists, fake.MethodListInstances,
	} {
		if n := f.CallCount(m); n != 1 {
			t.Errorf("%s called %d times, want 1", m, n)
		}
	}

	members, err := g.groupInstances(context.Background())
	if err != nil {
		t.Fatalf("groupInstances() = %v", err)
	}
	if len(members) != 2 || members[0].Name != memberName || members[1].Name != "ci-89abcdef" {
		t.Fatalf("members = %+v, want %s and ci-89abcdef", members, memberName)
	}

	logs := buf.String()
	for _, s := range []string{
		"[INFO]", "instance group initialized", "max_size=7", "region=br-ne1",
		"group=ci", "group_label=fleeting-group-ci", "existing_instances=2",
	} {
		if !strings.Contains(logs, s) {
			t.Errorf("logs lack %q:\n%s", s, logs)
		}
	}
}

func TestInitDefaultRegion(t *testing.T) {
	g := newTestGroup(&fake.API{}, validPluginConfig())
	info, err := g.Init(context.Background(), nil, validSettings())
	if err != nil {
		t.Fatalf("Init() = %v", err)
	}
	if info.ID != "magalucloud/br-se1/ci" {
		t.Fatalf("ID = %q, want magalucloud/br-se1/ci", info.ID)
	}
}

func TestInitFailures(t *testing.T) {
	snapshot := "00000000-0000-4000-8000-000000000099"
	tests := []struct {
		name     string
		cfg      func(*PluginConfig)
		settings func(*provider.Settings)
		fake     func(*fake.API)
		want     []string
		noCalls  bool
	}{
		{
			name:    "invalid name",
			cfg:     func(c *PluginConfig) { c.Name = "CI_bad" },
			want:    []string{"invalid plugin_config", "name"},
			noCalls: true,
		},
		{
			name:    "snapshot_id set",
			cfg:     func(c *PluginConfig) { c.SnapshotID = &snapshot },
			want:    []string{"snapshot_id", "D-022"},
			noCalls: true,
		},
		{
			name:    "missing api_key",
			cfg:     func(c *PluginConfig) { c.APIKey = Secret{} },
			want:    []string{"api_key is required"},
			noCalls: true,
		},
		{
			name:    "missing machine_type and max_size",
			cfg:     func(c *PluginConfig) { c.MachineType = ""; c.MaxSize = 0 },
			want:    []string{"machine_type is required", "max_size is required"},
			noCalls: true,
		},
		{
			name:    "unreadable user_data_file",
			cfg:     func(c *PluginConfig) { c.UserDataFile = "/missing" },
			want:    []string{"user_data_file"},
			noCalls: true,
		},
		{
			name:     "empty username",
			settings: func(s *provider.Settings) { s.Username = "" },
			want:     []string{"username", "D-048"},
			noCalls:  true,
		},
		{
			name:     "winrm protocol rejected",
			settings: func(s *provider.Settings) { s.Protocol = provider.ProtocolWinRM },
			want:     []string{"protocol", "winrm", "D-050"},
			noCalls:  true,
		},
		{
			name:     "winrm+https protocol rejected",
			settings: func(s *provider.Settings) { s.Protocol = provider.ProtocolWinRMHttps },
			want:     []string{"protocol", "winrm+https", "D-050"},
			noCalls:  true,
		},
		{
			name: "credentials rejected",
			fake: func(f *fake.API) { f.FailNext(fake.MethodCheckCredentials, fake.APIError(401, "unauthorized")) },
			want: []string{"validating api_key", "401"},
		},
		{
			name: "machine type not found",
			fake: func(f *fake.API) { f.MachineTypes = []string{"BV2-2-20"} },
			want: []string{"machine_type", testMachineType, "not found"},
		},
		{
			name: "machine type lookup error",
			fake: func(f *fake.API) { f.FailNext(fake.MethodMachineTypeExists, fake.APIError(500, "internal")) },
			want: []string{"checking machine_type", "500"},
		},
		{
			name: "image not found",
			fake: func(f *fake.API) { f.Images = []string{"other"} },
			want: []string{"image", testImage, "not found"},
		},
		{
			name: "image lookup error",
			fake: func(f *fake.API) { f.FailNext(fake.MethodImageExists, fake.APIError(500, "internal")) },
			want: []string{"checking image", "500"},
		},
		{
			name: "ssh key not found",
			fake: func(f *fake.API) { f.SSHKeys = []string{"other"} },
			want: []string{"ssh_key_name", testSSHKey, "not found"},
		},
		{
			name: "ssh key lookup error other than 401/403",
			fake: func(f *fake.API) { f.FailNext(fake.MethodSSHKeyExists, fake.APIError(500, "internal")) },
			want: []string{"checking ssh_key_name", "500"},
		},
		{
			name: "ssh key lookup network error",
			fake: func(f *fake.API) { f.FailNext(fake.MethodSSHKeyExists, errors.New("connection reset")) },
			want: []string{"checking ssh_key_name", "connection reset"},
		},
		{
			name: "instance listing error",
			fake: func(f *fake.API) { f.FailNext(fake.MethodListInstances, fake.APIError(503, "unavailable")) },
			want: []string{"listing instances", "503"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fake.API{}
			if tt.fake != nil {
				tt.fake(f)
			}
			cfg := validPluginConfig()
			if tt.cfg != nil {
				tt.cfg(&cfg)
			}
			settings := validSettings()
			if tt.settings != nil {
				tt.settings(&settings)
			}
			g := newTestGroup(f, cfg)
			_, err := g.Init(context.Background(), hclog.NewNullLogger(), settings)
			if err == nil {
				t.Fatal("Init() = nil, want error")
			}
			for _, w := range tt.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q lacks %q", err, w)
				}
			}
			if strings.Contains(err.Error(), providerAPIKey) {
				t.Errorf("error leaks the API key: %q", err)
			}
			if tt.noCalls && len(f.Calls()) != 0 {
				t.Errorf("API called before local validation passed: %+v", f.Calls())
			}
			// A failed Init leaves the group unusable rather than half set up.
			if hbErr := g.Heartbeat(context.Background(), fake.ExampleID(1)); !errors.Is(hbErr, errNotInitialized) {
				t.Errorf("Heartbeat after failed Init = %v, want errNotInitialized", hbErr)
			}
		})
	}
}

// D-043: a 401 or 403 from the SSH key API only warns.
func TestInitSSHKeyAuthErrorWarns(t *testing.T) {
	for _, status := range []int{401, 403} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			f := &fake.API{}
			f.FailNext(fake.MethodSSHKeyExists, fake.APIError(status, "forbidden"))
			buf := &syncBuffer{}
			g := newTestGroup(f, validPluginConfig())
			if _, err := g.Init(context.Background(), newLogger(buf), validSettings()); err != nil {
				t.Fatalf("Init() = %v, want nil", err)
			}
			logs := buf.String()
			for _, s := range []string{"[WARN]", "ssh_key_name=" + testSSHKey, "could not verify ssh_key_name"} {
				if !strings.Contains(logs, s) {
					t.Errorf("logs lack %q:\n%s", s, logs)
				}
			}
		})
	}
}

// With no injected client, Init builds the real one. A cancelled context
// keeps the credentials check from reaching the network.
func TestInitBuildsRealClient(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	g := &InstanceGroup{PluginConfig: validPluginConfig(), resolveDeps: hermeticDeps()}
	_, err := g.Init(ctx, hclog.NewNullLogger(), validSettings())
	if err == nil || !strings.Contains(err.Error(), "validating api_key") {
		t.Fatalf("Init() = %v, want a credentials error", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Init() = %v, want context.Canceled in the chain", err)
	}
	if strings.Contains(err.Error(), providerAPIKey) {
		t.Fatalf("error leaks the API key: %q", err)
	}
}

func TestConnectInfo(t *testing.T) {
	f := &fake.API{}
	withPublic := f.AddInstance(mgcclient.Instance{
		Name: memberName, State: fake.StateRunning, Status: fake.StatusCompleted,
		Labels: []string{groupLabel}, PrivateIPv4: "192.0.2.10", PublicIPv4: "198.51.100.10",
	})
	privateOnly := f.AddInstance(mgcclient.Instance{
		Name: "ci-89abcdef", State: fake.StateRunning, Status: fake.StatusCompleted,
		Labels: []string{groupLabel}, PrivateIPv4: "192.0.2.11",
	})

	t.Run("defaults", func(t *testing.T) {
		g := initGroup(t, f)
		info, err := g.ConnectInfo(context.Background(), withPublic)
		if err != nil {
			t.Fatalf("ConnectInfo() = %v", err)
		}
		if info.ID != withPublic || info.InternalAddr != "192.0.2.10" || info.ExternalAddr != "198.51.100.10" {
			t.Fatalf("addresses = %+v", info)
		}
		if info.OS != "linux" || info.Arch != "amd64" || info.Protocol != provider.ProtocolSSH || info.ProtocolPort != 22 {
			t.Fatalf("defaults not applied: %+v", info.ConnectorConfig)
		}
		if info.Username != "ubuntu" || string(info.Key) != testPrivateKey || !info.UseStaticCredentials {
			t.Fatalf("operator settings not passed through: username=%q static=%v", info.Username, info.UseStaticCredentials)
		}
	})

	t.Run("no public IP", func(t *testing.T) {
		g := initGroup(t, f)
		info, err := g.ConnectInfo(context.Background(), privateOnly)
		if err != nil {
			t.Fatalf("ConnectInfo() = %v", err)
		}
		if info.InternalAddr != "192.0.2.11" || info.ExternalAddr != "" {
			t.Fatalf("addresses = internal %q external %q", info.InternalAddr, info.ExternalAddr)
		}
	})

	// D-050: empty protocol means ssh, explicit ssh is kept, the port
	// defaults to 22 only when unset.
	for _, tc := range []struct {
		name     string
		protocol provider.Protocol
		port     int
		wantPort int
	}{
		{"empty protocol is ssh", "", 0, 22},
		{"explicit ssh", provider.ProtocolSSH, 0, 22},
		{"explicit port kept", provider.ProtocolSSH, 2222, 2222},
		{"explicit port with empty protocol", "", 2200, 2200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newTestGroup(f, validPluginConfig())
			s := validSettings()
			s.Protocol, s.ProtocolPort = tc.protocol, tc.port
			if _, err := g.Init(context.Background(), hclog.NewNullLogger(), s); err != nil {
				t.Fatalf("Init() = %v", err)
			}
			info, err := g.ConnectInfo(context.Background(), withPublic)
			if err != nil {
				t.Fatalf("ConnectInfo() = %v", err)
			}
			if info.Protocol != provider.ProtocolSSH || info.ProtocolPort != tc.wantPort {
				t.Fatalf("protocol %q port %d, want ssh %d", info.Protocol, info.ProtocolPort, tc.wantPort)
			}
		})
	}

	t.Run("operator overrides", func(t *testing.T) {
		g := newTestGroup(f, validPluginConfig())
		s := validSettings()
		s.OS, s.Arch, s.Protocol, s.ProtocolPort = "freebsd", "arm64", provider.ProtocolSSH, 2222
		if _, err := g.Init(context.Background(), hclog.NewNullLogger(), s); err != nil {
			t.Fatalf("Init() = %v", err)
		}
		info, err := g.ConnectInfo(context.Background(), withPublic)
		if err != nil {
			t.Fatalf("ConnectInfo() = %v", err)
		}
		if info.OS != "freebsd" || info.Arch != "arm64" || info.Protocol != provider.ProtocolSSH || info.ProtocolPort != 2222 {
			t.Fatalf("overrides lost: %+v", info.ConnectorConfig)
		}
	})
}

func TestConnectInfoErrors(t *testing.T) {
	f := &fake.API{}
	noLabel := f.AddInstanceIn("ci-11111111", fake.StateRunning, fake.StatusCompleted)
	wrongName := f.AddInstanceIn("ci-arm-22222222", fake.StateRunning, fake.StatusCompleted, groupLabel)
	g := initGroup(t, f)

	for _, id := range []string{noLabel, wrongName} {
		_, err := g.ConnectInfo(context.Background(), id)
		var nm *notMemberError
		if !errors.As(err, &nm) {
			t.Errorf("ConnectInfo(%s) = %v, want not a member", id, err)
		}
	}

	if _, err := g.ConnectInfo(context.Background(), fake.ExampleID(404)); !errors.Is(err, mgcclient.ErrNotFound) {
		t.Errorf("ConnectInfo(missing) = %v, want ErrNotFound", err)
	}

	f.GetInstanceFunc = func(_ context.Context, id string) (*mgcclient.Instance, error) {
		return &mgcclient.Instance{ID: id, Name: memberName, Labels: []string{groupLabel},
			State: fake.StateRunning, Status: fake.StatusCompleted}, nil
	}
	_, err := g.ConnectInfo(context.Background(), fake.ExampleID(9))
	if err == nil || !strings.Contains(err.Error(), "no private IPv4") {
		t.Errorf("ConnectInfo(no private IP) = %v, want no private IPv4 error", err)
	}

	if _, err := (&InstanceGroup{}).ConnectInfo(context.Background(), "x"); !errors.Is(err, errNotInitialized) {
		t.Errorf("ConnectInfo before Init = %v, want errNotInitialized", err)
	}
}

func TestHeartbeat(t *testing.T) {
	healthy := []struct{ state, status string }{
		{"running", "completed"},
	}
	// Every unhealthy class: D-024 rule 7, plus creating (rule 5), deleting
	// (rule 4) and deleted (rule 1) literals of an existing VM.
	unhealthy := []struct{ state, status string }{
		{"error", "completed"},
		{"stopped", "completed"},
		{"suspended", "completed"},
		{"running", "stopping_pending"},
		{"running", "stopping"},
		{"running", "suspending_pending"},
		{"running", "suspending"},
		{"running", "rebooting_pending"},
		{"running", "rebooting"},
		{"running", "retyping_pending"},
		{"running", "retyping"},
		{"running", "retyping_confirmed"},
		{"running", "retyping_error"},
		{"running", "stopping_error"},
		{"running", "starting_error"},
		{"running", "deleting_error"},
		{"running", "deleting_network_error"},
		{"running", "attaching_nic"},
		{"running", "detaching_nic"},
		{"running", "attach_nic_pending"},
		{"running", "detaching_nic_error"},
		{"running", "some_future_literal"},
		{"some_future_state", "completed"},
		{"new", "provisioning"},
		{"new", "creating"},
		{"running", "starting"},
		{"new", "creating_error_quota_vcpu"},
		{"running", "deleting_pending"},
		{"running", "deleting"},
		{"deleted", "deleted"},
	}

	f := &fake.API{}
	ids := map[string]string{}
	for _, c := range append(healthy, unhealthy...) {
		ids[c.state+"/"+c.status] = f.AddInstanceIn(memberName, c.state, c.status, groupLabel)
	}
	g := initGroup(t, f)
	ctx := context.Background()

	for _, c := range healthy {
		if err := g.Heartbeat(ctx, ids[c.state+"/"+c.status]); err != nil {
			t.Errorf("Heartbeat(%s/%s) = %v, want nil", c.state, c.status, err)
		}
	}
	for _, c := range unhealthy {
		err := g.Heartbeat(ctx, ids[c.state+"/"+c.status])
		if !errors.Is(err, provider.ErrInstanceUnhealthy) {
			t.Errorf("Heartbeat(%s/%s) = %v, want ErrInstanceUnhealthy", c.state, c.status, err)
			continue
		}
		if !strings.Contains(err.Error(), `"`+c.state+`"`) || !strings.Contains(err.Error(), `"`+c.status+`"`) {
			t.Errorf("Heartbeat(%s/%s) reason missing: %q", c.state, c.status, err)
		}
	}
}

func TestHeartbeatMissingAndForeign(t *testing.T) {
	f := &fake.API{}
	noLabel := f.AddInstanceIn("ci-11111111", fake.StateRunning, fake.StatusCompleted)
	otherGroup := f.AddInstanceIn("ci-arm-22222222", fake.StateRunning, fake.StatusCompleted, "fleeting-group-ci-arm")
	g := initGroup(t, f)
	ctx := context.Background()

	err := g.Heartbeat(ctx, fake.ExampleID(404))
	if !errors.Is(err, provider.ErrInstanceUnhealthy) || !strings.Contains(err.Error(), "not found") {
		t.Errorf("Heartbeat(missing) = %v, want unhealthy not found", err)
	}

	for _, id := range []string{noLabel, otherGroup} {
		err := g.Heartbeat(ctx, id)
		if !errors.Is(err, provider.ErrInstanceUnhealthy) || !strings.Contains(err.Error(), "not a member") {
			t.Errorf("Heartbeat(%s) = %v, want unhealthy not a member", id, err)
		}
	}
}

// D-052: a transient API or transport error is no evidence of a bad VM, so
// Heartbeat returns nil and warns.
func TestHeartbeatTransientErrorIsHealthy(t *testing.T) {
	f := &fake.API{}
	id := f.AddInstanceIn(memberName, fake.StateRunning, fake.StatusCompleted, groupLabel)
	g, buf := initGroupLogged(t, f)

	for _, tc := range []struct {
		err    error
		needle string
	}{
		{fake.APIError(503, "unavailable"), "status 503"},
		{fake.APIError(500, "internal"), "status 500"},
		{fake.APIError(429, "too_many_requests"), "status 429"},
		{errors.New("dial tcp: connection refused"), "connection refused"},
		{context.DeadlineExceeded, "deadline exceeded"},
	} {
		f.FailNext(fake.MethodGetInstance, tc.err)
		if err := g.Heartbeat(context.Background(), id); err != nil {
			t.Errorf("Heartbeat with %v = %v, want nil", tc.err, err)
		}
		lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
		last := lines[len(lines)-1]
		if !strings.Contains(last, "[WARN]") || !strings.Contains(last, tc.needle) {
			t.Errorf("last log line is not a warn with %q: %s", tc.needle, last)
		}
	}

	// Positive evidence still fails while transient errors are ignored.
	f.SetStatus(id, "stopped", fake.StatusCompleted)
	if err := g.Heartbeat(context.Background(), id); !errors.Is(err, provider.ErrInstanceUnhealthy) {
		t.Errorf("Heartbeat(stopped) = %v, want ErrInstanceUnhealthy", err)
	}
}

// D-052: Heartbeat bounds itself; its own timeout is transient. The fake
// gives up on its own after 2s, so a regression of the own timeout fails the
// test instead of hanging it.
func TestHeartbeatOwnTimeout(t *testing.T) {
	f := &fake.API{}
	id := f.AddInstanceIn(memberName, fake.StateRunning, fake.StatusCompleted, groupLabel)
	g, buf := initGroupLogged(t, f)
	g.heartbeatTimeout = 20 * time.Millisecond
	errFakeGaveUp := errors.New("fake gave up waiting for the heartbeat deadline")
	f.GetInstanceFunc = func(ctx context.Context, _ string) (*mgcclient.Instance, error) {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("getting instance: %w", ctx.Err())
		case <-time.After(2 * time.Second):
			return nil, errFakeGaveUp
		}
	}

	start := time.Now()
	if err := g.Heartbeat(context.Background(), id); err != nil {
		t.Fatalf("Heartbeat on timeout = %v, want nil", err)
	}
	if d := time.Since(start); d >= 2*time.Second {
		t.Fatalf("Heartbeat took %s, want about 20ms: its own timeout did not fire", d)
	}
	logs := buf.String()
	if strings.Contains(logs, errFakeGaveUp.Error()) {
		t.Fatalf("the fake gave up before the Heartbeat timeout fired:\n%s", logs)
	}
	if !strings.Contains(logs, "[WARN]") || !strings.Contains(logs, "deadline exceeded") {
		t.Fatalf("no timeout warn in logs:\n%s", logs)
	}
}

func TestHeartbeatDefaultTimeout(t *testing.T) {
	f := &fake.API{}
	id := f.AddInstanceIn(memberName, fake.StateRunning, fake.StatusCompleted, groupLabel)
	g := initGroup(t, f)
	var remaining time.Duration
	f.GetInstanceFunc = func(ctx context.Context, id string) (*mgcclient.Instance, error) {
		deadline, ok := ctx.Deadline()
		if !ok {
			return nil, errors.New("no deadline")
		}
		remaining = time.Until(deadline)
		return &mgcclient.Instance{ID: id, Name: memberName, Labels: []string{groupLabel},
			State: fake.StateRunning, Status: fake.StatusCompleted, PrivateIPv4: "192.0.2.1"}, nil
	}
	if err := g.Heartbeat(context.Background(), id); err != nil {
		t.Fatalf("Heartbeat() = %v", err)
	}
	if remaining <= 25*time.Second || remaining > 30*time.Second {
		t.Fatalf("deadline in %s, want about 30s", remaining)
	}
}

// A cancellation by the caller is returned as the bare context.Canceled,
// never turned into nil: it is no evidence of a healthy VM.
func TestHeartbeatCallerCanceled(t *testing.T) {
	f := &fake.API{}
	id := f.AddInstanceIn(memberName, fake.StateRunning, fake.StatusCompleted, groupLabel)
	g := initGroup(t, f)
	f.GetInstanceFunc = func(ctx context.Context, _ string) (*mgcclient.Instance, error) {
		<-ctx.Done()
		return nil, fmt.Errorf("getting instance: %w", ctx.Err())
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := g.Heartbeat(ctx, id); err != context.Canceled { //nolint:errorlint // asserts the bare sentinel, not a wrapped one.
		t.Fatalf("Heartbeat() = %v, want bare context.Canceled", err)
	}

	// Positive evidence wins over a cancellation that arrived too late.
	f.GetInstanceFunc = nil
	if err := g.Heartbeat(ctx, fake.ExampleID(404)); !errors.Is(err, provider.ErrInstanceUnhealthy) {
		t.Fatalf("Heartbeat(missing) = %v, want ErrInstanceUnhealthy", err)
	}
}

// AC-008, SEC-001, SEC-002: neither the API key, the user_data nor the
// connector private key reaches the logs or the errors, even at trace level.
func TestNoSecretsInLogs(t *testing.T) {
	f := &fake.API{}
	member := f.AddInstanceIn(memberName, fake.StateRunning, fake.StatusCompleted, groupLabel)
	stopped := f.AddInstanceIn("ci-89abcdef", "stopped", fake.StatusCompleted, groupLabel)
	foreign := f.AddInstanceIn("ci-11111111", fake.StateRunning, fake.StatusCompleted)
	f.FailNext(fake.MethodSSHKeyExists, fake.APIError(403, "forbidden"))

	buf := &syncBuffer{}
	logger := newLogger(buf)
	ctx := context.Background()
	errs := make([]error, 0, 16)

	cfg := validPluginConfig()
	cfg.UserDataFile = providerUserDataFn
	g := newTestGroup(f, cfg)
	if _, err := g.Init(ctx, logger, validSettings()); err != nil {
		t.Fatalf("Init() = %v", err)
	}
	for _, id := range []string{member, stopped, foreign, fake.ExampleID(404)} {
		_, err := g.ConnectInfo(ctx, id)
		errs = append(errs, err, g.Heartbeat(ctx, id))
	}

	// Failing Inits, each with the secrets configured.
	for _, fail := range []func(*fake.API){
		func(f *fake.API) { f.FailNext(fake.MethodCheckCredentials, fake.APIError(401, "unauthorized")) },
		func(f *fake.API) { f.Images = []string{"other"} },
		func(f *fake.API) { f.SSHKeys = []string{"other"} },
	} {
		ff := &fake.API{}
		fail(ff)
		_, err := newTestGroup(ff, cfg).Init(ctx, logger, validSettings())
		errs = append(errs, err)
	}
	bad := cfg
	bad.Name = ""
	_, err := newTestGroup(f, bad).Init(ctx, logger, validSettings())
	errs = append(errs, err)

	// Any rendering of the group itself, through fmt and hclog.
	for _, verb := range groupVerbs {
		logger.Info("group", "rendered", fmt.Sprintf(verb, g), "rendered_value", fmt.Sprintf(verb, *g))
	}
	logger.Info("group", "group", g, "group_value", *g)

	secrets := []string{
		providerAPIKey,
		"USERDATA-AC008-marker",
		providerUserData,
		privateKeyMarker,
		testPassword,
	}
	logs := buf.String()
	if logs == "" {
		t.Fatal("no logs captured")
	}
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

func TestSuspendResumeNotSupported(t *testing.T) {
	g := &InstanceGroup{}
	ctx := context.Background()

	tests := []struct {
		name string
		call func() ([]string, error)
	}{
		{"suspend", func() ([]string, error) { return g.Suspend(ctx, []string{"a"}) }},
		{"resume", func() ([]string, error) { return g.Resume(ctx, []string{"a"}) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.call()
			if !errors.Is(err, provider.ErrSuspendResumeNotSupported) {
				t.Fatalf("err = %v, want ErrSuspendResumeNotSupported", err)
			}
			if len(got) != 0 {
				t.Fatalf("succeeded = %v, want empty", got)
			}
		})
	}
}

// REQ-011, D-017: Shutdown deletes nothing.
func TestShutdownDeletesNothing(t *testing.T) {
	f := &fake.API{}
	f.AddInstanceIn(memberName, fake.StateRunning, fake.StatusCompleted, groupLabel)
	g := initGroup(t, f)
	before := len(f.Calls())
	if err := g.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() = %v, want nil", err)
	}
	if calls := f.Calls()[before:]; len(calls) != 0 {
		t.Fatalf("Shutdown called the API: %+v", calls)
	}
	if err := (&InstanceGroup{}).Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() before Init = %v, want nil", err)
	}
}

// Update, Increase and Decrease refuse to run before a successful Init.
func TestLifecycleBeforeInit(t *testing.T) {
	g := &InstanceGroup{}
	ctx := context.Background()

	tests := []struct {
		name string
		call func() error
	}{
		{"update", func() error {
			return g.Update(ctx, func(string, provider.State) { t.Error("fn called before Init") })
		}},
		{"increase", func() error { _, err := g.Increase(ctx, 1); return err }},
		{"decrease", func() error { _, err := g.Decrease(ctx, []string{"a"}); return err }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.call(); !errors.Is(err, errNotInitialized) {
				t.Fatalf("err = %v, want errNotInitialized", err)
			}
		})
	}
}

// groupVerbs are the fmt verbs a log statement could apply to the group.
var groupVerbs = []string{"%s", "%q", "%v", "%+v", "%d", "%#v", "%x", "%X"}

// AC-008, SEC-001, D-037: no fmt verb and no hclog format renders the
// connector private key or password held by the group.
func TestGroupRenderingRedacted(t *testing.T) {
	g, _ := initGroupLogged(t, &fake.API{})

	rendered := make([]string, 0, 2*len(groupVerbs)+4)
	for _, verb := range groupVerbs {
		rendered = append(rendered, fmt.Sprintf(verb, g), fmt.Sprintf(verb, *g))
	}
	rendered = append(rendered, g.String(), g.GoString())
	for _, jsonFormat := range []bool{false, true} {
		buf := &syncBuffer{}
		l := hclog.New(&hclog.LoggerOptions{Output: buf, Level: hclog.Trace, JSONFormat: jsonFormat})
		l.Info("group", "group", g, "group_value", *g)
		rendered = append(rendered, buf.String())
	}

	for _, r := range rendered {
		if form := leakedSecret(r, privateKeyMarker, testPassword, providerAPIKey); form != "" {
			t.Errorf("rendering leaks %q: %s", form, r)
		}
	}
	if got := fmt.Sprintf("%v", g); got != redactedGroup {
		t.Errorf("%%v = %q, want %q", got, redactedGroup)
	}
	if got := fmt.Sprintf("%q", *g); got != `"`+redactedGroup+`"` {
		t.Errorf("%%q = %q", got)
	}
}

// REQ-002: a failing Init after a successful one leaves the group
// uninitialized instead of mixing old and new state.
func TestReinitFailureResets(t *testing.T) {
	f := &fake.API{}
	id := f.AddInstanceIn(memberName, fake.StateRunning, fake.StatusCompleted, groupLabel)
	g := initGroup(t, f)
	if err := g.Heartbeat(context.Background(), id); err != nil {
		t.Fatalf("Heartbeat after Init = %v", err)
	}

	f.FailNext(fake.MethodImageExists, fake.APIError(500, "internal"))
	if _, err := g.Init(context.Background(), hclog.NewNullLogger(), validSettings()); err == nil {
		t.Fatal("second Init = nil, want error")
	}
	if err := g.Heartbeat(context.Background(), id); !errors.Is(err, errNotInitialized) {
		t.Errorf("Heartbeat after failed re-Init = %v, want errNotInitialized", err)
	}
	if _, err := g.ConnectInfo(context.Background(), id); !errors.Is(err, errNotInitialized) {
		t.Errorf("ConnectInfo after failed re-Init = %v, want errNotInitialized", err)
	}
	if _, err := g.groupInstances(context.Background()); !errors.Is(err, errNotInitialized) {
		t.Errorf("groupInstances after failed re-Init = %v, want errNotInitialized", err)
	}

	// A later good Init works again.
	if _, err := g.Init(context.Background(), hclog.NewNullLogger(), validSettings()); err != nil {
		t.Fatalf("third Init = %v", err)
	}
	if err := g.Heartbeat(context.Background(), id); err != nil {
		t.Errorf("Heartbeat after good re-Init = %v", err)
	}
}
