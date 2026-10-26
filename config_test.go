package magalucloud

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Fake values only (SEC-007).
const (
	testAPIKey    = "fake-key-0123456789abcdef"
	testEnvAPIKey = "fake-env-key-fedcba9876543210"
	testUserData  = "#cloud-config\nruncmd: [echo fake-token-xyz]\n"
)

func validConfig() PluginConfig {
	return PluginConfig{
		Name:        "ci",
		APIKey:      NewSecret(testAPIKey),
		MachineType: "BV1-1-10",
		Image:       "cloud-ubuntu-24.04 LTS",
		SSHKeyName:  "runner-key",
		MaxSize:     10,
	}
}

func noEnv(string) (string, bool) { return "", false }

func envWith(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func filesWith(m map[string][]byte) func(string) ([]byte, error) {
	return func(name string) ([]byte, error) {
		if b, ok := m[name]; ok {
			return b, nil
		}
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
}

func hermetic() ResolveDeps {
	return ResolveDeps{LookupEnv: noEnv, ReadFile: filesWith(nil), Rand: bytes.NewReader([]byte{0xde, 0xad, 0xbe, 0xef})}
}

func TestPluginConfigDecodesFlatWhenEmbedded(t *testing.T) {
	type group struct {
		PluginConfig
		Other string `json:"other"`
	}
	raw := `{
		"name": "ci",
		"region": "br-ne1",
		"api_key": "` + testAPIKey + `",
		"machine_type": "BV1-1-10",
		"image": "img",
		"availability_zone": "br-ne1-a",
		"vpc_id": "vpc-fake",
		"subnet_id": "subnet-fake",
		"security_group_ids": ["sg-a", "sg-b"],
		"associate_public_ip": true,
		"ssh_key_name": "key",
		"user_data_file": "/etc/fake/cloud-init.yaml",
		"labels": ["team-ci", "env-test"],
		"max_size": 7,
		"creation_timeout": "10m",
		"other": "kept"
	}`
	var g group
	if err := json.Unmarshal([]byte(raw), &g); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	want := PluginConfig{
		Name:              "ci",
		Region:            "br-ne1",
		MachineType:       "BV1-1-10",
		Image:             "img",
		AvailabilityZone:  "br-ne1-a",
		VPCID:             "vpc-fake",
		SubnetID:          "subnet-fake",
		SecurityGroupIDs:  []string{"sg-a", "sg-b"},
		AssociatePublicIP: true,
		SSHKeyName:        "key",
		UserDataFile:      "/etc/fake/cloud-init.yaml",
		Labels:            []string{"team-ci", "env-test"},
		MaxSize:           7,
		CreationTimeout:   "10m",
	}
	if g.APIKey.Value() != testAPIKey {
		t.Errorf("api_key not decoded")
	}
	got := g.PluginConfig
	got.APIKey = Secret{}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("decoded = %#v\nwant %#v", got, want)
	}
	if g.Other != "kept" {
		t.Errorf("Other = %q, want kept", g.Other)
	}
}

func TestSecretUnmarshalJSON(t *testing.T) {
	tests := []struct {
		name     string
		raw      string
		want     string
		wantKind string // non-empty means a type error with this JSON kind
	}{
		{"string", `{"api_key":"abc"}`, "abc", ""},
		{"null", `{"api_key":null}`, "", ""},
		{"absent", `{}`, "", ""},
		{"empty", `{"api_key":""}`, "", ""},
		{"number", `{"api_key":12345}`, "", "number"},
		{"bool", `{"api_key":true}`, "", "bool"},
		{"object", `{"api_key":{"k":"v12345"}}`, "", "object"},
		{"array", `{"api_key":["v12345"]}`, "", "array"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var c PluginConfig
			c.APIKey = NewSecret("previous")
			if tt.name == "absent" {
				c.APIKey = Secret{}
			}
			err := json.Unmarshal([]byte(tt.raw), &c)
			if tt.wantKind != "" {
				var te *json.UnmarshalTypeError
				if !errors.As(err, &te) {
					t.Fatalf("err = %v, want *json.UnmarshalTypeError", err)
				}
				if te.Field != "api_key" || te.Value != tt.wantKind {
					t.Errorf("Field = %q, Value = %q; want api_key, %s", te.Field, te.Value, tt.wantKind)
				}
				if !strings.Contains(err.Error(), "api_key") {
					t.Errorf("error does not name the key: %v", err)
				}
				if strings.Contains(err.Error(), "12345") {
					t.Errorf("error echoes the input: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Unmarshal: %v", err)
			}
			if got := c.APIKey.Value(); got != tt.want {
				t.Errorf("Value() = %q, want %q", got, tt.want)
			}
			if got := c.APIKey.IsZero(); got != (tt.want == "") {
				t.Errorf("IsZero() = %v", got)
			}
		})
	}
}

func TestSecretDecodeErrorNamesKeyWhenEmbedded(t *testing.T) {
	var g struct{ PluginConfig }
	err := json.Unmarshal([]byte(`{"name":"ci","api_key":12345}`), &g)
	if err == nil || !strings.Contains(err.Error(), "api_key") || strings.Contains(err.Error(), "12345") {
		t.Errorf("err = %v, want an error naming api_key without the value", err)
	}
}

func TestJSONKindEmpty(t *testing.T) {
	if got := jsonKind(nil); got != "invalid value" {
		t.Errorf("jsonKind(nil) = %q", got)
	}
}

func TestPluginConfigPromotesNoCodecMethods(t *testing.T) {
	type group struct{ PluginConfig }
	ifaces := []reflect.Type{
		reflect.TypeFor[json.Unmarshaler](),
		reflect.TypeFor[json.Marshaler](),
		reflect.TypeFor[fmt.Stringer](),
		reflect.TypeFor[fmt.GoStringer](),
		reflect.TypeFor[fmt.Formatter](),
	}
	for _, typ := range []reflect.Type{
		reflect.TypeFor[PluginConfig](), reflect.TypeFor[*PluginConfig](),
		reflect.TypeFor[group](), reflect.TypeFor[*group](),
	} {
		for _, it := range ifaces {
			if typ.Implements(it) {
				t.Errorf("%v implements %v; it would hijack the embedding InstanceGroup", typ, it)
			}
		}
	}
}

func TestSnapshotIDRejected(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		wantErr bool
	}{
		{"absent", `{}`, false},
		{"null", `{"snapshot_id":null}`, false},
		{"set", `{"snapshot_id":"snap-fake"}`, true},
		{"set empty", `{"snapshot_id":""}`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var g struct{ PluginConfig }
			g.PluginConfig = validConfig()
			if err := json.Unmarshal([]byte(tt.raw), &g); err != nil {
				t.Fatalf("Unmarshal: %v", err)
			}
			_, err := g.Resolve(hermetic())
			if !tt.wantErr {
				if err != nil {
					t.Fatalf("Resolve: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "snapshot_id is not supported") || !strings.Contains(err.Error(), "D-022") {
				t.Errorf("err = %v, want snapshot_id rejection citing D-022", err)
			}
		})
	}
}

func TestResolvedIdentityIsImmutable(t *testing.T) {
	c := validConfig()
	c.Labels = []string{"team-ci"}
	deps := hermetic()
	deps.Rand = bytes.NewReader([]byte{0, 0, 0, 1, 0, 0, 0, 2})
	r, err := c.Resolve(deps)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	// Mutate everything the caller can reach.
	c.Name = "other"
	c.Labels[0] = "mutated"
	labels := r.Labels()
	labels[0] = "fleeting-group-other"
	labels = append(labels, "extra")
	_ = labels
	cp := *r
	cp.Region = RegionBRNE1

	for _, rr := range []*ResolvedConfig{r, &cp} {
		if rr.Name() != "ci" || rr.GroupLabel() != "fleeting-group-ci" {
			t.Errorf("identity changed: Name=%q GroupLabel=%q", rr.Name(), rr.GroupLabel())
		}
		if want := []string{"fleeting-group-ci", "team-ci"}; !reflect.DeepEqual(rr.Labels(), want) {
			t.Errorf("Labels() = %v, want %v", rr.Labels(), want)
		}
		if rr.Labels()[0] != rr.GroupLabel() {
			t.Errorf("Labels()[0] != GroupLabel()")
		}
		if !rr.MatchesInstanceName("ci-1a2b3c4d") || rr.MatchesInstanceName("other-1a2b3c4d") {
			t.Errorf("matcher changed")
		}
	}
	n, err := r.NewInstanceName()
	if err != nil || n != "ci-00000001" || !r.MatchesInstanceName(n) {
		t.Errorf("NewInstanceName() = %q, %v", n, err)
	}
}

func TestResolvedConfigZeroValue(t *testing.T) {
	for name, r := range map[string]*ResolvedConfig{"zero": {}, "nil": nil} {
		t.Run(name, func(t *testing.T) {
			if r.Name() != "" || r.GroupLabel() != "" || r.Labels() != nil {
				t.Errorf("zero value has an identity")
			}
			for _, vm := range []string{"", "-", "-1a2b3c4d", "ci-1a2b3c4d", "anything"} {
				if r.MatchesInstanceName(vm) {
					t.Errorf("zero value matches %q", vm)
				}
			}
			if n, err := r.NewInstanceName(); !errors.Is(err, errNoGroupIdentity) || n != "" {
				t.Errorf("NewInstanceName() = %q, %v; want errNoGroupIdentity", n, err)
			}
		})
	}
}

func TestResolveDefaults(t *testing.T) {
	r, err := validConfig().Resolve(hermetic())
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if r.Region != RegionBRSE1 {
		t.Errorf("Region = %q, want %q", r.Region, RegionBRSE1)
	}
	if r.CreationTimeout != 5*time.Minute {
		t.Errorf("CreationTimeout = %v, want 5m", r.CreationTimeout)
	}
	if r.AssociatePublicIP {
		t.Errorf("AssociatePublicIP = true, want false")
	}
	if !r.UserData.IsZero() {
		t.Errorf("UserData set without user_data_file")
	}
	if want := []string{"fleeting-group-ci"}; !reflect.DeepEqual(r.Labels(), want) {
		t.Errorf("Labels = %v, want %v", r.Labels(), want)
	}
	if r.MaxSize != 10 || r.Name() != "ci" || r.MachineType != "BV1-1-10" || r.SSHKeyName != "runner-key" {
		t.Errorf("fields not copied: %+v", r)
	}
}

func TestResolveCopiesOptionalFields(t *testing.T) {
	c := validConfig()
	c.Region = RegionBRNE1
	c.AvailabilityZone = "br-ne1-a"
	c.VPCID = "vpc-fake"
	c.SubnetID = "subnet-fake"
	c.SecurityGroupIDs = []string{"sg-a"}
	c.AssociatePublicIP = true
	c.CreationTimeout = "90s"
	c.Labels = []string{"team-ci", "env-test"}

	r, err := c.Resolve(hermetic())
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if r.Region != RegionBRNE1 || r.AvailabilityZone != "br-ne1-a" || r.VPCID != "vpc-fake" ||
		r.SubnetID != "subnet-fake" || !r.AssociatePublicIP || r.CreationTimeout != 90*time.Second {
		t.Errorf("fields not copied: %+v", r)
	}
	if !reflect.DeepEqual(r.SecurityGroupIDs, []string{"sg-a"}) {
		t.Errorf("SecurityGroupIDs = %v", r.SecurityGroupIDs)
	}
	c.SecurityGroupIDs[0] = "mutated"
	if r.SecurityGroupIDs[0] != "sg-a" {
		t.Errorf("SecurityGroupIDs aliases the input slice")
	}
	// D-037: group label first, then extras in order.
	if want := []string{"fleeting-group-ci", "team-ci", "env-test"}; !reflect.DeepEqual(r.Labels(), want) {
		t.Errorf("Labels = %v, want %v", r.Labels(), want)
	}
}

// labelFormMsg ends the error of a label in a form the Magalu API refuses.
const labelFormMsg = "must have only lowercase letters, digits and hyphens, and start and end with a letter or digit"

func TestResolveValidation(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*PluginConfig)
		wantErr string // empty means success
	}{
		{"valid", func(*PluginConfig) {}, ""},

		// name (D-027)
		{"name single char", func(c *PluginConfig) { c.Name = "a" }, ""},
		{"name two chars", func(c *PluginConfig) { c.Name = "a1" }, ""},
		{"name with hyphen", func(c *PluginConfig) { c.Name = "ci-arm" }, ""},
		{"name 48 chars", func(c *PluginConfig) { c.Name = strings.Repeat("a", 48) }, ""},
		{"name 49 chars", func(c *PluginConfig) { c.Name = strings.Repeat("a", 49) }, "name"},
		{"name empty", func(c *PluginConfig) { c.Name = "" }, "name"},
		{"name uppercase", func(c *PluginConfig) { c.Name = "CI" }, "name"},
		{"name leading hyphen", func(c *PluginConfig) { c.Name = "-ci" }, "name"},
		{"name trailing hyphen", func(c *PluginConfig) { c.Name = "ci-" }, "name"},
		{"name underscore", func(c *PluginConfig) { c.Name = "ci_arm" }, "name"},
		{"name dot", func(c *PluginConfig) { c.Name = "ci.arm" }, "name"},

		// required fields
		{"machine_type missing", func(c *PluginConfig) { c.MachineType = "" }, "machine_type is required"},
		{"image missing", func(c *PluginConfig) { c.Image = "" }, "image is required"},
		{"ssh_key_name missing", func(c *PluginConfig) { c.SSHKeyName = "" }, "ssh_key_name is required"},

		// max_size (VER-C2: uint32 on the wire)
		{"max_size missing", func(c *PluginConfig) { c.MaxSize = 0 }, "max_size is required"},
		{"max_size negative", func(c *PluginConfig) { c.MaxSize = -1 }, "max_size -1 must be between 1 and 4294967295"},
		{"max_size one", func(c *PluginConfig) { c.MaxSize = 1 }, ""},
		{"max_size uint32 max", func(c *PluginConfig) { c.MaxSize = math.MaxUint32 }, ""},
		{"max_size over uint32", func(c *PluginConfig) { c.MaxSize = math.MaxUint32 + 1 }, "max_size 4294967296 must be between"},

		// region (REQ-012)
		{"region br-se1", func(c *PluginConfig) { c.Region = "br-se1" }, ""},
		{"region br-ne1", func(c *PluginConfig) { c.Region = "br-ne1" }, ""},
		{"region unknown", func(c *PluginConfig) { c.Region = "us-east-1" }, `region "us-east-1"`},

		// creation_timeout (REQ-009)
		{"creation_timeout valid", func(c *PluginConfig) { c.CreationTimeout = "1m30s" }, ""},
		{"creation_timeout invalid", func(c *PluginConfig) { c.CreationTimeout = "five" }, "not a valid duration"},
		{"creation_timeout zero", func(c *PluginConfig) { c.CreationTimeout = "0s" }, "greater than zero"},
		{"creation_timeout negative", func(c *PluginConfig) { c.CreationTimeout = "-1m" }, "greater than zero"},

		// labels (D-036)
		{"label valid", func(c *PluginConfig) { c.Labels = []string{"team-ci"} }, ""},
		{"label 63 chars", func(c *PluginConfig) { c.Labels = []string{strings.Repeat("x", 63)} }, ""},
		{"label 63 chars, all forms", func(c *PluginConfig) { c.Labels = []string{"a0-" + strings.Repeat("x", 59) + "9"} }, ""},
		{"label 1 char", func(c *PluginConfig) { c.Labels = []string{"7"} }, ""},
		{"label 63 multibyte chars", func(c *PluginConfig) { c.Labels = []string{strings.Repeat("é", 63)} }, labelFormMsg},
		{"label 64 chars", func(c *PluginConfig) { c.Labels = []string{strings.Repeat("x", 64)} }, "at most 63 characters"},
		// Formats the Magalu API refuses with a 422.
		{"label key=value", func(c *PluginConfig) { c.Labels = []string{"k=v"} }, `labels[0] "k=v" ` + labelFormMsg},
		{"label env=prod", func(c *PluginConfig) { c.Labels = []string{"env=prod"} }, labelFormMsg},
		{"label colon", func(c *PluginConfig) { c.Labels = []string{"a:b"} }, labelFormMsg},
		{"label slash", func(c *PluginConfig) { c.Labels = []string{"x/y"} }, labelFormMsg},
		{"label dot", func(c *PluginConfig) { c.Labels = []string{"a.b"} }, labelFormMsg},
		{"label dot team.ci", func(c *PluginConfig) { c.Labels = []string{"team.ci"} }, labelFormMsg},
		{"label underscore", func(c *PluginConfig) { c.Labels = []string{"a_b"} }, labelFormMsg},
		{"label upper case", func(c *PluginConfig) { c.Labels = []string{"M2-Case"} }, labelFormMsg},
		{"label title case", func(c *PluginConfig) { c.Labels = []string{"Prod"} }, labelFormMsg},
		{"label upper case inside", func(c *PluginConfig) { c.Labels = []string{"aBc"} }, labelFormMsg},
		{"label upper case after a hyphen", func(c *PluginConfig) { c.Labels = []string{"team-Ci"} }, labelFormMsg},
		{"label non-ASCII", func(c *PluginConfig) { c.Labels = []string{"ação"} }, labelFormMsg},
		{"label leading hyphen", func(c *PluginConfig) { c.Labels = []string{"-ci"} }, labelFormMsg},
		{"label trailing hyphen", func(c *PluginConfig) { c.Labels = []string{"ci-"} }, labelFormMsg},
		{"label second of two", func(c *PluginConfig) { c.Labels = []string{"team-ci", "Prod"} }, `labels[1] "Prod" ` + labelFormMsg},
		{"label empty", func(c *PluginConfig) { c.Labels = []string{""} }, "labels[0] must not be empty"},
		{"label space", func(c *PluginConfig) { c.Labels = []string{"a b"} }, "whitespace"},
		{"label tab", func(c *PluginConfig) { c.Labels = []string{"a\tb"} }, "whitespace"},
		{"label reserved prefix", func(c *PluginConfig) { c.Labels = []string{"fleeting-group-other"} }, "reserved prefix"},
		{"label is own group label", func(c *PluginConfig) { c.Labels = []string{"fleeting-group-ci"} }, "reserved prefix"},
		{"label reserved prefix title case", func(c *PluginConfig) { c.Labels = []string{"Fleeting-Group-x"} }, "reserved prefix"},
		{"label reserved prefix upper case", func(c *PluginConfig) { c.Labels = []string{"FLEETING-GROUP-x"} }, "reserved prefix"},
		{"label reserved prefix mixed case", func(c *PluginConfig) { c.Labels = []string{"fleeting-GROUP-ci"} }, "reserved prefix"},
		{"label shorter than prefix", func(c *PluginConfig) { c.Labels = []string{"fleeting"} }, ""},
		{"label shorter than prefix, upper case", func(c *PluginConfig) { c.Labels = []string{"FLEETING"} }, labelFormMsg},
		{"label prefix without hyphen ok", func(c *PluginConfig) { c.Labels = []string{"fleeting-groupie"} }, ""},
		{"label duplicate", func(c *PluginConfig) { c.Labels = []string{"a", "b", "a"} }, `labels[2] "a" is a duplicate`},

		// user_data_file (D-030)
		{"user_data_file missing file", func(c *PluginConfig) { c.UserDataFile = "/nonexistent/fake" }, "reading user_data_file"},
		{"user_data_file present", func(c *PluginConfig) { c.UserDataFile = "/etc/fake/ud" }, ""},
	}

	deps := hermetic()
	deps.ReadFile = filesWith(map[string][]byte{"/etc/fake/ud": []byte(testUserData)})

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := validConfig()
			tt.mutate(&c)
			r, err := c.Resolve(deps)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Resolve: unexpected error %v", err)
				}
				if r == nil {
					t.Fatal("Resolve returned nil config")
				}
				return
			}
			if err == nil {
				t.Fatalf("Resolve: want error containing %q, got nil", tt.wantErr)
			}
			if r != nil {
				t.Errorf("Resolve returned a config together with an error")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error %q does not contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestResolveAPIKey(t *testing.T) {
	tests := []struct {
		name    string
		cfgKey  string
		env     map[string]string
		want    string
		wantErr bool
	}{
		{"config only", testAPIKey, nil, testAPIKey, false},
		{"env fallback", "", map[string]string{APIKeyEnv: testEnvAPIKey}, testEnvAPIKey, false},
		{"config wins over env", testAPIKey, map[string]string{APIKeyEnv: testEnvAPIKey}, testAPIKey, false},
		{"neither", "", nil, "", true},
		{"env set but empty", "", map[string]string{APIKeyEnv: ""}, "", true},
		{"other env var ignored", "", map[string]string{"MGC_API_TOKEN": testEnvAPIKey}, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := validConfig()
			c.APIKey = Secret{}
			if tt.cfgKey != "" {
				c.APIKey = NewSecret(tt.cfgKey)
			}
			deps := hermetic()
			deps.LookupEnv = envWith(tt.env)
			r, err := c.Resolve(deps)
			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), "api_key is required") {
					t.Fatalf("err = %v, want api_key is required", err)
				}
				if !strings.Contains(err.Error(), APIKeyEnv) {
					t.Errorf("error does not name %s: %v", APIKeyEnv, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if got := r.APIKey.Value(); got != tt.want {
				t.Errorf("APIKey is not the expected source")
			}
		})
	}
}

