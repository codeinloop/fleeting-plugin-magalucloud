//go:build integration

package magalucloud

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
	"golang.org/x/time/rate"
)

// A fake Magalu tenant for the tests of the harness's safety logic: the
// session claim, the scope of the session cleanup, the ledger order, the
// single-attempt creates, the halt and the whole of session 1.
//
// The helper client of a fake run gets the fake as its transport explicitly.
// The plugin builds its own client at Init from http.DefaultTransport, so
// m2InstallFake also puts the fake there for one test only, and m2FakeEnv
// refuses to build a run until it is: the tests that call the real API, in
// the same binary, are untouched. The fake refuses any host but
// api.magalu.cloud and any request without the fake key: nothing here
// reaches the network.

const (
	m2FakeKey     = "fake-m2-tenant-key-material-0000"
	m2FakeSession = "20261025123045-abcd"
	m2FakeOther   = "20261024090000-1111"
	// m2FakeLonger extends this session's ID: its names and label share
	// this session's as a prefix.
	m2FakeLonger = m2FakeSession + "1"
)

// Pre-existing tenant resources, which no test may touch.
const (
	m2FakeProdVM     = "00000000-0000-4000-d000-000000000001"
	m2FakeProdPort   = "00000000-0000-4000-d000-000000000002"
	m2FakeProdIP     = "00000000-0000-4000-d000-000000000003"
	m2FakeOtherVM    = "00000000-0000-4000-d000-000000000011"
	m2FakeLongerVM   = "00000000-0000-4000-d000-000000000012"
	m2FakeLooseVM    = "00000000-0000-4000-d000-000000000013"
	m2FakeOtherSnap  = "00000000-0000-4000-d000-000000000021"
	m2FakeDefaultSG  = "00000000-0000-4000-d000-000000000031"
	m2FakeOtherSG    = "00000000-0000-4000-d000-000000000032"
	m2FakeOtherIP    = "00000000-0000-4000-d000-000000000041"
	m2FakeOtherIPVal = "203.0.113.41"
)

var m2FakePreexisting = []string{m2FakeProdVM, m2FakeProdIP, m2FakeOtherVM, m2FakeLongerVM, m2FakeLooseVM,
	m2FakeOtherSnap, m2FakeDefaultSG, m2FakeOtherSG, m2FakeOtherIP}

type m2FakeVM struct {
	ID, Name, State, Status, PortID string
	Labels, SGs                     []string
	CreatedAt                       time.Time
	Gone                            bool
	// hidden is how many more listings leave the VM out.
	hidden int
	// undeletable refuses every delete with a 409.
	undeletable bool
	// ErrorSlug is the asynchronous error of a VM left in a creation error.
	ErrorSlug string
}

// m2FakeForever hides a VM from every listing.
const m2FakeForever = math.MaxInt

type m2FakeIP struct {
	ID, IP, PortID, CreatedAt string
	Gone                      bool
	// hidden leaves the IP out of every listing; a read by ID still finds it.
	hidden bool
}

type m2FakeNamed struct {
	ID, Name, Source string
	Gone             bool
}

type m2FakeReq struct{ Method, Path, Query, UA string }

type m2Fake struct {
	mu    sync.Mutex
	reqs  []m2FakeReq
	vms   []*m2FakeVM
	ips   []*m2FakeIP
	snaps []*m2FakeNamed
	sgs   []*m2FakeNamed
	rules map[string][]map[string]any
	seq   int

	// Knobs.
	restoreInherits bool
	// postStatus answers the helper's create of a type (vm, snapshot,
	// restore, security_group) with this status instead; 0 keeps the
	// normal answer.
	postStatus map[string]int
	// createAnyway creates the resource even when postStatus refuses it.
	createAnyway bool
	// hideNewVMs leaves each new VM out of that many listings.
	hideNewVMs int
	// hidePluginVMs leaves every VM the plugin creates out of all listings;
	// a read by ID still finds it.
	hidePluginVMs bool
	// extraSG is added to the security groups of every new VM, as a default
	// group the API would add.
	extraSG string
	// onHelperCreate runs on each helper create, after the intent check;
	// onPluginCreate on each VM create of the plugin, before the fake
	// answers it.
	onHelperCreate func(typ, name string)
	onPluginCreate func(*http.Request)
	// quota, when set, is how many VMs may hold quota at once, the
	// pre-existing ones included. A create beyond it is refused with HTTP
	// 403 and quotaSlug at the root of the body or, with quotaAsync,
	// accepted and then shown in status quotaStatus (by default
	// creating_error_quota_instance) with quotaSlug and quotaMessage as the
	// VM's error.
	quota        int
	quotaAsync   bool
	quotaSlug    string
	quotaStatus  string
	quotaMessage string
	// labelRule, when set, refuses with a 422 "generic" every VM create
	// whose labels it matches; foldLabels lowercases the labels a VM keeps.
	// maxProbeVMs is the most m2t-probe- VMs alive at once.
	labelRule   func([]string) bool
	foldLabels  bool
	maxProbeVMs int
	// stuckProbeDeletes refuses that many deletes of m2t-probe- VMs with a
	// 409.
	stuckProbeDeletes int
	// rateLimitLabel answers 429 to every VM create that has this label.
	rateLimitLabel string
	// external are the IDs of resources a scenario adds as another
	// workload's: the audit treats them as pre-existing.
	external []string
	// pluginCreates counts the plugin's VM creates. The one numbered
	// provisioningCreate, from 1, stays in creation: it is provisioning.
	pluginCreates      int
	provisioningCreate int
	provisioning       *m2FakeVM
	// ledgerPath is checked on every helper create: its last line must be
	// the intent of that create.
	ledgerPath string
	violations []string
}

// m2InstallFake makes f the tenant of every client built during the test,
// and lifts the helper's read rate.
func m2InstallFake(t *testing.T, f *m2Fake) *m2Fake {
	t.Helper()
	if f.rules == nil {
		f.rules = map[string][]map[string]any{}
	}
	prevTransport, prevRate := http.DefaultTransport, m2ReadLimit
	http.DefaultTransport, m2ReadLimit = f, rate.Inf
	prevRecheck, prevRecheckFor := m2RecheckEvery, m2RecheckFor
	prevResolve, prevResolveFor := m2ResolveEvery, m2ResolveFor
	prevNeed, prevT10Need, prevT10Poll := m2Session1Need, m2T10Need, m2T10Poll
	prevT10Ready, prevT10Gone, prevT04bNeed := m2T10ReadyFor, m2T10GoneFor, m2T04bNeed
	prevT10Sample, prevT10Sleep := m2T10SampleFor, m2T10Sleep
	prevT04bRunning, prevT04bDelete := m2T04bRunningFor, m2T04bDeleteFor
	prevListedFor, prevListedPoll := m2ListedFor, m2ListedPoll
	m2RecheckEvery, m2RecheckFor = 10*time.Millisecond, 3*time.Second
	m2ResolveEvery, m2ResolveFor = 10*time.Millisecond, 200*time.Millisecond
	m2Session1Need, m2T10Need, m2T10Poll = 0, 0, 10*time.Millisecond
	m2T10ReadyFor, m2T10GoneFor, m2T04bNeed = 2*time.Second, 2*time.Second, 0
	// The plugin's creation pause is waited out by moving its clock.
	m2T10SampleFor, m2T10Sleep = 2*time.Second, func(q *m2T10, d time.Duration) { q.skew.Add(int64(d)) }
	m2T04bRunningFor, m2T04bDeleteFor = 2*time.Second, 2*time.Second
	m2ListedFor, m2ListedPoll = 300*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() {
		http.DefaultTransport, m2ReadLimit = prevTransport, prevRate
		m2RecheckEvery, m2RecheckFor = prevRecheck, prevRecheckFor
		m2ResolveEvery, m2ResolveFor = prevResolve, prevResolveFor
		m2Session1Need, m2T10Need, m2T10Poll = prevNeed, prevT10Need, prevT10Poll
		m2T10ReadyFor, m2T10GoneFor, m2T04bNeed = prevT10Ready, prevT10Gone, prevT04bNeed
		m2T10SampleFor, m2T10Sleep = prevT10Sample, prevT10Sleep
		m2T04bRunningFor, m2T04bDeleteFor = prevT04bRunning, prevT04bDelete
		m2ListedFor, m2ListedPoll = prevListedFor, prevListedPoll
	})
	return f
}

