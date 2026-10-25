//go:build integration

package magalucloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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
	// transport carries every request of the helper clients: the real
	// network, or a fake tenant.
	transport http.RoundTripper
	// halt is raised by the watchdog; the ledger shares it.
	halt *m2Halt
	// claimed is set by m2ClaimSession: only then may a session cleanup be
	// armed.
	claimed bool
}

// m2Setup checks the guards and opens the raw log, the ledger and the helper
// client of the configured region, on the real network. The sanitized
// summary is printed when the test ends.
func m2Setup(t *testing.T) *m2Env {
	t.Helper()
	cfg := m2Require(t)
	if err := m2CheckRealTransport(http.DefaultTransport); err != nil {
		t.Fatal(err)
	}
	return m2NewEnv(t, cfg, os.Getenv(APIKeyEnv), http.DefaultTransport)
}

// m2CheckRealTransport refuses a fake tenant where the real network is
// expected: a run against it would report fake findings as real ones.
func m2CheckRealTransport(rt http.RoundTripper) error {
	if _, fake := rt.(*m2Fake); fake {
		return errors.New("http.DefaultTransport is the fake tenant: refusing to run a real M2 test against it")
	}
	return nil
}

// m2NewEnv builds the environment of a test from its configuration and key.
// Every helper request goes through transport.
func m2NewEnv(t *testing.T, cfg m2Config, apiKey string, transport http.RoundTripper) *m2Env {
	t.Helper()
	raw := m2OpenRawLog(t, cfg)
	env := &m2Env{cfg: cfg, raw: raw, stats: newM2HTTPStats(), sum: &m2Summary{}, halt: newM2Halt(), transport: transport}
	t.Cleanup(func() { m2PrintSummary(t, raw, env.sum, env.stats) })

	var err error
	if env.client, err = m2NewClient(apiKey, cfg.Region, transport, raw, env.stats); err != nil {
		m2Fatalf(t, "%v", err)
	}
	if env.ledger, err = m2OpenLedger(cfg.Dir, cfg.Session, cfg.Region); err != nil {
		m2Fatalf(t, "%v", err)
	}
	env.ledger.halt = env.halt
	raw.Logger.Info("m2 setup", "session", cfg.Session, "region", cfg.Region, "machine_type", cfg.MachineType,
		"image", cfg.Image, "ssh_key_name", cfg.SSHKeyName, "cleanup_apply", cfg.CleanupApply)
	return env
}

// m2ClaimSession makes this run the only one using its session, before any
// cleanup is armed: the session cleanup deletes without asking, so a second
// run sharing the session would delete the first run's resources.
//
// The claim is a lock file created with O_EXCL and never removed, so a
// session ID is never reused, even after a crash. Then the tenant must have
// nothing of the session: no VM carrying its group label or named like its
// group, no security group or snapshot under its names. A listing that fails
// proves nothing, so it fails the claim too.
func m2ClaimSession(ctx context.Context, env *m2Env) error {
	cfg := env.cfg
	if cfg.Session == "" {
		return errors.New("no session to claim")
	}
	if err := os.MkdirAll(cfg.Dir, 0o700); err != nil {
		return fmt.Errorf("creating the M2 directory: %w", err)
	}
	lock, err := os.OpenFile(filepath.Join(cfg.Dir, "session-"+cfg.Session+".lock"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("session %s was already used by another run: leave M2_SESSION unset or pick a new one", cfg.Session)
	}
	if err != nil {
		return fmt.Errorf("claiming session %s: %w", cfg.Session, err)
	}
	_, werr := lock.WriteString(time.Now().UTC().Format(time.RFC3339) + "\n")
	if cerr := lock.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return fmt.Errorf("claiming session %s: %w", cfg.Session, werr)
	}
	if _, err := os.Stat(cfg.LedgerPath()); err == nil {
		return fmt.Errorf("session %s already has a ledger: another run used it", cfg.Session)
	}

	found, err := m2SessionFootprint(ctx, env.client, cfg.Session)
	if err != nil {
		return fmt.Errorf("checking that the tenant has nothing of session %s: %w", cfg.Session, err)
	}
	if found > 0 {
		return fmt.Errorf("the tenant already has %d resources of session %s: another run uses it", found, cfg.Session)
	}
	env.claimed = true
	return nil
}

