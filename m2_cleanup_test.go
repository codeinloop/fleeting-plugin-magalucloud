//go:build integration

package magalucloud

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MagaluCloud/mgc-sdk-go/compute"
	"github.com/MagaluCloud/mgc-sdk-go/network"
)

// The tenant of the M2 runs has other live workloads, so the cleaner selects
// only what is provably an M2 resource:
//   - VM: name with the m2t- prefix AND one of: the m2-test label, a label
//     starting with fleeting-group-m2t-, or its ID in the ledger;
//   - snapshot, custom image, security group: name with the m2t- prefix AND
//     its ID in the ledger, under the same name;
//   - public IP (it has no name and no labels): its ID in the ledger, under
//     the name of an m2t- VM, at the recorded address, AND detached (empty
//     port_id).
//
// A create that never returned an ID is not selected: its resource, if any,
// is reported for a human to remove in the console. Everything else is
// left alone, whatever its name.
//
// The cleanup a test arms for itself is narrower: it reads only the ledger
// of its session, and a label selects a VM only when it is the exact group
// label of that session, so it never touches another session's resources.
//
// The listing alone does not prove that a resource is gone: it may show a VM
// late, or not at all, while its ID already answers. So every run also reads
// by ID each VM and public IP of its ledger without a confirmed deletion,
// under the same rules, and whatever it cannot confirm gone counts as left.

// Cleaner timings.
const (
	m2DefaultVMWait = 10 * time.Minute
	m2DefaultPoll   = 10 * time.Second
)

// m2WatchdogMargin is how long before the test deadline the watchdog runs
// the cleaner.
const m2WatchdogMargin = 10 * time.Minute

// m2SessionGroupLabel is the group label of the plugin VMs of a session.
func m2SessionGroupLabel(session string) string {
	return m2GroupLabelPrefix + session
}

// m2SelectVM applies the VM rule. With a groupLabel, the cleanup is scoped
// to one session and only that exact label, or the ledger, selects.
func m2SelectVM(name, id string, labels []string, idx *m2LedgerIndex, groupLabel string) (bool, string) {
	if !strings.HasPrefix(name, m2Prefix) {
		return false, "name without the " + m2Prefix + " prefix"
	}
	switch {
	case groupLabel != "" && slices.Contains(labels, groupLabel):
		return true, "label of this session's group"
	case groupLabel == "" && slices.Contains(labels, m2Label):
		return true, "label " + m2Label
	case groupLabel == "" && slices.ContainsFunc(labels, func(l string) bool { return strings.HasPrefix(l, m2GroupLabelPrefix) }):
		return true, "label " + m2GroupLabelPrefix + "*"
	}
	if _, ok := idx.Lookup(m2TypeVM, id); ok {
		return true, "ledger"
	}
	return false, "no M2 label and not in the ledger"
}

// m2SelectByLedger applies the rule of snapshots, custom images and security
// groups: the ledger is required.
func m2SelectByLedger(typ, name, id string, idx *m2LedgerIndex) (bool, string) {
	if !strings.HasPrefix(name, m2Prefix) {
		return false, "name without the " + m2Prefix + " prefix"
	}
	rec, ok := idx.Lookup(typ, id)
	switch {
	case !ok:
		return false, "not in the ledger"
	case rec.Name != name:
		return false, "name differs from the ledger"
	}
	return true, "ledger"
}

// m2SelectPublicIP applies the public IP rule.
func m2SelectPublicIP(id, address, portID string, idx *m2LedgerIndex) (bool, string) {
	rec, ok := idx.Lookup(m2TypePublicIP, id)
	switch {
	case !ok:
		return false, "not in the ledger"
	case !strings.HasPrefix(rec.Name, m2Prefix):
		return false, "ledger owner without the " + m2Prefix + " prefix"
	case rec.Address != "" && rec.Address != address:
		return false, "address differs from the ledger"
	case portID != "":
		return false, "attached to a port"
	}
	return true, "ledger, detached"
}

// m2Resource is a listed resource that has the m2t- prefix or is in the
// ledger, with the cleaner's verdict.
type m2Resource struct {
	Type   string
	ID     string
	Name   string
	State  string
	Labels []string
	// Address and PortID are set for public IPs.
	Address string
	PortID  string
	// PublicIPv4 and PrimaryPortID are set for VMs.
	PublicIPv4    string
	PrimaryPortID string

	Selected bool
	Reason   string
}

// Deleting reports a resource already on its way out.
func (r *m2Resource) Deleting() bool {
	for _, s := range strings.Split(r.State, "/") {
		switch s {
		case "deleting", "deleting_pending", "deleted":
			return true
		}
	}
	return false
}

// m2Inventory is one look at the tenant.
type m2Inventory struct {
	// Totals counts every listed resource by type, M2 or not.
	Totals map[string]int
	// Resources holds the M2 candidates only.
	Resources []m2Resource
	// Failed marks the types whose listing failed.
	Failed map[string]bool
	Errs   []error
}

// Selected returns the selected resources of typ.
func (inv *m2Inventory) Selected(typ string) []m2Resource {
	var out []m2Resource
	for _, r := range inv.Resources {
		if r.Type == typ && r.Selected {
			out = append(out, r)
		}
	}
	return out
}

// Find returns the resource typ/id if it was listed as a candidate. A nil
// inventory lists nothing.
func (inv *m2Inventory) Find(typ, id string) (m2Resource, bool) {
	if inv == nil {
		return m2Resource{}, false
	}
	for _, r := range inv.Resources {
		if r.Type == typ && r.ID == id {
			return r, true
		}
	}
	return m2Resource{}, false
}

