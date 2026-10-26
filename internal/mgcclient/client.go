package mgcclient

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	sdkclient "github.com/MagaluCloud/mgc-sdk-go/client"
	"github.com/MagaluCloud/mgc-sdk-go/compute"
	"github.com/MagaluCloud/mgc-sdk-go/network"
	"github.com/MagaluCloud/mgc-sdk-go/sshkeys"
	"github.com/hashicorp/go-hclog"
)

const (
	RegionBrSe1   = "br-se1"
	RegionBrNe1   = "br-ne1"
	DefaultRegion = RegionBrSe1
)

const MaxUserDataLength = 65000

const expandLabels compute.InstanceExpand = "labels"

var instanceExpand = []compute.InstanceExpand{expandLabels, compute.InstanceNetworkExpand}

const (
	defaultHTTPTimeout      = 60 * time.Second
	defaultInstancePageSize = 1000
	defaultLookupPageSize   = 50

	maxPagesWithoutTotal = 200
)

const (
	retryMaxAttempts = sdkclient.DefaultMaxAttempts
	retryInitial     = sdkclient.DefaultInitialInterval
	retryMax         = sdkclient.DefaultMaxInterval
	retryFactor      = sdkclient.DefaultBackoffFactor
)

type Config struct {
	APIKey string

	Region string

	UserAgent string

	Logger hclog.Logger
}

type options struct {
	baseURL      sdkclient.MgcUrl
	globalURL    sdkclient.MgcUrl
	transport    http.RoundTripper
	limiter      Limiter
	httpTimeout  time.Duration
	retryInitial time.Duration
	retryMax     time.Duration
	instancePage int
	lookupPage   int
}

type Client struct {
	key          *secret
	reads        *compute.VirtualMachineClient
	netReads     *network.NetworkClient
	keys         *sshkeys.SSHKeyClient
	deletes      *compute.VirtualMachineClient
	netDeletes   *network.NetworkClient
	creates      *compute.VirtualMachineClient
	instancePage int
	lookupPage   int
}

var _ API = (*Client)(nil)

func (c *Client) Format(f fmt.State, _ rune) {
	_, _ = io.WriteString(f, c.String())
}

func (c *Client) String() string { return "mgcclient.Client{apiKey: " + redactedText + "}" }

func (c *Client) GoString() string { return c.String() }

func (c *Client) MarshalJSON() ([]byte, error) { return []byte(`"` + c.String() + `"`), nil }

func New(cfg Config) (*Client, error) {
	return newClient(cfg, options{})
}

func refuseRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func newClient(cfg Config, opts options) (*Client, error) {
	if cfg.APIKey == "" {
		return nil, errors.New("magalu: api key is empty")
	}

	baseURL := opts.baseURL
	if baseURL == "" {
		var err error
		if baseURL, err = regionURL(cfg.Region); err != nil {
			return nil, err
		}
	}

	key := newSecret(cfg.APIKey)
	logger := cfg.Logger
	if logger == nil {
		logger = hclog.NewNullLogger()
	}
	sdkLogger := newSDKLogger(logger.Named("mgc-sdk"), key)

	transport := opts.transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	transport = &emptyBodyGuard{next: transport}
	limiter := opts.limiter
	if limiter == nil {
		limiter = newReadLimiter()
	}
	timeout := opts.httpTimeout
	if timeout == 0 {
		timeout = defaultHTTPTimeout
	}
	initial, maxInterval := opts.retryInitial, opts.retryMax
	if initial == 0 {
		initial = retryInitial
	}
	if maxInterval == 0 {
		maxInterval = retryMax
	}

	limitedHTTP := &http.Client{
		Timeout:       timeout,
		Transport:     &limitedTransport{limiter: limiter, next: transport},
		CheckRedirect: refuseRedirect,
	}
	plainHTTP := &http.Client{Timeout: timeout, Transport: transport, CheckRedirect: refuseRedirect}

	core := func(httpClient *http.Client, attempts int) *sdkclient.CoreClient {
		o := []sdkclient.Option{
			sdkclient.WithAPIKey(key.value()),
			sdkclient.WithBaseURL(baseURL),
			sdkclient.WithLogger(sdkLogger),
			sdkclient.WithHTTPClient(httpClient),
			sdkclient.WithRetryConfig(attempts, initial, maxInterval, retryFactor),
		}
		if cfg.UserAgent != "" {
			o = append(o, sdkclient.WithUserAgent(cfg.UserAgent))
		}
		return sdkclient.NewMgcClient(o...)
	}

	readCore := core(limitedHTTP, retryMaxAttempts)
	deleteCore := core(plainHTTP, retryMaxAttempts)

	var keyOpts []sshkeys.ClientOption
	if opts.globalURL != "" {
		keyOpts = append(keyOpts, sshkeys.WithGlobalBasePath(opts.globalURL))
	}

	c := &Client{
		key:          key,
		reads:        compute.New(readCore),
		netReads:     network.New(readCore),
		keys:         sshkeys.New(core(limitedHTTP, retryMaxAttempts), keyOpts...),
		deletes:      compute.New(deleteCore),
		netDeletes:   network.New(deleteCore),
		creates:      compute.New(core(plainHTTP, 1)),
		instancePage: defaultInstancePageSize,
		lookupPage:   defaultLookupPageSize,
	}
	if opts.instancePage > 0 {
		c.instancePage = opts.instancePage
	}
	if opts.lookupPage > 0 {
		c.lookupPage = opts.lookupPage
	}
	return c, nil
}

