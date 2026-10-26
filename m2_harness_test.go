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
	"maps"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MagaluCloud/mgc-sdk-go/compute"
	"github.com/hashicorp/go-hclog"
	"gitlab.com/gitlab-org/fleeting/fleeting"
	"gitlab.com/gitlab-org/fleeting/fleeting/integration"
	"gitlab.com/gitlab-org/fleeting/fleeting/plugin"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
)

const (
	m2T11MaxVMs = 3

	m2T11SetupWait = 5 * time.Minute

	m2T11HarnessWait    = 30 * time.Minute
	m2T11ConnectTimeout = 10 * time.Minute
	m2T11ObserveEvery   = 5 * time.Second

	m2T11GoneWait = 5 * time.Minute
	m2T11IPWait   = 5 * time.Minute
	m2T11SGWait   = 5 * time.Minute
	m2T11Margin   = 15 * time.Minute
)

const m2T11WorstCase = m2T11SetupWait + m2T11HarnessWait + m2T11GoneWait + m2T11IPWait + m2T11SGWait

const m2T11VMLifetime = m2T11WorstCase + m2WatchdogMargin/2

var (
	m2T11Need        = m2T11WorstCase + m2T11Margin
	m2T11ArmFor      = m2T11WorstCase + m2WatchdogMargin
	m2T11ObserveFor  = m2T11ObserveEvery
	m2T11GoneFor     = m2T11GoneWait
	m2T11IPFor       = m2T11IPWait
	m2T11SGFor       = m2T11SGWait
	m2T11SGPoll      = 15 * time.Second
	m2T11SkipExecute = false
	m2T11Harness     = m2T11Official
)

const (
	m2ServePluginEnv = "M2_T11_SERVE_PLUGIN"

	m2HaltFileEnv = "M2_T11_HALT_FILE"

	m2CreateCapEnv = "M2_T11_CREATE_CAP"

	m2FakeURLEnv = "M2_T11_FAKE_URL"

	m2ForwardedHostHeader = "X-M2-Forwarded-Host"
)

const m2GuardRefusal = "m2 create guard: refusing a VM create: "

func init() {
	if os.Getenv(m2ServePluginEnv) == "1" {
		m2ServePlugin(os.Getenv)
		os.Exit(0)
	}
}

func m2ServePlugin(getenv func(string) string) {
	http.DefaultTransport = m2GuardFromEnv(getenv, http.DefaultTransport)
	plugin.Main(&InstanceGroup{}, Version)
}

type m2CreateGuard struct {
	next   http.RoundTripper
	halted func() bool
	limit  int
	mu     sync.Mutex
	sent   int
}

func (g *m2CreateGuard) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/compute/v1/instances") {
		g.mu.Lock()
		var why string
		switch {
		case g.halted():
			why = "the watchdog fired"
		case g.sent >= g.limit:
			why = fmt.Sprintf("the cap of %d creates was reached", g.limit)
		default:
			g.sent++
		}
		g.mu.Unlock()
		if why != "" {
			if r.Body != nil {
				_ = r.Body.Close()
			}
			return nil, errors.New(m2GuardRefusal + why)
		}
	}
	return g.next.RoundTrip(r)
}

func m2GuardFromEnv(getenv func(string) string, network http.RoundTripper) *m2CreateGuard {
	next := network
	if raw := getenv(m2FakeURLEnv); raw != "" {
		next = m2NewForwarder(raw, network)
	}
	limit, err := strconv.Atoi(getenv(m2CreateCapEnv))
	if err != nil || limit < 0 {
		limit = 0
	}
	halt := getenv(m2HaltFileEnv)
	return &m2CreateGuard{next: next, limit: limit, halted: func() bool {
		if halt == "" {
			return true
		}
		_, err := os.Stat(halt)
		return !errors.Is(err, fs.ErrNotExist)
	}}
}

type m2Forwarder struct {
	base *url.URL
	next http.RoundTripper
	err  error
}

func m2NewForwarder(raw string, next http.RoundTripper) *m2Forwarder {
	u, err := url.Parse(raw)
	if err == nil {
		addr, perr := netip.ParseAddr(u.Hostname())
		if u.Scheme != "http" || perr != nil || !addr.IsLoopback() {
			err = errors.New("the fake tenant must be served on a loopback http address")
		}
	}
	return &m2Forwarder{base: u, next: next, err: err}
}

func (f *m2Forwarder) RoundTrip(r *http.Request) (*http.Response, error) {
	if f.err != nil {
		return nil, f.err
	}
	out := r.Clone(r.Context())
	out.Header.Set(m2ForwardedHostHeader, r.URL.Host)
	out.URL.Scheme, out.URL.Host, out.Host = f.base.Scheme, f.base.Host, ""
	return f.next.RoundTrip(out)
}

func m2ServeFake(t *testing.T, f *m2Fake) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		out := r.Clone(r.Context())
		out.URL.Scheme, out.URL.Host = "https", r.Header.Get(m2ForwardedHostHeader)
		out.Host, out.RequestURI = out.URL.Host, ""
		resp, err := f.RoundTrip(out)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		maps.Copy(w.Header(), resp.Header)
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

var m2NotPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
}

func m2PublicSSHSource(s string) (string, error) {
	if s == "" {
		return "", errors.New("M2_SSH_SOURCE_IP is empty: set it to the public IPv4 address of this machine, the only source the VMs accept SSH from")
	}
	cidr, err := m2SSHSource(s)
	if err != nil {
		return "", fmt.Errorf("M2_SSH_SOURCE_IP: %w", err)
	}
	a := netip.MustParsePrefix(cidr).Addr()
	if a.IsPrivate() || a.IsLoopback() || a.IsLinkLocalUnicast() || a.IsMulticast() || a.IsUnspecified() ||
		slices.ContainsFunc(m2NotPublic, func(p netip.Prefix) bool { return p.Contains(a) }) {
		return "", errors.New("M2_SSH_SOURCE_IP must be a public IPv4 address")
	}
	return cidr, nil
}

