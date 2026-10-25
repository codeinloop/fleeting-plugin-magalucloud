//go:build integration

package magalucloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdkclient "github.com/MagaluCloud/mgc-sdk-go/client"
	"github.com/MagaluCloud/mgc-sdk-go/compute"
	"github.com/MagaluCloud/mgc-sdk-go/network"
	"github.com/MagaluCloud/mgc-sdk-go/sshkeys"
	"github.com/hashicorp/go-hclog"
	"golang.org/x/time/rate"
)

// m2Env is what an M2 test that calls the API works with.
type m2Env struct {
	cfg    m2Config
	raw    *m2RawLog
	stats  *m2HTTPStats
	sum    *m2Summary
	client *m2Client
	ledger *m2Ledger
}

// m2Setup checks the guards and opens the raw log, the ledger and the helper
// client of the configured region. The sanitized summary is printed when the
// test ends.
func m2Setup(t *testing.T) *m2Env {
	t.Helper()
	cfg := m2Require(t)
	raw := m2OpenRawLog(t, cfg)
	env := &m2Env{cfg: cfg, raw: raw, stats: newM2HTTPStats(), sum: &m2Summary{}}
	t.Cleanup(func() { m2PrintSummary(t, raw, env.sum, env.stats) })

	var err error
	if env.client, err = m2NewClient(os.Getenv(APIKeyEnv), cfg.Region, raw, env.stats); err != nil {
		t.Fatal(err)
	}
	if env.ledger, err = m2OpenLedger(cfg.Dir, cfg.Session, cfg.Region); err != nil {
		t.Fatal(err)
	}
	raw.Logger.Info("m2 setup", "session", cfg.Session, "region", cfg.Region, "machine_type", cfg.MachineType,
		"image", cfg.Image, "ssh_key_name", cfg.SSHKeyName, "cleanup_apply", cfg.CleanupApply)
	return env
}

// Helper client policy: the same retries as the plugin for reads and
// deletes, a single attempt for creates so that an ambiguous failure never
// creates a resource twice, and the plugin's read rate (5 per second, burst
// 10), because the tenant runs other workloads. It has no suspend or stop
// call.
const (
	m2HTTPTimeout      = 60 * time.Second
	m2ReadRate         = 5
	m2ReadBurst        = 10
	m2PageSize         = 50
	m2InstancePageSize = 1000
	m2MaxPages         = 200
	m2UserAgent        = "fleeting-plugin-magalucloud-m2-tests"
)

// m2InstanceExpand asks for labels (group membership) and network
// (addresses and primary port) on every VM read.
var m2InstanceExpand = []compute.InstanceExpand{"labels", compute.InstanceNetworkExpand}

// errM2EmptyResponse replaces a 204 answer to a GET or POST: SDK v1.21.1
// would dereference a nil result.
var errM2EmptyResponse = errors.New("magalu: empty response body")

// m2Client calls Magalu Cloud through mgc-sdk-go for what the tests need
// besides the plugin: preflight reads, the cleaner and test-only resources.
type m2Client struct {
	region     string
	vmReads    *compute.VirtualMachineClient
	vmDeletes  *compute.VirtualMachineClient
	netReads   *network.NetworkClient
	netDeletes *network.NetworkClient
	netCreates *network.NetworkClient
	keys       *sshkeys.SSHKeyClient
}

// String keeps the client opaque if it is ever printed.
func (c *m2Client) String() string { return "m2Client{" + c.region + "}" }

// m2RegionURL maps a region to its API base URL.
func m2RegionURL(region string) (sdkclient.MgcUrl, error) {
	switch region {
	case RegionBRSE1:
		return sdkclient.BrSe1, nil
	case RegionBRNE1:
		return sdkclient.BrNe1, nil
	default:
		return "", fmt.Errorf("unsupported region %q", region)
	}
}

