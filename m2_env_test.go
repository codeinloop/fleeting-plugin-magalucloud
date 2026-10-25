//go:build integration

// M2 integration tests call the real Magalu Cloud API and may create billable
// resources. Three guards keep them from running by accident: the
// integration build tag (without it these files do not compile), M2_CONFIRM=yes,
// and a non-empty MGC_API_KEY. An API key exported for another purpose must
// not be enough to spend money.
//
// The API key reaches the test process only through MGC_API_KEY. It is never
// read from a file, logged, or put in a plugin config: the plugin subprocess
// of the official harness inherits it from the environment.
//
// Everything a run leaves on disk (ledger, raw logs) lives in ~/.m2t, outside
// the repository, because it holds tenant IDs and addresses.

package magalucloud

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"
)

// Names and labels that mark M2 resources. The cleaner never selects a
// resource whose name lacks m2Prefix (see m2_cleanup_test.go).
const (
	m2Prefix            = "m2t-"
	m2Label             = "m2-test"
	m2GroupLabelPrefix  = GroupLabelPrefix + m2Prefix
	m2SecurityGroupName = m2Prefix + "sg"
)

// Defaults of the non-secret configuration. The machine type, image and
// username are the literals that the preflight checks, so a wrong value
// fails there, before any VM exists.
const (
	m2DefaultRegion      = RegionBRSE1
	m2DefaultMachineType = "BV1-1-10"
	m2DefaultImage       = "cloud-ubuntu-24.04 LTS"
	m2DefaultUsername    = "ubuntu"
)

// m2SessionRE keeps the session usable in file names and in the group name
// m2t-<session>, which must also match groupNameRE.
var m2SessionRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)

// m2Config is the non-secret configuration of an M2 run, read from the
// environment. Nothing in it is committed to the repository.
type m2Config struct {
	// Region is M2_REGION: br-se1 (default) or br-ne1.
	Region string
	// MachineType is M2_MACHINE_TYPE.
	MachineType string
	// Image is M2_IMAGE.
	Image string
	// SSHKeyName is M2_SSH_KEY_NAME, the key registered in the console.
	SSHKeyName string
	// SSHKeyPath is M2_SSH_KEY_PATH, the private key of that pair.
	SSHKeyPath string
	// Username is M2_USERNAME, the SSH user of the image.
	Username string
	// CleanupApply is M2_CLEANUP_APPLY=yes; otherwise the cleaner only lists
	// what it would delete.
	CleanupApply bool
	// Session is M2_SESSION, or m2NewSession: the UTC start time to the
	// second plus a random suffix, so two runs never share one by accident.
	Session string
	// Dir is ~/.m2t.
	Dir string
}

// m2LoadConfig reads the M2_* variables through lookup. home is the user's
// home directory and now dates the default session.
func m2LoadConfig(lookup func(string) (string, bool), home string, now time.Time) (m2Config, error) {
	get := func(key, def string) string {
		if v, ok := lookup(key); ok && v != "" {
			return v
		}
		return def
	}
	dir := filepath.Join(home, ".m2t")
	cfg := m2Config{
		Region:       get("M2_REGION", m2DefaultRegion),
		MachineType:  get("M2_MACHINE_TYPE", m2DefaultMachineType),
		Image:        get("M2_IMAGE", m2DefaultImage),
		SSHKeyName:   get("M2_SSH_KEY_NAME", ""),
		SSHKeyPath:   get("M2_SSH_KEY_PATH", filepath.Join(dir, "id_ed25519")),
		Username:     get("M2_USERNAME", m2DefaultUsername),
		CleanupApply: get("M2_CLEANUP_APPLY", "") == "yes",
		Session:      get("M2_SESSION", ""),
		Dir:          dir,
	}
	if cfg.Session == "" {
		cfg.Session = m2NewSession(now)
	}

	var errs []error
	if cfg.Region != RegionBRSE1 && cfg.Region != RegionBRNE1 {
		errs = append(errs, fmt.Errorf("M2_REGION %q must be %q or %q", cfg.Region, RegionBRSE1, RegionBRNE1))
	}
	if !m2SessionRE.MatchString(cfg.Session) {
		errs = append(errs, fmt.Errorf("M2_SESSION %q must match %s", cfg.Session, m2SessionRE))
	}
	return cfg, errors.Join(errs...)
}

// m2NewSession returns a fresh session ID: the UTC time to the second and 4
// random hex characters, as 20261025123045-a1b2. The group name m2t-<it>
// matches groupNameRE.
func m2NewSession(now time.Time) string {
	var b [2]byte
	_, _ = rand.Read(b[:])
	return now.UTC().Format("20060102150405") + "-" + hex.EncodeToString(b[:])
}

// LedgerPath is the ledger of this session.
func (c m2Config) LedgerPath() string {
	return filepath.Join(c.Dir, "ledger-"+c.Session+".jsonl")
}

// LogDir holds the raw logs of this session.
func (c m2Config) LogDir() string {
	return filepath.Join(c.Dir, "logs", c.Session)
}

// GroupName is the plugin group of this session: VMs are named
// m2t-<session>-<8 hex> and carry the label fleeting-group-m2t-<session>.
func (c m2Config) GroupName() string {
	return m2Prefix + c.Session
}

// m2Require skips the test unless the run is confirmed and the key is set,
// then returns the configuration. It never prints the key or the
// environment.
func m2Require(t *testing.T) m2Config {
	t.Helper()
	if os.Getenv("M2_CONFIRM") != "yes" {
		t.Skip("M2 tests call the real Magalu API and may create billable resources: set M2_CONFIRM=yes to run them")
	}
	if os.Getenv(APIKeyEnv) == "" {
		t.Skip(APIKeyEnv + " is empty")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		m2Fatalf(t, "finding the home directory: %v", err)
	}
	cfg, err := m2LoadConfig(os.LookupEnv, home, time.Now())
	if err != nil {
		m2Fatalf(t, "%v", err)
	}
	return cfg
}

// m2PluginConfig returns the plugin_config of an M2 group for the official
// fleeting integration harness, which json.Marshals whatever it is given.
//
// It is a map without api_key on purpose. Secret always marshals to
// "[REDACTED]", so a PluginConfig struct would hand the plugin that marker as
// its key: it is not empty, the MGC_API_KEY fallback never runs, and Init
// fails with 401. Without api_key the plugin reads MGC_API_KEY, which its
// subprocess inherits.
//
// Every VM of the group carries the m2-test label besides the group label.
// Callers add or change keys (security_group_ids, region) on the result.
func m2PluginConfig(cfg m2Config, group string, maxSize int, associatePublicIP bool) map[string]any {
	return map[string]any{
		"name":                group,
		"region":              cfg.Region,
		"machine_type":        cfg.MachineType,
		"image":               cfg.Image,
		"ssh_key_name":        cfg.SSHKeyName,
		"max_size":            maxSize,
		"associate_public_ip": associatePublicIP,
		"labels":              []string{m2Label},
	}
}
