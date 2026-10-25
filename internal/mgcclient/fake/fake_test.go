package fake

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"gitlab.com/codeinloop/fleeting-plugin-magalucloud/internal/mgcclient"
)

func TestZeroValueUsable(t *testing.T) {
	var f API
	ctx := context.Background()

	if got, err := f.ListInstances(ctx); err != nil || len(got) != 0 {
		t.Fatalf("ListInstances: %v %v", got, err)
	}
	if got, err := f.ListPublicIPs(ctx); err != nil || len(got) != 0 {
		t.Fatalf("ListPublicIPs: %v %v", got, err)
	}
	if _, err := f.GetInstance(ctx, ExampleID(1)); !errors.Is(err, mgcclient.ErrNotFound) {
		t.Fatalf("GetInstance: %v", err)
	}
	if err := f.DeleteInstance(ctx, ExampleID(1), true); !errors.Is(err, mgcclient.ErrNotFound) {
		t.Fatalf("DeleteInstance: %v", err)
	}
	if _, err := f.InitLogs(ctx, ExampleID(1), 0); !errors.Is(err, mgcclient.ErrNotFound) {
		t.Fatalf("InitLogs: %v", err)
	}
	if err := f.DeletePublicIP(ctx, ExampleID(1)); !errors.Is(err, mgcclient.ErrNotFound) {
		t.Fatalf("DeletePublicIP: %v", err)
	}
	if err := f.CheckCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	for _, fn := range []func(context.Context, string) (bool, error){f.MachineTypeExists, f.ImageExists, f.SSHKeyExists} {
		if ok, err := fn(ctx, "anything"); !ok || err != nil {
			t.Fatalf("nil list must accept every name: %v %v", ok, err)
		}
	}
	if f.CallCount(MethodListInstances) != 1 || len(f.Calls()) != 10 {
		t.Fatalf("calls %+v", f.Calls())
	}
}

func TestSeedAndRead(t *testing.T) {
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	f := &API{Now: func() time.Time { return created }}
	ctx := context.Background()

	a := f.AddInstanceIn("ci-00000001", StateRunning, StatusCompleted, "fleeting-group-ci")
	b := f.AddInstance(mgcclient.Instance{ID: "00000000-0000-4000-8000-0000000000bb", Name: "other", State: "stopped", Status: "completed"})
	if !f.SetStatus(a, "error", "creating_error_quota_vcpu") || !f.SetError(a, "create_error_quota_vcpu", "quota") {
		t.Fatal("seeded VM not found")
	}
	if f.SetStatus("missing", "x", "y") || f.SetError("missing", "x", "y") {
		t.Fatal("missing VM reported as found")
	}

	list, err := f.ListInstances(ctx)
	if err != nil || len(list) != 2 || list[0].ID != a || list[1].ID != b {
		t.Fatalf("list %+v %v", list, err)
	}
	got := list[0]
	if got.Status != "creating_error_quota_vcpu" || got.ErrorSlug != "create_error_quota_vcpu" ||
		got.PrivateIPv4 == "" || got.PrimaryInterfaceID == "" || !got.CreatedAt.Equal(created) {
		t.Fatalf("instance %+v", got)
	}

	// Returned values are copies.
	list[0].Labels[0] = "mutated"
	inst, err := f.GetInstance(ctx, a)
	if err != nil || inst.Labels[0] != "fleeting-group-ci" {
		t.Fatalf("fake state shared with caller: %+v %v", inst, err)
	}
	if _, ok := f.Instance("missing"); ok {
		t.Fatal("Instance(missing)")
	}
	if ids := f.InstanceIDs(); len(ids) != 2 {
		t.Fatalf("ids %v", ids)
	}
}

func TestCreateAndDelete(t *testing.T) {
	f := &API{}
	ctx := context.Background()

	withIP, err := f.CreateInstance(ctx, mgcclient.CreateRequest{Name: "ci-0000000a", Labels: []string{"fleeting-group-ci"}, AssociatePublicIP: true})
	if err != nil {
		t.Fatal(err)
	}
	keepIP, _ := f.CreateInstance(ctx, mgcclient.CreateRequest{Name: "ci-0000000b", AssociatePublicIP: true})
	noIP, _ := f.CreateInstance(ctx, mgcclient.CreateRequest{Name: "ci-0000000c"})

	inst, _ := f.Instance(withIP)
	if inst.State != StateNew || inst.Status != StatusProvisioning || inst.PublicIPv4 == "" {
		t.Fatalf("created %+v", inst)
	}
	ips := f.PublicIPs()
	if len(ips) != 2 || ips[0].PortID != inst.PrimaryInterfaceID || ips[0].Address != inst.PublicIPv4 || ips[0].Status != PublicIPAttached {
		t.Fatalf("ips %+v", ips)
	}

	if err := f.DeleteInstance(ctx, withIP, true); err != nil {
		t.Fatal(err)
	}
	if err := f.DeleteInstance(ctx, keepIP, false); err != nil {
		t.Fatal(err)
	}
	ips = f.PublicIPs()
	if len(ips) != 1 || ips[0].PortID != "" || ips[0].Status != PublicIPDetached {
		t.Fatalf("after delete: %+v", ips)
	}
	if ids := f.InstanceIDs(); len(ids) != 1 || ids[0] != noIP {
		t.Fatalf("remaining %v", ids)
	}
	if err := f.DeletePublicIP(ctx, ips[0].ID); err != nil || len(f.PublicIPs()) != 0 {
		t.Fatalf("DeletePublicIP: %v", err)
	}

	calls := f.Calls()
	last := calls[len(calls)-2]
	if last.Method != MethodDeleteInstance || last.Args[1] != false {
		t.Fatalf("delete call not recorded with its flag: %+v", last)
	}
}