func (inv *m2Inventory) fail(typ string, err error) {
	inv.Failed[typ] = true
	inv.Errs = append(inv.Errs, err)
}

// m2PrimaryInterface picks the interface that carries the VM addresses, as
// the plugin does: primary true, then no primary key, then the first.
func m2PrimaryInterface(inst *compute.Instance) *compute.NetworkInterface {
	if inst.Network == nil || inst.Network.Interfaces == nil || len(*inst.Network.Interfaces) == 0 {
		return nil
	}
	ifaces := *inst.Network.Interfaces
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

// m2TakeInventory lists every resource type the cleaner handles and keeps
// the candidates. Listing errors are collected, never fatal. A non-empty
// groupLabel scopes the VM rule to one session (see m2SelectVM).
func m2TakeInventory(ctx context.Context, c *m2Client, idx *m2LedgerIndex, groupLabel string) *m2Inventory {
	inv := &m2Inventory{Totals: map[string]int{}, Failed: map[string]bool{}}

	if vms, err := c.ListInstances(ctx); err != nil {
		inv.fail(m2TypeVM, err)
	} else {
		inv.Totals[m2TypeVM] = len(vms)
		for i := range vms {
			vm := &vms[i]
			name := m2Deref(vm.Name)
			labels := m2Deref(vm.Labels)
			if _, inLedger := idx.Lookup(m2TypeVM, vm.ID); !strings.HasPrefix(name, m2Prefix) && !inLedger {
				continue
			}
			r := m2Resource{Type: m2TypeVM, ID: vm.ID, Name: name, State: vm.State + "/" + vm.Status, Labels: labels}
			if p := m2PrimaryInterface(vm); p != nil {
				r.PrimaryPortID, r.PublicIPv4 = p.ID, m2Deref(p.AssociatedPublicIpv4)
			}
			r.Selected, r.Reason = m2SelectVM(name, vm.ID, labels, idx, groupLabel)
			inv.Resources = append(inv.Resources, r)
		}
	}

	if ips, err := c.ListPublicIPs(ctx); err != nil {
		inv.fail(m2TypePublicIP, err)
	} else {
		inv.Totals[m2TypePublicIP] = len(ips)
		for i := range ips {
			id := m2Deref(ips[i].ID)
			rec, ok := idx.Lookup(m2TypePublicIP, id)
			if !ok {
				continue
			}
			r := m2Resource{Type: m2TypePublicIP, ID: id, Name: rec.Name, State: m2Deref(ips[i].Status),
				Address: m2Deref(ips[i].PublicIP), PortID: m2Deref(ips[i].PortID)}
			r.Selected, r.Reason = m2SelectPublicIP(id, r.Address, r.PortID, idx)
			inv.Resources = append(inv.Resources, r)
		}
	}

	if snaps, err := c.ListSnapshots(ctx); err != nil {
		inv.fail(m2TypeSnapshot, err)
	} else {
		inv.Totals[m2TypeSnapshot] = len(snaps)
		for _, s := range snaps {
			inv.addNamed(idx, m2TypeSnapshot, s.ID, s.Name, s.State+"/"+s.Status)
		}
	}

	if imgs, err := c.ListCustomImages(ctx); err != nil {
		inv.fail(m2TypeImage, err)
	} else {
		inv.Totals[m2TypeImage] = len(imgs)
		for _, img := range imgs {
			inv.addNamed(idx, m2TypeImage, img.ID, img.Name, string(img.Status))
		}
	}

	if sgs, err := c.ListSecurityGroups(ctx); err != nil {
		inv.fail(m2TypeSecurityGroup, err)
	} else {
		inv.Totals[m2TypeSecurityGroup] = len(sgs)
		for _, sg := range sgs {
			inv.addNamed(idx, m2TypeSecurityGroup, m2Deref(sg.ID), m2Deref(sg.Name), sg.Status)
		}
	}
	return inv
}

func (inv *m2Inventory) addNamed(idx *m2LedgerIndex, typ, id, name, state string) {
	if _, inLedger := idx.Lookup(typ, id); !strings.HasPrefix(name, m2Prefix) && !inLedger {
		return
	}
	r := m2Resource{Type: typ, ID: id, Name: name, State: state}
	r.Selected, r.Reason = m2SelectByLedger(typ, name, id, idx)
	inv.Resources = append(inv.Resources, r)
}

// m2CleanupOptions configures one cleaner run.
type m2CleanupOptions struct {
	// Apply deletes; otherwise the run only lists what it would delete.
	Apply bool
	// VMWait bounds the wait for the selected VMs to disappear.
	VMWait time.Duration
	// Poll is the interval between VM reads while waiting.
	Poll time.Duration
	// Session, when set, scopes the run to that session: only its ledger is
	// read, and only its exact group label selects a VM by label.
	Session string
}

// m2CleanupCounts are the outcomes of one resource type.
type m2CleanupCounts struct {
	// Selected resources at the start of the run.
	Selected int
	// Deleted resources, confirmed gone.
	Deleted int
	// Failed delete calls.
	Failed int
	// Deleting resources still listed but on their way out.
	Deleting int
	// Left selected resources still listed at the end, and ledger records
	// whose deletion could not be confirmed.
	Left int
	// Unselected m2t- resources that the rules do not allow to touch.
	Unselected int
	// Checked ledger records read by ID, Gone the ones a read found gone,
	// Unconfirmed the ones whose deletion could not be confirmed.
	Checked, Gone, Unconfirmed int
}

// m2CleanupReport is the outcome of one cleaner run.
type m2CleanupReport struct {
	Apply       bool
	Scoped      bool
	Counts      map[string]*m2CleanupCounts
	Ledgers     int
	BadLines    int
	OpenIntents int
	// OpenIntentNames are the open intents as "type name".
	OpenIntentNames []string
	// Rechecks is the number of inventories taken after the first deletion
	// pass, while VMs asked of the plugin might still appear.
	Rechecks int
	// UnconfirmedNames are the ledger records not confirmed deleted, as
	// "type name: why".
	UnconfirmedNames []string
	Errs             []error
}

func (r *m2CleanupReport) count(typ string) *m2CleanupCounts {
	if r.Counts[typ] == nil {
		r.Counts[typ] = &m2CleanupCounts{}
	}
	return r.Counts[typ]
}

// Left is the number of selected resources still there and not deleting.
func (r *m2CleanupReport) Left() int {
	n := 0
	for _, c := range r.Counts {
		n += c.Left
	}
	return n
}

// Lines renders the report without IDs or addresses.
func (r *m2CleanupReport) Lines() []string {
	mode, scope := "dry run", "all sessions"
	if r.Apply {
		mode = "apply"
	}
	if r.Scoped {
		scope = "this session"
	}
	lines := make([]string, 0, 1+len(m2Types)+len(r.OpenIntentNames)+len(r.UnconfirmedNames)+len(r.Errs))
	lines = append(lines, fmt.Sprintf("cleanup mode %s, scope %s: %d ledgers, %d unreadable lines, %d creates without an ID, %d rechecks",
		mode, scope, r.Ledgers, r.BadLines, r.OpenIntents, r.Rechecks))
	for _, typ := range m2Types {
		c := r.count(typ)
		line := fmt.Sprintf("%s: selected %d, deleted %d, failed %d, deleting %d, left %d, m2t- named but not selectable %d",
			typ, c.Selected, c.Deleted, c.Failed, c.Deleting, c.Left, c.Unselected)
		if typ == m2TypeVM || typ == m2TypePublicIP {
			line += fmt.Sprintf("; ledger records read by ID %d, gone %d, not confirmed deleted %d", c.Checked, c.Gone, c.Unconfirmed)
		}
		lines = append(lines, line)
	}
	for _, name := range r.OpenIntentNames {
		lines = append(lines, "create without an ID, check the console: "+name)
	}
	for _, name := range r.UnconfirmedNames {
		lines = append(lines, "NOT CONFIRMED DELETED, check the console: "+name)
	}
	for _, err := range r.Errs {
		lines = append(lines, "error: "+m2PluginError(err))
	}
	return lines
}

// m2RecheckEvery and m2RecheckFor pace the inventories a session's cleanup
// takes after its first pass, while a VM the plugin created may still be
// missing from the listing. Unit tests shorten them.
var (
	m2RecheckEvery = 30 * time.Second
	m2RecheckFor   = 3 * time.Minute
)

// m2CleanupScope reads the ledgers of a run and names its group label.
type m2CleanupScope struct {
	read       func() (*m2LedgerIndex, error)
	groupLabel string
}

// m2ScopeOf returns where a run looks: every ledger of dir, or one session's
// ledger plus the lines this process could not write.
func m2ScopeOf(dir string, l *m2Ledger, session string) m2CleanupScope {
	if session == "" {
		return m2CleanupScope{read: func() (*m2LedgerIndex, error) { return m2ReadLedgers(dir) }}
	}
	return m2CleanupScope{
		read: func() (*m2LedgerIndex, error) {
			idx, err := m2ReadLedgerFiles(filepath.Join(dir, "ledger-"+session+".jsonl"))
			if err == nil {
				idx.Add(l.Unrecorded()...)
			}
			return idx, err
		},
		groupLabel: m2SessionGroupLabel(session),
	}
}

// m2RunCleanup runs the cleaner: VMs (deleted with delete_public_ip=true)
// first, then a wait until each is gone (404 or state deleted), then the
// detached public IPs of the ledger, the snapshots, the custom images and
// the security groups. It ends with a fresh listing of what is left.
//
// dir is the M2 directory. Unless opts.Session is set, every ledger in it is
// read, so a run also finds what an earlier session left. l receives the
// address and deletion lines; a dry run writes nothing. logf receives
// progress lines and must sanitize them.
//
// When a session asked the plugin for VMs, a VM may be missing from the
// listing for a while after its create was accepted. A session's run then
// takes the inventory again every m2RecheckEvery, for up to m2RecheckFor,
// deleting what appears, until two passes in a row find nothing.
//
// Then, because a listing that never shows a VM proves nothing, every VM and
// public IP of the ledger without a confirmed deletion is read by ID and,
// if it still exists, deleted under the same rules and waited for (see
// m2SweepLedger). Each one not confirmed gone counts as left and is named in
// the report.
func m2RunCleanup(ctx context.Context, c *m2Client, l *m2Ledger, dir string, opts m2CleanupOptions, logf func(string, ...any)) *m2CleanupReport {
	rep := &m2CleanupReport{Apply: opts.Apply, Scoped: opts.Session != "", Counts: map[string]*m2CleanupCounts{}}
	if opts.VMWait <= 0 {
		opts.VMWait = m2DefaultVMWait
	}
	if opts.Poll <= 0 {
		opts.Poll = m2DefaultPoll
	}
	scope := m2ScopeOf(dir, l, opts.Session)

	idx, err := scope.read()
	if err != nil {
		rep.Errs = append(rep.Errs, err)
		return rep
	}
	inv := m2TakeInventory(ctx, c, idx, scope.groupLabel)
	rep.Errs = append(rep.Errs, inv.Errs...)

	if !opts.Apply {
		for _, r := range inv.Resources {
			if r.Selected {
				logf("would delete %s %s %s (%s)", r.Type, r.Name, r.ID, r.Reason)
			}
		}
		for _, typ := range m2Types {
			rep.count(typ).Selected = len(inv.Selected(typ))
		}
		unconfirmed := m2SweepLedger(ctx, c, l, scope, inv, opts, rep, logf)
		m2TallyLeft(rep, idx, inv)
		m2TallyUnconfirmed(rep, inv, unconfirmed)
		return rep
	}

	attempted := m2CleanPass(ctx, c, l, scope, inv, opts, rep, logf)

	if opts.Session != "" && idx.PluginCreates > 0 {
		deadline, quiet := time.Now().Add(m2RecheckFor), 0
		for quiet < 2 && time.Now().Before(deadline) && ctx.Err() == nil {
			select {
			case <-ctx.Done():
				continue
			case <-time.After(m2RecheckEvery):
			}
			rep.Rechecks++
			if idx, err = scope.read(); err != nil {
				rep.Errs = append(rep.Errs, err)
				break
			}
			again := m2TakeInventory(ctx, c, idx, scope.groupLabel)
			if len(again.Errs) > 0 || !again.HasLive() {
				// A failed listing proves nothing: it does not count as quiet.
				if len(again.Errs) == 0 {
					quiet++
				}
				continue
			}
			quiet = 0
			logf("recheck %d found resources of this session, deleting them", rep.Rechecks)
			attempted = append(attempted, m2CleanPass(ctx, c, l, scope, again, opts, rep, logf)...)
		}
	}

	unconfirmed := m2SweepLedger(ctx, c, l, scope, nil, opts, rep, logf)

	if idx, err = scope.read(); err != nil {
		rep.Errs = append(rep.Errs, err)
		return rep
	}
	final := m2TakeInventory(ctx, c, idx, scope.groupLabel)
	rep.Errs = append(rep.Errs, final.Errs...)
	m2TallyLeft(rep, idx, final)
	m2TallyUnconfirmed(rep, final, unconfirmed)

	// A delete is confirmed when the resource is no longer listed; a type
	// that could not be listed confirms nothing.
	for _, r := range attempted {
		if _, still := final.Find(r.Type, r.ID); still || final.Failed[r.Type] {
			continue
		}
		rep.count(r.Type).Deleted++
		if err := l.Deleted(r.Type, r.Name, r.ID); err != nil {
			rep.Errs = append(rep.Errs, err)
		}
	}
	return rep
}

// m2CleanPass deletes what inv selects: the VMs first, waiting until each is
// gone, then, from a fresh inventory (the VMs' public IPs are detached and
// in the ledger by then), the public IPs, snapshots, custom images and
// security groups. It returns the non-VM resources whose delete was
// accepted, for confirmation.
func m2CleanPass(ctx context.Context, c *m2Client, l *m2Ledger, scope m2CleanupScope, inv *m2Inventory,
	opts m2CleanupOptions, rep *m2CleanupReport, logf func(string, ...any)) []m2Resource {
	rep.count(m2TypeVM).Selected += len(inv.Selected(m2TypeVM))
	m2CleanVMs(ctx, c, l, inv, opts, rep, logf)

	idx, err := scope.read()
	if err != nil {
		rep.Errs = append(rep.Errs, err)
		return nil
	}
	inv = m2TakeInventory(ctx, c, idx, scope.groupLabel)
	rep.Errs = append(rep.Errs, inv.Errs...)
	var attempted []m2Resource
	for _, typ := range m2Types[1:] {
		selected := inv.Selected(typ)
		rep.count(typ).Selected += len(selected)
		for _, r := range selected {
			logf("deleting %s %s %s (%s)", r.Type, r.Name, r.ID, r.Reason)
			if err := m2Delete(ctx, c, r); err != nil && !m2IsNotFound(err) {
				rep.count(typ).Failed++
				rep.Errs = append(rep.Errs, err)
				continue
			}
			attempted = append(attempted, r)
		}
	}
	return attempted
}

// HasLive reports whether inv selects a resource that is not already on its
// way out.
func (inv *m2Inventory) HasLive() bool {
	return slices.ContainsFunc(inv.Resources, func(r m2Resource) bool { return r.Selected && !r.Deleting() })
}

// m2TallyLeft counts what inv still holds: selected resources left or on
// their way out, and m2t- resources the rules do not allow to touch.
func m2TallyLeft(rep *m2CleanupReport, idx *m2LedgerIndex, inv *m2Inventory) {
	rep.Ledgers, rep.BadLines, rep.OpenIntents = idx.Files, idx.BadLines, idx.OpenIntents()
	rep.OpenIntentNames = idx.OpenIntentList()
	for _, r := range inv.Resources {
		c := rep.count(r.Type)
		switch {
		case !r.Selected && strings.HasPrefix(r.Name, m2Prefix):
			c.Unselected++
		case !r.Selected:
		case r.Deleting():
			c.Deleting++
		default:
			c.Left++
		}
	}
}

// m2Delete deletes one non-VM resource.
func m2Delete(ctx context.Context, c *m2Client, r m2Resource) error {
	switch r.Type {
	case m2TypePublicIP:
		return c.DeletePublicIP(ctx, r.ID)
	case m2TypeSnapshot:
		return c.DeleteSnapshot(ctx, r.ID)
	case m2TypeImage:
		return c.DeleteCustomImage(ctx, r.ID)
	case m2TypeSecurityGroup:
		return c.DeleteSecurityGroup(ctx, r.ID)
	default:
		return fmt.Errorf("cleaner: no delete for type %q", r.Type)
	}
}

// m2CleanVMs deletes the selected VMs, releasing their public IPs, and waits
// until each read answers 404 or state deleted. Before a VM goes, its public
// IP is recorded in the ledger, so that the IP step can still delete it if
// the API leaves it behind.
func m2CleanVMs(ctx context.Context, c *m2Client, l *m2Ledger, inv *m2Inventory, opts m2CleanupOptions, rep *m2CleanupReport, logf func(string, ...any)) {
	vms := inv.Selected(m2TypeVM)
	if len(vms) == 0 {
		return
	}
	counts := rep.count(m2TypeVM)
	ips, err := c.ListPublicIPs(ctx)
	if err != nil {
		rep.Errs = append(rep.Errs, err)
	}

	pending := map[string]m2Resource{}
	for _, vm := range vms {
		m2RecordVMAddress(l, ips, vm.Name, vm.PublicIPv4, vm.PrimaryPortID, rep)
		logf("deleting vm %s %s (%s)", vm.Name, vm.ID, vm.Reason)
		if err := c.DeleteInstance(ctx, vm.ID); err != nil && !m2IsNotFound(err) {
			// Still wait: a VM already being deleted refuses a second delete.
			counts.Failed++
			rep.Errs = append(rep.Errs, err)
		}
		pending[vm.ID] = vm
	}

	deadline := time.Now().Add(opts.VMWait)
	for len(pending) > 0 && ctx.Err() == nil {
		for id, vm := range pending {
			inst, err := c.GetInstance(ctx, id)
			if m2IsNotFound(err) || (err == nil && (inst.State == "deleted" || inst.Status == "deleted")) {
				delete(pending, id)
				counts.Deleted++
				if err := l.Deleted(m2TypeVM, vm.Name, vm.ID); err != nil {
					rep.Errs = append(rep.Errs, err)
				}
			}
		}
		if len(pending) == 0 || time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(opts.Poll):
		}
	}
	for _, vm := range pending {
		logf("vm %s %s still exists after %s", vm.Name, vm.ID, opts.VMWait)
	}
}