const m2MaxKeySize = 64 << 10

func m2ReadPrivateKey(path string) ([]byte, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("M2_SSH_KEY_PATH: %w", err)
	}
	if !fi.Mode().IsRegular() || fi.Size() == 0 || fi.Size() > m2MaxKeySize {
		return nil, errors.New("M2_SSH_KEY_PATH must name a private key file of at most 64 KiB")
	}
	key, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("M2_SSH_KEY_PATH: %w", err)
	}
	if !bytes.Contains(key, []byte("PRIVATE KEY-----")) {
		return nil, errors.New("M2_SSH_KEY_PATH does not hold a PEM private key")
	}
	return key, nil
}

func TestM2_T11_OfficialHarness(t *testing.T) {
	m2RunT11(t, m2Setup(t))
}

type m2T11 struct {
	env   *m2Env
	group string

	source string
	key    []byte
	sgName string
	sgID   string

	plugin, haltFile string

	hlog     *m2LogBuffer
	hlogMark int

	mu sync.Mutex

	vms map[string]*m2T11VM
	ips map[string]string

	listed int

	observeErrs, exposed, unchecked int

	harnessPassed bool
	harnessTook   time.Duration
	vmsLeft       int
	ipsLeft       int
	vmsGone       bool
	ipsGone       bool
	sgGone        bool
}

type m2T11VM struct {
	Name string

	UUID   bool
	Detail string

	FromLog, FromListing, APITime bool
	Gone                          bool
}

func m2RunT11(t *testing.T, env *m2Env) {
	deadline, hasDeadline := t.Deadline()
	if err := m2CheckDeadline(time.Now(), deadline, hasDeadline, m2T11Need, "T11"); err != nil {
		t.Fatal(err)
	}
	if env.cfg.MachineType != m2DefaultMachineType {
		t.Fatalf("T11 runs only with M2_MACHINE_TYPE %s, which its cost is priced for", m2DefaultMachineType)
	}
	if env.cfg.SSHKeyName == "" {
		t.Fatal("M2_SSH_KEY_NAME is empty: set it to the name of the SSH key registered in the console")
	}
	source, err := m2PublicSSHSource(env.cfg.SSHSourceIP)
	if err != nil {
		t.Fatal(err)
	}
	key, err := m2ReadPrivateKey(env.cfg.SSHKeyPath)
	if err != nil {
		m2Fatalf(t, "%v", err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("finding this test binary, the plugin process: %v", err)
	}
	r := &m2T11{env: env, group: env.cfg.GroupName(), source: source, key: key,
		sgName: m2Prefix + "sg-" + env.cfg.Session, plugin: exe, haltFile: filepath.Join(t.TempDir(), "halt"),
		hlog: &m2LogBuffer{}, vms: map[string]*m2T11VM{}, ips: map[string]string{}}
	ctx, cancel := context.WithTimeout(t.Context(), m2T11SetupWait)
	err = m2ClaimSession(ctx, env)
	cancel()
	if err != nil {
		m2Fatalf(t, "claiming the session, nothing armed or created: %v", err)
	}

	env.halt.OnRaise(func() {
		if err := os.WriteFile(r.haltFile, nil, 0o600); err != nil {
			m2Stderrf("T11: writing the halt file, the plugin process may still create: %v", err)
		}
	})
	t.Setenv(m2ServePluginEnv, "1")
	t.Setenv(m2HaltFileEnv, r.haltFile)
	t.Setenv(m2CreateCapEnv, strconv.Itoa(m2T11MaxVMs))
	fakeURL := ""
	if f, ok := env.transport.(*m2Fake); ok {
		fakeURL = m2ServeFake(t, f)
	}
	t.Setenv(m2FakeURLEnv, fakeURL)

	t.Cleanup(func() { r.reportUsage(t) })
	armBy := time.Now().Add(m2T11ArmFor)
	if hasDeadline && deadline.Before(armBy) {
		armBy = deadline
	}
	m2ArmCleanupUntil(t, env, armBy, true)
	env.sum.Addf("T11 worst case: %d VMs with a public IP, each living at most %s: R$ %.4f at the BV1-1-10 price; public IPs not priced",
		m2T11MaxVMs, m2T11VMLifetime, m2WorstVMCost(m2T11MaxVMs, m2T11VMLifetime))

	if t.Run("Setup", r.setup) {
		r.run(t)
	}
	if r.sgID != "" {
		t.Run("Teardown", r.teardown)
	}
	r.report(t)
}

func (r *m2T11) setup(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), m2T11SetupWait)
	defer cancel()
	id, err := m2CreateSecurityGroup(ctx, r.env.client, r.env.ledger, r.sgName, r.source)
	r.sgID = id
	if err != nil {
		m2Fatalf(t, "creating the session security group: %v", err)
	}
	r.env.sum.Addf("T11 session security group: created, its only ingress TCP 22 from the M2_SSH_SOURCE_IP /32")
}

func (r *m2T11) run(t *testing.T) {
	if err := r.env.ledger.PluginCreate(r.group, m2T11MaxVMs); err != nil {
		m2Errorf(t, "T11 recording the plugin creates, the harness is not run: %v", err)
		return
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			r.observe(ctx)
			select {
			case <-ctx.Done():
				return
			case <-time.After(m2T11ObserveFor):
			}
		}
	}()
	start := time.Now()
	r.harnessPassed = t.Run("Harness", r.harness)
	r.harnessTook = time.Since(start)
	stop()
	<-done
	t.Run("After", r.after)
}

func (r *m2T11) harness(t *testing.T) {
	out := io.MultiWriter(r.env.raw.Writer, r.hlog)
	prevOut, prevDefault := hclog.DefaultOutput, hclog.Default()
	hclog.DefaultOutput = out
	hclog.SetDefault(hclog.New(&hclog.LoggerOptions{Name: "fleeting", Output: out, Level: hclog.Trace}))
	defer func() {
		hclog.DefaultOutput = prevOut
		hclog.SetDefault(prevDefault)
	}()
	m2T11Harness(t, r)
}