func regionURL(region string) (sdkclient.MgcUrl, error) {
	switch region {
	case "", RegionBrSe1:
		return sdkclient.BrSe1, nil
	case RegionBrNe1:
		return sdkclient.BrNe1, nil
	default:
		return "", fmt.Errorf("magalu: unsupported region %q (supported: %s, %s)", region, RegionBrSe1, RegionBrNe1)
	}
}

func (c *Client) wrap(op string, err error) error {
	return translateError(op, err, redaction{secrets: []string{c.key.value()}})
}

type page struct {
	count int
	total int

	ids []string

	stop bool
}

func paginate(limit int, requireTotal bool, fetch func(offset int) (page, error)) error {
	firstTotal := 0
	unique := map[string]struct{}{}
	for n := 0; ; n++ {
		offset := n * limit
		p, err := fetch(offset)
		if err != nil {
			return err
		}
		if p.stop {
			return nil
		}
		if n == 0 {
			firstTotal = p.total
		} else if p.total != firstTotal {
			return fmt.Errorf("%w: total changed from %d to %d during the listing", ErrIncompleteListing, firstTotal, p.total)
		}
		for _, id := range p.ids {
			if _, dup := unique[id]; dup {
				return fmt.Errorf("%w: item %s returned twice", ErrIncompleteListing, id)
			}
			unique[id] = struct{}{}
		}
		seen := offset + p.count

		if p.total <= 0 {
			if requireTotal {
				if seen == 0 {
					return nil
				}
				return fmt.Errorf("%w: page at offset %d has %d items but total is 0", ErrIncompleteListing, offset, p.count)
			}
			if p.count < limit {
				return nil
			}
			if n+1 >= maxPagesWithoutTotal {
				return fmt.Errorf("%w: no end after %d full pages", ErrIncompleteListing, n+1)
			}
			continue
		}

		if seen >= p.total {
			if requireTotal && len(unique) != p.total {
				return fmt.Errorf("%w: %d unique items for total %d", ErrIncompleteListing, len(unique), p.total)
			}
			return nil
		}
		if p.count < limit {
			return fmt.Errorf("%w: read %d of %d items, page at offset %d had %d", ErrIncompleteListing, seen, p.total, offset, p.count)
		}
	}
}

func (c *Client) ListInstances(ctx context.Context) ([]Instance, error) {
	var result []Instance
	limit := c.instancePage
	err := paginate(limit, true, func(offset int) (page, error) {
		resp, err := c.reads.Instances().List(ctx, compute.ListOptions{
			Limit:  &limit,
			Offset: &offset,
			Expand: instanceExpand,
		})
		if err != nil {
			return page{}, c.wrap("listing instances", err)
		}
		ids := make([]string, 0, len(resp.Instances))
		for i := range resp.Instances {
			result = append(result, toInstance(&resp.Instances[i]))
			ids = append(ids, resp.Instances[i].ID)
		}
		return page{count: len(resp.Instances), total: resp.Meta.Page.Total, ids: ids}, nil
	})
	if err != nil {
		if errors.Is(err, ErrIncompleteListing) {
			return nil, fmt.Errorf("listing instances: %w", err)
		}
		return nil, err
	}
	return result, nil
}

func (c *Client) GetInstance(ctx context.Context, id string) (*Instance, error) {
	op := fmt.Sprintf("getting instance %s", id)
	inst, err := c.reads.Instances().Get(ctx, id, instanceExpand)
	if err != nil {
		return nil, c.wrap(op, err)
	}
	out := toInstance(inst)
	return &out, nil
}

func (c *Client) CreateInstance(ctx context.Context, req CreateRequest) (string, error) {
	sdkReq, err := toCreateRequest(req)
	if err != nil {
		return "", err
	}
	op := fmt.Sprintf("creating instance %s", req.Name)
	id, err := c.creates.Instances().Create(ctx, sdkReq)
	if err != nil {
		return "", translateError(op, err, c.createRedaction(req.UserDataBase64))
	}
	if id == "" {
		return "", fmt.Errorf("%s: %w", op, ErrEmptyResponse)
	}
	return id, nil
}

