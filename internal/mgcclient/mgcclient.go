package mgcclient

import (
	"context"
	"time"
)

type Instance struct {
	ID string

	Name string

	State string

	Status string

	Labels []string

	CreatedAt time.Time

	ErrorSlug    string
	ErrorMessage string

	AvailabilityZone string

	PrimaryInterfaceID string

	PrivateIPv4 string

	PublicIPv4 string
}

type CreateRequest struct {
	Name string

	MachineType string

	Image string

	AvailabilityZone string

	SSHKeyName string

	UserDataBase64 string

	Labels []string

	VPCID string

	SubnetID string

	SecurityGroupIDs []string

	AssociatePublicIP bool
}

type PublicIP struct {
	ID          string
	Address     string
	PortID      string
	VPCID       string
	Status      string
	Description string
	CreatedAt   time.Time
}

const DefaultInitLogLines = 50

type API interface {
	ListInstances(ctx context.Context) ([]Instance, error)

	GetInstance(ctx context.Context, id string) (*Instance, error)

	CreateInstance(ctx context.Context, req CreateRequest) (string, error)

	DeleteInstance(ctx context.Context, id string, deletePublicIP bool) error

	InitLogs(ctx context.Context, id string, maxLines int) ([]string, error)

	ListPublicIPs(ctx context.Context) ([]PublicIP, error)

	DeletePublicIP(ctx context.Context, id string) error

	CheckCredentials(ctx context.Context) error

	MachineTypeExists(ctx context.Context, name string) (bool, error)

	ImageExists(ctx context.Context, name string) (bool, error)

	SSHKeyExists(ctx context.Context, name string) (bool, error)
}
