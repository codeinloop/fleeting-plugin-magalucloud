//go:build integration

package magalucloud

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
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
	"github.com/MagaluCloud/mgc-sdk-go/network"
	"github.com/hashicorp/go-hclog"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"

	"gitlab.com/codeinloop/fleeting-plugin-magalucloud/internal/mgcclient"
)

const (
	m2StatePoll       = 2 * time.Second
	m2SlowPoll        = 10 * time.Second
	m2CreateWait      = 12 * time.Minute
	m2DeleteWait      = 10 * time.Minute
	m2SnapshotWait    = 40 * time.Minute
	m2RestoreWait     = 20 * time.Minute
	m2PublicIPWait    = 3 * time.Minute
	m2ListedWait      = time.Minute
	m2SGDeleteWait    = 5 * time.Minute
	m2CreationTimeout = "10m"
)

const m2Session1WorstCase = m2ListedWait + m2CreateWait +
	m2DeleteWait + 2*m2PublicIPWait +
	m2SnapshotWait + m2RestoreWait +
	m2CreateWait + m2DeleteWait +
	m2DeleteWait + m2PublicIPWait +
	m2DeleteWait + m2SGDeleteWait

const m2Session1Margin = 15 * time.Minute

var m2Session1Need = m2Session1WorstCase + m2Session1Margin

var (
	m2ListedFor  = m2ListedWait
	m2ListedPoll = m2StatePoll
)

func m2CheckDeadline(now, deadline time.Time, hasDeadline bool, need time.Duration, what string) error {
	if !hasDeadline || deadline.Sub(now) >= need {
		return nil
	}
	return fmt.Errorf("the -timeout deadline is %s away, %s needs at least %s (worst-case waits plus margin): run with -timeout %dm or more",
		deadline.Sub(now).Round(time.Minute), what, need, m2SuggestTimeout(need))
}

func m2SuggestTimeout(need time.Duration) int {
	return int((need+time.Minute+10*time.Minute-1)/(10*time.Minute)) * 10
}

const m2Gone = "404"

const m2UnknownVMID = "00000000-0000-4000-8000-000000000000"

var m2Label63 = "m2-" + strings.Repeat("x", 60)

func TestM2_Session1(t *testing.T) {
	m2RunSession1(t, m2Setup(t))
}

func m2RunSession1(t *testing.T, env *m2Env) {
	deadline, hasDeadline := t.Deadline()
	if err := m2CheckDeadline(time.Now(), deadline, hasDeadline, m2Session1Need, "session 1"); err != nil {
		t.Fatal(err)
	}
	if env.cfg.SSHKeyName == "" {
		t.Fatal("M2_SSH_KEY_NAME is empty: set it to the name of the SSH key registered in the console")
	}
	if err := m2ClaimSession(t.Context(), env); err != nil {
		m2Fatalf(t, "claiming the session, nothing armed or created: %v", err)
	}
	s := &m2S1{
		env:   env,
		plog:  &m2LogBuffer{},
		group: env.cfg.GroupName(),
		label: m2SessionGroupLabel(env.cfg.Session),
		roles: map[string]string{},
	}

	t.Cleanup(s.reportUsage)
	m2ArmCleanup(t, env)

	if !t.Run("Setup", s.setup) {
		return
	}
	if !t.Run("T02_Lifecycle", s.t02Lifecycle) {
		s.abort("T02 failed")
	}
	t.Run("T05_LeakedIP", s.t05LeakedIP)
	t.Run("T03_SnapshotLabels", s.t03SnapshotLabels)
	t.Run("T04_GroupIsolation", s.t04GroupIsolation)
	t.Run("T02_Delete", s.t02Delete)
	t.Run("Teardown", s.teardown)
}

type m2S1 struct {
	env *m2Env
	g   *InstanceGroup

	plog   *m2LogBuffer
	group  string
	label  string
	sgID   string
	sgName string

	a1, a2 *m2S1VM
	r      *m2S1VM

	rIsMember bool
	snapID    string
	snapName  string

	mu    sync.Mutex
	roles map[string]string

	aborted string
}

func (s *m2S1) abort(why string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.aborted == "" {
		s.aborted = why
	}
}

func (s *m2S1) mayCreate(t *testing.T) {
	t.Helper()
	s.mu.Lock()
	why := s.aborted
	s.mu.Unlock()
	switch {
	case why != "":
		t.Skip("creating nothing more: " + why)
	case s.env.halt.Raised():
		t.Skip("creating nothing more: the watchdog fired")
	}
}

type m2S1VM struct {
	Role        string
	ID          string
	Name        string
	CreatedAt   time.Time
	Labels      []string
	PrivateIPv4 string
	PublicIPv4  string
	PortID      string
	PublicIPID  string

	IPInLedger bool

	SecurityGroups []string
	State          string
	Gone           bool
}

func (s *m2S1) setRole(id, role string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.roles[id] = role
}

type m2LogBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *m2LogBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *m2LogBuffer) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Len()
}

func (l *m2LogBuffer) Since(mark int) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()[mark:]
}