// m2NewClient builds the helper client of region. It performs no request.
func m2NewClient(apiKey, region string, raw *m2RawLog, stats *m2HTTPStats) (*m2Client, error) {
	if apiKey == "" {
		return nil, errors.New("m2 client: empty API key")
	}
	base, err := m2RegionURL(region)
	if err != nil {
		return nil, err
	}
	httpClient := &http.Client{
		Timeout: m2HTTPTimeout,
		Transport: &m2Transport{
			next:    http.DefaultTransport,
			limiter: rate.NewLimiter(m2ReadRate, m2ReadBurst),
			stats:   stats,
			raw:     raw.Logger.Named("http." + region),
		},
		// Never replay the X-API-Key header to another host.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	core := func(attempts int) *sdkclient.CoreClient {
		return sdkclient.NewMgcClient(
			sdkclient.WithAPIKey(apiKey),
			sdkclient.WithBaseURL(base),
			sdkclient.WithLogger(raw.Slog.With("component", "mgc-sdk", "region", region)),
			sdkclient.WithHTTPClient(httpClient),
			sdkclient.WithUserAgent(m2UserAgent),
			sdkclient.WithRetryConfig(attempts, sdkclient.DefaultInitialInterval,
				sdkclient.DefaultMaxInterval, sdkclient.DefaultBackoffFactor),
		)
	}
	retrying, once := core(sdkclient.DefaultMaxAttempts), core(1)
	return &m2Client{
		region:     region,
		vmReads:    compute.New(retrying),
		vmDeletes:  compute.New(retrying),
		netReads:   network.New(retrying),
		netDeletes: network.New(retrying),
		netCreates: network.New(once),
		// sshkeys.New rewrites the base URL of its core client to the global
		// endpoint, so it gets a core client of its own.
		keys: sshkeys.New(core(sdkclient.DefaultMaxAttempts)),
	}, nil
}

// m2StatusKey carries, in a request context, where to store the HTTP status
// of the exchange.
type m2StatusKey struct{}

// m2WithStatus returns a context whose HTTP exchanges store their status
// code in the returned value, 0 until an answer arrives.
func m2WithStatus(ctx context.Context) (context.Context, *atomic.Int32) {
	status := new(atomic.Int32)
	return context.WithValue(ctx, m2StatusKey{}, status), status
}

// m2Transport rate-limits GETs, records every exchange in the raw log and
// the HTTP counts, and refuses empty 2xx bodies on GET and POST. Request
// headers, which carry the API key, are never logged.
type m2Transport struct {
	next    http.RoundTripper
	limiter *rate.Limiter
	stats   *m2HTTPStats
	raw     hclog.Logger
}

// RoundTrip implements http.RoundTripper.
func (tr *m2Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodGet {
		if err := tr.limiter.Wait(req.Context()); err != nil {
			return nil, err
		}
	}
	key := req.Method + " " + m2PathTemplate(req.URL.Path)
	start := time.Now()
	resp, err := tr.next.RoundTrip(req)
	elapsed := time.Since(start)
	if err != nil {
		tr.stats.transportFailure(key)
		tr.raw.Debug("no answer", "method", req.Method, "url", req.URL.String(), "elapsed", elapsed, "err", err)
		return nil, err
	}

	if status, ok := req.Context().Value(m2StatusKey{}).(*atomic.Int32); ok {
		status.Store(int32(resp.StatusCode))
	}
	names := make([]string, 0, len(resp.Header))
	args := []any{"method", req.Method, "url", req.URL.String(), "status", resp.StatusCode, "elapsed", elapsed}
	for name, values := range resp.Header {
		names = append(names, name)
		args = append(args, "header."+name, strings.Join(values, ","))
	}
	tr.stats.record(key, resp.StatusCode, elapsed, names)

	// Error bodies (404 shape, quota slugs) are worth keeping, but only in
	// the raw log. Success bodies are listings and stay out of it.
	if resp.StatusCode >= http.StatusMultipleChoices {
		body, rerr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(body))
		if rerr != nil {
			args = append(args, "body_error", rerr)
		}
		args = append(args, "body", string(body))
	}
	tr.raw.Debug("answer", args...)

	if resp.StatusCode == http.StatusNoContent && (req.Method == http.MethodGet || req.Method == http.MethodPost) {
		_ = resp.Body.Close()
		return nil, errM2EmptyResponse
	}
	return resp, nil
}

// m2APIError is a non-2xx answer reduced to what may be printed: the
// operation, the status code and the error slug. The body is only in the raw
// log.
type m2APIError struct {
	Op     string
	Status int
	Slug   string
}

func (e *m2APIError) Error() string {
	msg := fmt.Sprintf("%s: magalu api status %d", e.Op, e.Status)
	if e.Slug != "" {
		msg += fmt.Sprintf(", slug %q", e.Slug)
	}
	return msg
}