const minFragment = 8

func (c *Client) createRedaction(encoded string) redaction {
	r := redaction{secrets: []string{c.key.value()}, strict: true}
	if encoded == "" {
		return r
	}
	r.secrets = append(r.secrets, encoded)
	r.sources = append(r.sources, encoded)
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(raw) == 0 {
		return r
	}
	r.secrets = append(r.secrets, string(raw))
	r.sources = append(r.sources, string(raw))
	for _, line := range strings.Split(string(raw), "\n") {
		if line = strings.TrimSpace(line); len(line) >= minFragment {
			r.fragments = append(r.fragments, line)
		}
	}
	return r
}

func (c *Client) DeleteInstance(ctx context.Context, id string, deletePublicIP bool) error {
	if err := c.deletes.Instances().Delete(ctx, id, deletePublicIP); err != nil {
		return c.wrap(fmt.Sprintf("deleting instance %s", id), err)
	}
	return nil
}

func (c *Client) InitLogs(ctx context.Context, id string, maxLines int) ([]string, error) {
	if maxLines <= 0 {
		maxLines = DefaultInitLogLines
	}
	op := fmt.Sprintf("reading init logs of instance %s", id)
	resp, err := c.reads.Instances().InitLog(ctx, id, &maxLines)
	if err != nil {
		return nil, c.wrap(op, err)
	}
	return resp.Logs, nil
}

func (c *Client) ListPublicIPs(ctx context.Context) ([]PublicIP, error) {
	ips, err := c.netReads.PublicIPs().List(ctx)
	if err != nil {
		return nil, c.wrap("listing public ips", err)
	}
	result := make([]PublicIP, 0, len(ips))
	for i := range ips {
		result = append(result, toPublicIP(&ips[i]))
	}
	return result, nil
}

func (c *Client) DeletePublicIP(ctx context.Context, id string) error {
	if err := c.netDeletes.PublicIPs().Delete(ctx, id); err != nil {
		return c.wrap(fmt.Sprintf("deleting public ip %s", id), err)
	}
	return nil
}

func (c *Client) CheckCredentials(ctx context.Context) error {
	limit, offset := 1, 0
	if _, err := c.reads.Instances().List(ctx, compute.ListOptions{Limit: &limit, Offset: &offset}); err != nil {
		return c.wrap("validating credentials", err)
	}
	return nil
}

func (c *Client) MachineTypeExists(ctx context.Context, name string) (bool, error) {
	found := false
	limit := c.lookupPage
	err := paginate(limit, false, func(offset int) (page, error) {
		resp, err := c.reads.InstanceTypes().List(ctx, compute.InstanceTypeListOptions{Limit: &limit, Offset: &offset})
		if err != nil {
			return page{}, c.wrap("listing machine types", err)
		}
		for _, t := range resp.InstanceTypes {
			found = found || t.Name == name
		}
		return page{count: len(resp.InstanceTypes), total: resp.Meta.Page.Total, stop: found}, nil
	})
	return found, lookupError("listing machine types", err)
}

func (c *Client) ImageExists(ctx context.Context, name string) (bool, error) {
	found := false
	limit := c.lookupPage
	err := paginate(limit, false, func(offset int) (page, error) {
		resp, err := c.reads.Images().List(ctx, compute.ImageListOptions{Limit: &limit, Offset: &offset})
		if err != nil {
			return page{}, c.wrap("listing images", err)
		}
		for _, img := range resp.Images {
			found = found || img.Name == name
		}
		return page{count: len(resp.Images), total: resp.Meta.Page.Total, stop: found}, nil
	})
	if err != nil || found {
		return found, lookupError("listing images", err)
	}

	err = paginate(limit, false, func(offset int) (page, error) {
		resp, err := c.reads.Images().ListCustom(ctx, compute.CustomImageListOptions{Limit: &limit, Offset: &offset})
		if err != nil {
			return page{}, c.wrap("listing custom images", err)
		}
		for _, img := range resp.Images {
			found = found || img.Name == name
		}
		return page{count: len(resp.Images), total: resp.Meta.Page.Total, stop: found}, nil
	})
	return found, lookupError("listing custom images", err)
}

func (c *Client) SSHKeyExists(ctx context.Context, name string) (bool, error) {
	found := false
	limit := c.lookupPage
	err := paginate(limit, false, func(offset int) (page, error) {
		keys, err := c.keys.Keys().List(ctx, sshkeys.ListOptions{Limit: &limit, Offset: &offset})
		if err != nil {
			return page{}, c.wrap("listing ssh keys", err)
		}
		for _, k := range keys {
			found = found || k.Name == name
		}
		return page{count: len(keys), stop: found}, nil
	})
	return found, lookupError("listing ssh keys", err)
}