func TestCreateStateOverride(t *testing.T) {
	f := &API{CreateState: StateRunning, CreateStatus: StatusCompleted}
	id, _ := f.CreateInstance(context.Background(), mgcclient.CreateRequest{Name: "ci-00000001"})
	if inst, _ := f.Instance(id); inst.State != StateRunning || inst.Status != StatusCompleted {
		t.Fatalf("got %+v", inst)
	}
}

func TestSoftDeleteAndPurge(t *testing.T) {
	f := &API{SoftDelete: true}
	ctx := context.Background()
	id := f.AddInstanceIn("ci-00000001", StateRunning, StatusCompleted)

	if err := f.DeleteInstance(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	inst, ok := f.Instance(id)
	if !ok || inst.Status != StatusDeletingPend {
		t.Fatalf("soft delete: %+v %v", inst, ok)
	}
	f.Purge(id)
	if _, err := f.GetInstance(ctx, id); !errors.Is(err, mgcclient.ErrNotFound) {
		t.Fatalf("after purge: %v", err)
	}
}

func TestInitLogs(t *testing.T) {
	f := &API{}
	ctx := context.Background()
	id := f.AddInstanceIn("ci-00000001", StateNew, StatusProvisioning)

	if lines, err := f.InitLogs(ctx, id, 0); err != nil || len(lines) != 0 {
		t.Fatalf("empty logs: %v %v", lines, err)
	}
	f.SetInitLogs(id, "one", "two", "three")
	lines, err := f.InitLogs(ctx, id, 2)
	if err != nil || len(lines) != 2 || lines[0] != "two" || lines[1] != "three" {
		t.Fatalf("tail: %v %v", lines, err)
	}
}

func TestFailureInjection(t *testing.T) {
	f := &API{}
	ctx := context.Background()
	a := f.AddInstanceIn("ci-00000001", StateRunning, StatusCompleted)
	b := f.AddInstanceIn("ci-00000002", StateRunning, StatusCompleted)

	quota := APIError(409, "create_error_quota_vcpu")
	f.FailNext(MethodCreateInstance, quota)
	if _, err := f.CreateInstance(ctx, mgcclient.CreateRequest{Name: "ci-00000003"}); !errors.Is(err, quota) {
		t.Fatalf("FailNext: %v", err)
	}
	if _, err := f.CreateInstance(ctx, mgcclient.CreateRequest{Name: "ci-00000003"}); err != nil {
		t.Fatalf("FailNext not consumed: %v", err)
	}

	// Partial failure: one VM fails, the other is deleted (REL-004).
	boom := errors.New("boom")
	f.FailFor(MethodDeleteInstance, a, boom)
	if err := f.DeleteInstance(ctx, a, true); !errors.Is(err, boom) {
		t.Fatalf("FailFor: %v", err)
	}
	if err := f.DeleteInstance(ctx, b, true); err != nil {
		t.Fatalf("other VM: %v", err)
	}
	f.FailFor(MethodDeleteInstance, a, nil)
	if err := f.DeleteInstance(ctx, a, true); err != nil {
		t.Fatalf("FailFor not cleared: %v", err)
	}

	f.FailFor(MethodCreateInstance, "ci-bad", NotFound())
	if _, err := f.CreateInstance(ctx, mgcclient.CreateRequest{Name: "ci-bad"}); !errors.Is(err, mgcclient.ErrNotFound) {
		t.Fatalf("FailFor by name: %v", err)
	}
	var apiErr *mgcclient.APIError
	if !errors.As(quota, &apiErr) || apiErr.Slug != "create_error_quota_vcpu" {
		t.Fatalf("APIError helper: %#v", quota)
	}
	if f.CallCount(MethodCreateInstance) != 3 {
		t.Fatalf("failed calls not recorded: %d", f.CallCount(MethodCreateInstance))
	}
}

func TestValidationLists(t *testing.T) {
	f := &API{MachineTypes: []string{"BV1-1-10"}, Images: []string{"cloud-ubuntu-24.04 LTS"}, SSHKeys: []string{}}
	ctx := context.Background()
	if ok, _ := f.MachineTypeExists(ctx, "BV1-1-10"); !ok {
		t.Fatal("known machine type rejected")
	}
	if ok, _ := f.ImageExists(ctx, "other"); ok {
		t.Fatal("unknown image accepted")
	}
	if ok, _ := f.SSHKeyExists(ctx, "any"); ok {
		t.Fatal("empty (non-nil) list must reject every name")
	}
}

func TestFuncOverrides(t *testing.T) {
	sentinel := errors.New("override")
	f := &API{
		ListInstancesFunc:     func(context.Context) ([]mgcclient.Instance, error) { return nil, sentinel },
		GetInstanceFunc:       func(context.Context, string) (*mgcclient.Instance, error) { return nil, sentinel },
		CreateInstanceFunc:    func(context.Context, mgcclient.CreateRequest) (string, error) { return "", sentinel },
		DeleteInstanceFunc:    func(context.Context, string, bool) error { return sentinel },
		InitLogsFunc:          func(context.Context, string, int) ([]string, error) { return nil, sentinel },
		ListPublicIPsFunc:     func(context.Context) ([]mgcclient.PublicIP, error) { return nil, sentinel },
		DeletePublicIPFunc:    func(context.Context, string) error { return sentinel },
		CheckCredentialsFunc:  func(context.Context) error { return sentinel },
		MachineTypeExistsFunc: func(context.Context, string) (bool, error) { return false, sentinel },
		ImageExistsFunc:       func(context.Context, string) (bool, error) { return false, sentinel },
		SSHKeyExistsFunc:      func(context.Context, string) (bool, error) { return false, sentinel },
	}
	ctx := context.Background()
	_, e1 := f.ListInstances(ctx)
	_, e2 := f.GetInstance(ctx, "x")
	_, e3 := f.CreateInstance(ctx, mgcclient.CreateRequest{})
	e4 := f.DeleteInstance(ctx, "x", true)
	_, e5 := f.InitLogs(ctx, "x", 1)
	_, e6 := f.ListPublicIPs(ctx)
	e7 := f.DeletePublicIP(ctx, "x")
	e8 := f.CheckCredentials(ctx)
	_, e9 := f.MachineTypeExists(ctx, "x")
	_, e10 := f.ImageExists(ctx, "x")
	_, e11 := f.SSHKeyExists(ctx, "x")
	for i, err := range []error{e1, e2, e3, e4, e5, e6, e7, e8, e9, e10, e11} {
		if !errors.Is(err, sentinel) {
			t.Errorf("method %d: override not used: %v", i, err)
		}
	}
	if len(f.Calls()) != 11 {
		t.Fatalf("overridden calls not recorded: %d", len(f.Calls()))
	}
}

func TestConcurrentUse(t *testing.T) {
	f := &API{}
	ctx := context.Background()
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			id, _ := f.CreateInstance(ctx, mgcclient.CreateRequest{Name: "ci", AssociatePublicIP: true})
			_, _ = f.ListInstances(ctx)
			_ = f.DeleteInstance(ctx, id, true)
		})
	}
	wg.Wait()
	if len(f.InstanceIDs()) != 0 || len(f.PublicIPs()) != 0 || f.CallCount(MethodCreateInstance) != 20 {
		t.Fatalf("ids=%v ips=%v", f.InstanceIDs(), f.PublicIPs())
	}
}

