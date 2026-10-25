// Package fake provides an in-memory implementation of mgcclient.API for
// tests (PAT-001, spec section 6). It never talks to the network.
//
// Fixture values use example UUIDs and RFC 5737 addresses only (SEC-007).
package fake

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"gitlab.com/codeinloop/fleeting-plugin-magalucloud/internal/mgcclient"
)

var _ mgcclient.API = (*API)(nil)

// Method names, as recorded in Calls and used as keys of FailNext and
// FailFor.
const (
	MethodListInstances     = "ListInstances"
	MethodGetInstance       = "GetInstance"
	MethodCreateInstance    = "CreateInstance"
	MethodDeleteInstance    = "DeleteInstance"
	MethodInitLogs          = "InitLogs"
	MethodListPublicIPs     = "ListPublicIPs"
	MethodDeletePublicIP    = "DeletePublicIP"
	MethodCheckCredentials  = "CheckCredentials"
	MethodMachineTypeExists = "MachineTypeExists"
	MethodImageExists       = "ImageExists"
	MethodSSHKeyExists      = "SSHKeyExists"
)

// Literal states and statuses used by the fake (QST-001).
const (
	StateNew           = "new"
	StateRunning       = "running"
	StateDeleted       = "deleted"
	StatusProvisioning = "provisioning"
	StatusCompleted    = "completed"
	StatusDeletingPend = "deleting_pending"
	// PublicIPAttached is the status of a bound IP (Discovery D).
	PublicIPAttached = "attached"
	// PublicIPDetached is a fake-only placeholder: the literal for an unbound
	// IP is not confirmed. Callers must rely on an empty PortID instead.
	PublicIPDetached = "fake_detached"
)

// Call records a single invocation of a method on the fake.
type Call struct {
	Method string
	Args   []any
}

// API is a configurable, in-memory mgcclient.API. The zero value is usable:
// it holds no VMs and no public IPs, and the validation reads accept every
// name until MachineTypes, Images or SSHKeys is set.
//
// Every method may be overridden by setting the matching Func field, which
// takes precedence over the in-memory behaviour (but not over FailNext and
// FailFor). The call is recorded either way.
//
// Concurrency: every method and helper is safe for concurrent use. The
// exported configuration fields (MachineTypes, Images, SSHKeys, CreateState,
// CreateStatus, SoftDelete, Now) and the Func hooks are plain fields, not
// guarded by the mutex: set them before the fake is shared with goroutines
// and do not change them afterwards.
type API struct {
	mu sync.Mutex

	instances map[string]*mgcclient.Instance
	order     []string
	publicIPs map[string]*mgcclient.PublicIP
	ipOrder   []string
	initLogs  map[string][]string

	// MachineTypes, Images and SSHKeys restrict the names the validation
	// reads accept. Nil accepts every name.
	MachineTypes []string
	Images       []string
	SSHKeys      []string

	// CreateState and CreateStatus are given to VMs created through the fake.
	// They default to "new" and "provisioning".
	CreateState  string
	CreateStatus string

	// SoftDelete makes DeleteInstance leave the VM in place with status
	// deleting_pending, as the API does for a while (FACT-A4); Purge then
	// removes it. When false, the VM disappears at once.
	SoftDelete bool

	// Now is the clock used for CreatedAt. Defaults to time.Now.
	Now func() time.Time

	calls    []Call
	failNext map[string][]error
	failFor  map[string]map[string]error
	nextID   int

	ListInstancesFunc     func(ctx context.Context) ([]mgcclient.Instance, error)
	GetInstanceFunc       func(ctx context.Context, id string) (*mgcclient.Instance, error)
	CreateInstanceFunc    func(ctx context.Context, req mgcclient.CreateRequest) (string, error)
	DeleteInstanceFunc    func(ctx context.Context, id string, deletePublicIP bool) error
	InitLogsFunc          func(ctx context.Context, id string, maxLines int) ([]string, error)
	ListPublicIPsFunc     func(ctx context.Context) ([]mgcclient.PublicIP, error)
	DeletePublicIPFunc    func(ctx context.Context, id string) error
	CheckCredentialsFunc  func(ctx context.Context) error
	MachineTypeExistsFunc func(ctx context.Context, name string) (bool, error)
	ImageExistsFunc       func(ctx context.Context, name string) (bool, error)
	SSHKeyExistsFunc      func(ctx context.Context, name string) (bool, error)
}

