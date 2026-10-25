// Package magalucloud implements a GitLab Runner fleeting plugin for Magalu
// Cloud.
package magalucloud

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/hashicorp/go-hclog"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"

	"gitlab.com/codeinloop/fleeting-plugin-magalucloud/internal/mgcclient"
	"gitlab.com/codeinloop/fleeting-plugin-magalucloud/internal/state"
)

// providerIDPrefix is the first segment of ProviderInfo.ID (D-049).
const providerIDPrefix = "magalucloud"

// Connector defaults applied by ConnectInfo when the operator left the field
// empty (D-048). The protocol is always ssh and the port defaults to
// provider.DefaultProtocolPorts[ssh] (D-050).
const (
	defaultConnectorOS   = "linux"
	defaultConnectorArch = "amd64"
)

// defaultHeartbeatTimeout bounds every Heartbeat: the runner applies none
// (D-052, FACT-E8).
const defaultHeartbeatTimeout = 30 * time.Second

// redactedGroup is how an InstanceGroup renders through fmt (AC-008, D-037).
const redactedGroup = "magalucloud.InstanceGroup{" + redactedMarker + "}"

// errNotInitialized is returned when a method runs before a successful Init.
var errNotInitialized = errors.New("instance group is not initialized")

var _ provider.InstanceGroup = (*InstanceGroup)(nil)

// InstanceGroup is the fleeting instance group backed by Magalu Cloud VMs.
//
// PluginConfig is embedded so that fleeting's json.Unmarshal decodes
// plugin_config flat into it (FACT-C2); for that reason the type has no JSON
// methods. Everything else is unexported and set by Init, all at once and
// only on success (REQ-002). The group identity is read only through the
// ResolvedConfig accessors, never from PluginConfig fields, so it cannot
// drift after Init (D-042, SEC-003).
//
// Every fmt verb renders the group as a fixed redacted marker, and the
// connector settings sit behind a closure that fmt cannot walk, so the SSH
// private key and password never reach a log (SEC-001, AC-008, D-037).
//
//nolint:recvcheck // The fmt methods use value receivers so that both g and *g are redacted; the rest need pointers.
type InstanceGroup struct {
	PluginConfig

	// cfg is the validated configuration produced by Resolve in Init.
	cfg *ResolvedConfig
	// client is the active Magalu API, set by a successful Init.
	client mgcclient.API
	// logger carries the group and region as structured fields.
	logger hclog.Logger
	// connector returns the runner's connector_config. It is a closure so
	// that fmt prints a function address instead of the private key
	// (SEC-001, AC-008).
	connector func() provider.ConnectorConfig

	// testClient is a test hook: when set, Init uses it instead of building
	// the real client (DigitalOcean pattern, PAT-001).
	testClient mgcclient.API
	// resolveDeps lets tests make Resolve hermetic (environment, user_data
	// file). The zero value uses the real environment and filesystem.
	resolveDeps ResolveDeps
	// heartbeatTimeout overrides defaultHeartbeatTimeout in tests (D-052).
	heartbeatTimeout time.Duration

	// tracker holds the plugin's own actions across calls: the self-deletion
	// set (D-024 rule 2) and the public IPs pending the D-023/D-054 check.
	// It is a pointer so that the fmt methods, which copy the group, never
	// copy its mutex. Init creates it once and a later Init keeps it.
	tracker *tracker
	// now is the clock used by Update for creation_timeout (REQ-009). Nil
	// means time.Now; tests inject a fixed clock.
	now func() time.Time
}

// Format implements fmt.Formatter: every verb renders a redacted marker
// (AC-008, D-037).
func (g InstanceGroup) Format(f fmt.State, verb rune) {
	if verb == 'q' {
		_, _ = io.WriteString(f, `"`+redactedGroup+`"`)
		return
	}
	_, _ = io.WriteString(f, redactedGroup)
}

// String implements fmt.Stringer with a redacted marker (AC-008).
func (g InstanceGroup) String() string { return redactedGroup }