// m2FakeTenant returns a tenant with live workloads and other sessions'
// resources, none of which a test may touch.
func m2FakeTenant() *m2Fake {
	old := time.Now().UTC().Add(-48 * time.Hour)
	stamp := old.Format("2006-01-02T15:04:05.000000")
	return &m2Fake{
		vms: []*m2FakeVM{
			{ID: m2FakeProdVM, Name: "prod-web-1", Labels: []string{"team-a"}, State: "running", Status: "completed", PortID: m2FakeProdPort, CreatedAt: old},
			{ID: m2FakeOtherVM, Name: "m2t-" + m2FakeOther + "-0123abcd", Labels: []string{m2SessionGroupLabel(m2FakeOther), m2Label},
				State: "running", Status: "completed", CreatedAt: old},
			{ID: m2FakeLongerVM, Name: "m2t-" + m2FakeLonger + "-0123abcd", Labels: []string{m2SessionGroupLabel(m2FakeLonger), m2Label},
				State: "running", Status: "completed", CreatedAt: old},
			{ID: m2FakeLooseVM, Name: "m2t-" + m2FakeOther + "-deadbeef", Labels: []string{m2Label}, State: "running", Status: "completed", CreatedAt: old},
		},
		ips: []*m2FakeIP{
			{ID: m2FakeProdIP, IP: "203.0.113.40", PortID: m2FakeProdPort, CreatedAt: stamp},
			{ID: m2FakeOtherIP, IP: m2FakeOtherIPVal, CreatedAt: stamp},
		},
		snaps: []*m2FakeNamed{{ID: m2FakeOtherSnap, Name: "m2t-snap-" + m2FakeOther}},
		sgs:   []*m2FakeNamed{{ID: m2FakeDefaultSG, Name: "default"}, {ID: m2FakeOtherSG, Name: "m2t-sg-" + m2FakeOther}},
	}
}

// m2FakeOtherLedger writes another session's ledger, naming its resources.
func m2FakeOtherLedger(t *testing.T, dir string) {
	t.Helper()
	l, err := m2OpenLedger(dir, m2FakeOther, RegionBRSE1)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(
		l.Created(m2TypeVM, "m2t-"+m2FakeOther+"-0123abcd", m2FakeOtherVM, http.StatusCreated),
		l.Created(m2TypeSnapshot, "m2t-snap-"+m2FakeOther, m2FakeOtherSnap, http.StatusCreated),
		l.Created(m2TypeSecurityGroup, "m2t-sg-"+m2FakeOther, m2FakeOtherSG, http.StatusOK),
		l.Address("m2t-"+m2FakeOther+"-0123abcd", m2FakeOtherIP, m2FakeOtherIPVal),
		l.PluginCreate("m2t-"+m2FakeOther, 1),
	); err != nil {
		t.Fatal(err)
	}
}

// m2FakeEnv builds the environment of a run of session against the fake,
// which must be installed first: the plugin's client takes
// http.DefaultTransport at Init.
func m2FakeEnv(t *testing.T, f *m2Fake, session string) *m2Env {
	t.Helper()
	if err := m2CheckFakeInstalled(f); err != nil {
		t.Fatal(err)
	}
	t.Setenv(APIKeyEnv, m2FakeKey)
	vars := map[string]string{"M2_SSH_KEY_NAME": "m2t-key", "M2_SESSION": session}
	cfg, err := m2LoadConfig(func(k string) (string, bool) { v, ok := vars[k]; return v, ok }, t.TempDir(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	env := m2NewEnv(t, cfg, m2FakeKey, f)
	f.mu.Lock()
	f.ledgerPath = cfg.LedgerPath()
	f.mu.Unlock()
	m2FakeOtherLedger(t, cfg.Dir)
	return env
}

// m2CheckFakeInstalled refuses a fake run unless f is http.DefaultTransport,
// which the plugin's client takes at Init: otherwise the plugin would reach
// the real API while the helper talks to the fake.
func m2CheckFakeInstalled(f *m2Fake) error {
	if f == nil || http.DefaultTransport != http.RoundTripper(f) {
		return errors.New("the fake tenant is not http.DefaultTransport: call m2InstallFake before m2FakeEnv")
	}
	return nil
}

func (f *m2Fake) id() string {
	f.seq++
	return fmt.Sprintf("00000000-0000-4000-c000-%012d", f.seq)
}

// Requests returns the requests so far.
func (f *m2Fake) Requests() []m2FakeReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reqs)
}

// posts counts the creates sent to path.
func (f *m2Fake) posts(path string) int {
	n := 0
	for _, r := range f.Requests() {
		if r.Method == http.MethodPost && strings.HasSuffix(r.Path, path) {
			n++
		}
	}
	return n
}

// checkIntent records a violation unless the ledger's last line is the
// intent of this create, then runs the onHelperCreate hook.
func (f *m2Fake) checkIntent(typ, name string) {
	if f.onHelperCreate != nil {
		defer f.onHelperCreate(typ, name)
	}
	b, err := os.ReadFile(f.ledgerPath)
	if err != nil {
		f.violations = append(f.violations, fmt.Sprintf("create %s %s: no ledger", typ, name))
		return
	}
	lines := bytes.Split(bytes.TrimSpace(b), []byte("\n"))
	var e m2LedgerEntry
	_ = json.Unmarshal(lines[len(lines)-1], &e)
	if e.Event != m2EventIntent || e.Type != typ || e.Name != name {
		f.violations = append(f.violations, fmt.Sprintf("create %s %s: last ledger line is %s %s %s", typ, name, e.Event, e.Type, e.Name))
	}
}

// RoundTrip implements http.RoundTripper.
func (f *m2Fake) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
		_ = r.Body.Close()
	}
	if r.URL.Host != "api.magalu.cloud" {
		return nil, fmt.Errorf("fake tenant: refusing host %q", r.URL.Host)
	}
	if r.Header.Get("X-API-Key") != m2FakeKey {
		return nil, errors.New("fake tenant: request without the key")
	}
	f.mu.Lock()
	hook := f.onPluginCreate
	f.mu.Unlock()
	if hook != nil && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/compute/v1/instances") &&
		!strings.Contains(r.Header.Get("User-Agent"), "m2-tests") {
		hook(r)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, m2FakeReq{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, UA: r.Header.Get("User-Agent")})
	helper := strings.Contains(r.Header.Get("User-Agent"), "m2-tests")
	status, out := f.route(r.Method, r.URL.Path, r.URL.Query(), body, helper)
	h := http.Header{"Content-Type": {"application/json"}, "Date": {time.Now().UTC().Format(http.TimeFormat)}}
	return &http.Response{StatusCode: status, Status: fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header: h, Body: io.NopCloser(strings.NewReader(out)), Request: r, ContentLength: int64(len(out))}, nil
}

func m2FakeJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return `{"slug":"fake_encoding_error"}`
	}
	return string(b)
}

func m2FakePage[T any](items []T, q url.Values) ([]T, map[string]any) {
	off, lim := 0, 50
	_, _ = fmt.Sscan(q.Get("_offset"), &off)
	_, _ = fmt.Sscan(q.Get("_limit"), &lim)
	total := len(items)
	off = min(off, len(items))
	page := items[off:min(off+lim, len(items))]
	if page == nil {
		page = []T{}
	}
	return page, map[string]any{"page": map[string]any{"offset": off, "limit": lim, "count": len(page), "total": total}}
}