func (r *m2T11) pluginConfig() map[string]any {
	pc := m2PluginConfig(r.env.cfg, r.group, m2T11MaxVMs, true)
	pc["security_group_ids"] = []string{r.sgID}
	pc["creation_timeout"] = m2CreationTimeout
	return pc
}

func m2T11Official(t *testing.T, r *m2T11) {
	integration.TestProvisioning(t, r.plugin, integration.Config{
		PluginConfig: r.pluginConfig(),
		ConnectorConfig: provider.ConnectorConfig{
			Username:             r.env.cfg.Username,
			Key:                  r.key,
			UseStaticCredentials: true,
			Timeout:              m2T11ConnectTimeout,
		},
		MaxInstances:       m2T11MaxVMs,
		UseExternalAddr:    true,
		SkipExecuteCommand: m2T11SkipExecute,
	})
}

var (
	m2T11CreatedID   = regexp.MustCompile(`\binstance[=":]+([0-9A-Za-z-]+)`)
	m2T11CreatedName = regexp.MustCompile(`\bname[=":]+([0-9A-Za-z-]+)`)
)

func m2T11LoggedCreates(logs string) [][2]string {
	var out [][2]string
	for line := range strings.SplitSeq(logs, "\n") {
		if !strings.Contains(line, "instance created") {
			continue
		}
		id, name := m2T11CreatedID.FindStringSubmatch(line), m2T11CreatedName.FindStringSubmatch(line)
		if id != nil && name != nil {
			out = append(out, [2]string{id[1], name[1]})
		}
	}
	return out
}

func m2T11Selects(name, group string) bool {
	return strings.HasPrefix(group, m2Prefix) && strings.HasPrefix(name, group+"-")
}

func (r *m2T11) observe(ctx context.Context) {
	logs := r.hlog.Since(r.hlogMark)
	r.hlogMark += len(logs)
	for _, c := range m2T11LoggedCreates(logs) {
		if m2T11Selects(c[1], r.group) {
			r.see(ctx, c[0], c[1], time.Time{}, false)
		}
	}

	vms, err := r.env.client.ListInstances(ctx)
	if err != nil {
		r.mu.Lock()
		r.observeErrs++
		r.mu.Unlock()
		return
	}
	var withIP []*compute.Instance
	n := 0
	for i := range vms {
		vm := &vms[i]
		name := m2Deref(vm.Name)
		if !m2T11Selects(name, r.group) {
			continue
		}
		n++
		r.see(ctx, vm.ID, name, vm.CreatedAt, true)
		p := m2PrimaryInterface(vm)
		if p == nil || m2Deref(p.AssociatedPublicIpv4) == "" {
			continue
		}
		withIP = append(withIP, vm)
		r.checkSecurityGroups(ctx, vm)
	}
	r.mu.Lock()
	r.listed = n
	r.mu.Unlock()
	r.recordIPs(ctx, withIP)
}

func (r *m2T11) see(ctx context.Context, id, name string, createdAt time.Time, listed bool) {
	r.mu.Lock()
	v, known := r.vms[id]
	if !known {
		v = &m2T11VM{Name: name, UUID: m2UUIDRE.FindString(id) == id}
		r.vms[id] = v
	}
	v.FromListing = v.FromListing || listed
	v.FromLog = v.FromLog || !listed
	needTime := listed && !v.APITime && !createdAt.IsZero()
	v.APITime = v.APITime || needTime
	r.mu.Unlock()

	if !known {
		at := createdAt
		if at.IsZero() {
			at = time.Now()
		}
		if err := r.env.ledger.CreatedAt(m2TypeVM, name, id, 0, at); err != nil {
			m2Stderrf("T11 observer: recording a VM: %v", err)
		}
		detail := "200"
		if _, err := r.env.client.GetInstance(ctx, id); err != nil {
			detail = fmt.Sprintf("HTTP %d", m2Status(err))
		}
		r.mu.Lock()
		v.Detail = detail
		r.mu.Unlock()
	}
	if needTime && known {
		if err := r.env.ledger.CreatedAt(m2TypeVM, name, id, 0, createdAt); err != nil {
			m2Stderrf("T11 observer: recording a VM: %v", err)
		}
	}
}

func (r *m2T11) checkSecurityGroups(ctx context.Context, vm *compute.Instance) {
	var entries []string
	if vm.Network != nil && vm.Network.Interfaces != nil {
		for _, iface := range *vm.Network.Interfaces {
			entries = append(entries, m2Deref(iface.SecurityGroups)...)
		}
	}
	foreign := slices.ContainsFunc(entries, func(e string) bool { return e != r.sgID && e != r.sgName })
	r.mu.Lock()
	if len(entries) == 0 {
		r.unchecked++
	}
	if foreign {
		r.exposed++
	}
	r.mu.Unlock()
	if !foreign {
		return
	}
	r.env.halt.Raise()
	if err := r.env.client.DeleteInstance(ctx, vm.ID); err != nil && !m2IsNotFound(err) {
		m2Stderrf("T11 observer: deleting an exposed VM: %v", err)
	}
}

func (r *m2T11) recordIPs(ctx context.Context, vms []*compute.Instance) {
	r.mu.Lock()
	recorded := slices.Collect(maps.Values(r.ips))
	r.mu.Unlock()
	vms = slices.DeleteFunc(vms, func(vm *compute.Instance) bool { return slices.Contains(recorded, m2Deref(vm.Name)) })
	if len(vms) == 0 {
		return
	}
	ips, err := r.env.client.ListPublicIPs(ctx)
	if err != nil {
		r.mu.Lock()
		r.observeErrs++
		r.mu.Unlock()
		return
	}
	for _, vm := range vms {
		p := m2PrimaryInterface(vm)
		address := m2Deref(p.AssociatedPublicIpv4)
		for i := range ips {
			if m2Deref(ips[i].PublicIP) != address || m2Deref(ips[i].PortID) != p.ID {
				continue
			}
			id := m2Deref(ips[i].ID)
			if err := r.env.ledger.AddressAt(m2Deref(vm.Name), id, address, vm.CreatedAt); err != nil {
				m2Stderrf("T11 observer: recording a public IP: %v", err)
				continue
			}
			r.mu.Lock()
			r.ips[id] = m2Deref(vm.Name)
			r.mu.Unlock()
		}
	}
}