func TestResolveUserData(t *testing.T) {
	// base64 (StdEncoding, padded) turns 3n bytes into 4n characters, so
	// 48750 bytes encode to exactly 65000 characters and 48751 bytes to
	// 65004, the smallest encoded length above the limit.
	tests := []struct {
		name       string
		size       int
		wantEncLen int
		wantErr    bool
	}{
		{"empty file", 0, 0, false},
		{"small", 10, 16, false},
		{"exactly limit", 48750, 65000, false},
		{"one byte over", 48751, 65004, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			content := bytes.Repeat([]byte("s"), tt.size)
			c := validConfig()
			c.UserDataFile = "/etc/fake/ud"
			deps := hermetic()
			deps.ReadFile = filesWith(map[string][]byte{"/etc/fake/ud": content})
			r, err := c.Resolve(deps)
			if tt.wantErr {
				if err == nil {
					t.Fatal("want error, got nil")
				}
				want := fmt.Sprintf("%d characters after base64 encoding, the limit is %d", tt.wantEncLen, MaxUserDataLength)
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err, want)
				}
				if strings.Contains(err.Error(), "sss") {
					t.Errorf("error leaks user_data content (SEC-002)")
				}
				return
			}
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if got := len(r.UserData.Value()); got != tt.wantEncLen {
				t.Errorf("encoded length = %d, want %d", got, tt.wantEncLen)
			}
		})
	}
}

