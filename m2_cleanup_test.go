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

const (
	m2DefaultVMWait = 10 * time.Minute
	m2DefaultPoll   = 10 * time.Second
)

const m2WatchdogMargin = 10 * time.Minute

func m2SessionGroupLabel(session string) string {
	return m2GroupLabelPrefix + session
}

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

type m2Resource struct {
	Type   string
	ID     string
	Name   string
	State  string
	Labels []string

	Address string
	PortID  string

	PublicIPv4    string
	PrimaryPortID string

	Selected bool
	Reason   string
}

func (r *m2Resource) Deleting() bool {
	for _, s := range strings.Split(r.State, "/") {
		switch s {
		case "deleting", "deleting_pending", "deleted":
			return true
		}
	}
	return false
}

type m2Inventory struct {
	Totals map[string]int

	Resources []m2Resource

	Failed map[string]bool
	Errs   []error
}

func (inv *m2Inventory) Selected(typ string) []m2Resource {
	var out []m2Resource
	for _, r := range inv.Resources {
		if r.Type == typ && r.Selected {
			out = append(out, r)
		}
	}
	return out
}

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

type m2CleanupOptions struct {
	Apply bool

	VMWait time.Duration

	Poll time.Duration

	Session string
}

type m2CleanupCounts struct {
	Selected int

	Deleted int

	Failed int

	Deleting int

	Left int

	Unselected int

	Checked, Gone, Unconfirmed int
}

type m2CleanupReport struct {
	Apply       bool
	Scoped      bool
	Counts      map[string]*m2CleanupCounts
	Ledgers     int
	BadLines    int
	OpenIntents int

	OpenIntentNames []string

	Rechecks int

	UnconfirmedNames []string
	Errs             []error
}

func (r *m2CleanupReport) count(typ string) *m2CleanupCounts {
	if r.Counts[typ] == nil {
		r.Counts[typ] = &m2CleanupCounts{}
	}
	return r.Counts[typ]
}