// GoString implements fmt.GoStringer with a redacted marker (AC-008).
func (g InstanceGroup) GoString() string { return redactedGroup }

// Init validates the configuration and the credentials with read calls,
// logs the effective MaxSize and the group inventory, and returns the
// provider information (REQ-002, D-043, D-048, D-049, D-050, D-051,
// section 4.4). A listing failure during the inventory fails Init (D-051).
//
// Everything is built in locals and stored only on success; a failed Init
// leaves the group uninitialized, even after an earlier successful one.
//
// Version and BuildInfo are filled from version.go, but fleeting reports the
// VersionInfo given to plugin.Main instead (D-016).
func (g *InstanceGroup) Init(ctx context.Context, logger hclog.Logger, settings provider.Settings) (provider.ProviderInfo, error) {
	g.reset()

	cfg, err := g.Resolve(g.resolveDeps)
	if err != nil {
		return provider.ProviderInfo{}, err
	}
	if settings.Username == "" {
		return provider.ProviderInfo{}, errors.New("connector_config username is required (D-048)")
	}
	// D-050: v1 is Linux/SSH only (CMP-003); an empty protocol means ssh.
	if settings.Protocol != "" && settings.Protocol != provider.ProtocolSSH {
		return provider.ProviderInfo{}, fmt.Errorf("connector_config protocol %q is not supported, only %q (D-050)",
			settings.Protocol, provider.ProtocolSSH)
	}

	if logger == nil {
		logger = hclog.NewNullLogger()
	}
	log := logger.With("group", cfg.Name(), "region", cfg.Region)

	client := g.testClient
	if client == nil {
		built, err := mgcclient.New(mgcclient.Config{
			APIKey:    cfg.APIKey.Value(),
			Region:    cfg.Region,
			UserAgent: Version.Name + "/" + Version.Version,
			Logger:    log,
		})
		if err != nil {
			return provider.ProviderInfo{}, fmt.Errorf("creating magalu client: %w", err)
		}
		client = built
	}

	if err := validateRemote(ctx, client, log, cfg); err != nil {
		return provider.ProviderInfo{}, err
	}
	members, err := listMembers(ctx, client, cfg)
	if err != nil {
		return provider.ProviderInfo{}, fmt.Errorf("listing instances of group %q: %w", cfg.Name(), err)
	}

	// Section 4.4: the effective ceiling is the smaller of max_size and the
	// runner's max_instances. D-049: a duplicated group name in the tenant
	// cannot be detected, only made visible through this count.
	log.Info("instance group initialized",
		"max_size", cfg.MaxSize,
		"group_label", cfg.GroupLabel(),
		"existing_instances", len(members),
		"machine_type", cfg.MachineType,
		"image", cfg.Image,
	)

	connector := settings.ConnectorConfig
	g.cfg, g.client, g.logger = cfg, client, log
	if g.tracker == nil {
		g.tracker = newTracker()
	}
	g.connector = func() provider.ConnectorConfig { return connector }

	return provider.ProviderInfo{
		ID:           providerIDPrefix + "/" + cfg.Region + "/" + cfg.Name(),
		MaxSize:      cfg.MaxSize,
		Version:      Version.Version,
		BuildInfo:    Version.BuildInfo(),
		Capabilities: nil,
	}, nil
}

// reset puts the group back in the uninitialized state.
func (g *InstanceGroup) reset() {
	g.cfg, g.client, g.logger, g.connector = nil, nil, nil, nil
}