// m2Wrap turns an SDK error into an m2APIError when the API answered. The
// SDK HTTPError holds the response, whose request carries the API key, so it
// never stays in the chain.
func m2Wrap(op string, err error) error {
	if err == nil {
		return nil
	}
	var retryErr *sdkclient.RetryError
	if errors.As(err, &retryErr) && retryErr.LastError != nil {
		err = retryErr.LastError
	}
	var httpErr *sdkclient.HTTPError
	if errors.As(err, &httpErr) {
		var body struct {
			Slug string `json:"slug"`
		}
		_ = json.Unmarshal(httpErr.Body, &body)
		return &m2APIError{Op: op, Status: httpErr.StatusCode, Slug: body.Slug}
	}
	return fmt.Errorf("%s: %w", op, err)
}

// m2Status returns the HTTP status of err, or 0 when the API did not answer.
func m2Status(err error) int {
	var apiErr *m2APIError
	if errors.As(err, &apiErr) {
		return apiErr.Status
	}
	return 0
}

// m2IsNotFound reports an HTTP 404.
func m2IsNotFound(err error) bool { return m2Status(err) == http.StatusNotFound }

// m2Pages reads pages of limit items from offset 0 until a short page, the
// reported total or m2MaxPages pages. A listing cut short can only make the
// cleaner select less.
func m2Pages(limit int, fetch func(offset int) (count, total int, err error)) error {
	for n := range m2MaxPages {
		count, total, err := fetch(n * limit)
		if err != nil {
			return err
		}
		if count < limit || (total > 0 && n*limit+count >= total) {
			return nil
		}
	}
	return fmt.Errorf("listing did not end after %d pages", m2MaxPages)
}

// CheckCredentials is the cheapest authenticated read, as in the plugin.
func (c *m2Client) CheckCredentials(ctx context.Context) error {
	limit, offset := 1, 0
	_, err := c.vmReads.Instances().List(ctx, compute.ListOptions{Limit: &limit, Offset: &offset})
	return m2Wrap("validating the api key", err)
}

// ListInstances lists every VM of the tenant with labels and network.
func (c *m2Client) ListInstances(ctx context.Context) ([]compute.Instance, error) {
	var out []compute.Instance
	limit := m2InstancePageSize
	err := m2Pages(limit, func(offset int) (int, int, error) {
		resp, err := c.vmReads.Instances().List(ctx, compute.ListOptions{Limit: &limit, Offset: &offset, Expand: m2InstanceExpand})
		if err != nil {
			return 0, 0, m2Wrap("listing vms", err)
		}
		out = append(out, resp.Instances...)
		return len(resp.Instances), resp.Meta.Page.Total, nil
	})
	return out, err
}

// GetInstance reads one VM with labels and network.
func (c *m2Client) GetInstance(ctx context.Context, id string) (*compute.Instance, error) {
	inst, err := c.vmReads.Instances().Get(ctx, id, m2InstanceExpand)
	return inst, m2Wrap("getting vm "+id, err)
}

// DeleteInstance deletes a VM and always releases its public IP.
func (c *m2Client) DeleteInstance(ctx context.Context, id string) error {
	return m2Wrap("deleting vm "+id, c.vmDeletes.Instances().Delete(ctx, id, true))
}

// ListInstanceTypes lists the machine types of the region.
func (c *m2Client) ListInstanceTypes(ctx context.Context) ([]compute.InstanceType, error) {
	var out []compute.InstanceType
	limit := m2PageSize
	err := m2Pages(limit, func(offset int) (int, int, error) {
		resp, err := c.vmReads.InstanceTypes().List(ctx, compute.InstanceTypeListOptions{Limit: &limit, Offset: &offset})
		if err != nil {
			return 0, 0, m2Wrap("listing machine types", err)
		}
		out = append(out, resp.InstanceTypes...)
		return len(resp.InstanceTypes), resp.Meta.Page.Total, nil
	})
	return out, err
}

// ListImages lists the public images of the region.
func (c *m2Client) ListImages(ctx context.Context) ([]compute.Image, error) {
	var out []compute.Image
	limit := m2PageSize
	err := m2Pages(limit, func(offset int) (int, int, error) {
		resp, err := c.vmReads.Images().List(ctx, compute.ImageListOptions{Limit: &limit, Offset: &offset})
		if err != nil {
			return 0, 0, m2Wrap("listing images", err)
		}
		out = append(out, resp.Images...)
		return len(resp.Images), resp.Meta.Page.Total, nil
	})
	return out, err
}