// m2RecordVMAddress records in the ledger the public IP attached to the
// primary port of a VM about to be deleted, so that the IP step can still
// delete it if the API leaves it behind.
func m2RecordVMAddress(l *m2Ledger, ips []network.PublicIPResponse, vmName, address, portID string, rep *m2CleanupReport) {
	if address == "" || portID == "" {
		return
	}
	for i := range ips {
		if m2Deref(ips[i].PublicIP) == address && m2Deref(ips[i].PortID) == portID {
			if err := l.Address(vmName, m2Deref(ips[i].ID), address); err != nil {
				rep.Errs = append(rep.Errs, err)
			}
		}
	}
}

// m2Unconfirmed is a ledger record whose deletion a cleaner run could not
// confirm.
type m2Unconfirmed struct {
	Type, ID, Name, Why string
}

// m2InstanceGone reports a VM read in state or status deleted.
func m2InstanceGone(inst *compute.Instance) bool {
	return inst != nil && (inst.State == "deleted" || inst.Status == "deleted")
}

// m2SweepLedger reads by ID every VM and public IP that the scope's ledger
// records without a confirmed deletion. The listing may show a VM late, or
// not at all, while its ID already answers; the listing passes then miss it,
// and a report that only counts the listing would say nothing is left.
//
// A VM that still exists under an m2t- name is deleted with its public IP,
// after its address is recorded, and waited for until a read answers 404 or
// state deleted. A public IP still there is deleted only under the public IP
// rule (owner with the prefix, same address, detached), then waited for
// until 404. Everything else is never touched. Each record confirmed gone
// gets its deletion line; the others are returned with why, to count as
// left.
//
// A dry run only reads, writes nothing, and skips the records the listing in
// listed already showed: the listing pass reports those.
func m2SweepLedger(ctx context.Context, c *m2Client, l *m2Ledger, scope m2CleanupScope, listed *m2Inventory,
	opts m2CleanupOptions, rep *m2CleanupReport, logf func(string, ...any)) []m2Unconfirmed {
	idx, err := scope.read()
	if err != nil {
		rep.Errs = append(rep.Errs, err)
		return nil
	}
	out := m2SweepVMs(ctx, c, l, idx, listed, opts, rep, logf)
	// Read again: the VM step recorded the addresses of the VMs it deleted.
	if idx, err = scope.read(); err != nil {
		rep.Errs = append(rep.Errs, err)
		return out
	}
	return append(out, m2SweepIPs(ctx, c, l, idx, listed, opts, rep, logf)...)
}