func TestResolveUserDataEncodingAndRedaction(t *testing.T) {
	c := validConfig()
	c.UserDataFile = "/etc/fake/ud"
	deps := hermetic()
	deps.ReadFile = filesWith(map[string][]byte{"/etc/fake/ud": []byte(testUserData)})
	r, err := c.Resolve(deps)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	const want = "I2Nsb3VkLWNvbmZpZwpydW5jbWQ6IFtlY2hvIGZha2UtdG9rZW4teHl6XQo="
	if r.UserData.Value() != want {
		t.Errorf("UserData = %q, want %q", r.UserData.Value(), want)
	}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		out := fmt.Sprintf(verb, r)
		if strings.Contains(out, want) || strings.Contains(out, "fake-token-xyz") {
			t.Errorf("%s of ResolvedConfig leaks user_data (SEC-002): %s", verb, out)
		}
	}
}

func TestResolveReadErrorDoesNotLeak(t *testing.T) {
	c := validConfig()
	c.UserDataFile = "/etc/fake/ud"
	deps := hermetic()
	sentinel := errors.New("permission denied")
	deps.ReadFile = func(string) ([]byte, error) { return []byte(testUserData), sentinel }
	_, err := c.Resolve(deps)
	if !errors.Is(err, sentinel) {
		t.Fatalf("err = %v, want wrapped sentinel", err)
	}
	if strings.Contains(err.Error(), "fake-token-xyz") {
		t.Errorf("error leaks user_data content (SEC-002)")
	}
}