// ListCustomImages lists the tenant's custom images.
func (c *m2Client) ListCustomImages(ctx context.Context) ([]compute.CustomImage, error) {
	var out []compute.CustomImage
	limit := m2PageSize
	err := m2Pages(limit, func(offset int) (int, int, error) {
		resp, err := c.vmReads.Images().ListCustom(ctx, compute.CustomImageListOptions{Limit: &limit, Offset: &offset})
		if err != nil {
			return 0, 0, m2Wrap("listing custom images", err)
		}
		out = append(out, resp.Images...)
		return len(resp.Images), resp.Meta.Page.Total, nil
	})
	return out, err
}

// DeleteCustomImage deletes a custom image.
func (c *m2Client) DeleteCustomImage(ctx context.Context, id string) error {
	return m2Wrap("deleting custom image "+id, c.vmDeletes.Images().DeleteCustom(ctx, id))
}

// ListSnapshots lists the tenant's VM snapshots.
func (c *m2Client) ListSnapshots(ctx context.Context) ([]compute.Snapshot, error) {
	var out []compute.Snapshot
	limit := m2PageSize
	err := m2Pages(limit, func(offset int) (int, int, error) {
		resp, err := c.vmReads.Snapshots().List(ctx, compute.SnapshotListOptions{Limit: &limit, Offset: &offset})
		if err != nil {
			return 0, 0, m2Wrap("listing snapshots", err)
		}
		out = append(out, resp.Snapshots...)
		return len(resp.Snapshots), resp.Meta.Page.Total, nil
	})
	return out, err
}

// DeleteSnapshot deletes a VM snapshot.
func (c *m2Client) DeleteSnapshot(ctx context.Context, id string) error {
	return m2Wrap("deleting snapshot "+id, c.vmDeletes.Snapshots().Delete(ctx, id))
}

// ListPublicIPs lists the tenant's public IPs (the endpoint is not paged).
func (c *m2Client) ListPublicIPs(ctx context.Context) ([]network.PublicIPResponse, error) {
	ips, err := c.netReads.PublicIPs().List(ctx)
	return ips, m2Wrap("listing public ips", err)
}

// DeletePublicIP deletes a public IP.
func (c *m2Client) DeletePublicIP(ctx context.Context, id string) error {
	return m2Wrap("deleting public ip "+id, c.netDeletes.PublicIPs().Delete(ctx, id))
}

// ListSecurityGroups lists the tenant's security groups (not paged).
func (c *m2Client) ListSecurityGroups(ctx context.Context) ([]network.SecurityGroupResponse, error) {
	sgs, err := c.netReads.SecurityGroups().List(ctx)
	return sgs, m2Wrap("listing security groups", err)
}

// ListSecurityGroupRules lists the rules of one security group.
func (c *m2Client) ListSecurityGroupRules(ctx context.Context, id string) ([]network.RuleResponse, error) {
	rules, err := c.netReads.Rules().List(ctx, id)
	return rules, m2Wrap("listing rules of security group "+id, err)
}

// DeleteSecurityGroup deletes a security group and its rules.
func (c *m2Client) DeleteSecurityGroup(ctx context.Context, id string) error {
	return m2Wrap("deleting security group "+id, c.netDeletes.SecurityGroups().Delete(ctx, id))
}

// ListSSHKeys lists the account's SSH keys on the global endpoint. The
// endpoint reports no total.
func (c *m2Client) ListSSHKeys(ctx context.Context) ([]sshkeys.SSHKey, error) {
	var out []sshkeys.SSHKey
	limit := m2PageSize
	err := m2Pages(limit, func(offset int) (int, int, error) {
		keys, err := c.keys.Keys().List(ctx, sshkeys.ListOptions{Limit: &limit, Offset: &offset})
		if err != nil {
			return 0, 0, m2Wrap("listing ssh keys", err)
		}
		out = append(out, keys...)
		return len(keys), 0, nil
	})
	return out, err
}

// m2Ambiguous reports whether a failed create may still have created the
// resource: no answer, a 5xx, or a 2xx the client could not use.
func m2Ambiguous(status int) bool {
	return status == 0 || status >= http.StatusInternalServerError ||
		(status >= http.StatusOK && status < http.StatusMultipleChoices)
}

// m2CreateRecorded runs one create attempt between two ledger lines: the
// intent (type and name) before the POST, and the ID once the API accepted
// it. Without the intent line nothing is sent. A crash or an ambiguous
// failure leaves the intent open, which the cleanup report counts.
func m2CreateRecorded(ctx context.Context, l *m2Ledger, typ, name string, create func(context.Context) (string, error)) (string, error) {
	if err := l.Intent(typ, name); err != nil {
		return "", fmt.Errorf("not creating %s %s: %w", typ, name, err)
	}
	ctx, status := m2WithStatus(ctx)
	id, err := create(ctx)
	code := int(status.Load())
	if err == nil && id == "" {
		err = fmt.Errorf("creating %s %s: the answer has no ID", typ, name)
	}
	if err != nil {
		if lerr := l.CreateFailed(typ, name, code, m2Ambiguous(code)); lerr != nil {
			err = errors.Join(err, lerr)
		}
		return "", err
	}
	return id, l.Created(typ, name, id, code)
}