// m2SweepTargets returns the records of typ without a confirmed deletion,
// sorted by name. A record of another region cannot be read by this client:
// a 404 there would prove nothing, so it is returned apart, unconfirmed.
func m2SweepTargets(idx *m2LedgerIndex, typ, region string) ([]m2LedgerRecord, []m2Unconfirmed) {
	var (
		own   []m2LedgerRecord
		other []m2Unconfirmed
	)
	for _, rec := range idx.Records(typ) {
		switch {
		case rec.Deleted:
		case rec.Region != "" && rec.Region != region:
			other = append(other, m2Unconfirmed{Type: typ, ID: rec.ID, Name: rec.Name,
				Why: "recorded in region " + rec.Region + ": run the cleaner there"})
		default:
			own = append(own, rec)
		}
	}
	slices.SortFunc(own, func(a, b m2LedgerRecord) int { return strings.Compare(a.Name+a.ID, b.Name+b.ID) })
	return own, other
}

// m2ConfirmGone records the deletion of a record a read found gone, unless
// the run is dry.
func m2ConfirmGone(l *m2Ledger, opts m2CleanupOptions, rep *m2CleanupReport, rec m2LedgerRecord) {
	if !opts.Apply {
		return
	}
	if err := l.Deleted(rec.Type, rec.Name, rec.ID); err != nil {
		rep.Errs = append(rep.Errs, err)
	}
}

