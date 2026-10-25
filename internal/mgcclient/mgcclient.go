// Package mgcclient wraps the parts of the Magalu Cloud API used by the plugin
// behind an interface, so that the provider can be tested against an
// in-memory fake (see package fake) without reaching the real API (PAT-001,
// spec section 6).
//
// No type of the Magalu SDK leaks out of this package: callers only see the
// plugin-owned domain types declared here.
package mgcclient

import (
	"context"
	"time"
)

// Instance is the plugin-owned view of a Magalu virtual machine.
//
// State and Status carry the literal values returned by the API (QST-001,
// D-024); mapping them to fleeting states is the provider's job.
type Instance struct {
	// ID is the UUID of the VM, the instance ID handed to fleeting (REQ-015).
	ID string
	// Name is the VM name chosen by the plugin at creation (D-027).
	Name string
	// State is the API "state" literal (new, running, stopped, ...).
	State string
	// Status is the API "status" literal (provisioning, completed, ...).
	Status string
	// Labels are the VM labels. They are only returned when the request asks
	// for expand=labels, which every read of this package does (Discovery D).
	// Nil and empty both mean "no labels".
	Labels []string
	// CreatedAt is the creation time reported by the API (REQ-009).
	CreatedAt time.Time
	// ErrorSlug and ErrorMessage come from the asynchronous "error" object of
	// the instance, set for creating_error* statuses (REQ-010, D-032).
	ErrorSlug    string
	ErrorMessage string
	// AvailabilityZone is the zone the VM was placed in.
	AvailabilityZone string
	// PrimaryInterfaceID is the ID of the primary network interface. It is
	// the port_id that links a public IP to the VM (FACT-B5, D-023).
	PrimaryInterfaceID string
	// PrivateIPv4 is the private IPv4 address of the primary interface
	// (REQ-007).
	PrivateIPv4 string
	// PublicIPv4 is the public IPv4 associated with the primary interface, or
	// empty when the VM has none (REQ-007, CST-002).
	PublicIPv4 string
}

// CreateRequest describes a VM to create (REQ-004, QST-011, D-030).
type CreateRequest struct {
	// Name is the VM name (D-027).
	Name string
	// MachineType is the machine type name.
	MachineType string
	// Image is the image name.
	Image string
	// AvailabilityZone is optional; empty lets Magalu choose.
	AvailabilityZone string
	// SSHKeyName is the name of a key already registered on the account
	// (REQ-013).
	SSHKeyName string
	// UserDataBase64 is the cloud-init payload, already base64 encoded by the
	// caller (D-030). Empty means no user data. It is never logged (SEC-002).
	UserDataBase64 string
	// Labels are sent in the given order: group label first (D-037).
	Labels []string
	// VPCID is optional; empty uses the default VPC.
	VPCID string
	// SubnetID is optional.
	SubnetID string
	// SecurityGroupIDs are applied to the primary interface.
	SecurityGroupIDs []string
	// AssociatePublicIP is always sent explicitly, because the API defaults to
	// true when it is omitted (FACT-B7, D-030).
	AssociatePublicIP bool
}

// PublicIP is a public IPv4 reserved on the tenant (FACT-B5, D-023).
//
// Public IPs carry no labels; the only link to a VM is PortID, which equals
// the VM's primary interface ID (Discovery D).
type PublicIP struct {
	ID          string
	Address     string
	PortID      string
	VPCID       string
	Status      string
	Description string
	CreatedAt   time.Time
}

// DefaultInitLogLines is the number of boot log lines requested when the
// caller does not say otherwise; it matches the API default (FACT-A5).
const DefaultInitLogLines = 50

// API is the subset of the Magalu Cloud API used by the plugin.
//
// It deliberately has no suspend, stop or start method: the plugin never
// calls the Magalu suspend action and suspend/resume is out of v1 (CST-001,
// CON-002, D-006).
type API interface {
	// ListInstances returns every VM of the tenant, across all pages, with
	// labels and network expanded. No server side name filter is used: the
	// caller filters by exact name and group label (D-025, D-027, CON-004).
	ListInstances(ctx context.Context) ([]Instance, error)

	// GetInstance returns a single VM with labels and network details
	// (ConnectInfo, Heartbeat). A missing VM yields an error for which
	// errors.Is(err, ErrNotFound) is true.
	GetInstance(ctx context.Context, id string) (*Instance, error)

	// CreateInstance requests a new VM and returns its ID. Creation is
	// asynchronous (201 with the ID, FACT-B6) and attempted exactly once: an
	// ambiguous failure must not be retried here, or a VM could be duplicated
	// (REL-002, D-028).
	CreateInstance(ctx context.Context, req CreateRequest) (string, error)

	// DeleteInstance deletes a VM, optionally releasing its public IPv4
	// (REQ-005, FACT-A4). A missing VM yields ErrNotFound, which the caller
	// treats as success (D-028).
	DeleteInstance(ctx context.Context, id string, deletePublicIP bool) error

	// InitLogs returns up to maxLines of the most recent boot log lines
	// (REQ-009, FACT-A5). maxLines <= 0 uses DefaultInitLogLines.
	InitLogs(ctx context.Context, id string, maxLines int) ([]string, error)

	// ListPublicIPs returns every public IPv4 of the tenant (D-023, FACT-B5).
	ListPublicIPs(ctx context.Context) ([]PublicIP, error)

	// DeletePublicIP deletes a public IPv4 by ID (D-023). A missing IP yields
	// ErrNotFound.
	DeletePublicIP(ctx context.Context, id string) error

	// CheckCredentials performs the cheapest authenticated read of the VM
	// product to validate the API key (REQ-002).
	CheckCredentials(ctx context.Context) error

	// MachineTypeExists reports whether a machine type with this exact name
	// exists (REQ-002).
	MachineTypeExists(ctx context.Context, name string) (bool, error)

	// ImageExists reports whether an image with this exact name exists, among
	// the public images and then the tenant's custom images (REQ-002, D-022).
	ImageExists(ctx context.Context, name string) (bool, error)

	// SSHKeyExists reports whether an SSH key with this exact name is
	// registered on the account (REQ-002, REQ-013).
	SSHKeyExists(ctx context.Context, name string) (bool, error)
}