func TestResolveAggregatesErrors(t *testing.T) {
	snap := "snap-fake"
	c := PluginConfig{
		SnapshotID:      &snap,
		Name:            "Bad_Name",
		Region:          "mars-1",
		CreationTimeout: "soon",
		UserDataFile:    "/nonexistent/fake",
		Labels:          []string{"", "fleeting-group-x"},
		MaxSize:         -5,
	}
	_, err := c.Resolve(hermetic())
	if err == nil {
		t.Fatal("want error, got nil")
	}
	var joined interface{ Unwrap() []error }
	if !errors.As(err, &joined) {
		t.Fatalf("error is not an errors.Join result: %T", err)
	}
	if got := len(joined.Unwrap()); got != 12 {
		t.Errorf("joined %d errors, want 12: %v", got, err)
	}
	for _, want := range []string{
		"snapshot_id is not supported",
		`name "Bad_Name"`,
		"machine_type is required",
		"image is required",
		"ssh_key_name is required",
		"max_size -5",
		`region "mars-1"`,
		`creation_timeout "soon"`,
		"api_key is required",
		"reading user_data_file",
		"labels[0] must not be empty",
		"labels[1]",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not contain %q:\n%v", want, err)
		}
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("errors.Is(err, fs.ErrNotExist) = false")
	}
}

