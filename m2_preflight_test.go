//go:build integration

package magalucloud

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MagaluCloud/mgc-sdk-go/compute"
	"github.com/MagaluCloud/mgc-sdk-go/sshkeys"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"

	"gitlab.com/codeinloop/fleeting-plugin-magalucloud/internal/mgcclient"
)

// TestM2_T00_Preflight checks, with read-only GETs and at no cost, that the
// session can start: the API key works, the machine type and image literals
// exist in the region, the SSH key is registered, both regional base URLs
// answer, the plugin's own Init passes, and nothing named m2t- is left from
// an earlier session.
func TestM2_T00_Preflight(t *testing.T) {
	env := m2Setup(t)
	cfg := env.cfg
	if cfg.SSHKeyName == "" {
		t.Fatal("M2_SSH_KEY_NAME is empty: set it to the name of the SSH key registered in the console")
	}
	ctx := t.Context()
	env.sum.Addf("go %s %s/%s, region %s, session %s", runtime.Version(), runtime.GOOS, runtime.GOARCH, cfg.Region, cfg.Session)

	start := time.Now()
	if err := env.client.CheckCredentials(ctx); err != nil {
		m2Fatalf(t, "the API key does not work: %v", err)
	}
	env.sum.Addf("api key: ok (%s)", time.Since(start).Round(time.Millisecond))

	m2PreflightMachineType(t, env)
	m2PreflightImage(t, env)
	m2PreflightSSHKey(t, env)

	for _, region := range []string{RegionBRSE1, RegionBRNE1} {
		c, err := m2NewClient(os.Getenv(APIKeyEnv), region, env.transport, env.raw, env.stats)
		if err != nil {
			m2Fatalf(t, "%v", err)
		}
		start := time.Now()
		err = c.CheckCredentials(ctx)
		elapsed := time.Since(start).Round(time.Millisecond)
		if err != nil {
			m2Errorf(t, "base URL of %s: %v", region, err)
			continue
		}
		env.sum.Addf("base URL of %s: 200 (%s)", region, elapsed)
	}

	m2PreflightPluginInit(t, env)
	m2PreflightLeftovers(t, env)
}

// m2PreflightMachineType checks the machine type literal and lists the BV
// types, which size the quota test.
func m2PreflightMachineType(t *testing.T, env *m2Env) {
	t.Helper()
	types, err := env.client.ListInstanceTypes(t.Context())
	if err != nil {
		m2Errorf(t, "listing machine types: %v", err)
		return
	}
	var bv []string
	for _, it := range types {
		if strings.HasPrefix(it.Name, "BV") {
			bv = append(bv, it.Name)
		}
	}
	slices.Sort(bv)
	env.sum.Addf("machine types: %d in %s, %d BV: %s", len(types), env.cfg.Region, len(bv), strings.Join(bv, " "))

	i := slices.IndexFunc(types, func(it compute.InstanceType) bool { return it.Name == env.cfg.MachineType })
	if i < 0 {
		m2Errorf(t, "machine type %q not found in %s", env.cfg.MachineType, env.cfg.Region)
		return
	}
	mt := types[i]
	env.sum.Addf("machine type %s: found, vcpus %d, ram %d, disk %d, status %q", mt.Name, mt.VCPUs, mt.RAM, mt.Disk, mt.Status)
	// The default name promises 1 vCPU and a 10 GB disk; the RAM unit of the
	// API is not documented, so RAM is only reported.
	if mt.Name == m2DefaultMachineType && (mt.VCPUs != 1 || mt.Disk != 10) {
		m2Errorf(t, "machine type %s has %d vcpus and disk %d, want 1 and 10", mt.Name, mt.VCPUs, mt.Disk)
	}
}

// m2PreflightImage checks the image literal among the public images, then
// the custom ones, as the plugin's Init does.
func m2PreflightImage(t *testing.T, env *m2Env) {
	t.Helper()
	ctx := t.Context()
	images, err := env.client.ListImages(ctx)
	if err != nil {
		m2Errorf(t, "listing images: %v", err)
		return
	}
	if i := slices.IndexFunc(images, func(img compute.Image) bool { return img.Name == env.cfg.Image }); i >= 0 {
		img := images[i]
		env.sum.Addf("image %q: public, status %q, minimum vcpu %d, ram %d, disk %d", img.Name, img.Status,
			img.MinimumRequirements.VCPU, img.MinimumRequirements.RAM, img.MinimumRequirements.Disk)
		return
	}

	var ubuntu []string
	for _, img := range images {
		if strings.Contains(strings.ToLower(img.Name), "ubuntu") {
			ubuntu = append(ubuntu, img.Name)
		}
	}
	slices.Sort(ubuntu)
	env.sum.Addf("public images: %d, not %q; ubuntu ones: %q", len(images), env.cfg.Image, ubuntu)

	custom, err := env.client.ListCustomImages(ctx)
	if err != nil {
		m2Errorf(t, "listing custom images: %v", err)
		return
	}
	if slices.ContainsFunc(custom, func(img compute.CustomImage) bool { return img.Name == env.cfg.Image }) {
		env.sum.Addf("image %q: custom", env.cfg.Image)
		return
	}
	m2Errorf(t, "image %q not found among %d public and %d custom images", env.cfg.Image, len(images), len(custom))
}