func (r *m2CleanupReport) Left() int {
	n := 0
	for _, c := range r.Counts {
		n += c.Left
	}
	return n
}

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
		if typ == m2TypeVM || typ == m2TypePublicIP || typ == m2TypeImage {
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

var (
	m2RecheckEvery = 30 * time.Second
	m2RecheckFor   = 3 * time.Minute
)

type m2CleanupScope struct {
	read       func() (*m2LedgerIndex, error)
	groupLabel string
}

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

func (inv *m2Inventory) HasLive() bool {
	return slices.ContainsFunc(inv.Resources, func(r m2Resource) bool { return r.Selected && !r.Deleting() })
}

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

type m2Unconfirmed struct {
	Type, ID, Name, Why string
}

func m2InstanceGone(inst *compute.Instance) bool {
	return inst != nil && (inst.State == "deleted" || inst.Status == "deleted")
}

func m2SweepLedger(ctx context.Context, c *m2Client, l *m2Ledger, scope m2CleanupScope, listed *m2Inventory,
	opts m2CleanupOptions, rep *m2CleanupReport, logf func(string, ...any)) []m2Unconfirmed {
	idx, err := scope.read()
	if err != nil {
		rep.Errs = append(rep.Errs, err)
		return nil
	}
	out := m2SweepVMs(ctx, c, l, idx, listed, opts, rep, logf)

	if idx, err = scope.read(); err != nil {
		rep.Errs = append(rep.Errs, err)
		return out
	}
	out = append(out, m2SweepIPs(ctx, c, l, idx, listed, opts, rep, logf)...)
	return append(out, m2SweepImages(ctx, c, l, idx, listed, opts, rep, logf)...)
}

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

func m2ConfirmGone(l *m2Ledger, opts m2CleanupOptions, rep *m2CleanupReport, rec m2LedgerRecord) {
	if !opts.Apply {
		return
	}
	if err := l.Deleted(rec.Type, rec.Name, rec.ID); err != nil {
		rep.Errs = append(rep.Errs, err)
	}
}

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

func m2ImageGone(img *compute.CustomImage) bool {
	return img != nil && img.Status == compute.ImageStatusDeleted
}

func m2SweepImages(ctx context.Context, c *m2Client, l *m2Ledger, idx *m2LedgerIndex, listed *m2Inventory,
	opts m2CleanupOptions, rep *m2CleanupReport, logf func(string, ...any)) []m2Unconfirmed {
	counts := rep.count(m2TypeImage)
	targets, out := m2SweepTargets(idx, m2TypeImage, c.region)
	var pending []m2LedgerRecord
	for _, rec := range targets {
		if _, ok := listed.Find(m2TypeImage, rec.ID); ok {
			continue
		}
		counts.Checked++
		unconfirmed := func(why string) {
			out = append(out, m2Unconfirmed{Type: m2TypeImage, ID: rec.ID, Name: rec.Name, Why: why})
		}
		img, err := c.GetCustomImage(ctx, rec.ID)
		if m2IsNotFound(err) || (err == nil && m2ImageGone(img)) {
			counts.Gone++
			m2ConfirmGone(l, opts, rep, rec)
			continue
		}
		if err != nil {
			rep.Errs = append(rep.Errs, err)
			unconfirmed("its read failed")
			continue
		}
		ok, why := m2SelectByLedger(m2TypeImage, img.Name, rec.ID, idx)
		switch {
		case !ok:
			unconfirmed(why + ", not touched")
		case !opts.Apply:
			logf("would delete image %s %s (ledger, read by ID, status %s)", rec.Name, rec.ID, img.Status)
			unconfirmed("dry run")
		default:
			logf("deleting image %s %s (ledger, read by ID, status %s)", rec.Name, rec.ID, img.Status)
			if err := c.DeleteCustomImage(ctx, rec.ID); err != nil && !m2IsNotFound(err) {
				counts.Failed++
				rep.Errs = append(rep.Errs, err)
			}
			pending = append(pending, rec)
		}
	}

	left := m2AwaitGone(ctx, pending, opts, func(ctx context.Context, id string) bool {
		img, err := c.GetCustomImage(ctx, id)
		return m2IsNotFound(err) || (err == nil && m2ImageGone(img))
	}, func(rec m2LedgerRecord) {
		counts.Deleted++
		m2ConfirmGone(l, opts, rep, rec)
	})
	for _, rec := range left {
		out = append(out, m2Unconfirmed{Type: m2TypeImage, ID: rec.ID, Name: rec.Name,
			Why: "still exists " + opts.VMWait.String() + " after its delete"})
	}
	return out
}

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

func m2TallyUnconfirmed(rep *m2CleanupReport, inv *m2Inventory, unconfirmed []m2Unconfirmed) {
	for _, u := range unconfirmed {
		c := rep.count(u.Type)
		c.Unconfirmed++
		r, ok := inv.Find(u.Type, u.ID)
		switch {
		case ok && r.Selected && !r.Deleting():

		case ok && r.Selected:
			c.Deleting--
			c.Left++
		default:
			c.Left++
		}
		rep.UnconfirmedNames = append(rep.UnconfirmedNames, u.Type+" "+u.Name+": "+u.Why)
	}
}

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

type m2CleanupRunner func(ctx context.Context, vmWait time.Duration, logf func(string, ...any)) *m2CleanupReport

type m2Halt struct {
	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	hooks  []func()
	raised bool
}

func newM2Halt() *m2Halt {
	ctx, cancel := context.WithCancel(context.Background())
	return &m2Halt{ctx: ctx, cancel: cancel}
}

func (h *m2Halt) Raise() {
	if h == nil {
		return
	}
	h.mu.Lock()
	hooks, first := h.hooks, !h.raised
	h.hooks, h.raised = nil, true
	h.mu.Unlock()
	if first {
		for _, f := range hooks {
			f()
		}
	}
	h.cancel()
}

func (h *m2Halt) OnRaise(f func()) {
	h.mu.Lock()
	if !h.raised {
		h.hooks = append(h.hooks, f)
		h.mu.Unlock()
		return
	}
	h.mu.Unlock()
	f()
}

func (h *m2Halt) Raised() bool {
	return h != nil && h.ctx.Err() != nil
}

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

func m2Armable(env *m2Env) error {
	switch {
	case env.cfg.Session == "":
		return errors.New("refusing to arm a cleanup without a session")
	case !env.claimed:
		return fmt.Errorf("refusing to arm the cleanup of session %s: this run did not claim it", env.cfg.Session)
	}
	return nil
}

func m2ArmCleanup(t *testing.T, env *m2Env) {
	t.Helper()
	deadline, hasDeadline := t.Deadline()
	m2ArmCleanupUntil(t, env, deadline, hasDeadline)
}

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

func m2CleanupBudget(left, reserve time.Duration) time.Duration {
	budget := left - reserve
	if left < 2*reserve {
		budget = left * 3 / 4
	}
	return max(budget, time.Second)
}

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
