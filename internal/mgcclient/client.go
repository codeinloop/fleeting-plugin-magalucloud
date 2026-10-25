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

// Supported regions (REQ-012, D-029).
const (
	RegionBrSe1   = "br-se1"
	RegionBrNe1   = "br-ne1"
	DefaultRegion = RegionBrSe1
)

// MaxUserDataLength is the API limit on user_data, counted on the base64
// encoded string (D-030, QST-011).
const MaxUserDataLength = 65000

// expandLabels is not an SDK constant in v1.21.1, but the type is a string
// (FACT-B9). Labels are only returned when it is requested (Discovery D).
const expandLabels compute.InstanceExpand = "labels"

// instanceExpand is sent on every instance read: labels identify the group
// (REQ-003) and network carries the IPs and the primary port (REQ-007, D-023).
var instanceExpand = []compute.InstanceExpand{expandLabels, compute.InstanceNetworkExpand}

// Defaults of the transport and pagination.
const (
	defaultHTTPTimeout      = 60 * time.Second
	defaultInstancePageSize = 1000 // API maximum (FACT-A1, D-044).
	defaultLookupPageSize   = 50   // API default page size.
	// maxPagesWithoutTotal bounds listings whose endpoint reports no total
	// (SSH keys), so that a misbehaving server cannot make a read loop until
	// the context deadline (D-044).
	maxPagesWithoutTotal = 200
)

// Retry policy for reads and deletes (REL-001, D-040): the SDK's own
// exponential backoff, which stops waiting when the context is cancelled.
const (
	retryMaxAttempts = sdkclient.DefaultMaxAttempts
	retryInitial     = sdkclient.DefaultInitialInterval
	retryMax         = sdkclient.DefaultMaxInterval
	retryFactor      = sdkclient.DefaultBackoffFactor
)

// Config holds what the caller resolves from plugin_config. This package never
// reads environment variables (D-029, SEC-001).
type Config struct {
	// APIKey is sent as the X-API-Key header. It is never logged nor included
	// in an error (SEC-001, AC-008).
	APIKey string
	// Region is br-se1 (default when empty) or br-ne1 (REQ-012).
	Region string
	// UserAgent is optional.
	UserAgent string
	// Logger receives the SDK logs at debug level (FACT-B2, D-028). Nil means
	// no logging.
	Logger hclog.Logger
}

// options are internal knobs, overridden by tests only.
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

// Client is the Magalu backed implementation of API.
//
// It holds four SDK clients because the SDK only supports client-wide retry
// configuration, and because the SSH key client rewrites the base URL of the
// core client it is given:
//   - reads: retries, read limiter;
//   - SSH key reads: retries, read limiter, global endpoint (D-043);
//   - deletes: retries, no limiter (D-009);
//   - create: exactly one attempt, no limiter (REL-002, D-028).
//
// Printing a Client with any fmt verb never shows the API key (SEC-001).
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

// Format implements fmt.Formatter so that %v, %+v, %#v, %s and %q never
// render the API key (SEC-001, D-037).
func (c *Client) Format(f fmt.State, _ rune) {
	_, _ = io.WriteString(f, c.String())
}

// String implements fmt.Stringer.
func (c *Client) String() string { return "mgcclient.Client{apiKey: " + redactedText + "}" }

// GoString implements fmt.GoStringer.
func (c *Client) GoString() string { return c.String() }

// MarshalJSON keeps the client opaque in JSON logs.
func (c *Client) MarshalJSON() ([]byte, error) { return []byte(`"` + c.String() + `"`), nil }

// New builds a Client for the given region and API key. It performs no
// request; call CheckCredentials to validate the key (REQ-002).
func New(cfg Config) (*Client, error) {
	return newClient(cfg, options{})
}

// refuseRedirect stops at the first redirect and hands the 3xx response back,
// which the SDK turns into an error without retrying. The X-API-Key header is
// therefore never replayed to another host (SEC-001).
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

	// sshkeys.New rewrites the BaseURL of the core client it is given to the
	// global endpoint, so it gets a core client of its own.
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

// regionURL maps a region name to the SDK base URL constant (D-029).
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

// page is what paginate needs to know about one page.
type page struct {
	count int
	total int
	// ids are the item IDs of the page; listings that report a total and
	// pass IDs are checked for duplicates and for a unique count equal to the
	// total (D-044).
	ids []string
	// stop ends the listing early, for lookups that found their match.
	stop bool
}