// m2SessionFootprint counts the tenant's resources that belong to session:
// VMs with its group label or named m2t-<session>-*, and its security group
// and snapshot by name.
func m2SessionFootprint(ctx context.Context, c *m2Client, session string) (int, error) {
	label, prefix := m2SessionGroupLabel(session), m2Prefix+session+"-"
	n := 0
	vms, err := c.ListInstances(ctx)
	if err != nil {
		return 0, err
	}
	for i := range vms {
		if strings.HasPrefix(m2Deref(vms[i].Name), prefix) || slices.Contains(m2Deref(vms[i].Labels), label) {
			n++
		}
	}
	sgs, err := c.ListSecurityGroups(ctx)
	if err != nil {
		return 0, err
	}
	for _, sg := range sgs {
		if m2Deref(sg.Name) == m2Prefix+"sg-"+session {
			n++
		}
	}
	snaps, err := c.ListSnapshots(ctx)
	if err != nil {
		return 0, err
	}
	for _, s := range snaps {
		if s.Name == m2Prefix+"snap-"+session {
			n++
		}
	}
	return n, nil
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

// m2ReadLimit is the helper's read rate; tests against the fake tenant lift
// it.
var m2ReadLimit = rate.Limit(m2ReadRate)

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
	vmCreates  *compute.VirtualMachineClient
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

// m2NewClient builds the helper client of region on transport, given
// explicitly so that a test can never pick up whatever http.DefaultTransport
// holds at the time. It performs no request.
func m2NewClient(apiKey, region string, transport http.RoundTripper, raw *m2RawLog, stats *m2HTTPStats) (*m2Client, error) {
	if apiKey == "" {
		return nil, errors.New("m2 client: empty API key")
	}
	if transport == nil {
		return nil, errors.New("m2 client: no transport")
	}
	base, err := m2RegionURL(region)
	if err != nil {
		return nil, err
	}
	httpClient := &http.Client{
		Timeout: m2HTTPTimeout,
		Transport: &m2Transport{
			next:    transport,
			limiter: rate.NewLimiter(m2ReadLimit, m2ReadBurst),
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
		vmCreates:  compute.New(once),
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

// m2BodyKey carries, in a request context, a sink for the raw body of a
// successful answer.
type m2BodyKey struct{}

// m2Body is the raw body of the last successful answer of a request made
// with m2WithBody. It holds tenant data: it is parsed, never printed.
type m2Body struct {
	mu sync.Mutex
	b  []byte
}

// Bytes returns the captured body.
func (s *m2Body) Bytes() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b
}

// m2WithBody returns a context whose successful answers leave their raw body
// in the returned sink, for the fields the SDK reinterprets (a timestamp
// without zone, a null against an absent key).
func m2WithBody(ctx context.Context) (context.Context, *m2Body) {
	sink := &m2Body{}
	return context.WithValue(ctx, m2BodyKey{}, sink), sink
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
	if date, err := http.ParseTime(resp.Header.Get("Date")); err == nil {
		tr.stats.noteServerDate(date)
	}
	if sink, ok := req.Context().Value(m2BodyKey{}).(*m2Body); ok &&
		resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			return nil, err
		}
		resp.Body = io.NopCloser(bytes.NewReader(body))
		sink.mu.Lock()
		sink.b = body
		sink.mu.Unlock()
	}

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

// DeleteInstanceKeepingPublicIP deletes a VM with delete_public_ip=false, so
// that its public IP is left behind. Only the leaked-IP test calls it, on
// purpose; everything else releases the IP with the VM.
func (c *m2Client) DeleteInstanceKeepingPublicIP(ctx context.Context, id string) error {
	return m2Wrap("deleting vm "+id+" keeping its public ip", c.vmDeletes.Instances().Delete(ctx, id, false))
}

// ListInstancesNamed lists the VMs that the API's own name filter returns,
// one page of up to 1000.
func (c *m2Client) ListInstancesNamed(ctx context.Context, name string) ([]compute.Instance, error) {
	limit, offset := m2InstancePageSize, 0
	resp, err := c.vmReads.Instances().List(ctx, compute.ListOptions{Limit: &limit, Offset: &offset, Name: &name})
	if err != nil {
		return nil, m2Wrap("listing vms by name", err)
	}
	return resp.Instances, nil
}

// GetSnapshot reads one VM snapshot.
func (c *m2Client) GetSnapshot(ctx context.Context, id string) (*compute.Snapshot, error) {
	snap, err := c.vmReads.Snapshots().Get(ctx, id, nil)
	return snap, m2Wrap("getting snapshot "+id, err)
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

// GetPublicIP reads one public IP.
func (c *m2Client) GetPublicIP(ctx context.Context, id string) (*network.PublicIPResponse, error) {
	ip, err := c.netReads.PublicIPs().Get(ctx, id)
	return ip, m2Wrap("getting public ip "+id, err)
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

// m2ResolveEvery and m2ResolveFor pace the search by name after an
// ambiguous create, since a resource may be listed late. Unit tests shorten
// them.
var (
	m2ResolveEvery = 10 * time.Second
	m2ResolveFor   = time.Minute
)

// m2CreateRecorded runs one create attempt between two ledger lines: the
// intent (type and name) before the POST, and the ID once the API accepted
// it. Without the intent line nothing is sent, and once the watchdog has
// fired no intent is accepted.
//
// After an ambiguous failure the resource may exist anyway: c, when given,
// looks it up by its exact name, which is unique within a claimed session,
// and records the ID it finds. Otherwise the intent stays open, which the
// cleanup report lists by type and name.
//
// The ID is returned whenever the API gave one, even if its ledger line
// could not be written; the ledger then keeps it in memory for this
// process's cleanup.
func m2CreateRecorded(ctx context.Context, c *m2Client, l *m2Ledger, typ, name string, create func(context.Context) (string, error)) (string, error) {
	if err := l.Intent(typ, name); err != nil {
		return "", fmt.Errorf("not creating %s %s: %w", typ, name, err)
	}
	sctx, status := m2WithStatus(ctx)
	id, err := create(sctx)
	code := int(status.Load())
	if err == nil && id == "" {
		err = fmt.Errorf("creating %s %s: the answer has no ID", typ, name)
	}
	if err == nil {
		return id, l.Created(typ, name, id, code)
	}

	ambiguous := m2Ambiguous(code)
	if ambiguous && c != nil {
		if found, ferr := m2ResolveByName(ctx, c, typ, name); ferr == nil && found != "" {
			return found, l.Resolved(typ, name, found, code)
		}
	}
	if lerr := l.CreateFailed(typ, name, code, ambiguous); lerr != nil {
		err = errors.Join(err, lerr)
	}
	return "", err
}

// m2ResolveByName looks for the one resource of typ named exactly name,
// polling for a while. It returns "" when there is none, and an error when
// there are several, which it never picks from.
func m2ResolveByName(ctx context.Context, c *m2Client, typ, name string) (string, error) {
	deadline := time.Now().Add(m2ResolveFor)
	for {
		ids, err := m2IDsNamed(ctx, c, typ, name)
		switch {
		case err == nil && len(ids) == 1:
			return ids[0], nil
		case len(ids) > 1:
			return "", fmt.Errorf("%d resources of type %s are named %s", len(ids), typ, name)
		}
		if time.Now().After(deadline) {
			return "", err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(m2ResolveEvery):
		}
	}
}

// m2IDsNamed lists the IDs of the resources of typ named exactly name.
func m2IDsNamed(ctx context.Context, c *m2Client, typ, name string) ([]string, error) {
	var ids []string
	switch typ {
	case m2TypeVM:
		vms, err := c.ListInstances(ctx)
		if err != nil {
			return nil, err
		}
		for i := range vms {
			if m2Deref(vms[i].Name) == name {
				ids = append(ids, vms[i].ID)
			}
		}
	case m2TypeSnapshot:
		snaps, err := c.ListSnapshots(ctx)
		if err != nil {
			return nil, err
		}
		for _, s := range snaps {
			if s.Name == name {
				ids = append(ids, s.ID)
			}
		}
	case m2TypeImage:
		imgs, err := c.ListCustomImages(ctx)
		if err != nil {
			return nil, err
		}
		for _, img := range imgs {
			if img.Name == name {
				ids = append(ids, img.ID)
			}
		}
	case m2TypeSecurityGroup:
		sgs, err := c.ListSecurityGroups(ctx)
		if err != nil {
			return nil, err
		}
		for _, sg := range sgs {
			if m2Deref(sg.Name) == name {
				ids = append(ids, m2Deref(sg.ID))
			}
		}
	default:
		return nil, fmt.Errorf("no lookup by name for type %q", typ)
	}
	return ids, nil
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

// m2CreateSecurityGroup creates the security group name, records it in the
// ledger and returns its ID. With an sshSource (an IPv4 /32) its only
// ingress rule is TCP 22 from there; with "" it has no ingress rule at all.
// The cleaner deletes it through the ledger.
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
// The ingress rules are then read back and must be exactly the requested
// ones.
func m2CreateSecurityGroup(ctx context.Context, c *m2Client, l *m2Ledger, name, sshSource string) (string, error) {
	if !strings.HasPrefix(name, m2Prefix) {
		return "", fmt.Errorf("security group name %q must start with %s", name, m2Prefix)
	}
	var cidr string
	if sshSource != "" {
		var err error
		if cidr, err = m2SSHSource(sshSource); err != nil {
			return "", err
		}
	}
	skipDefaults := true
	description := "M2 integration tests"
	id, err := m2CreateRecorded(ctx, c, l, m2TypeSecurityGroup, name, func(ctx context.Context) (string, error) {
		id, err := c.netCreates.SecurityGroups().Create(ctx, network.SecurityGroupCreateRequest{
			Name:             name,
			Description:      &description,
			SkipDefaultRules: &skipDefaults,
		})
		return id, m2Wrap("creating security group "+name, err)
	})
	if err != nil {
		// The ID, if any, still goes back: the caller deletes it.
		return id, err
	}

	rules := []network.RuleCreateRequest{
		{Direction: m2Ptr("egress"), EtherType: "IPv4", Description: m2Ptr("M2: all egress")},
		{Direction: m2Ptr("egress"), EtherType: "IPv6", Description: m2Ptr("M2: all egress")},
	}
	if cidr != "" {
		rules = append(rules, network.RuleCreateRequest{
			Direction:      m2Ptr("ingress"),
			EtherType:      "IPv4",
			Protocol:       m2Ptr("tcp"),
			PortRangeMin:   m2Ptr(22),
			PortRangeMax:   m2Ptr(22),
			RemoteIPPrefix: &cidr,
			Description:    m2Ptr("M2: SSH from the test machine"),
		})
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
	switch {
	case cidr == "" && len(ingress) != 0:
		return id, fmt.Errorf("security group %s has %d ingress rules, want none", id, len(ingress))
	case cidr != "" && (len(ingress) != 1 || m2Deref(ingress[0].Protocol) != "tcp" ||
		m2Deref(ingress[0].PortRangeMin) != 22 || m2Deref(ingress[0].PortRangeMax) != 22 ||
		m2Deref(ingress[0].RemoteIPPrefix) != cidr):
		return id, fmt.Errorf("security group %s has %d ingress rules, want only TCP 22 from the given /32", id, len(ingress))
	}
	return id, nil
}

// m2VMSpec is a VM the helper creates itself: a decoy, never through the
// plugin. It has no public IP.
type m2VMSpec struct {
	Name            string
	Labels          []string
	SecurityGroupID string
}

// m2CreateVM creates a VM from the session's machine type, image and SSH key
// in one attempt, between its ledger lines, and returns its ID.
func m2CreateVM(ctx context.Context, env *m2Env, spec m2VMSpec) (string, error) {
	if !strings.HasPrefix(spec.Name, m2Prefix) {
		return "", fmt.Errorf("vm name %q must start with %s", spec.Name, m2Prefix)
	}
	cfg := env.cfg
	return m2CreateRecorded(ctx, env.client, env.ledger, m2TypeVM, spec.Name, func(ctx context.Context) (string, error) {
		req := compute.CreateRequest{
			Name:        spec.Name,
			MachineType: compute.IDOrName{Name: m2Ptr(cfg.MachineType)},
			Image:       compute.IDOrName{Name: m2Ptr(cfg.Image)},
			SshKeyName:  m2Ptr(cfg.SSHKeyName),
			Network:     m2PrivateNetwork(spec.SecurityGroupID),
		}
		if len(spec.Labels) > 0 {
			req.Labels = m2Ptr(slices.Clone(spec.Labels))
		}
		id, err := env.client.vmCreates.Instances().Create(ctx, req)
		return id, m2Wrap("creating vm "+spec.Name, err)
	})
}

// m2PrivateNetwork is the network of a helper VM: no public IP, always said
// explicitly because the API defaults to one, and the given security group.
func m2PrivateNetwork(securityGroupID string) *compute.CreateParametersNetwork {
	n := &compute.CreateParametersNetwork{AssociatePublicIp: m2Ptr(false)}
	if securityGroupID != "" {
		n.Interface = &compute.CreateParametersNetworkInterface{
			SecurityGroups: &[]compute.CreateParametersNetworkInterfaceWithID{{ID: securityGroupID}},
		}
	}
	return n
}

// m2CreateSnapshot snapshots a VM in one attempt, between its ledger lines.
func m2CreateSnapshot(ctx context.Context, env *m2Env, name, vmID string) (string, error) {
	if !strings.HasPrefix(name, m2Prefix) {
		return "", fmt.Errorf("snapshot name %q must start with %s", name, m2Prefix)
	}
	return m2CreateRecorded(ctx, env.client, env.ledger, m2TypeSnapshot, name, func(ctx context.Context) (string, error) {
		id, err := env.client.vmCreates.Snapshots().Create(ctx, compute.CreateSnapshotRequest{
			Name:     name,
			Instance: compute.IDOrName{ID: m2Ptr(vmID)},
		})
		return id, m2Wrap("creating snapshot "+name, err)
	})
}

// m2RestoreSnapshot creates the VM name from a snapshot in one attempt,
// between its ledger lines. The restore request has no labels field.
func m2RestoreSnapshot(ctx context.Context, env *m2Env, snapshotID, name, securityGroupID string) (string, error) {
	if !strings.HasPrefix(name, m2Prefix) {
		return "", fmt.Errorf("vm name %q must start with %s", name, m2Prefix)
	}
	cfg := env.cfg
	return m2CreateRecorded(ctx, env.client, env.ledger, m2TypeVM, name, func(ctx context.Context) (string, error) {
		id, err := env.client.vmCreates.Snapshots().Restore(ctx, snapshotID, compute.RestoreSnapshotRequest{
			Name:        name,
			MachineType: compute.IDOrName{Name: m2Ptr(cfg.MachineType)},
			SSHKeyName:  m2Ptr(cfg.SSHKeyName),
			Network:     m2PrivateNetwork(securityGroupID),
		})
		return id, m2Wrap("restoring snapshot "+snapshotID+" as "+name, err)
	})
}

func m2Ptr[T any](v T) *T { return &v }

func m2Deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}