// validateRemote runs the Init validation reads (REQ-002, section 9): the
// credentials, the machine type, the image and the SSH key (D-043).
func validateRemote(ctx context.Context, client mgcclient.API, log hclog.Logger, cfg *ResolvedConfig) error {
	if err := client.CheckCredentials(ctx); err != nil {
		return fmt.Errorf("validating api_key: %w", err)
	}

	ok, err := client.MachineTypeExists(ctx, cfg.MachineType)
	if err != nil {
		return fmt.Errorf("checking machine_type %q: %w", cfg.MachineType, err)
	}
	if !ok {
		return fmt.Errorf("machine_type %q not found in region %s", cfg.MachineType, cfg.Region)
	}

	ok, err = client.ImageExists(ctx, cfg.Image)
	if err != nil {
		return fmt.Errorf("checking image %q: %w", cfg.Image, err)
	}
	if !ok {
		return fmt.Errorf("image %q not found in region %s", cfg.Image, cfg.Region)
	}

	// D-043: best effort. The scope required by the SSH key API is unknown
	// (QST-013), so an authorization failure only warns.
	ok, err = client.SSHKeyExists(ctx, cfg.SSHKeyName)
	switch {
	case isAuthError(err):
		log.Warn("could not verify ssh_key_name, the API key lacks access to the SSH key API; continuing",
			"ssh_key_name", cfg.SSHKeyName, "err", err)
	case err != nil:
		return fmt.Errorf("checking ssh_key_name %q: %w", cfg.SSHKeyName, err)
	case !ok:
		return fmt.Errorf("ssh_key_name %q not found in the account", cfg.SSHKeyName)
	}
	return nil
}

// isAuthError reports whether err is an HTTP 401 or 403 from the API (D-043).
func isAuthError(err error) bool {
	var apiErr *mgcclient.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	return apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusForbidden
}

// isMember reports whether a VM belongs to the group: its name matches the
// exact group pattern AND one of its labels equals the group label exactly
// (REQ-003, D-027, SEC-003). This is the only definition of group
// membership.
func isMember(cfg *ResolvedConfig, inst *mgcclient.Instance) bool {
	return inst != nil &&
		cfg.MatchesInstanceName(inst.Name) &&
		slices.Contains(inst.Labels, cfg.GroupLabel())
}

// listMembers lists every VM of the tenant and keeps only the members of the
// group (REQ-003, SEC-003, D-025, CON-004). A listing error is returned as
// is, never as a partial result (D-044).
func listMembers(ctx context.Context, client mgcclient.API, cfg *ResolvedConfig) ([]mgcclient.Instance, error) {
	all, err := client.ListInstances(ctx)
	if err != nil {
		return nil, err
	}
	members := make([]mgcclient.Instance, 0, len(all))
	for i := range all {
		if isMember(cfg, &all[i]) {
			members = append(members, all[i])
		}
	}
	return members, nil
}

// groupInstances returns the VMs of this group (REQ-003, SEC-003), as Update
// lists them.
func (g *InstanceGroup) groupInstances(ctx context.Context) ([]mgcclient.Instance, error) {
	if g.client == nil || g.cfg == nil {
		return nil, errNotInitialized
	}
	return listMembers(ctx, g.client, g.cfg)
}

// getMember fetches a VM and refuses it when it is not a member of the group
// (SEC-003). A missing VM yields an error matching mgcclient.ErrNotFound.
func (g *InstanceGroup) getMember(ctx context.Context, id string) (*mgcclient.Instance, error) {
	if g.client == nil || g.cfg == nil {
		return nil, errNotInitialized
	}
	inst, err := g.client.GetInstance(ctx, id)
	if err != nil {
		return nil, err
	}
	if !isMember(g.cfg, inst) {
		return nil, &notMemberError{id: id, group: g.cfg.Name()}
	}
	return inst, nil
}

// notMemberError is returned for a VM outside the group (SEC-003).
type notMemberError struct {
	id    string
	group string
}

func (e *notMemberError) Error() string {
	return fmt.Sprintf("instance %s is not a member of group %q", e.id, e.group)
}