// m2SweepVMs is the VM step of m2SweepLedger.
func m2SweepVMs(ctx context.Context, c *m2Client, l *m2Ledger, idx *m2LedgerIndex, listed *m2Inventory,
	opts m2CleanupOptions, rep *m2CleanupReport, logf func(string, ...any)) []m2Unconfirmed {
	counts := rep.count(m2TypeVM)
	targets, out := m2SweepTargets(idx, m2TypeVM, c.region)
	var (
		pending []m2LedgerRecord
		ips     []network.PublicIPResponse
		ipsRead bool
	)
	for _, rec := range targets {
		if _, ok := listed.Find(m2TypeVM, rec.ID); ok {
			continue
		}
		counts.Checked++
		unconfirmed := func(why string) {
			out = append(out, m2Unconfirmed{Type: m2TypeVM, ID: rec.ID, Name: rec.Name, Why: why})
		}
		inst, err := c.GetInstance(ctx, rec.ID)
		switch {
		case m2IsNotFound(err) || (err == nil && m2InstanceGone(inst)):
			counts.Gone++
			m2ConfirmGone(l, opts, rep, rec)
		case err != nil:
			rep.Errs = append(rep.Errs, err)
			unconfirmed("its read failed")
		case !strings.HasPrefix(m2Deref(inst.Name), m2Prefix):
			unconfirmed("its ID now names a VM without the " + m2Prefix + " prefix, not touched")
		case !opts.Apply:
			logf("would delete vm %s %s (ledger, read by ID)", rec.Name, rec.ID)
			unconfirmed("dry run")
		default:
			if !ipsRead {
				if ips, err = c.ListPublicIPs(ctx); err != nil {
					rep.Errs = append(rep.Errs, err)
				}
				ipsRead = true
			}
			if p := m2PrimaryInterface(inst); p != nil {
				m2RecordVMAddress(l, ips, m2Deref(inst.Name), m2Deref(p.AssociatedPublicIpv4), p.ID, rep)
			}
			logf("deleting vm %s %s (ledger, read by ID)", rec.Name, rec.ID)
			if err := c.DeleteInstance(ctx, rec.ID); err != nil && !m2IsNotFound(err) {
				// Still wait: a VM already being deleted refuses a second delete.
				counts.Failed++
				rep.Errs = append(rep.Errs, err)
			}
			pending = append(pending, rec)
		}
	}

	left := m2AwaitGone(ctx, pending, opts, func(ctx context.Context, id string) bool {
		inst, err := c.GetInstance(ctx, id)
		return m2IsNotFound(err) || (err == nil && m2InstanceGone(inst))
	}, func(rec m2LedgerRecord) {
		counts.Deleted++
		m2ConfirmGone(l, opts, rep, rec)
	})
	for _, rec := range left {
		out = append(out, m2Unconfirmed{Type: m2TypeVM, ID: rec.ID, Name: rec.Name,
			Why: "still exists " + opts.VMWait.String() + " after its delete"})
	}
	return out
}

