package workload

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// Deleting a StatefulSet retains its data. Recreation must neither initialize
// a second installation nor bypass a pending upgrade or Raft removal.
func (m *Manager) checkPoolRecreation(ctx context.Context, cluster *api.OpenBaoCluster, name string, spec StatefulSetSpec) error {
	claims, err := resourceownership.RetainedData(ctx, m.reader, cluster, name)
	if err != nil {
		return err
	}
	if len(claims) == 0 {
		if spec.Pool == constants.LabelValueOpenBaoWorkloadPoolVoter && !spec.DisableSelfInit && portworkload.InstallationStarted(&cluster.Status) {
			return fmt.Errorf("%w: missing data claims for the existing voter pool %s. Recover the original volumes before restarting voters", ErrStatefulSetPrerequisitesMissing, name)
		}
		return nil
	}
	if !settledPool(cluster) || !claimsMatch(cluster, name, claims, spec.Replicas) {
		return fmt.Errorf("%w: cannot recreate StatefulSet %s over retained data. Verify installation ownership, version and pool membership before recovery", ErrStatefulSetPrerequisitesMissing, name)
	}
	return nil
}

// The StatefulSet deletes data claims on scale-down. A surviving claim
// for a new ordinal can belong to a removed peer, even with our cluster UID.
func (m *Manager) checkNewOrdinals(ctx context.Context, cluster *api.OpenBaoCluster, pool string, current, target int32) error {
	claims, err := resourceownership.RetainedData(ctx, m.reader, cluster, pool)
	if err != nil {
		return err
	}
	for i := range claims {
		ordinal, match := resourceidentity.DataClaimOrdinal(pool, claims[i].Name)
		if match && ordinal >= int64(current) && ordinal < int64(target) {
			return fmt.Errorf("%w: cannot grow StatefulSet %s while retained data claim %s occupies a new ordinal", ErrStatefulSetPrerequisitesMissing, pool, claims[i].Name)
		}
	}
	return nil
}

func settledPool(cluster *api.OpenBaoCluster) bool {
	s := &cluster.Status
	return s.Initialized && s.Upgrade == nil && s.OperationLock == nil &&
		s.CurrentVersion != "" && s.CurrentVersion == cluster.Spec.Version &&
		(s.BlueGreen == nil || s.BlueGreen.Phase == api.PhaseIdle)
}

func claimsMatch(cluster *api.OpenBaoCluster, name string, claims []metav1.PartialObjectMetadata, replicas int32) bool {
	if int64(len(claims)) != int64(replicas) {
		return false
	}
	for i := range claims {
		pvc := &claims[i]
		ordinal, ok := resourceidentity.DataClaimOrdinal(name, pvc.Name)
		if !ok || ordinal >= int64(replicas) || !pvc.DeletionTimestamp.IsZero() ||
			!resourceownership.HasOwnerUIDAnnotation(pvc, cluster) || pvc.CreationTimestamp.Before(&cluster.CreationTimestamp) {
			return false
		}
	}
	return true
}
