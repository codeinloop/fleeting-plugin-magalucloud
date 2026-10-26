//go:build integration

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

const (
	m2Prefix            = "m2t-"
	m2Label             = "m2-test"
	m2GroupLabelPrefix  = GroupLabelPrefix + m2Prefix
	m2SecurityGroupName = m2Prefix + "sg"
)

const (
	m2DefaultRegion      = RegionBRSE1
	m2DefaultMachineType = "BV1-1-10"
	m2DefaultImage       = "cloud-ubuntu-24.04 LTS"
	m2DefaultUsername    = "ubuntu"
)

var m2SessionRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)

type m2Config struct {
	Region string

	MachineType string

	Image string

	SSHKeyName string

	SSHKeyPath string

	Username string

	CleanupApply bool

	Session string

	SSHSourceIP string
	T06Ready    time.Duration

	T10AllowTenantFull bool

	Dir string
}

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
		SSHSourceIP:  get("M2_SSH_SOURCE_IP", ""),
		Username:     get("M2_USERNAME", m2DefaultUsername),
		CleanupApply: get("M2_CLEANUP_APPLY", "") == "yes",
		Session:      get("M2_SESSION", ""),
		Dir:          dir,

		T10AllowTenantFull: get("M2_T10_ALLOW_TENANT_FULL", "") == "yes",
	}
	if cfg.Session == "" {
		cfg.Session = m2NewSession(now)
	}

	var errs []error
	if v := get("M2_T06_READY", ""); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			errs = append(errs, fmt.Errorf("M2_T06_READY %q must be a positive Go duration, such as 20s", v))
		}
		cfg.T06Ready = d
	}
	if cfg.Region != RegionBRSE1 && cfg.Region != RegionBRNE1 {
		errs = append(errs, fmt.Errorf("M2_REGION %q must be %q or %q", cfg.Region, RegionBRSE1, RegionBRNE1))
	}
	if !m2SessionRE.MatchString(cfg.Session) {
		errs = append(errs, fmt.Errorf("M2_SESSION %q must match %s", cfg.Session, m2SessionRE))
	}
	return cfg, errors.Join(errs...)
}

func m2NewSession(now time.Time) string {
	var b [2]byte
	_, _ = rand.Read(b[:])
	return now.UTC().Format("20060102150405") + "-" + hex.EncodeToString(b[:])
}

func (c m2Config) LedgerPath() string {
	return filepath.Join(c.Dir, "ledger-"+c.Session+".jsonl")
}

func (c m2Config) LogDir() string {
	return filepath.Join(c.Dir, "logs", c.Session)
}

func (c m2Config) GroupName() string {
	return m2Prefix + c.Session
}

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