func TestResolveDefaultDeps(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cloud-init.yaml")
	if err := os.WriteFile(path, []byte(testUserData), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(APIKeyEnv, testEnvAPIKey)

	c := validConfig()
	c.APIKey = Secret{}
	c.UserDataFile = path
	r, err := c.Resolve(ResolveDeps{})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if r.APIKey.Value() != testEnvAPIKey {
		t.Errorf("os.LookupEnv default not used")
	}
	if r.UserData.IsZero() {
		t.Errorf("os.ReadFile default not used")
	}
	name, err := r.NewInstanceName()
	if err != nil {
		t.Fatalf("NewInstanceName: %v", err)
	}
	if !r.MatchesInstanceName(name) {
		t.Errorf("crypto/rand name %q does not match", name)
	}
}

func TestInstanceNames(t *testing.T) {
	deps := hermetic()
	deps.Rand = bytes.NewReader([]byte{0x01, 0x2a, 0xbc, 0xff})
	c := validConfig()
	r, err := c.Resolve(deps)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got := r.GroupLabel(); got != "fleeting-group-ci" {
		t.Errorf("GroupLabel() = %q", got)
	}
	name, err := r.NewInstanceName()
	if err != nil {
		t.Fatalf("NewInstanceName: %v", err)
	}
	if name != "ci-012abcff" {
		t.Errorf("NewInstanceName() = %q, want ci-012abcff", name)
	}
	if _, err := r.NewInstanceName(); err == nil {
		t.Errorf("NewInstanceName with exhausted rand: want error")
	}

	tests := []struct {
		vm   string
		want bool
	}{
		{"ci-012abcff", true},
		{"ci-00000000", true},
		{"ci-1a2b3c4d", true},
		{"ci-arm-1a2b3c4d", false}, // another group (D-027)
		{"ci-1A2B3C4D", false},     // uppercase hex
		{"ci-1a2b3c4", false},      // 7 hex
		{"ci-1a2b3c4d5", false},    // 9 hex
		{"ci-1a2b3c4g", false},     // not hex
		{"xci-1a2b3c4d", false},    // prefix
		{"ci-1a2b3c4d\n", false},   // trailing newline
		{"ci1a2b3c4d", false},      // no separator
		{"", false},
	}
	for _, tt := range tests {
		if got := r.MatchesInstanceName(tt.vm); got != tt.want {
			t.Errorf("MatchesInstanceName(%q) = %v, want %v", tt.vm, got, tt.want)
		}
	}

	c.Name = "ci-arm"
	arm, err := c.Resolve(hermetic())
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !arm.MatchesInstanceName("ci-arm-1a2b3c4d") || arm.MatchesInstanceName("ci-1a2b3c4d") {
		t.Errorf("ci-arm matcher is wrong")
	}
}

func TestInstanceNamesAreRandom(t *testing.T) {
	r, err := validConfig().Resolve(ResolveDeps{LookupEnv: noEnv})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	seen := map[string]bool{}
	for range 50 {
		n, err := r.NewInstanceName()
		if err != nil {
			t.Fatalf("NewInstanceName: %v", err)
		}
		if !r.MatchesInstanceName(n) {
			t.Fatalf("generated %q does not match", n)
		}
		seen[n] = true
	}
	if len(seen) < 49 {
		t.Errorf("only %d distinct names out of 50", len(seen))
	}
}

func TestSecretRedaction(t *testing.T) {
	s := NewSecret(testAPIKey)
	verbs := []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d", "%10s", "%-12v"}

	t.Run("secret", func(t *testing.T) {
		for _, verb := range verbs {
			out := fmt.Sprintf(verb, s)
			if strings.Contains(out, testAPIKey) {
				t.Errorf("%s leaks the key: %s", verb, out)
			}
			if !strings.Contains(out, redactedMarker) {
				t.Errorf("%s = %q, want the redaction marker", verb, out)
			}
		}
		if got := fmt.Sprintf("%q", s); got != `"[REDACTED]"` {
			t.Errorf("%%q = %s", got)
		}
		if s.String() != redactedMarker || s.GoString() != redactedMarker {
			t.Errorf("String/GoString not redacted")
		}
		if got := fmt.Sprint(&s); strings.Contains(got, testAPIKey) {
			t.Errorf("pointer leaks the key: %s", got)
		}
		b, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != `"[REDACTED]"` {
			t.Errorf("json.Marshal = %s", b)
		}
		if s.Value() != testAPIKey {
			t.Errorf("Value() does not return the raw key")
		}
	})

	t.Run("plugin config", func(t *testing.T) {
		c := validConfig()
		var g struct{ PluginConfig }
		g.PluginConfig = c
		for _, v := range []any{c, &c, g, &g} {
			for _, verb := range verbs {
				if out := fmt.Sprintf(verb, v); strings.Contains(out, testAPIKey) {
					t.Errorf("%s of %T leaks the key: %s", verb, v, out)
				}
			}
		}
		for _, v := range []any{c, &c, g} {
			b, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(b), testAPIKey) {
				t.Errorf("json.Marshal(%T) leaks the key: %s", v, b)
			}
			if !strings.Contains(string(b), `"api_key":"[REDACTED]"`) {
				t.Errorf("json.Marshal(%T) = %s, want redacted api_key", v, b)
			}
		}
	})

	t.Run("resolved config", func(t *testing.T) {
		deps := hermetic()
		deps.LookupEnv = envWith(map[string]string{APIKeyEnv: testEnvAPIKey})
		c := validConfig()
		c.APIKey = Secret{}
		r, err := c.Resolve(deps)
		if err != nil {
			t.Fatal(err)
		}
		for _, verb := range verbs {
			if out := fmt.Sprintf(verb, r); strings.Contains(out, testEnvAPIKey) {
				t.Errorf("%s of ResolvedConfig leaks the key: %s", verb, out)
			}
			if out := fmt.Sprintf(verb, *r); strings.Contains(out, testEnvAPIKey) {
				t.Errorf("%s of ResolvedConfig value leaks the key: %s", verb, out)
			}
		}
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), testEnvAPIKey) {
			t.Errorf("json.Marshal(ResolvedConfig) leaks the key: %s", b)
		}
	})

	t.Run("unexported holder", func(t *testing.T) {
		// Reflection through an unexported field bypasses Format; the
		// pointer representation still hides the content.
		type holder struct{ cfg PluginConfig }
		h := holder{cfg: validConfig()}
		for _, verb := range []string{"%v", "%+v", "%#v"} {
			if out := fmt.Sprintf(verb, h); strings.Contains(out, testAPIKey) {
				t.Errorf("%s through unexported field leaks the key: %s", verb, out)
			}
		}
	})

	t.Run("errors", func(t *testing.T) {
		c := validConfig()
		c.Name = "BAD"
		c.MaxSize = 0
		_, err := c.Resolve(hermetic())
		if err == nil {
			t.Fatal("want error")
		}
		if strings.Contains(err.Error(), testAPIKey) {
			t.Errorf("error leaks the key: %v", err)
		}
	})
}