// ConnectInfo returns how to reach a group VM: the connector_config with the
// D-048 and D-050 defaults applied only to empty fields, the private IPv4 as
// internal address and the public IPv4, if any, as external address
// (REQ-007, GUD-001, REQ-015). VMs outside the group are refused (SEC-003).
func (g *InstanceGroup) ConnectInfo(ctx context.Context, id string) (provider.ConnectInfo, error) {
	inst, err := g.getMember(ctx, id)
	if err != nil {
		return provider.ConnectInfo{}, fmt.Errorf("connect info: %w", err)
	}
	if inst.PrivateIPv4 == "" {
		return provider.ConnectInfo{}, fmt.Errorf("connect info: instance %s has no private IPv4 address", id)
	}

	info := provider.ConnectInfo{
		ConnectorConfig: g.connector(),
		ID:              id,
		InternalAddr:    inst.PrivateIPv4,
		ExternalAddr:    inst.PublicIPv4,
	}
	if info.OS == "" {
		info.OS = defaultConnectorOS
	}
	if info.Arch == "" {
		info.Arch = defaultConnectorArch
	}
	if info.Protocol == "" {
		info.Protocol = provider.ProtocolSSH
	}
	if info.ProtocolPort == 0 {
		info.ProtocolPort = provider.DefaultProtocolPorts[provider.ProtocolSSH]
	}

	g.logger.Debug("connect info", "instance", id,
		"internal_addr", info.InternalAddr, "external_addr", info.ExternalAddr)
	return info, nil
}

// Heartbeat fails only on positive evidence of a bad VM (REQ-008, D-052):
// the VM no longer exists, is not a member of the group, or its state and
// status are not running/completed (D-024). Those errors wrap
// provider.ErrInstanceUnhealthy with the reason.
//
// The runner counts any Heartbeat error toward failure_threshold (QST-016),
// so a transient API or transport error (5xx, 429, network, the
// Heartbeat's own timeout), already retried by the client, returns nil with
// a warning. A cancellation by the caller returns the bare context.Canceled
// rather than nil, so that a cancelled check is never reported as healthy.
// The runner's own "== context.Canceled" test only matches the error of its
// own context: across the plugin boundary gRPC turns the handler's context
// error into a status, so the sentinel identity does not survive and
// returning it is merely harmless. Each call is bounded by its own timeout,
// because the runner applies none (D-052).
func (g *InstanceGroup) Heartbeat(ctx context.Context, id string) error {
	if g.client == nil || g.cfg == nil {
		return errNotInitialized
	}
	timeout := g.heartbeatTimeout
	if timeout <= 0 {
		timeout = defaultHeartbeatTimeout
	}
	hbCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	inst, err := g.getMember(hbCtx, id)
	var notMember *notMemberError
	switch {
	case errors.Is(err, mgcclient.ErrNotFound):
		return fmt.Errorf("%w: instance %s not found", provider.ErrInstanceUnhealthy, id)
	case errors.As(err, &notMember):
		return fmt.Errorf("%w: %s", provider.ErrInstanceUnhealthy, notMember.Error())
	case err != nil && errors.Is(ctx.Err(), context.Canceled):
		// The caller gave up: not evidence of a healthy VM. The bare
		// sentinel is harmless; gRPC turns it into a status anyway.
		return context.Canceled
	case err != nil:
		g.logger.Warn("heartbeat could not read the instance, reporting it healthy (D-052)",
			"instance", id, "err", err)
		return nil
	}

	if !state.Healthy(inst.State, inst.Status) {
		g.logger.Debug("instance unhealthy", "instance", id, "state", inst.State, "status", inst.Status)
		return fmt.Errorf("%w: instance %s has state %q and status %q",
			provider.ErrInstanceUnhealthy, id, inst.State, inst.Status)
	}
	return nil
}

// Suspend is not supported (REQ-001).
func (g *InstanceGroup) Suspend(_ context.Context, _ []string) ([]string, error) {
	return nil, provider.ErrSuspendResumeNotSupported
}

// Resume is not supported (REQ-001).
func (g *InstanceGroup) Resume(_ context.Context, _ []string) ([]string, error) {
	return nil, provider.ErrSuspendResumeNotSupported
}

// Shutdown releases plugin resources. It deliberately deletes no instances
// (REQ-011, D-017): the runner owns the instance lifecycle.
func (g *InstanceGroup) Shutdown(_ context.Context) error {
	return nil
}