// json renders the IP as the API does: a detached one has a null port_id.
func (ip *m2FakeIP) json() map[string]any {
	m := map[string]any{"id": ip.ID, "public_ip": ip.IP, "status": "created", "created_at": ip.CreatedAt, "port_id": nil}
	if ip.PortID != "" {
		m["port_id"] = ip.PortID
	}
	return m
}

func (f *m2Fake) ipOfPort(port string) *m2FakeIP {
	for _, ip := range f.ips {
		if !ip.Gone && port != "" && ip.PortID == port {
			return ip
		}
	}
	return nil
}

func (f *m2Fake) vmJSON(vm *m2FakeVM) map[string]any {
	iface := map[string]any{"id": vm.PortID, "name": "eth0", "primary": true, "security_groups": vm.SGs,
		"ip_addresses": map[string]any{"private_ipv4": "10.0.0.5"}}
	if ip := f.ipOfPort(vm.PortID); ip != nil {
		iface["associated_public_ipv4"] = ip.IP
	}
	out := map[string]any{"id": vm.ID, "name": vm.Name, "labels": vm.Labels, "state": vm.State, "status": vm.Status,
		"created_at": vm.CreatedAt.Format(time.RFC3339Nano), "network": map[string]any{"interfaces": []any{iface}},
		"machine_type": map[string]any{"id": "t1", "name": "BV1-1-10", "vcpus": 1, "ram": 1024, "disk": 10}}
	if vm.ErrorSlug != "" {
		out["error"] = map[string]string{"slug": vm.ErrorSlug, "message": cmp.Or(f.quotaMessage, "tenant acme-corp has no quota left")}
	}
	return out
}

// quotaHeld counts the VMs that hold quota: the live ones not in a
// creation error.
func (f *m2Fake) quotaHeld() int {
	n := 0
	for _, vm := range f.vms {
		if !vm.Gone && vm.ErrorSlug == "" {
			n++
		}
	}
	return n
}

// m2FakeCreate is the part of a create body the fake reads.
type m2FakeCreate struct {
	Name     string   `json:"name"`
	Labels   []string `json:"labels"`
	Instance struct {
		ID string `json:"id"`
	} `json:"instance"`
	Network *m2FakeNetwork `json:"network"`
}

// m2FakeNetwork is the network part of a VM create body.
type m2FakeNetwork struct {
	AssociatePublicIP *bool `json:"associate_public_ip"`
	Interface         *struct {
		SecurityGroups []struct {
			ID string `json:"id"`
		} `json:"security_groups"`
	} `json:"interface"`
}

// newPrivateVM adds a VM without a public IP, as a test fixture.
func (f *m2Fake) newPrivateVM(name string, labels []string) *m2FakeVM {
	return f.newVM(m2FakeCreate{Name: name, Network: &m2FakeNetwork{AssociatePublicIP: m2Ptr(false)}}, labels)
}

func (f *m2Fake) newVM(req m2FakeCreate, labels []string) *m2FakeVM {
	vm := &m2FakeVM{ID: f.id(), Name: req.Name, Labels: labels, State: "running", Status: "completed",
		PortID: f.id(), CreatedAt: time.Now().UTC(), hidden: f.hideNewVMs}
	public := true
	if req.Network != nil {
		if req.Network.AssociatePublicIP != nil {
			public = *req.Network.AssociatePublicIP
		}
		if req.Network.Interface != nil {
			for _, sg := range req.Network.Interface.SecurityGroups {
				vm.SGs = append(vm.SGs, sg.ID)
			}
		}
	}
	if f.extraSG != "" {
		vm.SGs = append(vm.SGs, f.extraSG)
	}
	f.vms = append(f.vms, vm)
	if public {
		f.ips = append(f.ips, &m2FakeIP{ID: f.id(), IP: fmt.Sprintf("203.0.113.%d", 100+f.seq%100), PortID: vm.PortID,
			CreatedAt: vm.CreatedAt.Format("2006-01-02T15:04:05.000000")})
	}
	return vm
}

// refuse answers a helper create of typ with the configured status, if
// any; it reports whether the create must still happen.
func (f *m2Fake) refuse(typ string, helper bool) (int, bool) {
	st := f.postStatus[typ]
	if !helper || st == 0 {
		return 0, true
	}
	return st, f.createAnyway
}