// m2SSHSource parses the only address allowed to reach the VMs over SSH:
// one IPv4 address, as a.b.c.d or a.b.c.d/32.
func m2SSHSource(s string) (string, error) {
	if !strings.Contains(s, "/") {
		s += "/32"
	}
	p, err := netip.ParsePrefix(s)
	if err != nil {
		return "", errors.New("ssh source must be an IPv4 address or an IPv4 /32")
	}
	if !p.Addr().Is4() || p.Bits() != 32 {
		return "", errors.New("ssh source must be a single IPv4 address (/32)")
	}
	return p.String(), nil
}

// m2CreateSecurityGroup creates the m2t-sg security group with one ingress
// rule, TCP 22 from sshSource (an IPv4 /32), records it in the ledger and
// returns its ID. The cleaner deletes it through the ledger.
//
// API (mgc-sdk-go v1.21.1, network package; OpenAPI network.openapi.yaml of
// the Magalu CLI): SecurityGroups().Create is POST /v0/security_groups and
// Rules().Create is POST /v0/security_groups/{id}/rules, both with the
// network.write scope; the verification reads use network.read.
//
// The group is created with skip_default_rules, because the default rules
// are not documented and may allow inbound traffic. Without default rules a
// group also has no egress, so the VMs could not reach package mirrors or
// registries: two egress rules (IPv4 and IPv6, any protocol) are added back.
// The ingress rules are then read back and must be exactly the SSH one.
//
// No test creates VMs yet; the ones that do come in later items.
func m2CreateSecurityGroup(ctx context.Context, c *m2Client, l *m2Ledger, sshSource string) (string, error) {
	cidr, err := m2SSHSource(sshSource)
	if err != nil {
		return "", err
	}
	skipDefaults := true
	description := "M2 integration tests: SSH from one IPv4 address"
	id, err := m2CreateRecorded(ctx, l, m2TypeSecurityGroup, m2SecurityGroupName, func(ctx context.Context) (string, error) {
		id, err := c.netCreates.SecurityGroups().Create(ctx, network.SecurityGroupCreateRequest{
			Name:             m2SecurityGroupName,
			Description:      &description,
			SkipDefaultRules: &skipDefaults,
		})
		return id, m2Wrap("creating security group "+m2SecurityGroupName, err)
	})
	if err != nil {
		return "", err
	}

	rules := []network.RuleCreateRequest{
		{
			Direction:      m2Ptr("ingress"),
			EtherType:      "IPv4",
			Protocol:       m2Ptr("tcp"),
			PortRangeMin:   m2Ptr(22),
			PortRangeMax:   m2Ptr(22),
			RemoteIPPrefix: &cidr,
			Description:    m2Ptr("M2: SSH from the test machine"),
		},
		{Direction: m2Ptr("egress"), EtherType: "IPv4", Description: m2Ptr("M2: all egress")},
		{Direction: m2Ptr("egress"), EtherType: "IPv6", Description: m2Ptr("M2: all egress")},
	}
	for _, r := range rules {
		if _, err := c.netCreates.Rules().Create(ctx, id, r); err != nil {
			return id, m2Wrap(fmt.Sprintf("creating %s rule of security group %s", *r.Direction, id), err)
		}
	}

	got, err := c.ListSecurityGroupRules(ctx, id)
	if err != nil {
		return id, err
	}
	ingress := slices.DeleteFunc(got, func(r network.RuleResponse) bool { return m2Deref(r.Direction) != "ingress" })
	if len(ingress) != 1 || m2Deref(ingress[0].Protocol) != "tcp" ||
		m2Deref(ingress[0].PortRangeMin) != 22 || m2Deref(ingress[0].PortRangeMax) != 22 ||
		m2Deref(ingress[0].RemoteIPPrefix) != cidr {
		return id, fmt.Errorf("security group %s has %d ingress rules, want only TCP 22 from the given /32", id, len(ingress))
	}
	return id, nil
}

func m2Ptr[T any](v T) *T { return &v }

func m2Deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}
