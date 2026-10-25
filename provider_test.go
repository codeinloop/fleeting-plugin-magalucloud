package magalucloud

import (
	"context"
	"errors"
	"testing"

	"github.com/hashicorp/go-hclog"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
)

func TestSuspendResumeNotSupported(t *testing.T) {
	g := &InstanceGroup{}
	ctx := context.Background()

	tests := []struct {
		name string
		call func() ([]string, error)
	}{
		{"suspend", func() ([]string, error) { return g.Suspend(ctx, []string{"a"}) }},
		{"resume", func() ([]string, error) { return g.Resume(ctx, []string{"a"}) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.call()
			if !errors.Is(err, provider.ErrSuspendResumeNotSupported) {
				t.Fatalf("err = %v, want ErrSuspendResumeNotSupported", err)
			}
			if len(got) != 0 {
				t.Fatalf("succeeded = %v, want empty", got)
			}
		})
	}
}

func TestShutdownReturnsNil(t *testing.T) {
	if err := (&InstanceGroup{}).Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() = %v, want nil", err)
	}
}

func TestStubsReturnNotImplemented(t *testing.T) {
	g := &InstanceGroup{}
	ctx := context.Background()

	tests := []struct {
		name string
		call func() error
	}{
		{"init", func() error { _, err := g.Init(ctx, hclog.NewNullLogger(), provider.Settings{}); return err }},
		{"update", func() error { return g.Update(ctx, func(string, provider.State) {}) }},
		{"increase", func() error { _, err := g.Increase(ctx, 1); return err }},
		{"decrease", func() error { _, err := g.Decrease(ctx, []string{"a"}); return err }},
		{"connect info", func() error { _, err := g.ConnectInfo(ctx, "a"); return err }},
		{"heartbeat", func() error { return g.Heartbeat(ctx, "a") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.call(); !errors.Is(err, errNotImplemented) {
				t.Fatalf("err = %v, want errNotImplemented", err)
			}
		})
	}
}