func (f *m2Fake) route(method, path string, q url.Values, body []byte, helper bool) (int, string) {
	p := path
	for _, pre := range []string{"/br-se1", "/br-ne1"} {
		if strings.HasPrefix(p, pre+"/") {
			p = strings.TrimPrefix(p, pre)
			break
		}
	}
	seg := strings.Split(strings.Trim(p, "/"), "/")
	last := seg[len(seg)-1]
	errBody := func(slug string) string {
		return m2FakeJSON(map[string]string{"slug": slug, "message": "tenant acme-corp, owner someone@example.com, ip 198.51.100.77"})
	}
	var req m2FakeCreate
	if method == http.MethodPost {
		_ = json.Unmarshal(body, &req)
	}

	switch {
	case method == http.MethodGet && p == "/compute/v1/instances":
		var list []map[string]any
		for _, vm := range f.vms {
			if vm.Gone {
				continue
			}
			if vm.hidden > 0 {
				vm.hidden--
				continue
			}
			if q.Get("name") == "" || strings.HasPrefix(vm.Name, q.Get("name")) {
				list = append(list, f.vmJSON(vm))
			}
		}
		page, meta := m2FakePage(list, q)
		return http.StatusOK, m2FakeJSON(map[string]any{"instances": page, "meta": meta})
	case method == http.MethodPost && p == "/compute/v1/instances":
		if helper {
			f.checkIntent(m2TypeVM, req.Name)
		} else {
			f.pluginCreates++
		}
		if f.rateLimitLabel != "" && slices.Contains(req.Labels, f.rateLimitLabel) {
			return http.StatusTooManyRequests, errBody("too_many_requests")
		}
		if f.labelRule != nil && f.labelRule(req.Labels) {
			return http.StatusUnprocessableEntity, errBody("generic")
		}
		if f.foldLabels {
			for i, l := range req.Labels {
				req.Labels[i] = strings.ToLower(l)
			}
		}
		if f.quota > 0 && f.quotaHeld() >= f.quota {
			if !f.quotaAsync {
				return http.StatusForbidden, errBody(f.quotaSlug)
			}
			vm := f.newVM(req, req.Labels)
			vm.State, vm.Status, vm.ErrorSlug = "error", cmp.Or(f.quotaStatus, "creating_error_quota_instance"), f.quotaSlug
			return http.StatusCreated, m2FakeJSON(map[string]string{"id": vm.ID})
		}
		st, create := f.refuse(m2TypeVM, helper)
		var vm *m2FakeVM
		if create {
			vm = f.newVM(req, req.Labels)
			if !helper && f.hidePluginVMs {
				vm.hidden = m2FakeForever
			}
			if !helper && f.pluginCreates == f.provisioningCreate {
				vm.State, vm.Status, f.provisioning = "new", "provisioning", vm
			}
			probes := 0
			for _, x := range f.vms {
				if !x.Gone && strings.HasPrefix(x.Name, m2Prefix+"probe-") {
					probes++
				}
			}
			f.maxProbeVMs = max(f.maxProbeVMs, probes)
		}
		if st != 0 {
			return st, errBody("fake_refused")
		}
		return http.StatusCreated, m2FakeJSON(map[string]string{"id": vm.ID})
	case len(seg) == 4 && seg[0] == "compute" && seg[2] == "instances":
		for _, vm := range f.vms {
			if vm.ID != last || vm.Gone {
				continue
			}
			if method == http.MethodGet {
				return http.StatusOK, m2FakeJSON(f.vmJSON(vm))
			}
			if method == http.MethodDelete {
				if vm.undeletable {
					return http.StatusConflict, errBody("fake_conflict")
				}
				if f.stuckProbeDeletes > 0 && strings.HasPrefix(vm.Name, m2Prefix+"probe-") {
					f.stuckProbeDeletes--
					return http.StatusConflict, errBody("fake_conflict")
				}
				if ip := f.ipOfPort(vm.PortID); ip != nil {
					if q.Get("delete_public_ip") == "true" {
						ip.Gone = true
					} else {
						ip.PortID = ""
					}
				}
				vm.Gone = true
				return http.StatusNoContent, ""
			}
		}
		return http.StatusNotFound, errBody("not_found")
	case method == http.MethodGet && p == "/compute/v1/instance-types":
		page, meta := m2FakePage([]map[string]any{{"id": "t1", "name": "BV1-1-10", "vcpus": 1, "ram": 1024, "disk": 10, "status": "active"}}, q)
		return http.StatusOK, m2FakeJSON(map[string]any{"instance_types": page, "meta": meta})
	case method == http.MethodGet && p == "/compute/v1/images":
		page, meta := m2FakePage([]map[string]any{{"id": "i1", "name": "cloud-ubuntu-24.04 LTS", "status": "active"}}, q)
		return http.StatusOK, m2FakeJSON(map[string]any{"images": page, "meta": meta})
	case method == http.MethodGet && p == "/compute/v1/images/custom":
		page, meta := m2FakePage([]map[string]any{}, q)
		return http.StatusOK, m2FakeJSON(map[string]any{"images": page, "meta": meta})
	case method == http.MethodGet && p == "/compute/v1/snapshots":
		var list []map[string]any
		for _, x := range f.snaps {
			if !x.Gone {
				list = append(list, map[string]any{"id": x.ID, "name": x.Name, "state": "available", "status": "completed"})
			}
		}
		page, meta := m2FakePage(list, q)
		return http.StatusOK, m2FakeJSON(map[string]any{"snapshots": page, "meta": meta})
	case method == http.MethodPost && p == "/compute/v1/snapshots":
		if helper {
			f.checkIntent(m2TypeSnapshot, req.Name)
		}
		st, create := f.refuse(m2TypeSnapshot, helper)
		var sn *m2FakeNamed
		if create {
			sn = &m2FakeNamed{ID: f.id(), Name: req.Name, Source: req.Instance.ID}
			f.snaps = append(f.snaps, sn)
		}
		if st != 0 {
			return st, errBody("fake_refused")
		}
		return http.StatusCreated, m2FakeJSON(map[string]string{"id": sn.ID})
	case len(seg) == 4 && seg[0] == "compute" && seg[2] == "snapshots":
		for _, x := range f.snaps {
			if x.ID != last || x.Gone {
				continue
			}
			switch method {
			case http.MethodGet:
				return http.StatusOK, m2FakeJSON(map[string]any{"id": x.ID, "name": x.Name, "state": "available", "status": "completed"})
			case http.MethodDelete:
				x.Gone = true
				return http.StatusNoContent, ""
			case http.MethodPost: // restore
				if helper {
					f.checkIntent(m2TypeVM, req.Name)
				}
				var labels []string
				if f.restoreInherits {
					for _, vm := range f.vms {
						if vm.ID == x.Source {
							labels = slices.Clone(vm.Labels)
						}
					}
				}
				st, create := f.refuse("restore", helper)
				var vm *m2FakeVM
				if create {
					vm = f.newVM(req, labels)
				}
				if st != 0 {
					return st, errBody("fake_refused")
				}
				return http.StatusAccepted, m2FakeJSON(map[string]string{"id": vm.ID})
			}
		}
		return http.StatusNotFound, errBody("not_found")
	case method == http.MethodGet && p == "/network/v0/public_ips":
		list := []map[string]any{}
		for _, ip := range f.ips {
			if !ip.Gone && !ip.hidden {
				list = append(list, ip.json())
			}
		}
		return http.StatusOK, m2FakeJSON(map[string]any{"public_ips": list})
	case method == http.MethodGet && strings.HasPrefix(p, "/network/v0/public_ips/"):
		for _, ip := range f.ips {
			if ip.ID == last && !ip.Gone {
				return http.StatusOK, m2FakeJSON(ip.json())
			}
		}
		return http.StatusNotFound, errBody("not_found")
	case method == http.MethodDelete && strings.HasPrefix(p, "/network/v0/public_ips/"):
		for _, ip := range f.ips {
			if ip.ID == last && !ip.Gone {
				ip.Gone = true
				return http.StatusNoContent, ""
			}
		}
		return http.StatusNotFound, errBody("not_found")
	case method == http.MethodGet && p == "/network/v0/security_groups":
		list := []map[string]any{}
		for _, x := range f.sgs {
			if !x.Gone {
				list = append(list, map[string]any{"id": x.ID, "name": x.Name, "status": "created"})
			}
		}
		return http.StatusOK, m2FakeJSON(map[string]any{"security_groups": list})
	case method == http.MethodPost && p == "/network/v0/security_groups":
		if helper {
			f.checkIntent(m2TypeSecurityGroup, req.Name)
		}
		st, create := f.refuse(m2TypeSecurityGroup, helper)
		var sg *m2FakeNamed
		if create {
			sg = &m2FakeNamed{ID: f.id(), Name: req.Name}
			f.sgs = append(f.sgs, sg)
			if q.Get("skip_default_rules") != "true" {
				f.rules[sg.ID] = append(f.rules[sg.ID], map[string]any{"id": f.id(), "direction": "ingress", "ethertype": "IPv4", "status": "created"})
			}
		}
		if st != 0 {
			return st, errBody("fake_refused")
		}
		return http.StatusOK, m2FakeJSON(map[string]string{"id": sg.ID})
	case method == http.MethodGet && len(seg) == 5 && seg[2] == "security_groups" && seg[4] == "rules":
		rules := f.rules[seg[3]]
		if rules == nil {
			rules = []map[string]any{}
		}
		return http.StatusOK, m2FakeJSON(map[string]any{"rules": rules})
	case method == http.MethodPost && len(seg) == 5 && seg[2] == "security_groups" && seg[4] == "rules":
		var rule map[string]any
		_ = json.Unmarshal(body, &rule)
		rule["id"], rule["status"] = f.id(), "created"
		f.rules[seg[3]] = append(f.rules[seg[3]], rule)
		return http.StatusOK, m2FakeJSON(map[string]string{"id": rule["id"].(string)})
	case method == http.MethodDelete && len(seg) == 4 && seg[2] == "security_groups":
		for _, x := range f.sgs {
			if x.ID == last && !x.Gone {
				x.Gone = true
				return http.StatusNoContent, ""
			}
		}
		return http.StatusNotFound, errBody("not_found")
	case method == http.MethodGet && p == "/profile/v0/ssh-keys":
		page, _ := m2FakePage([]map[string]any{{"id": "k1", "name": "m2t-key", "key": "ssh-ed25519 AAAA", "key_type": "ssh-ed25519"}}, q)
		return http.StatusOK, m2FakeJSON(map[string]any{"results": page})
	}
	return http.StatusBadRequest, errBody("fake_unrouted " + method + " " + p)
}

// m2FakeSettings is the runner's connector config for the plugin's Init.
func m2FakeSettings() provider.Settings {
	return provider.Settings{ConnectorConfig: provider.ConnectorConfig{Username: m2DefaultUsername}}
}