// ExampleID returns the n-th example UUID used by the fake.
func ExampleID(n int) string {
	return fmt.Sprintf("00000000-0000-4000-8000-%012d", n)
}

// NotFound returns an error that matches mgcclient.ErrNotFound, shaped like
// the real client's.
func NotFound() error {
	return &mgcclient.APIError{StatusCode: 404, Slug: "not_found", Message: "not found"}
}

// APIError returns an *mgcclient.APIError with the given status and slug.
func APIError(status int, slug string) error {
	return &mgcclient.APIError{StatusCode: status, Slug: slug, Message: slug}
}

// AddInstance seeds a VM. Missing ID, PrimaryInterfaceID, PrivateIPv4 and
// CreatedAt are filled with example values. It returns the VM ID.
func (f *API) AddInstance(inst mgcclient.Instance) string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.addInstanceLocked(inst)
}

// AddInstanceIn seeds a VM with the given name, labels, state and status.
func (f *API) AddInstanceIn(name, state, status string, labels ...string) string {
	return f.AddInstance(mgcclient.Instance{Name: name, State: state, Status: status, Labels: labels})
}

func (f *API) addInstanceLocked(inst mgcclient.Instance) string {
	if f.instances == nil {
		f.instances = map[string]*mgcclient.Instance{}
	}
	f.nextID++
	n := f.nextID
	if inst.ID == "" {
		inst.ID = ExampleID(n)
	}
	if inst.PrimaryInterfaceID == "" {
		inst.PrimaryInterfaceID = fmt.Sprintf("00000000-0000-4000-9000-%012d", n)
	}
	if inst.PrivateIPv4 == "" {
		inst.PrivateIPv4 = fmt.Sprintf("192.0.2.%d", n%254+1)
	}
	if inst.CreatedAt.IsZero() {
		inst.CreatedAt = f.now()
	}
	inst.Labels = slices.Clone(inst.Labels)
	if _, exists := f.instances[inst.ID]; !exists {
		f.order = append(f.order, inst.ID)
	}
	f.instances[inst.ID] = &inst
	return inst.ID
}

// AddPublicIP seeds a public IP. A missing ID is filled with an example UUID.
func (f *API) AddPublicIP(ip mgcclient.PublicIP) string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.addPublicIPLocked(ip)
}

func (f *API) addPublicIPLocked(ip mgcclient.PublicIP) string {
	if f.publicIPs == nil {
		f.publicIPs = map[string]*mgcclient.PublicIP{}
	}
	f.nextID++
	if ip.ID == "" {
		ip.ID = fmt.Sprintf("00000000-0000-4000-a000-%012d", f.nextID)
	}
	if _, exists := f.publicIPs[ip.ID]; !exists {
		f.ipOrder = append(f.ipOrder, ip.ID)
	}
	f.publicIPs[ip.ID] = &ip
	return ip.ID
}

// SetStatus changes the state and status of a seeded VM. It reports whether
// the VM exists.
func (f *API) SetStatus(id, state, status string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	inst, ok := f.instances[id]
	if ok {
		inst.State, inst.Status = state, status
	}
	return ok
}

// SetError sets the asynchronous error of a VM (REQ-010, D-032).
func (f *API) SetError(id, slug, message string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	inst, ok := f.instances[id]
	if ok {
		inst.ErrorSlug, inst.ErrorMessage = slug, message
	}
	return ok
}

// SetInitLogs sets the boot log lines returned for a VM.
func (f *API) SetInitLogs(id string, lines ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.initLogs == nil {
		f.initLogs = map[string][]string{}
	}
	f.initLogs[id] = slices.Clone(lines)
}

// Purge removes a VM, as the API eventually does after a delete.
func (f *API) Purge(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.removeInstanceLocked(id)
}

// Instance returns a copy of a VM held by the fake.
func (f *API) Instance(id string) (mgcclient.Instance, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()

	inst, ok := f.instances[id]
	if !ok {
		return mgcclient.Instance{}, false
	}
	return copyInstance(inst), true
}

// InstanceIDs returns the IDs of the VMs held by the fake, in insertion order.
func (f *API) InstanceIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.order)
}

// PublicIPs returns a copy of the public IPs held by the fake.
func (f *API) PublicIPs() []mgcclient.PublicIP {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.publicIPsLocked()
}

// FailNext queues an error returned by the next call of method, before any
// Func override or in-memory behaviour. Several calls queue several errors.
func (f *API) FailNext(method string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.failNext == nil {
		f.failNext = map[string][]error{}
	}
	f.failNext[method] = append(f.failNext[method], err)
}