// m2SweepIPs is the public IP step of m2SweepLedger.
func m2SweepIPs(ctx context.Context, c *m2Client, l *m2Ledger, idx *m2LedgerIndex, listed *m2Inventory,
	opts m2CleanupOptions, rep *m2CleanupReport, logf func(string, ...any)) []m2Unconfirmed {
	counts := rep.count(m2TypePublicIP)
	targets, out := m2SweepTargets(idx, m2TypePublicIP, c.region)
	var pending []m2LedgerRecord
	for _, rec := range targets {
		if _, ok := listed.Find(m2TypePublicIP, rec.ID); ok {
			continue
		}
		counts.Checked++
		unconfirmed := func(why string) {
			out = append(out, m2Unconfirmed{Type: m2TypePublicIP, ID: rec.ID, Name: rec.Name, Why: why})
		}
		ip, err := c.GetPublicIP(ctx, rec.ID)
		if m2IsNotFound(err) || (err == nil && m2Deref(ip.Status) == "deleted") {
			counts.Gone++
			m2ConfirmGone(l, opts, rep, rec)
			continue
		}
		if err != nil {
			rep.Errs = append(rep.Errs, err)
			unconfirmed("its read failed")
			continue
		}
		ok, why := m2SelectPublicIP(rec.ID, m2Deref(ip.PublicIP), m2Deref(ip.PortID), idx)
		switch {
		case !ok:
			unconfirmed(why + ", not touched")
		case !opts.Apply:
			logf("would delete public_ip %s %s (ledger, read by ID)", rec.Name, rec.ID)
			unconfirmed("dry run")
		default:
			logf("deleting public_ip %s %s (ledger, read by ID)", rec.Name, rec.ID)
			if err := c.DeletePublicIP(ctx, rec.ID); err != nil && !m2IsNotFound(err) {
				counts.Failed++
				rep.Errs = append(rep.Errs, err)
			}
			pending = append(pending, rec)
		}
	}

	left := m2AwaitGone(ctx, pending, opts, func(ctx context.Context, id string) bool {
		ip, err := c.GetPublicIP(ctx, id)
		return m2IsNotFound(err) || (err == nil && m2Deref(ip.Status) == "deleted")
	}, func(rec m2LedgerRecord) {
		counts.Deleted++
		m2ConfirmGone(l, opts, rep, rec)
	})
	for _, rec := range left {
		out = append(out, m2Unconfirmed{Type: m2TypePublicIP, ID: rec.ID, Name: rec.Name,
			Why: "still exists " + opts.VMWait.String() + " after its delete"})
	}
	return out
}