func m2RandomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *m2S1) read(ctx context.Context, v *m2S1VM) (string, error) {
	inst, err := s.env.client.GetInstance(ctx, v.ID)
	if m2IsNotFound(err) {
		v.Gone = true
		return m2Gone, nil
	}
	if err != nil {
		return "", err
	}
	v.Name = m2Deref(inst.Name)
	v.CreatedAt = inst.CreatedAt
	v.Labels = m2Deref(inst.Labels)
	v.State = inst.State + "/" + inst.Status
	if p := m2PrimaryInterface(inst); p != nil {
		v.PortID, v.PrivateIPv4, v.PublicIPv4 = p.ID, p.IpAddresses.PrivateIpv4, m2Deref(p.AssociatedPublicIpv4)
	}
	v.SecurityGroups = nil
	if inst.Network != nil && inst.Network.Interfaces != nil {
		for _, iface := range *inst.Network.Interfaces {
			v.SecurityGroups = append(v.SecurityGroups, m2Deref(iface.SecurityGroups)...)
		}
	}
	return v.State, nil
}

func m2OnlySessionSG(entries []string, id, name string) bool {
	return len(entries) > 0 && !slices.ContainsFunc(entries, func(e string) bool { return e != id && e != name })
}

type m2Transition struct {
	State string
	At    time.Duration
}

func m2Transitions(ts []m2Transition) string {
	parts := make([]string, len(ts))
	for i, tr := range ts {
		parts[i] = tr.State + "@" + tr.At.Round(time.Second).String()
	}
	return "[" + strings.Join(parts, " ") + "]"
}

func m2Watch(ctx context.Context, interval, timeout time.Duration, read func(context.Context) (string, error), done func(string) bool) ([]m2Transition, bool) {
	start := time.Now()
	var ts []m2Transition
	for {
		st, err := read(ctx)
		if err == nil {
			if len(ts) == 0 || ts[len(ts)-1].State != st {
				ts = append(ts, m2Transition{State: st, At: time.Since(start)})
			}
			if done(st) {
				return ts, true
			}
		}
		if time.Since(start) > timeout {
			return ts, false
		}
		select {
		case <-ctx.Done():
			return ts, false
		case <-time.After(interval):
		}
	}
}

func m2Running(st string) bool { return st == "running/completed" }

func m2Errored(st string) bool { return strings.Contains(st, "error") }

func m2CreateDone(st string) bool { return m2Running(st) || m2Errored(st) || st == m2Gone }

func m2IsGone(st string) bool { return st == m2Gone }

func (s *m2S1) watchVMs(ctx context.Context, vms []*m2S1VM, timeout time.Duration, done func(string) bool) (map[string][]m2Transition, map[string]bool) {
	var mu sync.Mutex
	trans, ok := map[string][]m2Transition{}, map[string]bool{}
	var wg sync.WaitGroup
	for _, v := range vms {
		wg.Go(func() {
			ts, reached := m2Watch(ctx, m2StatePoll, timeout, func(ctx context.Context) (string, error) { return s.read(ctx, v) }, done)
			mu.Lock()
			defer mu.Unlock()
			trans[v.ID], ok[v.ID] = ts, reached
		})
	}
	wg.Wait()
	return trans, ok
}

func (s *m2S1) pluginLogger() hclog.Logger {
	return m2PluginLogger(s.env, s.plog)
}

func m2PluginLogger(env *m2Env, plog *m2LogBuffer) hclog.Logger {
	return hclog.New(&hclog.LoggerOptions{
		Name:   "plugin",
		Output: io.MultiWriter(env.raw.Writer, plog),
		Level:  hclog.Trace,
	})
}

func (s *m2S1) update(t *testing.T) map[string]provider.State {
	t.Helper()
	got := map[string]provider.State{}
	if err := s.g.Update(t.Context(), func(id string, st provider.State) { got[id] = st }); err != nil {
		m2Errorf(t, "plugin Update: %s", m2PluginError(err))
	}
	return got
}

func m2StateCounts(states map[string]provider.State) string {
	counts := map[string]int{}
	for _, st := range states {
		counts[string(st)]++
	}
	parts := make([]string, 0, len(counts))
	for _, st := range slices.Sorted(maps.Keys(counts)) {
		parts = append(parts, fmt.Sprintf("%s x%d", st, counts[st]))
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, ", ")
}

var m2InventoryRE = regexp.MustCompile(`instance group inventory:[^\n]*?\scount=(\d+)`)

var m2CreatedRE = regexp.MustCompile(`instance created:[^\n]*?\sinstance=(\S+)[^\n]*?\sname=(\S+)`)

func m2PluginCreated(logs string) [][2]string {
	matches := m2CreatedRE.FindAllStringSubmatch(logs, -1)
	out := make([][2]string, 0, len(matches))
	for _, m := range matches {
		out = append(out, [2]string{m[1], m[2]})
	}
	return out
}

func m2InventoryCount(logs string) int {
	m := m2InventoryRE.FindAllStringSubmatch(logs, -1)
	if len(m) == 0 {
		return -1
	}
	n, err := strconv.Atoi(m[len(m)-1][1])
	if err != nil {
		return -1
	}
	return n
}

func m2LeakedIPOutcome(logs string) string {
	for _, o := range []struct{ needle, outcome string }{
		{"could not delete leaked public IP", "delete failed, will retry"},
		{"deleted leaked public IP", "deleted the leaked IP"},
		{"was created at another time", "left it: created at another time"},
		{"has no comparable created_at", "left it: no comparable created_at"},
		{"now attached elsewhere", "left it: attached elsewhere"},
		{"public IP of deleted instance released", "released by the API"},
		{"could not list public IPs", "public IP listing failed"},
	} {
		if strings.Contains(logs, o.needle) {
			return o.outcome
		}
	}
	return "no check logged"
}

type m2RawPublicIP struct {
	ID          string          `json:"id"`
	PortID      json.RawMessage `json:"port_id"`
	CreatedAt   string          `json:"created_at"`
	Status      string          `json:"status"`
	Description *string         `json:"description"`
	ExternalID  *string         `json:"external_id"`
}