// m2PreflightSSHKey looks for M2_SSH_KEY_NAME. The SSH key API needs its own
// scope, which an API key may not be able to get; a 401 or 403 is reported
// as a data point, not as a failure, as the plugin's Init only warns.
func m2PreflightSSHKey(t *testing.T, env *m2Env) {
	t.Helper()
	keys, err := env.client.ListSSHKeys(t.Context())
	switch status := m2Status(err); {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		env.sum.Addf("ssh keys: the API answered %d to this API key (scope for the SSH key API missing); name not checked", status)
		m2Logf(t, "data point: listing SSH keys with this API key answers %d", status)
	case err != nil:
		m2Errorf(t, "listing ssh keys: %v", err)
	case slices.ContainsFunc(keys, func(k sshkeys.SSHKey) bool { return k.Name == env.cfg.SSHKeyName }):
		env.sum.Addf("ssh key %q: found among %d", env.cfg.SSHKeyName, len(keys))
	default:
		m2Errorf(t, "ssh key %q not found among %d keys", env.cfg.SSHKeyName, len(keys))
	}
}

// m2PreflightPluginInit runs the plugin's Init in-process in both regions,
// with the plugin config the official harness will get: no api_key, so the
// plugin reads MGC_API_KEY. Init is read-only. It must pass in the
// configured region; the other one is reported.
func m2PreflightPluginInit(t *testing.T, env *m2Env) {
	t.Helper()
	settings := provider.Settings{ConnectorConfig: provider.ConnectorConfig{Username: env.cfg.Username}}
	for _, region := range []string{RegionBRSE1, RegionBRNE1} {
		pc := m2PluginConfig(env.cfg, env.cfg.GroupName(), 1, false)
		pc["region"] = region
		data, err := json.Marshal(pc)
		if err != nil {
			m2Fatalf(t, "%v", err)
		}
		g := &InstanceGroup{}
		if err := json.Unmarshal(data, g); err != nil {
			m2Fatalf(t, "decoding the plugin config: %v", err)
		}

		start := time.Now()
		info, err := g.Init(t.Context(), env.raw.Logger.Named("plugin."+region), settings)
		elapsed := time.Since(start).Round(time.Millisecond)
		_ = g.Shutdown(t.Context())
		if err != nil {
			env.raw.Logger.Error("plugin Init failed", "region", region, "err", err)
		}
		switch {
		case err == nil:
			env.sum.Addf("plugin Init in %s: ok (%s), provider id %s, max size %d", region, elapsed, info.ID, info.MaxSize)
		case region == env.cfg.Region:
			m2Errorf(t, "plugin Init in %s: %s", region, m2PluginError(err))
		default:
			env.sum.Addf("plugin Init in %s: failed (%s): %s", region, elapsed, m2PluginError(err))
		}
	}
}

// m2PluginError renders a plugin error for the test output. Every API error
// in it, including each one of an errors.Join such as Increase returns,
// keeps only its status and slug: its message is copied from the response
// body and may name the tenant, which no pattern can catch. The full error
// is in the raw log.
func m2PluginError(err error) string {
	msg := err.Error()
	for _, apiErr := range m2APIErrors(err) {
		reduced := fmt.Sprintf("magalu api: status %d", apiErr.StatusCode)
		if apiErr.Slug != "" {
			reduced += fmt.Sprintf(", slug %q", apiErr.Slug)
		}
		msg = strings.ReplaceAll(msg, apiErr.Error(), reduced)
		if apiErr.Message != "" {
			// Whatever wrapping renders the message differently.
			msg = strings.ReplaceAll(msg, apiErr.Message, "[message dropped]")
		}
	}
	return msg
}

// m2APIErrors returns every *mgcclient.APIError in the tree of err, through
// both single and joined wrapping.
func m2APIErrors(err error) []*mgcclient.APIError {
	if err == nil {
		return nil
	}
	var out []*mgcclient.APIError
	if apiErr, ok := err.(*mgcclient.APIError); ok { //nolint:errorlint // Walks the tree node by node.
		out = append(out, apiErr)
	}
	switch w := err.(type) { //nolint:errorlint // Walks the tree node by node.
	case interface{ Unwrap() []error }:
		for _, e := range w.Unwrap() {
			out = append(out, m2APIErrors(e)...)
		}
	case interface{ Unwrap() error }:
		out = append(out, m2APIErrors(w.Unwrap())...)
	}
	return out
}

// m2PreflightLeftovers counts what an earlier session left. Only counts are
// printed.
func m2PreflightLeftovers(t *testing.T, env *m2Env) {
	t.Helper()
	idx, err := m2ReadLedgers(env.cfg.Dir)
	if err != nil {
		m2Fatalf(t, "%v", err)
	}
	inv := m2TakeInventory(t.Context(), env.client, idx, "")
	for _, err := range inv.Errs {
		m2Errorf(t, "inventory: %v", err)
	}
	leftovers := 0
	for _, typ := range m2Types {
		candidates, selected, live := 0, 0, 0
		for _, r := range inv.Resources {
			if r.Type == typ {
				candidates++
				if r.Selected {
					selected++
				}
			}
		}
		for _, rec := range idx.Records(typ) {
			if !rec.Deleted {
				live++
			}
		}
		leftovers += candidates
		env.sum.Addf("%s: %d in the tenant, %d M2 candidates (%d selectable), %d ledger records without deleted_at",
			typ, inv.Totals[typ], candidates, selected, live)
	}
	env.sum.Addf("ledger: %d files, %d unreadable lines, %d creates without an ID", idx.Files, idx.BadLines, idx.OpenIntents())
	for _, name := range idx.OpenIntentList() {
		env.sum.Addf("create without an ID, check the console: %s", name)
	}
	if leftovers > 0 {
		m2Errorf(t, "%d M2 resources from an earlier session: run TestM2_Cleanup (M2_CLEANUP_APPLY=yes) before going on", leftovers)
	}
}
