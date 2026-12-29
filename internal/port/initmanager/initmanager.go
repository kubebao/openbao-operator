package initmanager

import (
	"context"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/types"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

// Manager handles OpenBao cluster initialization.
type Manager interface {
	Reconcile(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (recon.Result, error)
	// RecoverSelfInit can retire published requests. It must never start initialization.
	RecoverSelfInit(context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster, PublishedSelfInit) (recon.Result, error)
}

// PublishedSelfInit identifies the resources observed before issuer discovery.
// CheckCurrent verifies the cluster again before retiring the requests.
type PublishedSelfInit struct {
	ConfigMapUID     types.UID
	ConfigMapVersion string
	VoterSetUID      types.UID
	CheckCurrent     func(context.Context) (bool, error)
}

// AutopilotRuntime exposes day-2 autopilot reconciliation capabilities used by workload orchestration.
type AutopilotRuntime interface {
	ReconcileAutopilotConfig(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, desired portopenbao.AutopilotConfig) error
}

// ScaleDownRuntime exposes authenticated Raft membership operations used to
// stage safe cluster scale-downs one replica at a time. Call check after
// remote reads and before each change to Autopilot or Raft. Report removed
// only if this call received a successful peer removal response. Observing
// a missing peer cannot establish that the removal committed.
type ScaleDownRuntime interface {
	PrepareScaleDown(
		ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
		statefulSetName string, currentReplicas, desiredReplicas int32, check func(context.Context) error,
	) (removed bool, err error)
}

// ReadReplicaScaleDownRuntime exposes authenticated non-voter membership
// operations. Call check after reading membership and before removing a peer.
type ReadReplicaScaleDownRuntime interface {
	PrepareReadReplicaScaleDown(
		ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
		statefulSetName string, currentReplicas, desiredReplicas int32, check func(context.Context) error,
	) error
}