// m2AwaitGone reads each record every opts.Poll, for up to opts.VMWait,
// until gone says so, calling confirmed for each; it returns the ones still
// there.
func m2AwaitGone(ctx context.Context, recs []m2LedgerRecord, opts m2CleanupOptions,
	gone func(context.Context, string) bool, confirmed func(m2LedgerRecord)) []m2LedgerRecord {
	deadline := time.Now().Add(opts.VMWait)
	for len(recs) > 0 && ctx.Err() == nil {
		recs = slices.DeleteFunc(recs, func(rec m2LedgerRecord) bool {
			if !gone(ctx, rec.ID) {
				return false
			}
			confirmed(rec)
			return true
		})
		if len(recs) == 0 || time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(opts.Poll):
		}
	}
	return recs
}

// m2TallyUnconfirmed counts each ledger record not confirmed deleted as left,
// whatever the listing said of it, and names it in the report.
func m2TallyUnconfirmed(rep *m2CleanupReport, inv *m2Inventory, unconfirmed []m2Unconfirmed) {
	for _, u := range unconfirmed {
		c := rep.count(u.Type)
		c.Unconfirmed++
		r, ok := inv.Find(u.Type, u.ID)
		switch {
		case ok && r.Selected && !r.Deleting():
			// m2TallyLeft counted it as left already.
		case ok && r.Selected:
			c.Deleting--
			c.Left++
		default:
			c.Left++
		}
		rep.UnconfirmedNames = append(rep.UnconfirmedNames, u.Type+" "+u.Name+": "+u.Why)
	}
}

// m2WatchdogDelay returns when the watchdog fires: m2WatchdogMargin before
// the deadline, or halfway there when the deadline is closer than twice the
// margin. Without a deadline there is no watchdog.
func m2WatchdogDelay(now, deadline time.Time, hasDeadline bool) (time.Duration, bool) {
	if !hasDeadline {
		return 0, false
	}
	left := deadline.Sub(now)
	if left > 2*m2WatchdogMargin {
		return left - m2WatchdogMargin, true
	}
	return max(left/2, 0), true
}

// m2CleanupRunner runs the cleaner with a bound on the VM wait and a sink
// for sanitized progress lines.
type m2CleanupRunner func(ctx context.Context, vmWait time.Duration, logf func(string, ...any)) *m2CleanupReport

// m2Halt is raised by the watchdog: from then on no create may start. The
// ledger refuses new intents, so no helper create starts, and the contexts
// from Bind are cancelled, so the plugin's Increase stops before its next
// create.
type m2Halt struct {
	ctx    context.Context
	cancel context.CancelFunc
}

func newM2Halt() *m2Halt {
	ctx, cancel := context.WithCancel(context.Background())
	return &m2Halt{ctx: ctx, cancel: cancel}
}

// Raise stops new creates for good.
func (h *m2Halt) Raise() {
	if h != nil {
		h.cancel()
	}
}

// Raised reports whether Raise was called. A nil halt never is.
func (h *m2Halt) Raised() bool {
	return h != nil && h.ctx.Err() != nil
}

// Bind returns a context cancelled with parent or when the halt is raised.
// A halt raised before the call cancels it before Bind returns: AfterFunc
// alone would cancel it from another goroutine, a moment too late to stop
// a create that starts right away.
func (h *m2Halt) Bind(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	if h == nil {
		return ctx, cancel
	}
	stop := context.AfterFunc(h.ctx, cancel)
	if h.Raised() {
		cancel()
	}
	return ctx, func() { stop(); cancel() }
}

// m2Armable checks that a session cleanup may be armed: the cleanup deletes
// without asking, so its scope must be a session that this run claimed (see
// m2ClaimSession), never a shared or empty one.
func m2Armable(env *m2Env) error {
	switch {
	case env.cfg.Session == "":
		return errors.New("refusing to arm a cleanup without a session")
	case !env.claimed:
		return fmt.Errorf("refusing to arm the cleanup of session %s: this run did not claim it", env.cfg.Session)
	}
	return nil
}

// m2ArmCleanup makes the cleaner run when a test that creates resources
// ends, through t.Cleanup, and also before the go test -timeout deadline,
// through a watchdog: on timeout the test binary panics and exits without
// running t.Cleanup. When the watchdog fires, it first raises the halt, so
// that nothing is created after it, and the test fails.
//
// This cleanup always deletes, whatever M2_CLEANUP_APPLY says, and only
// within the test's session, which the run must have claimed: the resources
// its ledger records and the VMs carrying its group label. Another
// session's resources are never touched.
func m2ArmCleanup(t *testing.T, env *m2Env) {
	t.Helper()
	deadline, hasDeadline := t.Deadline()
	m2ArmCleanupUntil(t, env, deadline, hasDeadline)
}