func lookupError(op string, err error) error {
	if err != nil && errors.Is(err, ErrIncompleteListing) {
		return fmt.Errorf("%s: %w", op, err)
	}
	return err
}

func toCreateRequest(req CreateRequest) (compute.CreateRequest, error) {
	switch {
	case req.Name == "":
		return compute.CreateRequest{}, errors.New("creating instance: name is empty")
	case req.MachineType == "":
		return compute.CreateRequest{}, errors.New("creating instance: machine type is empty")
	case req.Image == "":
		return compute.CreateRequest{}, errors.New("creating instance: image is empty")
	}

	associate := req.AssociatePublicIP
	netParams := &compute.CreateParametersNetwork{AssociatePublicIp: &associate}
	if req.VPCID != "" {
		netParams.Vpc = &compute.IDOrName{ID: ptr(req.VPCID)}
	}
	if req.SubnetID != "" || len(req.SecurityGroupIDs) > 0 {
		iface := &compute.CreateParametersNetworkInterface{}
		if req.SubnetID != "" {
			iface.Subnets = &[]compute.CreateParametersNetworkInterfaceWithID{{ID: req.SubnetID}}
		}
		if len(req.SecurityGroupIDs) > 0 {
			sgs := make([]compute.CreateParametersNetworkInterfaceWithID, 0, len(req.SecurityGroupIDs))
			for _, id := range req.SecurityGroupIDs {
				sgs = append(sgs, compute.CreateParametersNetworkInterfaceWithID{ID: id})
			}
			iface.SecurityGroups = &sgs
		}
		netParams.Interface = iface
	}

	out := compute.CreateRequest{
		Name:        req.Name,
		MachineType: compute.IDOrName{Name: ptr(req.MachineType)},
		Image:       compute.IDOrName{Name: ptr(req.Image)},
		Network:     netParams,
	}
	if req.AvailabilityZone != "" {
		out.AvailabilityZone = ptr(req.AvailabilityZone)
	}
	if req.SSHKeyName != "" {
		out.SshKeyName = ptr(req.SSHKeyName)
	}
	if len(req.Labels) > 0 {
		labels := append([]string(nil), req.Labels...)
		out.Labels = &labels
	}
	if req.UserDataBase64 != "" {
		if len(req.UserDataBase64) > MaxUserDataLength {
			return compute.CreateRequest{}, fmt.Errorf("creating instance: user data is %d characters once encoded, limit is %d", len(req.UserDataBase64), MaxUserDataLength)
		}
		if _, err := base64.StdEncoding.DecodeString(req.UserDataBase64); err != nil {
			return compute.CreateRequest{}, errors.New("creating instance: user data is not valid base64")
		}
		out.UserData = ptr(req.UserDataBase64)
	}
	return out, nil
}

func toInstance(in *compute.Instance) Instance {
	out := Instance{
		ID:        in.ID,
		Name:      deref(in.Name),
		State:     in.State,
		Status:    in.Status,
		CreatedAt: in.CreatedAt,
	}
	if in.Labels != nil {
		out.Labels = append([]string(nil), (*in.Labels)...)
	}
	if in.Error != nil {
		out.ErrorSlug = in.Error.Slug
		out.ErrorMessage = in.Error.Message
	}
	out.AvailabilityZone = deref(in.AvailabilityZone)

	if in.Network == nil || in.Network.Interfaces == nil {
		return out
	}
	if primary := primaryInterface(*in.Network.Interfaces); primary != nil {
		out.PrimaryInterfaceID = primary.ID
		out.PrivateIPv4 = primary.IpAddresses.PrivateIpv4
		out.PublicIPv4 = deref(primary.AssociatedPublicIpv4)
	}
	return out
}

func primaryInterface(ifaces []compute.NetworkInterface) *compute.NetworkInterface {
	if len(ifaces) == 0 {
		return nil
	}
	for i := range ifaces {
		if ifaces[i].Primary != nil && *ifaces[i].Primary {
			return &ifaces[i]
		}
	}
	for i := range ifaces {
		if ifaces[i].Primary == nil {
			return &ifaces[i]
		}
	}
	return &ifaces[0]
}

func toPublicIP(in *network.PublicIPResponse) PublicIP {
	out := PublicIP{
		ID:          deref(in.ID),
		Address:     deref(in.PublicIP),
		PortID:      deref(in.PortID),
		VPCID:       deref(in.VPCID),
		Status:      deref(in.Status),
		Description: deref(in.Description),
	}
	if in.CreatedAt != nil {
		out.CreatedAt = time.Time(*in.CreatedAt)
	}
	return out
}

func ptr[T any](v T) *T { return &v }

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}
