// Package magalucloud implements a GitLab Runner fleeting plugin for Magalu
// Cloud.
package magalucloud

import (
	"context"
	"errors"

	"github.com/hashicorp/go-hclog"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
)

// errNotImplemented is returned by the methods that are still stubs.
var errNotImplemented = errors.New("not implemented")

var _ provider.InstanceGroup = (*InstanceGroup)(nil)

// InstanceGroup is the fleeting instance group backed by Magalu Cloud VMs.
//
// This is a scaffold: configuration fields and Magalu logic are added by later
// plan items.
type InstanceGroup struct{}

// Init initializes the instance group.
func (g *InstanceGroup) Init(_ context.Context, _ hclog.Logger, _ provider.Settings) (provider.ProviderInfo, error) {
	return provider.ProviderInfo{}, errNotImplemented
}

// Update reports the state of every instance.
func (g *InstanceGroup) Update(_ context.Context, _ func(instance string, state provider.State)) error {
	return errNotImplemented
}

// Increase creates n instances.
func (g *InstanceGroup) Increase(_ context.Context, _ int) (int, error) {
	return 0, errNotImplemented
}

// Decrease deletes the given instances.
func (g *InstanceGroup) Decrease(_ context.Context, _ []string) ([]string, error) {
	return nil, errNotImplemented
}

// ConnectInfo returns how to connect to an instance.
func (g *InstanceGroup) ConnectInfo(_ context.Context, _ string) (provider.ConnectInfo, error) {
	return provider.ConnectInfo{}, errNotImplemented
}

// Heartbeat checks that an instance is healthy.
func (g *InstanceGroup) Heartbeat(_ context.Context, _ string) error {
	return errNotImplemented
}

// Suspend is not supported (REQ-001).
func (g *InstanceGroup) Suspend(_ context.Context, _ []string) ([]string, error) {
	return nil, provider.ErrSuspendResumeNotSupported
}

// Resume is not supported (REQ-001).
func (g *InstanceGroup) Resume(_ context.Context, _ []string) ([]string, error) {
	return nil, provider.ErrSuspendResumeNotSupported
}

// Shutdown releases plugin resources. It deliberately deletes no instances
// (REQ-011): the runner owns the instance lifecycle.
func (g *InstanceGroup) Shutdown(_ context.Context) error {
	return nil
}
