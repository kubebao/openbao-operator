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

// ScaleDownRuntime changes Raft membership one voter at a time.
type ScaleDownRuntime interface {
	// RemoveVoterForScaleDown can update Autopilot, request a leader
	// step-down or remove the last ordinal. Call authorize after remote
	// reads and before each write. Return true only if this call received
	// a successful removal response. An absent peer gives no acknowledgement.
	RemoveVoterForScaleDown(
		ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
		statefulSetName string, currentReplicas, desiredReplicas int32, authorize func(context.Context) error,
	) (voterRemovalAcknowledged bool, err error)
}

// ReadReplicaScaleDownRuntime removes a non-voter before the reader pool shrinks.
type ReadReplicaScaleDownRuntime interface {
	// RemoveReadReplicaForScaleDown calls authorize after reading membership
	// and before removal. If the peer is absent, it returns without a Raft write.
	RemoveReadReplicaForScaleDown(
		ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
		statefulSetName string, currentReplicas, desiredReplicas int32, authorize func(context.Context) error,
	) error
}