func TestAddPublicIPAndFailNextEverywhere(t *testing.T) {
	f := &API{}
	ctx := context.Background()

	id := f.AddPublicIP(mgcclient.PublicIP{Address: "203.0.113.9"})
	same := f.AddPublicIP(mgcclient.PublicIP{ID: id, Address: "203.0.113.10"})
	if ips := f.PublicIPs(); same != id || len(ips) != 1 || ips[0].Address != "203.0.113.10" || ips[0].PortID != "" {
		t.Fatalf("seeded ips %+v", ips)
	}

	boom := errors.New("boom")
	for _, m := range []string{
		MethodListInstances, MethodGetInstance, MethodInitLogs, MethodListPublicIPs, MethodDeletePublicIP,
		MethodCheckCredentials, MethodMachineTypeExists, MethodImageExists, MethodSSHKeyExists,
	} {
		f.FailNext(m, boom)
	}
	_, e1 := f.ListInstances(ctx)
	_, e2 := f.GetInstance(ctx, "x")
	_, e3 := f.InitLogs(ctx, "x", 1)
	_, e4 := f.ListPublicIPs(ctx)
	e5 := f.DeletePublicIP(ctx, id)
	e6 := f.CheckCredentials(ctx)
	_, e7 := f.MachineTypeExists(ctx, "x")
	_, e8 := f.ImageExists(ctx, "x")
	_, e9 := f.SSHKeyExists(ctx, "x")
	for i, err := range []error{e1, e2, e3, e4, e5, e6, e7, e8, e9} {
		if !errors.Is(err, boom) {
			t.Errorf("method %d: FailNext ignored: %v", i, err)
		}
	}
	if len(f.PublicIPs()) != 1 {
		t.Fatal("failed delete removed the ip")
	}
}
