package magalucloud

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"reflect"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// RegionBRSE1 is the default region (REQ-012).
	RegionBRSE1 = "br-se1"
	// RegionBRNE1 is the only other supported region (REQ-012).
	RegionBRNE1 = "br-ne1"

	// APIKeyEnv is the environment variable read when api_key is not set in
	// plugin_config (D-029).
	APIKeyEnv = "MGC_API_KEY" //nolint:gosec // G101 false positive: variable name, not a credential.

	// GroupLabelPrefix is the reserved prefix of the group label (D-027,
	// D-036).
	GroupLabelPrefix = "fleeting-group-"

	// DefaultCreationTimeout is used when creation_timeout is empty (4.3,
	// REQ-009).
	DefaultCreationTimeout = 5 * time.Minute

	// MaxUserDataLength is the maximum length of user_data after base64
	// encoding (D-030).
	MaxUserDataLength = 65000

	// maxLabelLength is the maximum length of an extra label, in characters
	// (D-036).
	maxLabelLength = 63

	// redactedMarker replaces every rendering of a Secret (SEC-001, D-037).
	redactedMarker = "[REDACTED]"
)

// groupNameRE validates the group name (D-027).
var groupNameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,46}[a-z0-9])?$`)

// labelRE is the form of an extra label: lowercase letters, digits and
// hyphens, 1 to 63 characters, starting and ending with a letter or digit.
// The Magalu API refuses a VM create whose labels have other characters,
// such as "=", ":", "/", ".", "_", upper case or non-ASCII letters, with a
// 422; nothing measured the rule for a leading or trailing hyphen, so it is
// refused too. The group label, fleeting-group-<name>, has this form.
var labelRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Secret holds a sensitive string such as the API key (SEC-001) or the
// encoded user_data (SEC-002). Every rendering (String, GoString, fmt verbs,
// JSON) yields a fixed redaction marker (D-037); only Value returns the raw
// content.
//
// The value is kept behind a pointer so that even reflection-based printing
// that bypasses the methods (for example through an unexported field) shows
// an address instead of the content.
//
//nolint:recvcheck // UnmarshalJSON must use a pointer; the rendering methods use values so fields printed or marshalled by value are still redacted.
type Secret struct {
	value *string
}

// NewSecret wraps s in a Secret.
func NewSecret(s string) Secret {
	return Secret{value: &s}
}

// Value returns the raw secret. Use it only to hand the value to the Magalu
// client, never to log it (SEC-001).
func (s Secret) Value() string {
	if s.value == nil {
		return ""
	}
	return *s.value
}

// IsZero reports whether the secret is empty.
func (s Secret) IsZero() bool {
	return s.Value() == ""
}

// String implements fmt.Stringer with the redaction marker (D-037).
func (s Secret) String() string {
	return redactedMarker
}

// GoString implements fmt.GoStringer with the redaction marker (D-037).
func (s Secret) GoString() string {
	return redactedMarker
}

// Format implements fmt.Formatter so that every verb, including %v, %+v,
// %#v, %s, %q and %x, renders the redaction marker (D-037).
func (s Secret) Format(f fmt.State, verb rune) {
	if verb == 'q' {
		_, _ = io.WriteString(f, `"`+redactedMarker+`"`)
		return
	}
	_, _ = io.WriteString(f, redactedMarker)
}

// MarshalJSON renders the redaction marker so the secret never reaches JSON
// logs (D-037).
func (s Secret) MarshalJSON() ([]byte, error) {
	return json.Marshal(redactedMarker)
}

// UnmarshalJSON decodes the secret from a JSON string; null leaves it empty.
//
// A non-string value yields a *json.UnmarshalTypeError carrying only the JSON
// kind, never the input (SEC-001). encoding/json fills in the struct field,
// so the message names the key, e.g. "... Go struct field X.api_key of type
// magalucloud.Secret".
func (s *Secret) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		*s = Secret{}
		return nil
	}
	var v string
	if err := json.Unmarshal(data, &v); err != nil {
		return &json.UnmarshalTypeError{Value: jsonKind(data), Type: reflect.TypeFor[Secret]()}
	}
	*s = NewSecret(v)
	return nil
}

// jsonKind names the kind of a JSON value from its first byte, as
// encoding/json does in its own type errors.
func jsonKind(data []byte) string {
	if len(data) == 0 {
		return "invalid value"
	}
	switch data[0] {
	case '{':
		return "object"
	case '[':
		return "array"
	case 't', 'f':
		return "bool"
	default:
		return "number"
	}
}

// PluginConfig is the plugin_config of section 4.3, decoded by fleeting with
// json.Unmarshal straight into the InstanceGroup (FACT-C2). It is meant to be
// embedded in InstanceGroup, so it deliberately has no UnmarshalJSON, String
// or Format method that would be promoted to the embedding struct.
//
// snapshot_id is not supported in M1 (D-022): it is decoded only so that
// Resolve can reject it instead of silently ignoring it (D-042).
type PluginConfig struct {
	// SnapshotID is a sentinel: any non-null value makes Resolve fail
	// (D-022, D-042).
	SnapshotID *string `json:"snapshot_id"`
	// Name is the group name: VM name prefix and group label (REQ-003, D-027).
	Name string `json:"name"`
	// Region is br-se1 (default) or br-ne1 (REQ-012).
	Region string `json:"region"`
	// APIKey falls back to MGC_API_KEY when empty (D-029, SEC-001).
	APIKey Secret `json:"api_key"`
	// MachineType is the Magalu machine type (REQ-004).
	MachineType string `json:"machine_type"`
	// Image is the image name (REQ-004).
	Image string `json:"image"`
	// AvailabilityZone is optional; empty lets Magalu choose.
	AvailabilityZone string `json:"availability_zone"`
	// VPCID is optional; empty uses the default VPC.
	VPCID string `json:"vpc_id"`
	// SubnetID is optional.
	SubnetID string `json:"subnet_id"`
	// SecurityGroupIDs are attached to the primary interface.
	SecurityGroupIDs []string `json:"security_group_ids"`
	// AssociatePublicIP creates a public IPv4 per VM (default false, D-030).
	AssociatePublicIP bool `json:"associate_public_ip"`
	// SSHKeyName is a key already registered in the account (REQ-013).
	SSHKeyName string `json:"ssh_key_name"`
	// UserDataFile is a cloud-init file path on the manager (D-030).
	UserDataFile string `json:"user_data_file"`
	// Labels are extra labels (REQ-014, D-036).
	Labels []string `json:"labels"`
	// MaxSize becomes ProviderInfo.MaxSize (REQ-002, 4.4).
	MaxSize int `json:"max_size"`
	// CreationTimeout is a Go duration string, default 5m (REQ-009).
	CreationTimeout string `json:"creation_timeout"`
}

// ResolveDeps holds the side effects used by PluginConfig.Resolve, so tests
// can stay hermetic. Nil fields fall back to the real implementation.
type ResolveDeps struct {
	// LookupEnv defaults to os.LookupEnv.
	LookupEnv func(key string) (string, bool)
	// ReadFile defaults to os.ReadFile.
	ReadFile func(name string) ([]byte, error)
	// Rand is the source for VM name suffixes; defaults to crypto/rand.Reader.
	Rand io.Reader
}

// ResolvedConfig is a validated plugin_config with defaults applied, ready
// for the provider.
//
// The group identity (name, group label, label list and name matcher) is
// fixed by Resolve in unexported fields and exposed only through read-only
// accessors, so it cannot drift after validation (SEC-003, D-027, D-042). The
// zero value has no identity: it matches no VM name and refuses to generate
// one.
type ResolvedConfig struct {
	Region            string
	APIKey            Secret
	MachineType       string
	Image             string
	AvailabilityZone  string
	VPCID             string
	SubnetID          string
	SecurityGroupIDs  []string
	AssociatePublicIP bool
	SSHKeyName        string
	// UserData is the base64-encoded user_data file, empty when no file is
	// configured (D-030, SEC-002).
	UserData        Secret
	MaxSize         int
	CreationTimeout time.Duration

	name           string
	groupLabel     string
	labels         []string
	instanceNameRE *regexp.Regexp
	rand           io.Reader
}

// Resolve validates the configuration (D-027, D-029, D-030, D-036), applies
// defaults (REQ-012, REQ-009) and returns a ready-to-use configuration. All
// problems are reported at once through errors.Join. Neither the API key nor
// the user_data content ever appears in an error (SEC-001, SEC-002).
func (c PluginConfig) Resolve(deps ResolveDeps) (*ResolvedConfig, error) {
	if deps.LookupEnv == nil {
		deps.LookupEnv = os.LookupEnv
	}
	if deps.ReadFile == nil {
		deps.ReadFile = os.ReadFile
	}
	if deps.Rand == nil {
		deps.Rand = rand.Reader
	}

	var errs []error
	r := &ResolvedConfig{
		Region:            c.Region,
		APIKey:            c.APIKey,
		MachineType:       c.MachineType,
		Image:             c.Image,
		AvailabilityZone:  c.AvailabilityZone,
		VPCID:             c.VPCID,
		SubnetID:          c.SubnetID,
		SecurityGroupIDs:  append([]string(nil), c.SecurityGroupIDs...),
		AssociatePublicIP: c.AssociatePublicIP,
		SSHKeyName:        c.SSHKeyName,
		MaxSize:           c.MaxSize,
		CreationTimeout:   DefaultCreationTimeout,
		rand:              deps.Rand,
	}

	if c.SnapshotID != nil {
		errs = append(errs, errors.New("snapshot_id is not supported in this version, use image (D-022)"))
	}

	if !groupNameRE.MatchString(c.Name) {
		errs = append(errs, fmt.Errorf("name %q must match %s", c.Name, groupNameRE))
	}

	for _, req := range []struct{ key, value string }{
		{"machine_type", c.MachineType},
		{"image", c.Image},
		{"ssh_key_name", c.SSHKeyName},
	} {
		if req.value == "" {
			errs = append(errs, fmt.Errorf("%s is required", req.key))
		}
	}

	switch {
	case c.MaxSize == 0:
		errs = append(errs, errors.New("max_size is required"))
	case c.MaxSize < 0 || int64(c.MaxSize) > math.MaxUint32:
		errs = append(errs, fmt.Errorf("max_size %d must be between 1 and %d", c.MaxSize, uint32(math.MaxUint32)))
	}

	switch c.Region {
	case "":
		r.Region = RegionBRSE1
	case RegionBRSE1, RegionBRNE1:
	default:
		errs = append(errs, fmt.Errorf("region %q must be %q or %q", c.Region, RegionBRSE1, RegionBRNE1))
	}

	if c.CreationTimeout != "" {
		d, err := time.ParseDuration(c.CreationTimeout)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("creation_timeout %q is not a valid duration", c.CreationTimeout))
		case d <= 0:
			errs = append(errs, fmt.Errorf("creation_timeout %q must be greater than zero", c.CreationTimeout))
		default:
			r.CreationTimeout = d
		}
	}

	if r.APIKey.IsZero() {
		if v, ok := deps.LookupEnv(APIKeyEnv); ok && v != "" {
			r.APIKey = NewSecret(v)
		} else {
			errs = append(errs, fmt.Errorf("api_key is required: set it in plugin_config or in %s", APIKeyEnv))
		}
	}

	if c.UserDataFile != "" {
		data, err := deps.ReadFile(c.UserDataFile)
		if err != nil {
			errs = append(errs, fmt.Errorf("reading user_data_file: %w", err))
		} else {
			encoded := base64.StdEncoding.EncodeToString(data)
			if len(encoded) > MaxUserDataLength {
				errs = append(errs, fmt.Errorf("user_data_file is %d characters after base64 encoding, the limit is %d",
					len(encoded), MaxUserDataLength))
			} else {
				r.UserData = NewSecret(encoded)
			}
		}
	}

	extras, labelErrs := validateLabels(c.Labels)
	errs = append(errs, labelErrs...)

	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("invalid plugin_config: %w", err)
	}

	r.name = c.Name
	r.groupLabel = GroupLabelPrefix + c.Name
	r.labels = append([]string{r.groupLabel}, extras...)
	r.instanceNameRE = regexp.MustCompile(`^` + regexp.QuoteMeta(c.Name) + `-[0-9a-f]{8}$`)
	return r, nil
}

// hasReservedPrefix reports whether label starts with the reserved group
// prefix, ignoring case (D-036, D-042).
func hasReservedPrefix(label string) bool {
	return len(label) >= len(GroupLabelPrefix) && strings.EqualFold(label[:len(GroupLabelPrefix)], GroupLabelPrefix)
}

// validateLabels checks the extra labels: non-empty, no whitespace, at most
// 63 characters, not using the reserved group prefix, in the form the
// Magalu API accepts (labelRE), no duplicates. A label the API would refuse
// would otherwise pass Init and make every create fail.
func validateLabels(labels []string) ([]string, []error) {
	var errs []error
	seen := make(map[string]bool, len(labels))
	out := make([]string, 0, len(labels))
	for i, l := range labels {
		switch {
		case l == "":
			errs = append(errs, fmt.Errorf("labels[%d] must not be empty", i))
		case strings.IndexFunc(l, unicode.IsSpace) >= 0:
			errs = append(errs, fmt.Errorf("labels[%d] %q must not contain whitespace", i, l))
		case utf8.RuneCountInString(l) > maxLabelLength:
			errs = append(errs, fmt.Errorf("labels[%d] must have at most %d characters", i, maxLabelLength))
		case hasReservedPrefix(l):
			errs = append(errs, fmt.Errorf("labels[%d] %q must not use the reserved prefix %q", i, l, GroupLabelPrefix))
		case !labelRE.MatchString(l):
			errs = append(errs, fmt.Errorf("labels[%d] %q must have only lowercase letters, digits and hyphens, "+
				"and start and end with a letter or digit", i, l))
		case seen[l]:
			errs = append(errs, fmt.Errorf("labels[%d] %q is a duplicate", i, l))
		default:
			seen[l] = true
			out = append(out, l)
		}
	}
	return out, errs
}

// errNoGroupIdentity is returned when a ResolvedConfig did not come from
// Resolve (D-042).
var errNoGroupIdentity = errors.New("config has no group identity: use PluginConfig.Resolve")

// Name returns the validated group name (D-027).
func (r *ResolvedConfig) Name() string {
	if r == nil {
		return ""
	}
	return r.name
}

// GroupLabel returns the label that marks VMs of this group (REQ-003, D-027).
func (r *ResolvedConfig) GroupLabel() string {
	if r == nil {
		return ""
	}
	return r.groupLabel
}

// Labels returns a copy of the labels to send on creation: the group label
// first, then the extra labels (D-037).
func (r *ResolvedConfig) Labels() []string {
	if r == nil {
		return nil
	}
	return append([]string(nil), r.labels...)
}

// NewInstanceName returns a VM name <name>-<8 lowercase hex> with a random
// suffix (REQ-003, D-027). It fails on a config that did not come from
// Resolve (D-042).
func (r *ResolvedConfig) NewInstanceName() (string, error) {
	if r == nil || r.instanceNameRE == nil || r.rand == nil {
		return "", errNoGroupIdentity
	}
	var b [4]byte
	if _, err := io.ReadFull(r.rand, b[:]); err != nil {
		return "", fmt.Errorf("generating instance name suffix: %w", err)
	}
	return r.name + "-" + hex.EncodeToString(b[:]), nil
}

// MatchesInstanceName reports whether name is exactly <name>-<8 lowercase
// hex>, so group "ci" never claims VMs of group "ci-arm" (D-027, SEC-003). A
// config that did not come from Resolve matches nothing (D-042).
func (r *ResolvedConfig) MatchesInstanceName(name string) bool {
	if r == nil || r.instanceNameRE == nil {
		return false
	}
	return r.instanceNameRE.MatchString(name)
}
