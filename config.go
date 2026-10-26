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
	RegionBRSE1 = "br-se1"

	RegionBRNE1 = "br-ne1"

	APIKeyEnv = "MGC_API_KEY" //nolint:gosec

	GroupLabelPrefix = "fleeting-group-"

	DefaultCreationTimeout = 5 * time.Minute

	MaxUserDataLength = 65000

	maxLabelLength = 63

	redactedMarker = "[REDACTED]"
)

var groupNameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,46}[a-z0-9])?$`)

var labelRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

//nolint:recvcheck
type Secret struct {
	value *string
}

func NewSecret(s string) Secret {
	return Secret{value: &s}
}

func (s Secret) Value() string {
	if s.value == nil {
		return ""
	}
	return *s.value
}

func (s Secret) IsZero() bool {
	return s.Value() == ""
}

func (s Secret) String() string {
	return redactedMarker
}

func (s Secret) GoString() string {
	return redactedMarker
}

func (s Secret) Format(f fmt.State, verb rune) {
	if verb == 'q' {
		_, _ = io.WriteString(f, `"`+redactedMarker+`"`)
		return
	}
	_, _ = io.WriteString(f, redactedMarker)
}

func (s Secret) MarshalJSON() ([]byte, error) {
	return json.Marshal(redactedMarker)
}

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

type PluginConfig struct {
	SnapshotID *string `json:"snapshot_id"`

	Name string `json:"name"`

	Region string `json:"region"`

	APIKey Secret `json:"api_key"`

	MachineType string `json:"machine_type"`

	Image string `json:"image"`

	AvailabilityZone string `json:"availability_zone"`

	VPCID string `json:"vpc_id"`

	SubnetID string `json:"subnet_id"`

	SecurityGroupIDs []string `json:"security_group_ids"`

	AssociatePublicIP bool `json:"associate_public_ip"`

	SSHKeyName string `json:"ssh_key_name"`

	UserDataFile string `json:"user_data_file"`

	Labels []string `json:"labels"`

	MaxSize int `json:"max_size"`

	CreationTimeout string `json:"creation_timeout"`
}

type ResolveDeps struct {
	LookupEnv func(key string) (string, bool)

	ReadFile func(name string) ([]byte, error)

	Rand io.Reader
}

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

	UserData        Secret
	MaxSize         int
	CreationTimeout time.Duration

	name           string
	groupLabel     string
	labels         []string
	instanceNameRE *regexp.Regexp
	rand           io.Reader
}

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

func hasReservedPrefix(label string) bool {
	return len(label) >= len(GroupLabelPrefix) && strings.EqualFold(label[:len(GroupLabelPrefix)], GroupLabelPrefix)
}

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

var errNoGroupIdentity = errors.New("config has no group identity: use PluginConfig.Resolve")

func (r *ResolvedConfig) Name() string {
	if r == nil {
		return ""
	}
	return r.name
}

func (r *ResolvedConfig) GroupLabel() string {
	if r == nil {
		return ""
	}
	return r.groupLabel
}

func (r *ResolvedConfig) Labels() []string {
	if r == nil {
		return nil
	}
	return append([]string(nil), r.labels...)
}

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

func (r *ResolvedConfig) MatchesInstanceName(name string) bool {
	if r == nil || r.instanceNameRE == nil {
		return false
	}
	return r.instanceNameRE.MatchString(name)
}