// m2ArmCleanupUntil is m2ArmCleanup with the test deadline given, so that
// its wiring (the claim, the halt, the session scope) can be tested with a
// deadline seconds away.
func m2ArmCleanupUntil(t testing.TB, env *m2Env, deadline time.Time, hasDeadline bool) {
	t.Helper()
	if err := m2Armable(env); err != nil {
		m2Fatalf(t, "%v", err)
	}
	m2ArmCleanupWith(t, env.sum, deadline, hasDeadline, env.halt.Raise,
		func(ctx context.Context, vmWait time.Duration, logf func(string, ...any)) *m2CleanupReport {
			opts := m2CleanupOptions{Apply: true, VMWait: vmWait, Poll: m2DefaultPoll, Session: env.cfg.Session}
			return m2RunCleanup(ctx, env.client, env.ledger, env.cfg.Dir, opts, logf)
		})
}

// m2CleanupBudget is how long a cleanup run may take when left remains
// before the deadline: all of it but a reserve, or three quarters of it when
// little is left, and never less than a second.
func m2CleanupBudget(left, reserve time.Duration) time.Duration {
	budget := left - reserve
	if left < 2*reserve {
		budget = left * 3 / 4
	}
	return max(budget, time.Second)
}

// m2ArmCleanupWith is m2ArmCleanup with the deadline, the halt and the
// cleaner given, so that the arming can be tested without the API. Runs
// never overlap: the t.Cleanup run waits for a watchdog run in progress,
// then runs again.
func m2ArmCleanupWith(t testing.TB, sum *m2Summary, deadline time.Time, hasDeadline bool, halt func(), run m2CleanupRunner) {
	t.Helper()
	var (
		mu    sync.Mutex
		fired atomic.Bool
	)
	serialized := func(ctx context.Context, vmWait time.Duration, logf func(string, ...any)) *m2CleanupReport {
		mu.Lock()
		defer mu.Unlock()
		return run(ctx, vmWait, logf)
	}

	// Registered first, so it runs after the watchdog is stopped.
	t.Cleanup(func() {
		budget := 20 * time.Minute
		if hasDeadline {
			budget = min(budget, m2CleanupBudget(time.Until(deadline), 30*time.Second))
		}
		ctx, cancel := context.WithTimeout(context.Background(), budget)
		defer cancel()
		rep := serialized(ctx, min(m2DefaultVMWait, budget/2), func(format string, args ...any) { m2Logf(t, format, args...) })
		for _, line := range rep.Lines() {
			sum.Addf("cleanup: %s", line)
		}
		if fired.Load() {
			m2Errorf(t, "the watchdog fired before the test ended: the run stopped creating and was cleaned up; raise -timeout")
		}
		for _, name := range rep.UnconfirmedNames {
			m2Errorf(t, "not confirmed deleted, check the console: %s", name)
		}
		if rep.Left() > 0 || len(rep.Errs) > 0 {
			m2Errorf(t, "the cleanup left %d resources of this session and hit %d errors: "+
				"run TestM2_Cleanup with M2_CLEANUP_APPLY=yes, or remove them in the console", rep.Left(), len(rep.Errs))
		}
	})

	delay, ok := m2WatchdogDelay(time.Now(), deadline, hasDeadline)
	if !ok {
		return
	}
	timer := time.AfterFunc(delay, func() {
		fired.Store(true)
		if halt != nil {
			halt()
		}
		budget := m2CleanupBudget(time.Until(deadline), time.Minute)
		ctx, cancel := context.WithTimeout(context.Background(), budget)
		defer cancel()
		m2Stderrf("watchdog: the test deadline is %s away: no new creates, running the cleaner", time.Until(deadline).Round(time.Second))
		rep := serialized(ctx, budget/2, m2Stderrf)
		for _, line := range rep.Lines() {
			m2Stderrf("watchdog: %s", line)
		}
	})
	t.Cleanup(func() { timer.Stop() })
}

// TestM2_Cleanup is the cleaner as a test, to run by hand at the end of a
// session or after a failure. It only lists what it would delete unless
// M2_CLEANUP_APPLY=yes.
func TestM2_Cleanup(t *testing.T) {
	env := m2Setup(t)
	opts := m2CleanupOptions{Apply: env.cfg.CleanupApply, VMWait: m2DefaultVMWait, Poll: m2DefaultPoll}
	if !opts.Apply {
		m2Logf(t, "dry run: set M2_CLEANUP_APPLY=yes to delete")
	}
	start := time.Now()
	rep := m2RunCleanup(t.Context(), env.client, env.ledger, env.cfg.Dir, opts, func(format string, args ...any) {
		m2Logf(t, format, args...)
	})
	env.sum.Addf("cleanup took %s", time.Since(start).Round(time.Second))
	for _, line := range rep.Lines() {
		env.sum.Addf("%s", line)
	}
	if len(rep.Errs) > 0 {
		m2Errorf(t, "the cleaner hit %d errors, see the summary", len(rep.Errs))
	}
	if opts.Apply && rep.Left() > 0 {
		m2Errorf(t, "%d M2 resources left after the cleanup", rep.Left())
	}
}