// m2FakeAudit checks the tenant after a run: nothing it created is left,
// nothing pre-existing (m2FakePreexisting and extra) was touched or even
// read by ID, every helper create had its intent line first, and no output
// leaks.
func m2FakeAudit(t *testing.T, f *m2Fake, env *m2Env, extra ...string) {
	t.Helper()
	for _, p := range m2FakeAuditProblems(f, env, extra...) {
		t.Error(p)
	}
}

// m2FakeAuditProblems is m2FakeAudit's findings, for a run whose own outcome
// is reported elsewhere.
func m2FakeAuditProblems(f *m2Fake, env *m2Env, extra ...string) []string {
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	pre := map[string]bool{}
	f.mu.Lock()
	for _, id := range slices.Concat(m2FakePreexisting, extra, f.external) {
		pre[id] = true
	}
	var left []string
	for _, vm := range f.vms {
		switch {
		case pre[vm.ID] && vm.Gone:
			add("pre-existing VM %s was deleted", vm.Name)
		case !pre[vm.ID] && !vm.Gone:
			left = append(left, "vm "+vm.Name)
		}
	}
	for _, ip := range f.ips {
		switch {
		case pre[ip.ID] && ip.Gone:
			add("pre-existing public IP %s was deleted", ip.ID)
		case !pre[ip.ID] && !ip.Gone:
			left = append(left, "public ip "+ip.ID)
		}
	}
	for _, x := range slices.Concat(f.snaps, f.sgs) {
		switch {
		case pre[x.ID] && x.Gone:
			add("pre-existing %s was deleted", x.Name)
		case !pre[x.ID] && !x.Gone:
			left = append(left, x.Name)
		}
	}
	violations := slices.Clone(f.violations)
	f.mu.Unlock()

	if len(left) > 0 {
		add("left in the tenant: %q", left)
	}
	for _, r := range f.Requests() {
		for id := range pre {
			if strings.Contains(r.Path, id) {
				add("request on a pre-existing resource: %s %s", r.Method, r.Path)
			}
		}
	}
	if len(violations) > 0 {
		add("creates without their intent line first: %q", violations)
	}
	for _, line := range env.sum.Lines() {
		for _, bad := range []string{m2FakeKey, "acme-corp", "someone@example.com", "198.51.100.77", "203.0.113."} {
			if strings.Contains(line, bad) {
				add("summary leaks %q: %q", bad, line)
			}
		}
		if m2UUIDRE.MatchString(line) {
			add("summary has a UUID: %q", line)
		}
	}
	raw, err := os.ReadFile(filepath.Join(env.cfg.LogDir(), env.raw.Name))
	if err != nil || bytes.Contains(raw, []byte(m2FakeKey)) {
		add("raw log: read error %v, has the key %v", err, bytes.Contains(raw, []byte(m2FakeKey)))
	}
	return problems
}

// m2FakeSession1 runs session 1 against tenant in a subtest and audits it.
func m2FakeSession1(t *testing.T, tenant *m2Fake) (*m2Fake, *m2Env) {
	f := m2InstallFake(t, tenant)
	env := m2FakeEnv(t, f, m2FakeSession)
	t.Run("session", func(t *testing.T) { m2RunSession1(t, env) })
	m2FakeAudit(t, f, env)
	return f, env
}

func TestM2_FakeSession1(t *testing.T) {
	f, env := m2FakeSession1(t, m2FakeTenant())
	lines := strings.Join(env.sum.Lines(), "\n")
	for _, want := range []string{
		"labels inherited by restored VM: false",
		"security groups of A1: 1 entries, only the session group true",
		"plugin leaked-IP check: deleted the leaked IP",
		"Update once running: states running x2, inventory log count 2",
		"Update after the deletes: 0 VMs reported, inventory log count 0",
		"Decrease on 2 decoys: 0 accepted, error returned true, refusal warnings 2, decoys untouched (GET 200, same state) true",
	} {
		if !strings.Contains(lines, want) {
			t.Errorf("summary lacks %q", want)
		}
	}
	// Each helper create is a single POST: two VMs from the plugin, a
	// snapshot, a restore and D2.
	if n := f.posts("/compute/v1/snapshots"); n != 1 {
		t.Errorf("%d snapshot creates, want 1", n)
	}
	if n := f.posts("/compute/v1/instances"); n != 3 {
		t.Errorf("%d VM creates, want 3 (A1, A2 by the plugin, D2 by the helper)", n)
	}
}

func TestM2_FakeSession1RestoreInherits(t *testing.T) {
	tenant := m2FakeTenant()
	tenant.restoreInherits = true
	_, env := m2FakeSession1(t, tenant)
	lines := strings.Join(env.sum.Lines(), "\n")
	if !strings.Contains(lines, "labels inherited by restored VM: true") || !strings.Contains(lines, "states seen during create (D1)") {
		t.Errorf("an inheriting restore did not lead to D1:\n%s", lines)
	}
}

// Another run uses the same session: its VM carries the session's group
// label. The claim fails, nothing is armed, and nothing is deleted.
func TestM2_FakeClaimCollision(t *testing.T) {
	tenant := m2FakeTenant()
	tenant.vms = append(tenant.vms, &m2FakeVM{ID: "00000000-0000-4000-d000-000000000051",
		Name: "m2t-" + m2FakeSession + "-aaaaaaaa", Labels: []string{m2SessionGroupLabel(m2FakeSession), m2Label},
		State: "running", Status: "completed", CreatedAt: time.Now().UTC()})
	f := m2InstallFake(t, tenant)
	env := m2FakeEnv(t, f, m2FakeSession)

	err := m2ClaimSession(t.Context(), env)
	if err == nil || !strings.Contains(err.Error(), "already has 1 resources") {
		t.Errorf("m2ClaimSession() = %v, want a collision", err)
	}
	if err := m2Armable(env); err == nil {
		t.Error("a session that failed its claim may be armed")
	}
	for _, r := range f.Requests() {
		if r.Method != http.MethodGet {
			t.Errorf("a failed claim sent %s %s", r.Method, r.Path)
		}
	}
	if _, err := os.Stat(env.cfg.LedgerPath()); err == nil {
		t.Error("a failed claim wrote the session ledger")
	}

	// The lock stays: the session can never be claimed again.
	tenant.mu.Lock()
	tenant.vms = tenant.vms[:len(tenant.vms)-1]
	tenant.mu.Unlock()
	if err := m2ClaimSession(t.Context(), env); err == nil || !strings.Contains(err.Error(), "already used") {
		t.Errorf("second claim = %v, want the session refused as used", err)
	}

	// A fresh session claims fine.
	env2 := m2FakeEnv(t, f, "20261025123046-beef")
	if err := m2ClaimSession(t.Context(), env2); err != nil || m2Armable(env2) != nil {
		t.Errorf("fresh session: claim %v, armable %v", err, m2Armable(env2))
	}
	env2.cfg.Session = ""
	if err := m2Armable(env2); err == nil {
		t.Error("a cleanup without a session may be armed")
	}
}