func m2ParseRawPublicIPs(body []byte) (map[string]m2RawPublicIP, error) {
	var resp struct {
		PublicIPs []m2RawPublicIP `json:"public_ips"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("decoding public ips: %w", err)
	}
	out := make(map[string]m2RawPublicIP, len(resp.PublicIPs))
	for _, ip := range resp.PublicIPs {
		out[ip.ID] = ip
	}
	return out, nil
}

func m2JSONForm(raw json.RawMessage) string {
	switch s := strings.TrimSpace(string(raw)); s {
	case "":
		return "absent"
	case "null":
		return "null"
	case `""`:
		return "empty string"
	default:
		return "set"
	}
}

var m2TimestampZoneRE = regexp.MustCompile(`(Z|[+-]\d{2}:?\d{2})$`)

func m2TimestampZone(s string) string {
	if s == "" {
		return "empty"
	}
	_, clock, ok := strings.Cut(s, "T")
	if !ok {
		return "unparsed"
	}
	if m := m2TimestampZoneRE.FindString(clock); m != "" {
		return m
	}
	return "none"
}

func m2ParseTimestamp(s string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("unparsable timestamp of %d characters", len(s))
}

const m2ClockWindow = 10 * time.Minute

func m2ClassifyClock(d time.Duration) string {
	switch {
	case d.Abs() <= m2ClockWindow:
		return "consistent with UTC"
	case (d + 3*time.Hour).Abs() <= m2ClockWindow:
		return "consistent with UTC-3 (Brasilia time) written without a zone"
	default:
		return "inconclusive"
	}
}

func m2Signed(d time.Duration) string {
	d = d.Round(time.Second)
	if d >= 0 {
		return "+" + d.String()
	}
	return d.String()
}

func m2WriteUserData(cfg m2Config) (string, error) {
	path, _, err := m2WriteCanaryUserData(cfg)
	return path, err
}

func m2WriteCanaryUserData(cfg m2Config) (path, canary string, err error) {
	path = filepath.Join(cfg.LogDir(), "user-data.yaml")
	canary = m2RandomHex(16)
	content := "#cloud-config\n# m2 canary " + canary + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return "", "", fmt.Errorf("writing user data: %w", err)
	}
	return path, canary, nil
}

func (s *m2S1) setup(t *testing.T) {
	ctx, env := t.Context(), s.env

	var err error
	start := time.Now()
	s.sgName = m2Prefix + "sg-" + env.cfg.Session
	s.sgID, err = m2CreateSecurityGroup(ctx, env.client, env.ledger, s.sgName, "")
	if err != nil {
		m2Fatalf(t, "creating the session security group: %v", err)
	}
	env.sum.Addf("session security group: created in %s, no ingress rule, egress to any address", time.Since(start).Round(time.Second))

	userData, err := m2WriteUserData(env.cfg)
	if err != nil {
		m2Fatalf(t, "%v", err)
	}
	pc := m2PluginConfig(env.cfg, s.group, 3, true)
	pc["security_group_ids"] = []string{s.sgID}
	pc["creation_timeout"] = m2CreationTimeout
	pc["user_data_file"] = userData
	data, err := json.Marshal(pc)
	if err != nil {
		m2Fatalf(t, "%v", err)
	}
	s.g = &InstanceGroup{}
	if err := json.Unmarshal(data, s.g); err != nil {
		m2Fatalf(t, "decoding the plugin config: %v", err)
	}

	start = time.Now()
	info, err := s.g.Init(ctx, s.pluginLogger(), provider.Settings{
		ConnectorConfig: provider.ConnectorConfig{Username: env.cfg.Username},
	})
	if err != nil {
		m2Fatalf(t, "plugin Init: %s", m2PluginError(err))
	}
	env.sum.Addf("plugin Init: ok in %s, max size %d", time.Since(start).Round(time.Millisecond), info.MaxSize)
}

func (s *m2S1) t02Lifecycle(t *testing.T) {
	ctx, env, c := t.Context(), s.env, s.env.client

	if before := s.update(t); len(before) != 0 {
		m2Fatalf(t, "the group of this session already has %d VMs: use a new M2_SESSION", len(before))
	}

	if err := c.CheckCredentials(ctx); err != nil {
		m2Fatalf(t, "reading the server clock: %v", err)
	}
	serverBefore := env.stats.ServerDate()

	if err := env.ledger.PluginCreate(s.group, 2); err != nil {
		m2Fatalf(t, "recording the plugin create, nothing created: %v", err)
	}
	mark := s.plog.Len()
	start := time.Now()
	ictx, cancel := env.halt.Bind(ctx)
	n, err := s.g.Increase(ictx, 2)
	cancel()
	env.sum.Addf("T02 Increase(2): %d accepted in %s", n, time.Since(start).Round(time.Millisecond))
	for _, pc := range m2PluginCreated(s.plog.Since(mark)) {
		if lerr := env.ledger.CreatedAt(m2TypeVM, pc[1], pc[0], 0, time.Now()); lerr != nil {
			m2Errorf(t, "recording a plugin VM: %v", lerr)
		}
	}
	if err != nil || n != 2 {
		m2Fatalf(t, "Increase(2) = %d, %s", n, m2ErrString(err))
	}

	var states map[string]provider.State
	start = time.Now()
	for {
		states = s.update(t)
		if len(states) >= 2 || time.Since(start) > m2ListedFor {
			break
		}
		time.Sleep(m2ListedPoll)
	}
	env.sum.Addf("T02 Update after Increase: %d VMs listed within %s, states: %s",
		len(states), time.Since(start).Round(time.Second), m2StateCounts(states))
	if len(states) != 2 {
		m2Fatalf(t, "Update reports %d VMs after Increase(2), want 2", len(states))
	}

	ids := slices.Sorted(maps.Keys(states))
	s.a1, s.a2 = &m2S1VM{Role: "A1", ID: ids[0]}, &m2S1VM{Role: "A2", ID: ids[1]}
	vms := []*m2S1VM{s.a1, s.a2}
	for _, v := range vms {
		s.setRole(v.ID, v.Role)
		if len(v.ID) != 36 || !m2UUIDRE.MatchString(v.ID) {
			m2Errorf(t, "Update reported an ID that is not a UUID: %q", v.ID)
		}
		if _, err := s.read(ctx, v); err != nil || v.Gone {
			m2Fatalf(t, "reading %s: %s", v.Role, m2ErrString(err))
		}

		if err := env.ledger.CreatedAt(m2TypeVM, v.Name, v.ID, 0, v.CreatedAt); err != nil {
			m2Errorf(t, "recording %s: %v", v.Role, err)
		}
	}

	trans, reached := s.watchVMs(ctx, vms, m2CreateWait, m2CreateDone)
	for _, v := range vms {
		env.sum.Addf("T02 states seen during create (%s): %s", v.Role, m2Transitions(trans[v.ID]))
		if !reached[v.ID] || !m2Running(v.State) {
			m2Fatalf(t, "%s did not reach running/completed: %s", v.Role, v.State)
		}
	}

	exposed := false
	for _, v := range vms {
		only := m2OnlySessionSG(v.SecurityGroups, s.sgID, s.sgName)
		env.sum.Addf("T02 security groups of %s: %d entries, only the session group %v", v.Role, len(v.SecurityGroups), only)
		exposed = exposed || !only
	}
	if exposed {
		env.sum.Addf("T02 finding: a VM with a public IP has a security group other than the session's (or none reported); deleting the VMs now")
		s.deleteVMs(t, "T02 VMs with a public IP", vms)
		m2Fatalf(t, "a VM with a public IP is not guarded by the session security group alone")
	}

	mark = s.plog.Len()
	states = s.update(t)
	env.sum.Addf("T02 Update once running: states %s, inventory log count %d",
		m2StateCounts(states), m2InventoryCount(s.plog.Since(mark)))
	for _, v := range vms {
		if states[v.ID] != provider.StateRunning {
			m2Errorf(t, "Update reports %s as %q, want running", v.Role, states[v.ID])
		}
	}

	want := []string{s.label, m2Label}
	for _, v := range vms {
		same := slices.Equal(v.Labels, want)
		env.sum.Addf("T02 labels of %s returned exactly as sent (order, case): %v", v.Role, same)
		if !same {
			m2Errorf(t, "%s labels = %q, want %q", v.Role, v.Labels, want)
		}

		info, err := s.g.ConnectInfo(ctx, v.ID)
		internal := err == nil && v.PrivateIPv4 != "" && info.InternalAddr == v.PrivateIPv4
		external := err == nil && v.PublicIPv4 != "" && info.ExternalAddr == v.PublicIPv4
		hb := s.g.Heartbeat(ctx, v.ID)
		env.sum.Addf("T02 %s: ConnectInfo internal addr is the private IPv4 %v, external addr is the public IPv4 %v; Heartbeat nil %v",
			v.Role, internal, external, hb == nil)
		if !internal || !external || hb != nil {
			m2Errorf(t, "%s: ConnectInfo %s, Heartbeat %s", v.Role, m2ErrString(err), m2ErrString(hb))
		}
	}

	s.t02PublicIPs(t, serverBefore)

	for _, f := range []string{s.group + "-", s.group + "_"} {
		found, err := c.ListInstancesNamed(ctx, f)
		if err != nil {
			m2Errorf(t, "listing with name filter %q: %v", f, err)
			continue
		}
		ours := 0
		for _, inst := range found {
			if inst.ID == s.a1.ID || inst.ID == s.a2.ID {
				ours++
			}
		}
		env.sum.Addf("T02 name filter %q: %d results, %d of the 2 session VMs", f, len(found), ours)
	}
}

func (s *m2S1) t02PublicIPs(t *testing.T, serverBefore time.Time) {
	ctx, env := t.Context(), s.env
	bodyCtx, body := m2WithBody(ctx)
	ips, err := env.client.ListPublicIPs(bodyCtx)
	if err != nil {
		m2Errorf(t, "listing public ips: %v", err)
		return
	}
	raw, err := m2ParseRawPublicIPs(body.Bytes())
	if err != nil {
		m2Errorf(t, "%v", err)
		return
	}

	for _, v := range []*m2S1VM{s.a1, s.a2} {
		i := slices.IndexFunc(ips, func(ip network.PublicIPResponse) bool {
			return v.PortID != "" && m2Deref(ip.PortID) == v.PortID
		})
		if i < 0 {
			m2Errorf(t, "no public IP is attached to the primary port of %s", v.Role)
			continue
		}
		v.PublicIPID = m2Deref(ips[i].ID)
		addr := m2Deref(ips[i].PublicIP)

		if err := env.ledger.AddressAt(v.Name, v.PublicIPID, addr, v.CreatedAt); err != nil {
			m2Errorf(t, "recording the public IP of %s, so it will not be leaked on purpose: %v", v.Role, err)
		} else {
			v.IPInLedger = true
		}
		if addr != v.PublicIPv4 {
			m2Errorf(t, "the public IP on the port of %s is not the address the VM reports", v.Role)
		}

		r := raw[v.PublicIPID]
		zone := m2TimestampZone(r.CreatedAt)
		asUTC, err := m2ParseTimestamp(r.CreatedAt)
		if err != nil {
			m2Errorf(t, "public IP created_at of %s: %v", v.Role, err)
			continue
		}
		vsVM := asUTC.Sub(v.CreatedAt)
		vsServer := "unknown (no Date header)"
		if !serverBefore.IsZero() {
			vsServer = m2Signed(asUTC.Sub(serverBefore))
		}
		env.sum.Addf("T02 public IP of %s: created_at zone %s; read as UTC it is %s from the VM created_at "+
			"and %s from the server Date before Increase; reading: %s",
			v.Role, zone, m2Signed(vsVM), vsServer, m2ClassifyClock(vsVM))
		env.sum.Addf("T02 public IP of %s: status %q, description set %v, external_id set %v",
			v.Role, r.Status, m2Deref(r.Description) != "", m2Deref(r.ExternalID) != "")
	}

	bodyCtx, body = m2WithBody(ctx)
	if _, err := env.client.GetInstance(bodyCtx, s.a1.ID); err == nil {
		var vm struct {
			CreatedAt string `json:"created_at"`
		}
		if json.Unmarshal(body.Bytes(), &vm) == nil {
			env.sum.Addf("T02 VM created_at zone: %s", m2TimestampZone(vm.CreatedAt))
		}
	}
}

func (s *m2S1) t05LeakedIP(t *testing.T) {
	s.mayCreate(t)
	a2 := s.a2
	switch {
	case a2 == nil || a2.Gone || a2.PublicIPID == "":
		t.Skip("A2 or its public IP is missing")
	case !a2.IPInLedger:

		t.Skip("the public IP of A2 is not in the ledger: not leaking it")
	}
	ctx, env, c := t.Context(), s.env, s.env.client

	if err := c.DeleteInstanceKeepingPublicIP(ctx, a2.ID); err != nil && !m2IsNotFound(err) {
		m2Fatalf(t, "deleting A2: %v", err)
	}
	trans, ok := s.watchVMs(ctx, []*m2S1VM{a2}, m2DeleteWait, m2IsGone)
	env.sum.Addf("T05 states seen during delete (A2, delete_public_ip=false): %s", m2Transitions(trans[a2.ID]))
	if !ok[a2.ID] {
		m2Fatalf(t, "A2 still exists after %s", m2DeleteWait)
	}
	if err := env.ledger.Deleted(m2TypeVM, a2.Name, a2.ID); err != nil {
		m2Errorf(t, "recording the deletion of A2: %v", err)
	}

	var (
		ip     m2RawPublicIP
		listed bool
	)
	_, _ = m2Watch(ctx, m2SlowPoll, m2PublicIPWait, func(ctx context.Context) (string, error) {
		bodyCtx, body := m2WithBody(ctx)
		if _, err := c.ListPublicIPs(bodyCtx); err != nil {
			return "", err
		}
		raw, err := m2ParseRawPublicIPs(body.Bytes())
		if err != nil {
			return "", err
		}
		ip, listed = raw[a2.PublicIPID]
		if !listed {
			return m2Gone, nil
		}
		return m2JSONForm(ip.PortID), nil
	}, func(st string) bool { return st != "set" })
	env.sum.Addf("T05 A2 public IP after the VM delete: listed %v, port_id %s, status %q, created_at zone %s",
		listed, m2JSONForm(ip.PortID), ip.Status, m2TimestampZone(ip.CreatedAt))
	if asUTC, err := m2ParseTimestamp(ip.CreatedAt); listed && err == nil {
		d := asUTC.Sub(a2.CreatedAt)
		env.sum.Addf("T05 leaked IP created_at read as UTC is %s from the VM created_at (plugin window %s): %s",
			m2Signed(d), publicIPWindow, m2ClassifyClock(d))
	}

	mark := s.plog.Len()
	s.g.tracker.recordIP(&mgcclient.Instance{ID: a2.ID, PublicIPv4: a2.PublicIPv4, CreatedAt: a2.CreatedAt})
	s.update(t)
	env.sum.Addf("T05 plugin leaked-IP check: %s", m2LeakedIPOutcome(s.plog.Since(mark)))

	_, gone := m2Watch(ctx, m2SlowPoll, m2PublicIPWait, s.publicIPState(a2.PublicIPID), m2IsGone)
	env.sum.Addf("T05 A2 public IP gone after the plugin's check: %v", gone)
	if gone {
		if err := env.ledger.Deleted(m2TypePublicIP, a2.Name, a2.PublicIPID); err != nil {
			m2Errorf(t, "recording the deletion of the leaked IP: %v", err)
		}
	}
}

func (s *m2S1) publicIPState(id string) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		ips, err := s.env.client.ListPublicIPs(ctx)
		if err != nil {
			return "", err
		}
		if slices.ContainsFunc(ips, func(ip network.PublicIPResponse) bool { return m2Deref(ip.ID) == id }) {
			return "listed", nil
		}
		return m2Gone, nil
	}
}

func (s *m2S1) t03SnapshotLabels(t *testing.T) {
	s.mayCreate(t)
	a1 := s.a1
	if a1 == nil || a1.Gone {
		t.Skip("A1 is missing")
	}
	ctx, env, c := t.Context(), s.env, s.env.client

	var err error
	s.snapName = m2Prefix + "snap-" + env.cfg.Session

	s.snapID, err = m2CreateSnapshot(ctx, env, s.snapName, a1.ID)
	if err != nil {
		m2Fatalf(t, "creating the snapshot of A1: %v", err)
	}
	trans, ok := m2Watch(ctx, m2SlowPoll, m2SnapshotWait, func(ctx context.Context) (string, error) {
		snap, err := c.GetSnapshot(ctx, s.snapID)
		if m2IsNotFound(err) {
			return m2Gone, nil
		}
		if err != nil {
			return "", err
		}
		return snap.State + "/" + snap.Status, nil
	}, func(st string) bool { return strings.HasPrefix(st, "available/") || m2Errored(st) || st == m2Gone })
	env.sum.Addf("T03 snapshot states: %s", m2Transitions(trans))
	if !ok || !strings.HasPrefix(trans[len(trans)-1].State, "available/") {
		m2Fatalf(t, "the snapshot did not become available within %s", m2SnapshotWait)
	}

	s.mayCreate(t)
	name := s.group + "-" + m2RandomHex(4)
	id, err := m2RestoreSnapshot(ctx, env, s.snapID, name, s.sgID)
	if id != "" {
		s.r = &m2S1VM{Role: "R", ID: id, Name: name}
		s.setRole(id, "R")
	}
	if err != nil {
		m2Fatalf(t, "restoring the snapshot: %v", err)
	}
	rt, rok := s.watchVMs(ctx, []*m2S1VM{s.r}, m2RestoreWait, m2CreateDone)
	env.sum.Addf("T03 states seen during restore (R): %s", m2Transitions(rt[id]))
	if !rok[id] || !m2Running(s.r.State) {
		m2Errorf(t, "R did not reach running/completed: %s", s.r.State)
	}

	inherited := slices.Equal(s.r.Labels, a1.Labels)
	s.rIsMember = slices.Contains(s.r.Labels, s.label)
	env.sum.Addf("T03 labels inherited by restored VM: %v (R has %d labels %q; group label present %v)",
		inherited, len(s.r.Labels), s.r.Labels, s.rIsMember)
}

func (s *m2S1) t04GroupIsolation(t *testing.T) {
	s.mayCreate(t)
	ctx, env := t.Context(), s.env

	var decoys []*m2S1VM
	if s.r != nil && !s.r.Gone && !s.rIsMember {
		decoys = append(decoys, s.r)
	} else {
		d1 := s.createDecoy(t, "D1", s.group+"-"+m2RandomHex(4), []string{m2Label})
		if d1 != nil {
			decoys = append(decoys, d1)
		}
	}
	d2, sent := s.createD2(t)
	if d2 != nil {
		decoys = append(decoys, d2)
	}
	if len(decoys) == 0 {
		t.Fatal("no decoy could be created")
	}
	var fresh []*m2S1VM
	for _, d := range decoys {
		if d.Role != "R" {
			fresh = append(fresh, d)
		}
	}
	trans, _ := s.watchVMs(ctx, fresh, m2CreateWait, m2CreateDone)
	for _, d := range fresh {
		env.sum.Addf("T04 states seen during create (%s): %s", d.Role, m2Transitions(trans[d.ID]))
	}
	if d2 != nil {
		same := slices.Equal(d2.Labels, sent)
		env.sum.Addf("T04 D2 labels returned exactly as sent (order, case, characters): %v", same)
		if !same {
			env.sum.Addf("T04 D2 labels sent %q, returned %q", sent, d2.Labels)
		}
	}

	known := map[string]bool{}
	for _, v := range []*m2S1VM{s.a1, s.a2, s.r} {
		if v != nil {
			known[v.ID] = true
		}
	}
	states := s.update(t)
	inCallback, outside := 0, 0
	for id := range states {
		switch {
		case slices.ContainsFunc(decoys, func(d *m2S1VM) bool { return d.ID == id }):
			inCallback++
		case !known[id]:
			outside++
		}
	}
	env.sum.Addf("T04 Update: %d VMs reported, decoys among them %d, IDs outside this session's VMs %d",
		len(states), inCallback, outside)
	if inCallback != 0 || outside != 0 {
		m2Errorf(t, "Update reported %d decoys and %d foreign VMs", inCallback, outside)
	}

	before := map[string]string{}
	ids := make([]string, 0, len(decoys))
	for _, d := range decoys {
		st, _ := s.read(ctx, d)
		before[d.ID] = st
		ids = append(ids, d.ID)
	}
	mark := s.plog.Len()
	accepted, err := s.g.Decrease(ctx, ids)
	refusals := strings.Count(s.plog.Since(mark), "refusing to delete an instance outside the group")
	untouched := true
	for _, d := range decoys {
		st, rerr := s.read(ctx, d)
		untouched = untouched && rerr == nil && !d.Gone && st == before[d.ID]
	}
	env.sum.Addf("T04 Decrease on %d decoys: %d accepted, error returned %v, refusal warnings %d, decoys untouched (GET 200, same state) %v",
		len(ids), len(accepted), err != nil, refusals, untouched)
	if len(accepted) != 0 || err == nil || refusals != len(ids) || !untouched {
		m2Errorf(t, "Decrease touched or accepted a decoy")
	}

	for _, d := range decoys {
		hb := s.g.Heartbeat(ctx, d.ID)
		notMember := errors.Is(hb, provider.ErrInstanceUnhealthy) && strings.Contains(hb.Error(), "not a member")
		_, ciErr := s.g.ConnectInfo(ctx, d.ID)
		env.sum.Addf("T04 %s: Heartbeat says not a member %v, ConnectInfo refused %v", d.Role, notMember, ciErr != nil)
		if !notMember || ciErr == nil {
			m2Errorf(t, "%s: Heartbeat %s, ConnectInfo %s", d.Role, m2ErrString(hb), m2ErrString(ciErr))
		}
	}

	targets := decoys
	if s.r != nil && !s.r.Gone && !slices.Contains(targets, s.r) {
		targets = append(targets, s.r)
	}
	s.deleteVMs(t, "T04 decoys and R", targets)
}

func (s *m2S1) createDecoy(t *testing.T, role, name string, labels []string) *m2S1VM {
	t.Helper()
	id, err := m2CreateVM(t.Context(), s.env, m2VMSpec{Name: name, Labels: labels, SecurityGroupID: s.sgID})
	if err != nil {
		m2Errorf(t, "creating %s: %v", role, err)
	}
	if id == "" {
		return nil
	}

	s.setRole(id, role)
	return &m2S1VM{Role: role, ID: id, Name: name}
}

func (s *m2S1) createD2(t *testing.T) (*m2S1VM, []string) {
	env := s.env
	exotic := []string{"k=v", "a:b", "x/y", "M2-Case", m2Label63}
	base := []string{s.label, m2Label}
	attempt := func(labels []string) (*m2S1VM, error) {
		name := m2Prefix + "probe-" + m2RandomHex(4)
		id, err := m2CreateVM(t.Context(), env, m2VMSpec{Name: name, Labels: labels, SecurityGroupID: s.sgID})
		if id == "" {
			return nil, err
		}
		if err != nil {
			m2Errorf(t, "creating D2: %v", err)
		}
		s.setRole(id, "D2")
		return &m2S1VM{Role: "D2", ID: id, Name: name}, nil
	}

	refusedSync := func(err error) bool {
		st := m2Status(err)
		return st >= http.StatusBadRequest && st < http.StatusInternalServerError && st != http.StatusTooManyRequests
	}

	all := slices.Concat(base, exotic)
	d2, err := attempt(all)
	if err == nil {
		env.sum.Addf("T04 D2 created with every label format (k=v, a:b, x/y, M2-Case, 63 characters)")
		return d2, all
	}
	env.sum.Addf("T04 D2 with every label format refused: %v", err)
	if !refusedSync(err) {
		m2Errorf(t, "creating D2: %v", err)
		return nil, nil
	}
	for i, e := range exotic {
		labels := slices.Concat(base, slices.Delete(slices.Clone(exotic), i, i+1))
		d2, err := attempt(labels)
		if err == nil {
			env.sum.Addf("T04 label format refused by the API: %q", e)
			return d2, labels
		}
		if !refusedSync(err) {
			m2Errorf(t, "creating D2 without %q: %v", e, err)
			return nil, nil
		}
	}
	d2, err = attempt(base)
	if err != nil {
		m2Errorf(t, "creating D2 with the plain labels: %v", err)
		return nil, nil
	}
	env.sum.Addf("T04 more than one label format is refused; D2 carries only the plain labels")
	return d2, base
}

func (s *m2S1) deleteVMs(t *testing.T, what string, vms []*m2S1VM) {
	t.Helper()
	ctx, env := t.Context(), s.env
	for _, v := range vms {
		if err := env.client.DeleteInstance(ctx, v.ID); err != nil && !m2IsNotFound(err) {
			m2Errorf(t, "deleting %s: %v", v.Role, err)
		}
	}
	start := time.Now()
	_, ok := s.watchVMs(ctx, vms, m2DeleteWait, m2IsGone)
	gone := 0
	for _, v := range vms {
		if !ok[v.ID] {
			m2Errorf(t, "%s still exists after %s", v.Role, m2DeleteWait)
			continue
		}
		gone++
		if err := env.ledger.Deleted(m2TypeVM, v.Name, v.ID); err != nil {
			m2Errorf(t, "recording the deletion of %s: %v", v.Role, err)
		}
	}
	env.sum.Addf("%s deleted: %d of %d confirmed gone (404) within %s", what, gone, len(vms), time.Since(start).Round(time.Second))
}

func (s *m2S1) t02Delete(t *testing.T) {
	a1 := s.a1
	if a1 == nil || a1.Gone {
		t.Skip("A1 is missing")
	}
	ctx, env, c := t.Context(), s.env, s.env.client

	accepted, err := s.g.Decrease(ctx, []string{a1.ID})
	env.sum.Addf("T02 Decrease(A1): %d accepted, error returned %v", len(accepted), err != nil)
	if len(accepted) != 1 || err != nil {
		m2Errorf(t, "Decrease(A1) = %d accepted, %s", len(accepted), m2ErrString(err))
	}

	var listed []m2Transition
	polls := 0
	start := time.Now()
	detail, ok := m2Watch(ctx, m2StatePoll, m2DeleteWait, func(ctx context.Context) (string, error) {
		polls++
		if polls%5 == 1 {
			if vms, err := c.ListInstances(ctx); err == nil {
				st := "absent"
				if i := slices.IndexFunc(vms, func(v compute.Instance) bool { return v.ID == a1.ID }); i >= 0 {
					st = vms[i].State + "/" + vms[i].Status
				}
				if len(listed) == 0 || listed[len(listed)-1].State != st {
					listed = append(listed, m2Transition{State: st, At: time.Since(start)})
				}
			}
		}
		return s.read(ctx, a1)
	}, m2IsGone)
	env.sum.Addf("T02 states seen during delete (A1, detail): %s", m2Transitions(detail))
	env.sum.Addf("T02 A1 in the listing during delete: %s", m2Transitions(listed))
	env.sum.Addf("T02 A1 shown as deleted in the detail for %s", m2TimeIn(detail, "deleted/"))
	if !ok {
		m2Fatalf(t, "A1 still exists after %s", m2DeleteWait)
	}
	if err := env.ledger.Deleted(m2TypeVM, a1.Name, a1.ID); err != nil {
		m2Errorf(t, "recording the deletion of A1: %v", err)
	}

	if a1.PublicIPID != "" {
		start := time.Now()
		_, gone := m2Watch(ctx, m2SlowPoll, m2PublicIPWait, s.publicIPState(a1.PublicIPID), m2IsGone)
		env.sum.Addf("T02 A1 public IP gone from the public IP listing: %v, within %s", gone, time.Since(start).Round(time.Second))
		if gone {
			if err := env.ledger.Deleted(m2TypePublicIP, a1.Name, a1.PublicIPID); err != nil {
				m2Errorf(t, "recording the deletion of the IP of A1: %v", err)
			}
		} else {
			m2Errorf(t, "the public IP of A1 outlived it by %s", m2PublicIPWait)
		}
	}

	mark := s.plog.Len()
	states := s.update(t)
	logs := s.plog.Since(mark)
	env.sum.Addf("T02 Update after the deletes: %d VMs reported, inventory log count %d, pending IP check of A1: %s",
		len(states), m2InventoryCount(logs), m2LeakedIPOutcome(logs))

	_, err = c.GetInstance(ctx, m2UnknownVMID)
	var apiErr *m2APIError
	if errors.As(err, &apiErr) {
		env.sum.Addf("T02 GET of an unknown VM ID: status %d, slug %q", apiErr.Status, apiErr.Slug)
	} else {
		env.sum.Addf("T02 GET of an unknown VM ID: %s", m2ErrString(err))
	}
}

func m2TimeIn(ts []m2Transition, prefix string) string {
	for i, tr := range ts {
		if !strings.HasPrefix(tr.State, prefix) {
			continue
		}
		if i+1 < len(ts) {
			return (ts[i+1].At - tr.At).Round(time.Second).String()
		}
		return "until the end of the wait"
	}
	return "0s (never seen)"
}

func (s *m2S1) teardown(t *testing.T) {
	ctx, env, c := t.Context(), s.env, s.env.client

	vmsGone := (s.a1 == nil || s.a1.Gone) && (s.r == nil || s.r.Gone)
	if s.snapID != "" && vmsGone {
		if err := c.DeleteSnapshot(ctx, s.snapID); err != nil && !m2IsNotFound(err) {
			m2Errorf(t, "deleting the snapshot: %v", err)
		}
		trans, gone := m2Watch(ctx, m2SlowPoll, m2DeleteWait, func(ctx context.Context) (string, error) {
			snap, err := c.GetSnapshot(ctx, s.snapID)
			if m2IsNotFound(err) {
				return m2Gone, nil
			}
			if err != nil {
				return "", err
			}
			return snap.State + "/" + snap.Status, nil
		}, m2IsGone)
		env.sum.Addf("teardown snapshot deleted: %v, states %s", gone, m2Transitions(trans))
		if gone {
			if err := env.ledger.Deleted(m2TypeSnapshot, s.snapName, s.snapID); err != nil {
				m2Errorf(t, "recording the deletion of the snapshot: %v", err)
			}
		}
	} else if s.snapID != "" {
		env.sum.Addf("teardown snapshot left to the cleanup: a VM restored from it may still exist")
	}

	if s.sgID == "" {
		return
	}

	start := time.Now()
	var lastErr error
	_, deleted := m2Watch(ctx, 15*time.Second, m2SGDeleteWait, func(ctx context.Context) (string, error) {
		lastErr = c.DeleteSecurityGroup(ctx, s.sgID)
		if lastErr == nil || m2IsNotFound(lastErr) {
			return m2Gone, nil
		}
		return fmt.Sprintf("refused %d", m2Status(lastErr)), nil
	}, m2IsGone)
	env.sum.Addf("teardown security group deleted: %v within %s", deleted, time.Since(start).Round(time.Second))
	if !deleted {
		m2Errorf(t, "deleting the security group: %v", lastErr)
		return
	}
	if err := env.ledger.Deleted(m2TypeSecurityGroup, s.sgName, s.sgID); err != nil {
		m2Errorf(t, "recording the deletion of the security group: %v", err)
	}
}

func (s *m2S1) reportUsage() {
	idx, err := m2SessionLedger(s.env)
	if err != nil {
		s.env.sum.Addf("usage: reading the ledger: %v", err)
		return
	}
	now := time.Now()
	m2SummarizeUsage(s.env, idx, now)

	s.mu.Lock()
	defer s.mu.Unlock()
	records := idx.Records(m2TypeVM)
	slices.SortFunc(records, func(a, b m2LedgerRecord) int { return a.CreatedAt.Compare(b.CreatedAt) })
	for _, r := range records {
		role := s.roles[r.ID]
		if role == "" {
			role = "other"
		}
		one := &m2LedgerIndex{byID: map[string]*m2LedgerRecord{m2Key(m2TypeVM, r.ID): &r}}
		s.env.sum.Addf("usage: %s %.0f VM-seconds", role, m2VMUsageOf(one, now).Seconds)
	}
}

func m2ErrString(err error) string {
	if err == nil {
		return "nil"
	}
	return m2PluginError(err)
}
