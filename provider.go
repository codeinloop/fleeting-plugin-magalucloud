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

const providerIDPrefix = "magalucloud"

const (
	defaultConnectorOS   = "linux"
	defaultConnectorArch = "amd64"
)

const defaultHeartbeatTimeout = 30 * time.Second

const redactedGroup = "magalucloud.InstanceGroup{" + redactedMarker + "}"

var errNotInitialized = errors.New("instance group is not initialized")

var _ provider.InstanceGroup = (*InstanceGroup)(nil)

//nolint:recvcheck
type InstanceGroup struct {
	PluginConfig

	cfg *ResolvedConfig

	client mgcclient.API

	logger hclog.Logger

	connector func() provider.ConnectorConfig

	testClient mgcclient.API

	resolveDeps ResolveDeps

	heartbeatTimeout time.Duration

	tracker *tracker

	now func() time.Time
}

func (g InstanceGroup) Format(f fmt.State, verb rune) {
	if verb == 'q' {
		_, _ = io.WriteString(f, `"`+redactedGroup+`"`)
		return
	}
	_, _ = io.WriteString(f, redactedGroup)
}

func (g InstanceGroup) String() string { return redactedGroup }

func (g InstanceGroup) GoString() string { return redactedGroup }

func (g *InstanceGroup) Init(ctx context.Context, logger hclog.Logger, settings provider.Settings) (provider.ProviderInfo, error) {
	g.reset()

	cfg, err := g.Resolve(g.resolveDeps)
	if err != nil {
		return provider.ProviderInfo{}, err
	}
	if settings.Username == "" {
		return provider.ProviderInfo{}, errors.New("connector_config username is required (D-048)")
	}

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

func (g *InstanceGroup) reset() {
	g.cfg, g.client, g.logger, g.connector = nil, nil, nil, nil
}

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

func isAuthError(err error) bool {
	var apiErr *mgcclient.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	return apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusForbidden
}

func isMember(cfg *ResolvedConfig, inst *mgcclient.Instance) bool {
	return inst != nil &&
		cfg.MatchesInstanceName(inst.Name) &&
		slices.Contains(inst.Labels, cfg.GroupLabel())
}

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

func (g *InstanceGroup) groupInstances(ctx context.Context) ([]mgcclient.Instance, error) {
	if g.client == nil || g.cfg == nil {
		return nil, errNotInitialized
	}
	return listMembers(ctx, g.client, g.cfg)
}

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

type notMemberError struct {
	id    string
	group string
}

func (e *notMemberError) Error() string {
	return fmt.Sprintf("instance %s is not a member of group %q", e.id, e.group)
}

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

func (g *InstanceGroup) Suspend(_ context.Context, _ []string) ([]string, error) {
	return nil, provider.ErrSuspendResumeNotSupported
}

func (g *InstanceGroup) Resume(_ context.Context, _ []string) ([]string, error) {
	return nil, provider.ErrSuspendResumeNotSupported
}

func (g *InstanceGroup) Shutdown(_ context.Context) error {
	return nil
}