// paginate reads pages of limit items until the listing is complete
// (D-044). It never returns successfully on a partial listing; each of these
// is ErrIncompleteListing:
//   - a short or empty page while total says more items exist;
//   - with requireTotal, a non-empty page with total 0 or absent (the
//     instance listing always reports it, FACT-A1);
//   - a total that changes between pages: items were created or deleted
//     during the listing, so offsets shifted and an item may have been
//     skipped;
//   - with IDs, a duplicate ID, or a unique ID count different from the
//     total at the end (for instance a server that ignores _offset);
//   - without a total, more than maxPagesWithoutTotal full pages.
//
// Without a total, a short or empty page ends the listing. A shift that
// leaves the total unchanged (one item deleted and another created between
// two pages) cannot be detected from the listing alone.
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

// ListInstances implements API. SDK: compute Instances().List, page by page
// with _limit=1000, so that each page goes through the read limiter.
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

// GetInstance implements API. SDK: compute Instances().Get.
func (c *Client) GetInstance(ctx context.Context, id string) (*Instance, error) {
	op := fmt.Sprintf("getting instance %s", id)
	inst, err := c.reads.Instances().Get(ctx, id, instanceExpand)
	if err != nil {
		return nil, c.wrap(op, err)
	}
	out := toInstance(inst)
	return &out, nil
}

// CreateInstance implements API. SDK: compute Instances().Create on a client
// configured with a single attempt (REL-002, D-028). The user data is
// redacted from any error body the API echoes back (SEC-002).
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

// minFragment is the shortest user data line whose presence drops an error
// message on create (SEC-002).
const minFragment = 8

// createRedaction returns the strict redaction applied to create errors:
// the API key, the encoded user data and its decoded content are redacted;
// an ExceptionModel message is then dropped when it still contains a trimmed
// user data line of minFragment or more characters, or shares any
// fragmentWindow-byte run with the encoded or decoded user data, which
// catches partial echoes (SEC-002).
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

// DeleteInstance implements API. SDK: compute Instances().Delete, which always
// sends delete_public_ip (FACT-A4).
func (c *Client) DeleteInstance(ctx context.Context, id string, deletePublicIP bool) error {
	if err := c.deletes.Instances().Delete(ctx, id, deletePublicIP); err != nil {
		return c.wrap(fmt.Sprintf("deleting instance %s", id), err)
	}
	return nil
}

// InitLogs implements API. SDK: compute Instances().InitLog.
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

// ListPublicIPs implements API. SDK: network PublicIPs().List (no pagination,
// Discovery D).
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

// DeletePublicIP implements API. SDK: network PublicIPs().Delete.
func (c *Client) DeletePublicIP(ctx context.Context, id string) error {
	if err := c.netDeletes.PublicIPs().Delete(ctx, id); err != nil {
		return c.wrap(fmt.Sprintf("deleting public ip %s", id), err)
	}
	return nil
}

// CheckCredentials implements API. SDK: compute Instances().List with
// _limit=1, the cheapest read that needs the virtual-machine.read scope.
func (c *Client) CheckCredentials(ctx context.Context) error {
	limit, offset := 1, 0
	if _, err := c.reads.Instances().List(ctx, compute.ListOptions{Limit: &limit, Offset: &offset}); err != nil {
		return c.wrap("validating credentials", err)
	}
	return nil
}

// MachineTypeExists implements API. SDK: compute InstanceTypes().List, page by
// page, stopping at the first exact match (the API has no name filter).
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

// ImageExists implements API. SDK: compute Images().List, then
// Images().ListCustom, page by page, stopping at the first exact match. The
// custom image "name" filter is not used: its semantics are undocumented,
// like the instance one (D-025).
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

// SSHKeyExists implements API. SDK: sshkeys Keys().List on the global
// endpoint (D-043), page by page, stopping at the first exact match. The
// endpoint reports no total. A 401 or 403 comes back as *APIError so that the
// caller can apply D-043.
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

// lookupError adds context to pagination errors raised by paginate itself;
// fetch errors are already wrapped.
func lookupError(op string, err error) error {
	if err != nil && errors.Is(err, ErrIncompleteListing) {
		return fmt.Errorf("%s: %w", op, err)
	}
	return err
}

// toCreateRequest builds the SDK request. It always sends network with an
// explicit associate_public_ip (D-030, FACT-B7) and never NetworkProfile.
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
		// The content is never put in an error or a log (SEC-002).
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

// toInstance converts an SDK instance.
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

// primaryInterface picks the interface carrying the VM addresses (REQ-007):
// an explicit primary:true first, then one without the primary key (the API
// default is true), then the first interface.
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

// toPublicIP converts an SDK public IP. Its timestamps have no zone and carry
// microseconds; the SDK type decodes both that and RFC 3339 (Discovery D).
// tenant_id is deliberately dropped (SEC-007).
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