// FailFor makes every call of method for the given key fail with err, to
// simulate partial failures (REL-004). The key is the VM or public IP ID, or
// the VM name for CreateInstance. A nil err clears it.
func (f *API) FailFor(method, key string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.failFor == nil {
		f.failFor = map[string]map[string]error{}
	}
	if f.failFor[method] == nil {
		f.failFor[method] = map[string]error{}
	}
	if err == nil {
		delete(f.failFor[method], key)
		return
	}
	f.failFor[method][key] = err
}

// Calls returns the recorded invocations, in order.
func (f *API) Calls() []Call {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.calls)
}

// CallCount returns how often the named method was invoked.
func (f *API) CallCount(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()

	n := 0
	for _, c := range f.calls {
		if c.Method == method {
			n++
		}
	}
	return n
}

// begin records the call and returns the injected error, if any.
func (f *API) begin(method, key string, args ...any) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, Call{Method: method, Args: args})
	if q := f.failNext[method]; len(q) > 0 {
		f.failNext[method] = q[1:]
		return q[0]
	}
	if err, ok := f.failFor[method][key]; ok && key != "" {
		return err
	}
	return nil
}

// ListInstances implements mgcclient.API.
func (f *API) ListInstances(ctx context.Context) ([]mgcclient.Instance, error) {
	if err := f.begin(MethodListInstances, ""); err != nil {
		return nil, err
	}
	if f.ListInstancesFunc != nil {
		return f.ListInstancesFunc(ctx)
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	result := make([]mgcclient.Instance, 0, len(f.order))
	for _, id := range f.order {
		result = append(result, copyInstance(f.instances[id]))
	}
	return result, nil
}

// GetInstance implements mgcclient.API.
func (f *API) GetInstance(ctx context.Context, id string) (*mgcclient.Instance, error) {
	if err := f.begin(MethodGetInstance, id, id); err != nil {
		return nil, err
	}
	if f.GetInstanceFunc != nil {
		return f.GetInstanceFunc(ctx, id)
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	inst, ok := f.instances[id]
	if !ok {
		return nil, fmt.Errorf("getting instance %s: %w", id, NotFound())
	}
	out := copyInstance(inst)
	return &out, nil
}

// CreateInstance implements mgcclient.API. When AssociatePublicIP is set, a
// public IP bound to the VM's primary interface is created as well.
func (f *API) CreateInstance(ctx context.Context, req mgcclient.CreateRequest) (string, error) {
	if err := f.begin(MethodCreateInstance, req.Name, req); err != nil {
		return "", err
	}
	if f.CreateInstanceFunc != nil {
		return f.CreateInstanceFunc(ctx, req)
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	state, status := f.CreateState, f.CreateStatus
	if state == "" {
		state = StateNew
	}
	if status == "" {
		status = StatusProvisioning
	}
	id := f.addInstanceLocked(mgcclient.Instance{
		Name:             req.Name,
		State:            state,
		Status:           status,
		Labels:           req.Labels,
		AvailabilityZone: req.AvailabilityZone,
	})
	if req.AssociatePublicIP {
		inst := f.instances[id]
		inst.PublicIPv4 = fmt.Sprintf("198.51.100.%d", f.nextID%254+1)
		f.addPublicIPLocked(mgcclient.PublicIP{
			Address:   inst.PublicIPv4,
			PortID:    inst.PrimaryInterfaceID,
			VPCID:     req.VPCID,
			Status:    PublicIPAttached,
			CreatedAt: inst.CreatedAt,
		})
	}
	return id, nil
}

// DeleteInstance implements mgcclient.API. The public IP bound to the VM is
// deleted when deletePublicIP is true and detached otherwise (FACT-A4).
func (f *API) DeleteInstance(ctx context.Context, id string, deletePublicIP bool) error {
	if err := f.begin(MethodDeleteInstance, id, id, deletePublicIP); err != nil {
		return err
	}
	if f.DeleteInstanceFunc != nil {
		return f.DeleteInstanceFunc(ctx, id, deletePublicIP)
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	inst, ok := f.instances[id]
	if !ok {
		return fmt.Errorf("deleting instance %s: %w", id, NotFound())
	}
	for _, ipID := range slices.Clone(f.ipOrder) {
		ip := f.publicIPs[ipID]
		if ip.PortID == "" || ip.PortID != inst.PrimaryInterfaceID {
			continue
		}
		if deletePublicIP {
			f.removePublicIPLocked(ipID)
		} else {
			ip.PortID = ""
			ip.Status = PublicIPDetached
		}
	}
	if f.SoftDelete {
		inst.Status = StatusDeletingPend
		inst.PublicIPv4 = ""
		return nil
	}
	f.removeInstanceLocked(id)
	return nil
}

// InitLogs implements mgcclient.API.
func (f *API) InitLogs(ctx context.Context, id string, maxLines int) ([]string, error) {
	if err := f.begin(MethodInitLogs, id, id, maxLines); err != nil {
		return nil, err
	}
	if f.InitLogsFunc != nil {
		return f.InitLogsFunc(ctx, id, maxLines)
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if _, ok := f.instances[id]; !ok {
		return nil, fmt.Errorf("reading init logs of instance %s: %w", id, NotFound())
	}
	if maxLines <= 0 {
		maxLines = mgcclient.DefaultInitLogLines
	}
	lines := f.initLogs[id]
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return slices.Clone(lines), nil
}

// ListPublicIPs implements mgcclient.API.
func (f *API) ListPublicIPs(ctx context.Context) ([]mgcclient.PublicIP, error) {
	if err := f.begin(MethodListPublicIPs, ""); err != nil {
		return nil, err
	}
	if f.ListPublicIPsFunc != nil {
		return f.ListPublicIPsFunc(ctx)
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	return f.publicIPsLocked(), nil
}

// DeletePublicIP implements mgcclient.API.
func (f *API) DeletePublicIP(ctx context.Context, id string) error {
	if err := f.begin(MethodDeletePublicIP, id, id); err != nil {
		return err
	}
	if f.DeletePublicIPFunc != nil {
		return f.DeletePublicIPFunc(ctx, id)
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if _, ok := f.publicIPs[id]; !ok {
		return fmt.Errorf("deleting public ip %s: %w", id, NotFound())
	}
	f.removePublicIPLocked(id)
	return nil
}

// CheckCredentials implements mgcclient.API.
func (f *API) CheckCredentials(ctx context.Context) error {
	if err := f.begin(MethodCheckCredentials, ""); err != nil {
		return err
	}
	if f.CheckCredentialsFunc != nil {
		return f.CheckCredentialsFunc(ctx)
	}
	return nil
}

// MachineTypeExists implements mgcclient.API.
func (f *API) MachineTypeExists(ctx context.Context, name string) (bool, error) {
	if err := f.begin(MethodMachineTypeExists, name, name); err != nil {
		return false, err
	}
	if f.MachineTypeExistsFunc != nil {
		return f.MachineTypeExistsFunc(ctx, name)
	}
	return f.known(func() []string { return f.MachineTypes }, name), nil
}

// ImageExists implements mgcclient.API.
func (f *API) ImageExists(ctx context.Context, name string) (bool, error) {
	if err := f.begin(MethodImageExists, name, name); err != nil {
		return false, err
	}
	if f.ImageExistsFunc != nil {
		return f.ImageExistsFunc(ctx, name)
	}
	return f.known(func() []string { return f.Images }, name), nil
}

// SSHKeyExists implements mgcclient.API.
func (f *API) SSHKeyExists(ctx context.Context, name string) (bool, error) {
	if err := f.begin(MethodSSHKeyExists, name, name); err != nil {
		return false, err
	}
	if f.SSHKeyExistsFunc != nil {
		return f.SSHKeyExistsFunc(ctx, name)
	}
	return f.known(func() []string { return f.SSHKeys }, name), nil
}

func (f *API) known(list func() []string, name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	names := list()
	return names == nil || slices.Contains(names, name)
}

func (f *API) now() time.Time {
	if f.Now != nil {
		return f.Now()
	}
	return time.Now()
}

func (f *API) removeInstanceLocked(id string) {
	delete(f.instances, id)
	f.order = slices.DeleteFunc(f.order, func(s string) bool { return s == id })
}

func (f *API) removePublicIPLocked(id string) {
	delete(f.publicIPs, id)
	f.ipOrder = slices.DeleteFunc(f.ipOrder, func(s string) bool { return s == id })
}

func (f *API) publicIPsLocked() []mgcclient.PublicIP {
	result := make([]mgcclient.PublicIP, 0, len(f.ipOrder))
	for _, id := range f.ipOrder {
		result = append(result, *f.publicIPs[id])
	}
	return result
}

func copyInstance(in *mgcclient.Instance) mgcclient.Instance {
	out := *in
	out.Labels = slices.Clone(in.Labels)
	return out
}