func (r *m2T11) after(t *testing.T) {
	ctx := t.Context()
	deadline := time.Now().Add(m2T11GoneFor)
	for {
		r.observe(ctx)
		r.vmsLeft = r.awaitVMs(ctx)
		r.mu.Lock()
		listed := r.listed
		r.mu.Unlock()
		if listed == 0 && r.vmsLeft == 0 {
			r.vmsGone = true
			break
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			r.vmsLeft = max(r.vmsLeft, listed)
			m2Errorf(t, "T11 %d VMs of the group still exist %s after the harness: the session cleanup takes over", r.vmsLeft, m2T11GoneFor)
			break
		}
		time.Sleep(m2T11ObserveFor)
	}

	deadline = time.Now().Add(m2T11IPFor)
	for {
		r.ipsLeft = r.awaitIPs(ctx)
		if r.ipsLeft == 0 {
			r.ipsGone = true
			return
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			m2Errorf(t, "T11 %d recorded public IPs are still listed %s after the harness: the session cleanup takes over", r.ipsLeft, m2T11IPFor)
			return
		}
		time.Sleep(m2T11ObserveFor)
	}
}

func (r *m2T11) awaitVMs(ctx context.Context) int {
	r.mu.Lock()
	pending := map[string]*m2T11VM{}
	for id, v := range r.vms {
		if !v.Gone {
			pending[id] = v
		}
	}
	r.mu.Unlock()
	left := 0
	for id, v := range pending {
		inst, err := r.env.client.GetInstance(ctx, id)
		if !m2IsNotFound(err) && (err != nil || !m2InstanceGone(inst)) {
			left++
			continue
		}
		if err := r.env.ledger.Deleted(m2TypeVM, v.Name, id); err != nil {
			m2Stderrf("T11: recording a deletion: %v", err)
		}
		r.mu.Lock()
		v.Gone = true
		r.mu.Unlock()
	}
	return left
}