// The session cleanup on a tenant with other sessions' resources: it reads
// only its own ledger, selects VMs by the exact group label, and deletes
// what is its own, in order.
func TestM2_FakeScopedCleanup(t *testing.T) {
	f := m2InstallFake(t, m2FakeTenant())
	env := m2FakeEnv(t, f, m2FakeSession)
	f.mu.Lock()
	label := m2SessionGroupLabel(m2FakeSession)
	a1 := f.newVM(m2FakeCreate{Name: "m2t-" + m2FakeSession + "-0a0a0a0a"}, []string{label, m2Label})
	r := f.newVM(m2FakeCreate{Name: "m2t-" + m2FakeSession + "-0b0b0b0b"}, nil)
	a2 := f.newVM(m2FakeCreate{Name: "m2t-" + m2FakeSession + "-0c0c0c0c"}, []string{label, m2Label})
	leaked := f.ipOfPort(a2.PortID)
	a2.Gone, leaked.PortID = true, ""
	// The other session's VM carries a label that starts like this one's.
	labelOnly := &m2FakeVM{ID: f.id(), Name: "web-2", Labels: []string{label}, State: "running", Status: "completed"}
	f.vms = append(f.vms, labelOnly)
	snap := &m2FakeNamed{ID: f.id(), Name: "m2t-snap-" + m2FakeSession}
	sg := &m2FakeNamed{ID: f.id(), Name: "m2t-sg-" + m2FakeSession}
	f.snaps, f.sgs = append(f.snaps, snap), append(f.sgs, sg)
	f.mu.Unlock()
	if err := errors.Join(
		env.ledger.Created(m2TypeVM, r.Name, r.ID, http.StatusAccepted),
		env.ledger.Address(a2.Name, leaked.ID, leaked.IP),
		env.ledger.Created(m2TypeSnapshot, snap.Name, snap.ID, http.StatusCreated),
		env.ledger.Created(m2TypeSecurityGroup, sg.Name, sg.ID, http.StatusOK),
	); err != nil {
		t.Fatal(err)
	}

	rep := m2RunCleanup(t.Context(), env.client, env.ledger, env.cfg.Dir,
		m2CleanupOptions{Apply: true, Session: m2FakeSession, VMWait: time.Second, Poll: 10 * time.Millisecond}, func(string, ...any) {})
	if len(rep.Errs) > 0 || rep.Left() != 0 {
		t.Errorf("cleanup: errors %v, left %d", rep.Errs, rep.Left())
	}
	f.mu.Lock()
	gone := map[string]bool{"a1": a1.Gone, "r": r.Gone, "leaked ip": leaked.Gone, "snapshot": snap.Gone, "sg": sg.Gone}
	labelOnlyGone := labelOnly.Gone
	f.mu.Unlock()
	for what, g := range gone {
		if !g {
			t.Errorf("%s of this session was not deleted", what)
		}
	}
	if labelOnlyGone {
		t.Error("a VM without the m2t- prefix was deleted for its label")
	}
	m2FakeAudit(t, f, env, labelOnly.ID)

	// The order: VM deletes come before the detached IP's, which come before
	// the snapshot's and the security group's.
	var order []string
	for _, rq := range f.Requests() {
		if rq.Method == http.MethodDelete {
			switch {
			case strings.Contains(rq.Path, "/instances/"):
				order = append(order, m2TypeVM)
			case strings.Contains(rq.Path, "/public_ips/"):
				order = append(order, m2TypePublicIP)
			case strings.Contains(rq.Path, "/snapshots/"):
				order = append(order, m2TypeSnapshot)
			case strings.Contains(rq.Path, "/security_groups/"):
				order = append(order, m2TypeSecurityGroup)
			}
		}
	}
	if want := []string{m2TypeVM, m2TypeVM, m2TypePublicIP, m2TypeSnapshot, m2TypeSecurityGroup}; !slices.Equal(order, want) {
		t.Errorf("delete order %q, want %q", order, want)
	}
}

// A VM the plugin created shows in the listing only late: the session
// cleanup takes the inventory again and deletes it.
func TestM2_FakeListingLag(t *testing.T) {
	tenant := m2FakeTenant()
	// Left out of the first three listings: the first pass and the first
	// recheck miss it, the second recheck finds it.
	tenant.hideNewVMs = 3
	f := m2InstallFake(t, tenant)
	env := m2FakeEnv(t, f, m2FakeSession)
	if err := env.ledger.PluginCreate("m2t-"+m2FakeSession, 1); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	late := f.newVM(m2FakeCreate{Name: "m2t-" + m2FakeSession + "-0d0d0d0d"}, []string{m2SessionGroupLabel(m2FakeSession), m2Label})
	f.mu.Unlock()

	rep := m2RunCleanup(t.Context(), env.client, env.ledger, env.cfg.Dir,
		m2CleanupOptions{Apply: true, Session: m2FakeSession, VMWait: time.Second, Poll: 10 * time.Millisecond}, func(string, ...any) {})
	f.mu.Lock()
	gone := late.Gone
	f.mu.Unlock()
	if !gone || rep.Rechecks < 2 {
		t.Errorf("late VM deleted %v after %d rechecks; want deleted, then two quiet rechecks", gone, rep.Rechecks)
	}
	m2FakeAudit(t, f, env)
}

// m2FakeSweepCleanup is the session cleanup of the sweep tests.
func m2FakeSweepCleanup(ctx context.Context, env *m2Env, apply bool) *m2CleanupReport {
	return m2RunCleanup(ctx, env.client, env.ledger, env.cfg.Dir,
		m2CleanupOptions{Apply: apply, Session: m2FakeSession, VMWait: 200 * time.Millisecond, Poll: 10 * time.Millisecond},
		func(string, ...any) {})
}

