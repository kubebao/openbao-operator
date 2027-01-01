package openbao

import (
	"context"
	"io"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
)

// RestoreOptions controls snapshot restore behavior.
type RestoreOptions struct {
	// Force bypasses OpenBao's seal-consistency verification for the snapshot.
	Force bool
}

// LeaderStepDown requests an election through an authenticated client.
type LeaderStepDown interface {
	StepDownLeader(ctx context.Context) error
}

// LeaderRuntime prepares an authenticated step-down for one voter.
type LeaderRuntime interface {
	// PrepareVoterStepDown returns nil when the named Pod does not lead.
	// Only that Pod can receive the prepared request.
	PrepareVoterStepDown(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, pod string) (LeaderStepDown, error)
}

// ClientFactory creates OpenBao API clients for a given configuration.
type ClientFactory func(config ClientConfig) (ClusterActions, error)

// ClusterActions defines the contract for performing cluster-level OpenBao operations.
type ClusterActions interface {
	LeaderStepDown
	IsSealed(ctx context.Context) (bool, error)
	IsHealthy(ctx context.Context) (bool, error)
	IsLeader(ctx context.Context) (bool, error)
	Snapshot(ctx context.Context, writer io.Writer) error
	LoginJWT(ctx context.Context, role, jwtToken string) (string, int, error)
	// Restore submits once without following redirects. Success means request
	// acceptance; an error does not prove that the server did not apply the data.
	Restore(ctx context.Context, reader io.Reader, options RestoreOptions) error
}

// PolicyClient reads and updates ACL policies using independently granted credentials.
type PolicyClient interface {
	// ReadACLPolicy returns nil when the policy does not exist.
	ReadACLPolicy(context.Context, string) (*string, error)
	WriteACLPolicy(context.Context, string, string) error
}