func (r *m2T11) awaitIPs(ctx context.Context) int {
	ips, err := r.env.client.ListPublicIPs(ctx)
	if err != nil {
		return -1
	}
	listed := map[string]bool{}
	for i := range ips {
		listed[m2Deref(ips[i].ID)] = true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	left := 0
	for id, owner := range r.ips {
		if listed[id] {
			left++
			continue
		}
		if err := r.env.ledger.Deleted(m2TypePublicIP, owner, id); err != nil {
			m2Stderrf("T11: recording a deletion: %v", err)
		}
		delete(r.ips, id)
	}
	return left
}

func (r *m2T11) teardown(t *testing.T) {
	var lastErr error
	_, r.sgGone = m2Watch(t.Context(), m2T11SGPoll, m2T11SGFor, func(ctx context.Context) (string, error) {
		lastErr = r.env.client.DeleteSecurityGroup(ctx, r.sgID)
		if lastErr == nil || m2IsNotFound(lastErr) {
			return m2Gone, nil
		}
		return fmt.Sprintf("refused %d", m2Status(lastErr)), nil
	}, m2IsGone)
	if !r.sgGone {
		m2Errorf(t, "T11 deleting the session security group: %v", lastErr)
		return
	}
	if err := r.env.ledger.Deleted(m2TypeSecurityGroup, r.sgName, r.sgID); err != nil {
		m2Errorf(t, "recording a deletion: %v", err)
	}
}

func (r *m2T11) report(t *testing.T) {
	sum := r.env.sum
	r.mu.Lock()
	defer r.mu.Unlock()
	details := map[string]int{}
	allUUID, fromLog, fromListing := true, 0, 0
	for _, v := range r.vms {
		details[v.Detail]++
		allUUID = allUUID && v.UUID
		if v.FromLog {
			fromLog++
		}
		if v.FromListing {
			fromListing++
		}
	}
	halted, capped := m2GuardRefusals(r.hlog.Since(0))
	sum.Addf("T11 harness: passed %v in %s; the plugin ran in its own process over go-plugin gRPC, its VM creates behind the guard (cap %d, none after the watchdog)",
		r.harnessPassed, r.harnessTook.Round(time.Second), m2T11MaxVMs)
	sum.Addf("T11 VMs seen: %d (cap %d), %d in the plugin's log, %d in the listing; every ID a UUID %v; first read by ID answered %v",
		len(r.vms), m2T11MaxVMs, fromLog, fromListing, allUUID, details)
	sum.Addf("T11 security groups: %d VMs with a public IP showed a group other than the session's, deleted at once; %d showed none to check",
		r.exposed, r.unchecked)
	sum.Addf("T11 create guard refusals in the plugin's log: %d after the watchdog, %d at the cap; listings that failed: %d", halted, capped, r.observeErrs)
	sum.Addf("T11 after the harness: group VMs gone %v (%d left), recorded public IPs gone %v (%d left); session security group deleted %v",
		r.vmsGone, r.vmsLeft, r.ipsGone, r.ipsLeft, r.sgGone)
	failures := r.failures()
	switch {
	case len(failures) == 0:
		sum.Addf("T11 result: the official harness passed and left nothing")
		return
	case r.exposed > 0:
		sum.Addf("T11 result: not confirmed, a VM was exposed")
	case r.env.halt.Raised():
		sum.Addf("T11 result: not confirmed, the watchdog fired")
	default:
		sum.Addf("T11 result: not confirmed")
	}
	m2Errorf(t, "T11 is not confirmed: %s", strings.Join(failures, "; "))
}

func (r *m2T11) failures() []string {
	var out []string
	add := func(failed bool, why string) {
		if failed {
			out = append(out, why)
		}
	}
	notUUID, notRead := 0, 0
	for _, v := range r.vms {
		if !v.UUID {
			notUUID++
		}
		if v.Detail != "200" {
			notRead++
		}
	}
	add(!r.harnessPassed, "the harness failed")
	add(r.env.halt.Raised(), "the halt was raised")
	add(len(r.vms) == 0, "no VM of the group was seen")
	add(len(r.vms) > m2T11MaxVMs, fmt.Sprintf("%d VMs of the group were seen, more than the cap of %d", len(r.vms), m2T11MaxVMs))
	add(notUUID > 0, fmt.Sprintf("%d IDs are not UUIDs", notUUID))
	add(notRead > 0, fmt.Sprintf("the first read by ID of %d VMs did not answer 200", notRead))
	add(r.exposed > 0, "a VM with a public IP had a security group other than the session's")
	add(!r.vmsGone, "VMs of the group were left")
	add(!r.ipsGone, "recorded public IPs were left")
	add(!r.sgGone, "the session security group was not deleted")
	return out
}

func m2GuardRefusals(logs string) (halted, capped int) {
	for line := range strings.SplitSeq(logs, "\n") {
		switch {
		case !strings.Contains(line, "creating instance failed"):
		case strings.Contains(line, m2GuardRefusal+"the watchdog fired"):
			halted++
		case strings.Contains(line, m2GuardRefusal+"the cap"):
			capped++
		}
	}
	return halted, capped
}

func (r *m2T11) reportUsage(t *testing.T) {
	idx, err := m2SessionLedger(r.env)
	if err != nil {
		r.env.sum.Addf("usage: reading the ledger: %v", err)
		return
	}
	now := time.Now()
	u := m2SummarizeUsage(r.env, idx, now)
	longest := m2LongestVMLife(idx, now)
	r.env.sum.Addf("usage: T11 %d VMs, %.0f VM-seconds, estimated R$ %.4f; longest VM lifetime %s (bound %s)",
		u.VMs, u.Seconds, u.Cost(), longest.Round(time.Second), m2T11VMLifetime)
	if longest > m2T11VMLifetime {
		m2Errorf(t, "a VM of T11 lived %s, past the %s bound", longest.Round(time.Second), m2T11VMLifetime)
	}
}

func m2T11StuckHarness(t *testing.T, r *m2T11) {
	data, err := json.Marshal(r.pluginConfig())
	if err != nil {
		t.Fatal(err)
	}
	runner, err := fleeting.RunPlugin(r.plugin, data)
	if err != nil {
		t.Fatalf("running the plugin process: %v", err)
	}
	defer runner.Kill()
	prov, err := fleeting.Init(t.Context(), nil, runner.InstanceGroup(),
		fleeting.WithMaxSize(m2T11MaxVMs),
		fleeting.WithInstanceGroupSettings(provider.Settings{ConnectorConfig: provider.ConnectorConfig{
			Username: r.env.cfg.Username, UseStaticCredentials: true}}),
		fleeting.WithUpdateInterval(100*time.Millisecond),
		fleeting.WithUpdateIntervalWhenExpecting(50*time.Millisecond))
	if err != nil {
		t.Fatalf("initializing the provisioner: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		prov.Shutdown(ctx)
	}()
	prov.Request(1)
	for wait := time.Now().Add(time.Minute); !r.env.halt.Raised(); {
		if time.Now().After(wait) || t.Context().Err() != nil {
			t.Error("the watchdog did not fire within a minute")
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	prov.Request(2)
	time.Sleep(3 * time.Second)
}

func m2T11LeavingHarness(t *testing.T, r *m2T11) {
	data, err := json.Marshal(r.pluginConfig())
	if err != nil {
		t.Fatal(err)
	}
	g := &InstanceGroup{}
	if err := json.Unmarshal(data, g); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Init(t.Context(), hclog.Default(), provider.Settings{
		ConnectorConfig: provider.ConnectorConfig{Username: r.env.cfg.Username}}); err != nil {
		t.Fatalf("plugin Init: %v", err)
	}
	if n, err := g.Increase(t.Context(), 1); n != 1 {
		t.Fatalf("Increase(1) = %d, %v", n, err)
	}
}

func TestM2_FakeT11OfficialHarness(t *testing.T) {
	f := m2InstallFake(t, m2FakeTenant())
	env := m2FakeEnv(t, f, m2FakeSession)
	if !t.Run("T11", func(t *testing.T) { m2RunT11(t, env) }) {
		t.Error("T11 failed against the fake tenant")
	}
	m2WantLines(t, env,
		"T11 worst case: 3 VMs with a public IP, each living at most 55m0s: R$ 0.1318",
		"T11 session security group: created, its only ingress TCP 22 from the M2_SSH_SOURCE_IP /32",
		"T11 harness: passed true",
		"T11 VMs seen: 3 (cap 3), 3 in the plugin's log, 3 in the listing; every ID a UUID true; first read by ID answered map[200:3]",
		"T11 security groups: 0 VMs with a public IP showed a group other than the session's, deleted at once; 0 showed none to check",
		"T11 create guard refusals in the plugin's log: 0 after the watchdog, 0 at the cap",
		"T11 after the harness: group VMs gone true (0 left), recorded public IPs gone true (0 left); session security group deleted true",
		"T11 result: the official harness passed and left nothing",
	)
	writes := m2FakeWrites(f.Requests())
	for w, n := range map[string]int{
		"POST /compute/v1/instances (plugin)":              3,
		"DELETE /compute/v1/instances/{id} (plugin)":       3,
		"POST /network/v0/security_groups (helper)":        1,
		"DELETE /network/v0/security_groups/{id} (helper)": 1,
		"DELETE /compute/v1/instances/{id} (helper)":       0,
	} {
		if got := m2CountWrites(writes, w); got != n {
			t.Errorf("%d x %s, want %d", got, w, n)
		}
	}
	idx, err := m2ReadLedgerFiles(env.cfg.LedgerPath())
	if err != nil {
		t.Fatal(err)
	}
	if vms, ips := idx.Records(m2TypeVM), idx.Records(m2TypePublicIP); len(vms) != 3 || len(ips) != 3 || idx.PluginCreates != 3 {
		t.Errorf("the ledger has %d VMs, %d public IPs and %d VMs asked of the plugin, want 3 of each", len(vms), len(ips), idx.PluginCreates)
	}
	m2FakeAudit(t, f, env)
}

func m2ChildT11Stuck(t *testing.T) m2ChildReport {
	tenant := m2FakeTenant()
	tenant.hidePluginVMs = true
	f := m2InstallFake(t, tenant)
	tenant.onPluginCreate = func(*http.Request) {
		halt := os.Getenv(m2HaltFileEnv)
		if _, err := os.Stat(halt); halt != "" && err == nil {
			f.mu.Lock()
			f.violations = append(f.violations, "a VM create of the plugin reached the tenant after the halt")
			f.mu.Unlock()
		}
	}
	prevHarness, prevArm := m2T11Harness, m2T11ArmFor
	m2T11Harness, m2T11ArmFor = m2T11StuckHarness, 30*time.Second
	t.Cleanup(func() { m2T11Harness, m2T11ArmFor = prevHarness, prevArm })
	env := m2FakeEnv(t, f, m2FakeSession)
	return m2ChildReport{Runs: []m2ChildRun{m2ChildSession(t, f, env, "T11", m2RunT11)}}
}

func m2ChildT11Leaving(tenant func() *m2Fake) func(*testing.T) m2ChildReport {
	return func(t *testing.T) m2ChildReport {
		f := m2InstallFake(t, tenant())
		prev := m2T11Harness
		m2T11Harness = m2T11LeavingHarness
		t.Cleanup(func() { m2T11Harness = prev })
		env := m2FakeEnv(t, f, m2FakeSession)
		return m2ChildReport{Runs: []m2ChildRun{m2ChildSession(t, f, env, "T11", m2RunT11)}}
	}
}

func m2FakeForeignSG() *m2Fake {
	tenant := m2FakeTenant()
	tenant.extraSG = m2FakeDefaultSG
	return tenant
}

func TestM2_FakeT11ExposedVM(t *testing.T) {
	run := m2RunChild(t, "t11-foreign-sg", 5*time.Minute).Run(t, "T11")
	if run.Passed {
		t.Error("T11 passed with an exposed VM")
	}
	for _, want := range []string{
		"T11 security groups: 1 VMs with a public IP showed a group other than the session's, deleted at once; 0 showed none to check",
		"T11 after the harness: group VMs gone true (0 left), recorded public IPs gone true (0 left); session security group deleted true",
		"T11 result: not confirmed, a VM was exposed",
	} {
		if !slices.Contains(run.Summary, want) {
			t.Errorf("the summary lacks %q: %q", want, run.Summary)
		}
	}
	if n := m2CountWrites(run.Writes, "DELETE /compute/v1/instances/{id} (helper)"); n != 1 {
		t.Errorf("%d VMs deleted by the helper, want the exposed one", n)
	}
	for _, p := range run.Problems {
		t.Error(p)
	}
}

func TestM2_FakeT11LeftoversFail(t *testing.T) {
	run := m2RunChild(t, "t11-leaves-vm", 5*time.Minute).Run(t, "T11")
	if run.Passed {
		t.Error("T11 passed with a VM left after the harness")
	}
	if !slices.Contains(run.Summary, "T11 after the harness: group VMs gone false (1 left), recorded public IPs gone false (1 left); session security group deleted true") {
		t.Errorf("the summary does not report the VM and the IP left: %q", run.Summary)
	}
	if !slices.Contains(run.Summary, "T11 result: not confirmed") {
		t.Errorf("the summary does not say T11 is not confirmed: %q", run.Summary)
	}
	if n := m2CountWrites(run.Writes, "DELETE /compute/v1/instances/{id} (helper)"); n != 1 {
		t.Errorf("the cleanup deleted %d VMs, want 1", n)
	}
	for _, p := range run.Problems {
		t.Error(p)
	}
}

func TestM2_FakeT11StuckHarness(t *testing.T) {
	rep := m2RunChild(t, "t11-stuck", 5*time.Minute)
	run := rep.Run(t, "T11")
	if run.Passed {
		t.Error("T11 passed with a harness that hung")
	}
	if n := m2CountWrites(run.Writes, "POST /compute/v1/instances (plugin)"); n != 1 {
		t.Errorf("the plugin sent %d creates, want 1: the one before the halt", n)
	}
	if n := m2CountWrites(run.Writes, "DELETE /compute/v1/instances/{id} (helper)"); n != 1 {
		t.Errorf("the cleanup deleted %d VMs, want the 1 the plugin created", n)
	}
	if !strings.Contains(rep.Output, "the watchdog fired before the test ended") {
		t.Error("T11 did not fail on the watchdog")
	}
	if !slices.ContainsFunc(run.Summary, func(l string) bool {
		return strings.Contains(l, "T11 create guard refusals in the plugin's log: ") && !strings.Contains(l, "log: 0 after the watchdog")
	}) {
		t.Errorf("the guard refused no create after the halt: %q", run.Summary)
	}
	if !slices.ContainsFunc(run.Summary, func(l string) bool {
		return strings.HasPrefix(l, "T11 VMs seen: 1 (cap 3), 1 in the plugin's log, 0 in the listing")
	}) {
		t.Errorf("the observer did not record the hidden VM from the plugin's log: %q", run.Summary)
	}
	if !slices.Contains(run.Summary, "T11 result: not confirmed, the watchdog fired") {
		t.Errorf("the summary does not say the watchdog fired: %q", run.Summary)
	}
	for _, p := range run.Problems {
		t.Error(p)
	}
}

func TestM2_FakeT11ObserverScope(t *testing.T) {
	f := m2InstallFake(t, m2FakeTenant())
	env := m2FakeEnv(t, f, m2FakeSession)
	label := m2SessionGroupLabel(m2FakeSession)
	f.mu.Lock()
	ours := f.newVM(m2FakeCreate{Name: "m2t-" + m2FakeSession + "-0a0a0a0a"}, []string{label, m2Label})
	runner := f.newVM(m2FakeCreate{Name: "runner-manager-1"}, []string{label})
	runner.SGs = []string{m2FakeDefaultSG}
	runnerIP := f.ipOfPort(runner.PortID)
	f.mu.Unlock()
	r := &m2T11{env: env, group: env.cfg.GroupName(), sgName: m2Prefix + "sg-" + m2FakeSession, sgID: m2FakeOtherSG,
		hlog: &m2LogBuffer{}, vms: map[string]*m2T11VM{}, ips: map[string]string{}}
	hlog := hclog.New(&hclog.LoggerOptions{Name: "plugin", Output: r.hlog, Level: hclog.Trace})
	hlog.Debug("instance created", "instance", runner.ID, "name", runner.Name)
	r.observe(t.Context())
	if len(r.vms) != 1 || r.vms[ours.ID] == nil || r.listed != 1 {
		t.Errorf("the observer took %d VMs, %d listed; want only the group's", len(r.vms), r.listed)
	}
	if r.exposed != 0 || env.halt.Raised() {
		t.Error("the observer acted on a VM outside the group")
	}
	for _, rq := range f.Requests() {
		if strings.Contains(rq.Path, runner.ID) || strings.Contains(rq.Path, runnerIP.ID) {
			t.Errorf("the observer sent %s %s", rq.Method, rq.Path)
		}
	}
	idx, err := m2ReadLedgerFiles(env.cfg.LedgerPath())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := idx.Lookup(m2TypeVM, runner.ID); ok || len(idx.Records(m2TypeVM)) != 1 || len(idx.Records(m2TypePublicIP)) != 1 {
		t.Errorf("the ledger has %d VMs and %d public IPs; want only the group VM and its IP", len(idx.Records(m2TypeVM)), len(idx.Records(m2TypePublicIP)))
	}
	m2FakeSessionCleanup(t, env)
	m2FakeAudit(t, f, env, runner.ID, runnerIP.ID)
}

func TestM2_T11Helpers(t *testing.T) {
	h := newM2Halt()
	var seen []bool
	h.OnRaise(func() { seen = append(seen, h.Raised()) })
	h.Raise()
	h.Raise()
	if !slices.Equal(seen, []bool{false}) || !h.Raised() {
		t.Errorf("the hook saw the halt as %v, want it run once, before the halt was raised", seen)
	}
	late := false
	h.OnRaise(func() { late = true })
	if !late {
		t.Error("a hook added after the halt did not run")
	}

	passed := func() *m2T11 {
		r := &m2T11{env: &m2Env{halt: newM2Halt()}, harnessPassed: true, vmsGone: true, ipsGone: true, sgGone: true,
			vms: map[string]*m2T11VM{}}
		for _, id := range []string{m2FixtureVMID, m2FixtureOtherID, m2UnknownVMID} {
			r.vms[id] = &m2T11VM{UUID: true, Detail: "200"}
		}
		return r
	}
	if f := passed().failures(); len(f) != 0 {
		t.Errorf("a passed run has failures %q", f)
	}
	for _, tc := range []struct {
		spoil func(*m2T11)
		want  string
	}{
		{func(r *m2T11) { r.harnessPassed = false }, "the harness failed"},
		{func(r *m2T11) { r.env.halt.Raise() }, "the halt was raised"},
		{func(r *m2T11) { r.vms = map[string]*m2T11VM{} }, "no VM of the group was seen"},
		{func(r *m2T11) { r.vms["x"] = &m2T11VM{UUID: true, Detail: "200"} }, "4 VMs of the group were seen, more than the cap of 3"},
		{func(r *m2T11) { r.vms[m2FixtureVMID].UUID = false }, "1 IDs are not UUIDs"},
		{func(r *m2T11) { r.vms[m2FixtureVMID].Detail = "HTTP 404" }, "the first read by ID of 1 VMs did not answer 200"},
		{func(r *m2T11) { r.exposed = 1 }, "a VM with a public IP had a security group other than the session's"},
		{func(r *m2T11) { r.vmsGone = false }, "VMs of the group were left"},
		{func(r *m2T11) { r.ipsGone = false }, "recorded public IPs were left"},
		{func(r *m2T11) { r.sgGone = false }, "the session security group was not deleted"},
	} {
		r := passed()
		tc.spoil(r)
		if f := r.failures(); !slices.Contains(f, tc.want) {
			t.Errorf("failures %q lack %q", f, tc.want)
		}
	}

	group := "m2t-" + m2FakeSession
	for name, want := range map[string]bool{group + "-0a0a0a0a": true, "runner-manager-1": false, group: false,
		"m2t-" + m2FakeLonger + "-0a0a0a0a": false, "x" + group + "-0a": false} {
		if got := m2T11Selects(name, group); got != want {
			t.Errorf("m2T11Selects(%q) = %v, want %v", name, got, want)
		}
	}
	if m2T11Selects("web-1-0a", "web-1") {
		t.Error("a group without the m2t- prefix selects")
	}

	if m2T11WorstCase != 50*time.Minute || m2T11VMLifetime != 55*time.Minute || m2SuggestTimeout(m2T11WorstCase+m2T11Margin) != 70 {
		t.Errorf("T11 worst case %s, VM lifetime %s, suggested -timeout %dm; want 50m, 55m and 70m",
			m2T11WorstCase, m2T11VMLifetime, m2SuggestTimeout(m2T11WorstCase+m2T11Margin))
	}
	for in, want := range map[string]string{"100.24.0.10": "100.24.0.10/32", "100.24.0.10/32": "100.24.0.10/32", "8.8.4.4": "8.8.4.4/32"} {
		if got, err := m2PublicSSHSource(in); got != want || err != nil {
			t.Errorf("m2PublicSSHSource(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "10.1.2.3", "172.16.0.1", "192.168.1.1", "127.0.0.1", "169.254.1.1", "224.0.0.1", "0.0.0.0",
		"0.1.2.3", "100.64.0.1", "100.127.255.254", "192.0.0.8", "192.0.2.1", "198.18.0.1", "198.51.100.7", "203.0.113.9",
		"240.0.0.1", "255.255.255.255", "100.24.0.0/24", "2001:db8::1", "example.com"} {
		if got, err := m2PublicSSHSource(in); err == nil {
			t.Errorf("m2PublicSSHSource(%q) = %q, want an error", in, got)
		}
	}

	dir := t.TempDir()
	pem := []byte("-----BEGIN OPENSSH PRIVATE KEY-----\nm2-fake-key-material\n-----END OPENSSH PRIVATE KEY-----\n")
	good, empty, public := filepath.Join(dir, "id"), filepath.Join(dir, "empty"), filepath.Join(dir, "id.pub")
	for p, b := range map[string][]byte{good: pem, empty: nil, public: []byte("ssh-ed25519 AAAA m2")} {
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if key, err := m2ReadPrivateKey(good); err != nil || !bytes.Equal(key, pem) {
		t.Errorf("m2ReadPrivateKey(good) = %d bytes, %v", len(key), err)
	}
	for _, p := range []string{empty, public, dir, filepath.Join(dir, "missing")} {
		_, err := m2ReadPrivateKey(p)
		if err == nil || strings.Contains(err.Error(), "ssh-ed25519") {
			t.Errorf("m2ReadPrivateKey(%s) = %v, want an error without the content", filepath.Base(p), err)
		}
	}

	network := &m2CountingTransport{}
	halt := filepath.Join(dir, "halt")
	env := func(vars map[string]string) func(string) string { return func(k string) string { return vars[k] } }
	send := func(g *m2CreateGuard, method string) error {
		var body io.Reader
		if method == http.MethodPost {
			body = strings.NewReader("{}")
		}
		req, _ := http.NewRequestWithContext(t.Context(), method, "https://api.magalu.cloud/br-se1/compute/v1/instances", body)
		resp, err := g.RoundTrip(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		return err
	}
	post := func(g *m2CreateGuard) error { return send(g, http.MethodPost) }
	g := m2GuardFromEnv(env(map[string]string{m2HaltFileEnv: halt, m2CreateCapEnv: "2"}), network)
	for i, want := range []string{"counting transport", "counting transport", m2GuardRefusal + "the cap of 2 creates was reached"} {
		if err := post(g); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("create %d: %v, want %q", i+1, err, want)
		}
	}
	g = m2GuardFromEnv(env(map[string]string{m2HaltFileEnv: halt, m2CreateCapEnv: "3"}), network)
	if err := os.WriteFile(halt, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := post(g); err == nil || !strings.Contains(err.Error(), m2GuardRefusal+"the watchdog fired") {
		t.Errorf("create after the halt file: %v", err)
	}
	for _, vars := range []map[string]string{{m2CreateCapEnv: "3"}, {m2HaltFileEnv: filepath.Join(dir, "none"), m2CreateCapEnv: "x"}} {
		if err := post(m2GuardFromEnv(env(vars), network)); err == nil || !strings.Contains(err.Error(), m2GuardRefusal) {
			t.Errorf("guard from %q let a create through: %v", vars, err)
		}
	}
	if n := network.n.Load(); n != 2 {
		t.Errorf("%d creates reached the network, want 2", n)
	}
	if err := send(g, http.MethodGet); network.n.Load() != 3 || err == nil || strings.Contains(err.Error(), m2GuardRefusal) {
		t.Errorf("a read after the halt: %v, %d requests on the network; want it passed to the network", err, network.n.Load())
	}
	for _, raw := range []string{"http://10.0.0.1:80", "https://127.0.0.1:1", "http://example.com"} {
		g := m2GuardFromEnv(env(map[string]string{m2FakeURLEnv: raw, m2HaltFileEnv: filepath.Join(dir, "none"), m2CreateCapEnv: "3"}), network)
		if err := send(g, http.MethodGet); err == nil || !strings.Contains(err.Error(), "loopback") {
			t.Errorf("forwarder to %s: %v", raw, err)
		}
	}

	var buf strings.Builder
	lg := hclog.New(&hclog.LoggerOptions{Name: "plugin.m2", Output: &buf, Level: hclog.Trace})
	lg.Debug("instance created", "name", "m2t-s-0123abcd", "plugin_version", "dev", "instance", m2FixtureVMID)
	lg.Debug("instance created", "instance", m2FixtureOtherID, "name", "m2t-s-0123abce")
	_, _ = buf.WriteString(`{"@message":"instance created","instance":"` + m2FixtureVMID + `","name":"m2t-s-0123abcf"}` + "\n")
	lg.Info("instance group inventory", "count", 1, "instances", []string{m2FixtureVMID})
	want := [][2]string{{m2FixtureVMID, "m2t-s-0123abcd"}, {m2FixtureOtherID, "m2t-s-0123abce"}, {m2FixtureVMID, "m2t-s-0123abcf"}}
	if got := m2T11LoggedCreates(buf.String()); !slices.Equal(got, want) {
		t.Errorf("m2T11LoggedCreates() = %q, want %q", got, want)
	}

	buf.Reset()
	lg.Error("creating instance failed", "name", "m2t-s-1", "err", `Post "https://api.magalu.cloud": `+m2GuardRefusal+"the watchdog fired")
	lg.Error("increase failed", "err", m2GuardRefusal+"the watchdog fired")
	lg.Error("creating instance failed", "name", "m2t-s-2", "err", m2GuardRefusal+"the cap of 3 creates was reached")
	lg.Error("creating instance failed", "name", "m2t-s-3", "err", "magalu api: status 403")
	if halted, capped := m2GuardRefusals(buf.String()); halted != 1 || capped != 1 {
		t.Errorf("m2GuardRefusals() = %d, %d; want 1 and 1", halted, capped)
	}
}