// The listing never shows a VM the plugin created, nor a detached public IP
// of the ledger, while their IDs answer. The rechecks find nothing, so only
// the ledger read by ID sees them: a dry run names them and touches
// nothing, and the session cleanup deletes both and confirms them gone.
func TestM2_FakeLedgerSweep(t *testing.T) {
	f := m2InstallFake(t, m2FakeTenant())
	env := m2FakeEnv(t, f, m2FakeSession)
	label := m2SessionGroupLabel(m2FakeSession)
	f.mu.Lock()
	vm := f.newVM(m2FakeCreate{Name: "m2t-" + m2FakeSession + "-0e0e0e0e"}, []string{label, m2Label})
	vm.hidden = m2FakeForever
	vmIP := f.ipOfPort(vm.PortID)
	earlier := f.newVM(m2FakeCreate{Name: "m2t-" + m2FakeSession + "-0f0f0f0f"}, []string{label, m2Label})
	leaked := f.ipOfPort(earlier.PortID)
	earlier.Gone, leaked.PortID, leaked.hidden = true, "", true
	f.mu.Unlock()
	if err := errors.Join(
		env.ledger.PluginCreate("m2t-"+m2FakeSession, 2),
		env.ledger.CreatedAt(m2TypeVM, vm.Name, vm.ID, 0, vm.CreatedAt),
		env.ledger.CreatedAt(m2TypeVM, earlier.Name, earlier.ID, 0, earlier.CreatedAt),
		env.ledger.Address(earlier.Name, leaked.ID, leaked.IP),
	); err != nil {
		t.Fatal(err)
	}

	dry := m2FakeSweepCleanup(t.Context(), env, false)
	for _, r := range f.Requests() {
		if r.Method != http.MethodGet {
			t.Errorf("a dry run sent %s %s", r.Method, r.Path)
		}
	}
	if got, want := dry.UnconfirmedNames, []string{"vm " + vm.Name + ": dry run", "public_ip " + earlier.Name + ": dry run"}; !slices.Equal(got, want) {
		t.Errorf("dry run unconfirmed = %q, want %q", got, want)
	}
	if dry.Left() != 2 {
		t.Errorf("dry run left %d, want 2", dry.Left())
	}

	rep := m2FakeSweepCleanup(t.Context(), env, true)
	if len(rep.Errs) > 0 || rep.Left() != 0 || len(rep.UnconfirmedNames) > 0 {
		t.Errorf("cleanup: errors %v, left %d, unconfirmed %q", rep.Errs, rep.Left(), rep.UnconfirmedNames)
	}
	f.mu.Lock()
	gone := map[string]bool{"hidden vm": vm.Gone, "its public ip": vmIP.Gone, "hidden detached ip": leaked.Gone}
	f.mu.Unlock()
	for what, g := range gone {
		if !g {
			t.Errorf("%s was not deleted", what)
		}
	}
	if c := rep.count(m2TypeVM); c.Checked != 2 || c.Gone != 1 || c.Deleted != 1 {
		t.Errorf("vm counts = %+v; want 2 read by ID, 1 found gone, 1 deleted", *c)
	}
	if c := rep.count(m2TypePublicIP); c.Checked != 2 || c.Gone != 1 || c.Deleted != 1 {
		t.Errorf("public ip counts = %+v; want 2 read by ID (the VM's, recorded before its delete, and the detached one), 1 gone, 1 deleted", *c)
	}
	idx, err := m2ReadLedgerFiles(env.cfg.LedgerPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, typ := range []string{m2TypeVM, m2TypePublicIP} {
		for _, r := range idx.Records(typ) {
			if !r.Deleted {
				t.Errorf("%s %s has no deletion line after the cleanup", typ, r.Name)
			}
		}
	}
	m2FakeAudit(t, f, env)
}

// What the session cleanup cannot confirm gone counts as left, each one by
// name, and fails the armed cleanup: a VM that refuses its delete, a ledger
// ID that now names a VM without the m2t- prefix, which is never touched,
// and a record of another region, which this client cannot read.
func TestM2_FakeLedgerSweepUnconfirmed(t *testing.T) {
	f := m2InstallFake(t, m2FakeTenant())
	env := m2FakeEnv(t, f, m2FakeSession)
	f.mu.Lock()
	stuck := f.newPrivateVM("m2t-"+m2FakeSession+"-1a1a1a1a", nil)
	stuck.hidden, stuck.undeletable = m2FakeForever, true
	renamed := f.newPrivateVM("web-3", nil)
	f.mu.Unlock()
	const otherRegionID = "00000000-0000-4000-c000-999999999998"
	at := time.Now().UTC()
	if err := errors.Join(
		env.ledger.CreatedAt(m2TypeVM, stuck.Name, stuck.ID, 0, at),
		env.ledger.CreatedAt(m2TypeVM, "m2t-"+m2FakeSession+"-2b2b2b2b", renamed.ID, 0, at),
		env.ledger.append(m2LedgerEntry{Event: m2EventCreated, Type: m2TypeVM, Name: "m2t-" + m2FakeSession + "-3c3c3c3c",
			ID: otherRegionID, Region: RegionBRNE1, CreatedAt: &at}),
	); err != nil {
		t.Fatal(err)
	}

	tb := &m2RecordingTB{TB: t}
	sum := &m2Summary{}
	var rep *m2CleanupReport
	m2ArmCleanupWith(tb, sum, time.Time{}, false, nil, func(ctx context.Context, _ time.Duration, _ func(string, ...any)) *m2CleanupReport {
		rep = m2FakeSweepCleanup(ctx, env, true)
		return rep
	})
	errs := tb.finish()
	if rep.Left() != 3 || rep.count(m2TypeVM).Unconfirmed != 3 {
		t.Errorf("left %d, vm counts %+v; want 3 left, 3 not confirmed", rep.Left(), *rep.count(m2TypeVM))
	}
	for _, want := range []string{
		"vm m2t-" + m2FakeSession + "-1a1a1a1a: still exists",
		"vm m2t-" + m2FakeSession + "-2b2b2b2b: its ID now names a VM without the m2t- prefix, not touched",
		"vm m2t-" + m2FakeSession + "-3c3c3c3c: recorded in region br-ne1",
	} {
		if !slices.ContainsFunc(errs, func(e string) bool { return strings.Contains(e, want) }) {
			t.Errorf("the armed cleanup did not fail naming %q: %q", want, errs)
		}
	}
	if !slices.ContainsFunc(errs, func(e string) bool { return strings.Contains(e, "left 3 resources") }) {
		t.Errorf("the armed cleanup did not fail on what is left: %q", errs)
	}
	if !slices.ContainsFunc(sum.Lines(), func(l string) bool { return strings.Contains(l, "NOT CONFIRMED DELETED") }) {
		t.Errorf("the summary does not name the unconfirmed records: %q", sum.Lines())
	}
	for _, r := range f.Requests() {
		if strings.Contains(r.Path, otherRegionID) || (r.Method != http.MethodGet && strings.Contains(r.Path, renamed.ID)) {
			t.Errorf("the cleanup sent %s %s", r.Method, r.Path)
		}
	}

	// Once the VM accepts its delete, the cleanup removes it.
	f.mu.Lock()
	stuck.undeletable = false
	f.mu.Unlock()
	if rep := m2FakeSweepCleanup(t.Context(), env, true); rep.Left() != 2 {
		t.Errorf("second cleanup left %d, want the 2 records it may not touch", rep.Left())
	}
	f.mu.Lock()
	stuckGone, renamedGone := stuck.Gone, renamed.Gone
	renamed.Gone = true // a human removes it in the console
	f.mu.Unlock()
	if !stuckGone || renamedGone {
		t.Errorf("stuck VM deleted %v, renamed VM deleted %v; want true, false", stuckGone, renamedGone)
	}
	m2FakeAudit(t, f, env)
}

// A create is one POST, after its intent line. An ambiguous failure is
// resolved by the unique exact name when the resource exists, and leaves
// the intent open, named in the report, when it does not.
func TestM2_FakeCreates(t *testing.T) {
	tenant := m2FakeTenant()
	tenant.postStatus = map[string]int{m2TypeSnapshot: http.StatusServiceUnavailable}
	f := m2InstallFake(t, tenant)
	env := m2FakeEnv(t, f, m2FakeSession)
	ctx := t.Context()

	if _, err := m2CreateSnapshot(ctx, env, "m2t-snap-"+m2FakeSession, "00000000-0000-4000-c000-999999999999"); err == nil {
		t.Fatal("an ambiguous create of nothing succeeded")
	}
	if n := f.posts("/compute/v1/snapshots"); n != 1 {
		t.Errorf("%d POSTs for one create after a 503, want 1: creates are never retried", n)
	}
	idx, err := m2ReadLedgerFiles(env.cfg.LedgerPath())
	if err != nil {
		t.Fatal(err)
	}
	if got := idx.OpenIntentList(); !slices.Equal(got, []string{"snapshot m2t-snap-" + m2FakeSession}) {
		t.Errorf("open intents = %q", got)
	}
	rep := m2RunCleanup(ctx, env.client, env.ledger, env.cfg.Dir, m2CleanupOptions{Session: m2FakeSession}, func(string, ...any) {})
	if !slices.ContainsFunc(rep.Lines(), func(l string) bool {
		return strings.HasSuffix(l, "check the console: snapshot m2t-snap-"+m2FakeSession)
	}) {
		t.Errorf("the report does not name the open intent: %q", rep.Lines())
	}

	// The same 503, but the API created the VM anyway: resolved by name.
	tenant.mu.Lock()
	tenant.postStatus, tenant.createAnyway = map[string]int{m2TypeVM: http.StatusBadGateway}, true
	tenant.mu.Unlock()
	name := "m2t-probe-" + m2RandomHex(4)
	id, err := m2CreateVM(ctx, env, m2VMSpec{Name: name, Labels: []string{m2Label}})
	if err != nil || id == "" {
		t.Fatalf("m2CreateVM after an ambiguous 502 = %q, %v; want the ID found by name", id, err)
	}
	if idx, _ := m2ReadLedgerFiles(env.cfg.LedgerPath()); idx != nil {
		if rec, ok := idx.Lookup(m2TypeVM, id); !ok || rec.Name != name {
			t.Errorf("the resolved VM is not in the ledger: %+v", rec)
		}
	}
	rep = m2RunCleanup(ctx, env.client, env.ledger, env.cfg.Dir,
		m2CleanupOptions{Apply: true, Session: m2FakeSession, VMWait: time.Second, Poll: 10 * time.Millisecond}, func(string, ...any) {})
	if rep.Left() != 0 || len(rep.Errs) > 0 {
		t.Errorf("cleanup after the resolved create: left %d, errors %v", rep.Left(), rep.Errs)
	}

	// A refused create (4xx) closes its intent: nothing may exist.
	tenant.mu.Lock()
	tenant.postStatus, tenant.createAnyway = map[string]int{m2TypeVM: http.StatusBadRequest}, false
	tenant.mu.Unlock()
	if _, err := m2CreateVM(ctx, env, m2VMSpec{Name: "m2t-probe-" + m2RandomHex(4)}); err == nil {
		t.Error("a refused create succeeded")
	}
	if idx, _ := m2ReadLedgerFiles(env.cfg.LedgerPath()); idx.OpenIntents() != 1 {
		t.Errorf("open intents after a 400 = %d, want still 1 (the snapshot)", idx.OpenIntents())
	}
	m2FakeAudit(t, f, env)
}

// Once the watchdog has fired, no create starts: the helper's are refused
// before their intent line, and the plugin's Increase stops on its
// context.
func TestM2_FakeHalt(t *testing.T) {
	f := m2InstallFake(t, m2FakeTenant())
	env := m2FakeEnv(t, f, m2FakeSession)
	env.halt.Raise()

	if _, err := m2CreateVM(t.Context(), env, m2VMSpec{Name: "m2t-probe-" + m2RandomHex(4)}); !errors.Is(err, errM2Halted) {
		t.Errorf("m2CreateVM after the halt = %v", err)
	}
	if _, err := m2CreateSecurityGroup(t.Context(), env.client, env.ledger, "m2t-sg-"+m2FakeSession, ""); !errors.Is(err, errM2Halted) {
		t.Errorf("m2CreateSecurityGroup after the halt = %v", err)
	}
	if err := env.ledger.PluginCreate("m2t-"+m2FakeSession, 2); !errors.Is(err, errM2Halted) {
		t.Errorf("PluginCreate after the halt = %v", err)
	}
	if _, err := os.Stat(env.cfg.LedgerPath()); err == nil {
		t.Error("the halted creates wrote ledger lines")
	}

	data, err := json.Marshal(m2PluginConfig(env.cfg, env.cfg.GroupName(), 2, false))
	if err != nil {
		t.Fatal(err)
	}
	g := &InstanceGroup{}
	if err := json.Unmarshal(data, g); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Init(t.Context(), nil, m2FakeSettings()); err != nil {
		t.Fatalf("plugin Init: %v", err)
	}
	ctx, cancel := env.halt.Bind(t.Context())
	defer cancel()
	if n, err := g.Increase(ctx, 2); n != 0 || err == nil {
		t.Errorf("Increase after the halt = %d, %v", n, err)
	}
	for _, r := range f.Requests() {
		if r.Method != http.MethodGet {
			t.Errorf("a halted run sent %s %s", r.Method, r.Path)
		}
	}
	m2FakeAudit(t, f, env)
}

// The ledger read by ID deletes a public IP only under the public IP rule.
// A ledgered IP attached to a port, one whose ledger owner lacks the m2t-
// prefix, and one at another address than the ledger's are never touched:
// each is reported as not confirmed deleted, with why, and counts as left.
func TestM2_FakeLedgerSweepIPRule(t *testing.T) {
	f := m2InstallFake(t, m2FakeTenant())
	env := m2FakeEnv(t, f, m2FakeSession)
	f.mu.Lock()
	// Not M2 VMs: the first holds the attached IP, the other two left their
	// IPs detached.
	host := f.newVM(m2FakeCreate{Name: "web-7"}, nil)
	attached := f.ipOfPort(host.PortID)
	left8 := f.newVM(m2FakeCreate{Name: "web-8"}, nil)
	foreign := f.ipOfPort(left8.PortID)
	left9 := f.newVM(m2FakeCreate{Name: "web-9"}, nil)
	moved := f.ipOfPort(left9.PortID)
	left8.Gone, foreign.PortID, left9.Gone, moved.PortID = true, "", true, ""
	f.mu.Unlock()
	owner := "m2t-" + m2FakeSession + "-4d4d4d4d"
	if err := errors.Join(
		env.ledger.Address(owner, attached.ID, attached.IP),
		env.ledger.Address("web-8", foreign.ID, foreign.IP),
		env.ledger.Address(owner, moved.ID, "203.0.113.250"),
	); err != nil {
		t.Fatal(err)
	}

	rep := m2FakeSweepCleanup(t.Context(), env, true)
	if c := rep.count(m2TypePublicIP); c.Unconfirmed != 3 || c.Deleted != 0 || rep.Left() != 3 {
		t.Errorf("public ip counts %+v, left %d; want 3 not confirmed, none deleted, 3 left", *c, rep.Left())
	}
	for _, want := range []string{
		"public_ip " + owner + ": attached to a port, not touched",
		"public_ip web-8: ledger owner without the m2t- prefix, not touched",
		"public_ip " + owner + ": address differs from the ledger, not touched",
	} {
		if !slices.Contains(rep.UnconfirmedNames, want) {
			t.Errorf("the report does not say %q: %q", want, rep.UnconfirmedNames)
		}
	}
	for _, r := range f.Requests() {
		if r.Method == http.MethodDelete {
			t.Errorf("the cleanup sent %s %s", r.Method, r.Path)
		}
	}
	f.mu.Lock()
	for _, ip := range []*m2FakeIP{attached, foreign, moved} {
		if ip.Gone {
			t.Errorf("public IP %s was deleted", ip.ID)
		}
		ip.Gone = true // a human removes it in the console
	}
	host.Gone = true
	f.mu.Unlock()
	m2FakeAudit(t, f, env)
}

// m2CountingTransport fails every request and counts them: it stands for
// the real network in the transport test.
type m2CountingTransport struct{ n atomic.Int32 }

func (c *m2CountingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	c.n.Add(1)
	return nil, errors.New("counting transport: blocked")
}

// The helper client uses the transport it was given, whatever
// http.DefaultTransport holds. A fake run refuses to start until the fake
// is http.DefaultTransport, where the plugin's client takes it at Init; and
// a real run refuses a fake there.
func TestM2_FakeTransport(t *testing.T) {
	network := &m2CountingTransport{}
	prev := http.DefaultTransport
	http.DefaultTransport = network
	t.Cleanup(func() { http.DefaultTransport = prev })

	f := m2FakeTenant()
	f.rules = map[string][]map[string]any{}
	if err := m2CheckFakeInstalled(f); err == nil {
		t.Error("a fake run may start while the plugin's client would take the network")
	}

	t.Setenv(APIKeyEnv, m2FakeKey)
	cfg, err := m2LoadConfig(func(k string) (string, bool) {
		return map[string]string{"M2_SESSION": m2FakeSession}[k], k == "M2_SESSION"
	},
		t.TempDir(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	env := m2NewEnv(t, cfg, m2FakeKey, f)
	if err := env.client.CheckCredentials(t.Context()); err != nil {
		t.Fatalf("CheckCredentials through the fake = %v", err)
	}
	if n := network.n.Load(); n != 0 || len(f.Requests()) != 1 {
		t.Errorf("the helper sent %d requests to http.DefaultTransport and %d to its own transport; want 0 and 1", n, len(f.Requests()))
	}
	if _, err := m2NewClient(m2FakeKey, cfg.Region, nil, env.raw, env.stats); err == nil {
		t.Error("a helper client was built without a transport")
	}

	m2InstallFake(t, f)
	if err := m2CheckFakeInstalled(f); err != nil {
		t.Errorf("an installed fake was refused: %v", err)
	}
	if err := m2CheckRealTransport(http.DefaultTransport); err == nil {
		t.Error("a real run may start against the fake tenant")
	}
	if err := m2CheckRealTransport(network); err != nil {
		t.Errorf("a real transport was refused: %v", err)
	}
}
