package rolling

import (
	"context"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

func (m *Manager) retryTransition(ctx context.Context, c *api.OpenBaoCluster, request string) error {
	old := portworkload.Transition(c)
	in, err := m.transitionInputs(c)
	if err != nil {
		return err
	}
	if _, err := m.readRollingStart(ctx, c); err != nil {
		return err
	}
	if request == "" || !core.IsUpgradeOperationLockHeldByUs(c.Status.OperationLock) || in.VoterUID != old.VoterUID ||
		in.ReaderUID != old.ReaderUID || in.Replicas != old.Replicas || in.ReadReplicas != old.ReadReplicas ||
		in.VoterSource != old.VoterSource && in.VoterSource != old.VoterTarget ||
		in.ReaderSource != old.ReaderSource && in.ReaderSource != old.ReaderTarget {
		return rollingAttemptChanged()
	}
	// Retrying before publication must still pass the original full-health
	// gate. Only a proved earlier publication can have mixed revisions.
	if in.VoterSource == old.VoterTarget && m.candidate.Voters.Annotations[constants.AnnotationPoolAttempt] == c.Status.Upgrade.ExecutionID {
		in.VoterCorrection = true
	} else if in.VoterSource == old.VoterSource {
		in.VoterCorrection = old.VoterCorrection
	} else {
		return rollingAttemptChanged()
	}
	in.SnapshotUID, in.SnapshotPolicy = old.SnapshotUID, old.SnapshotPolicy
	// Invalidate outstanding writes on both UIDs before changing the grant.
	for _, set := range []*appsv1.StatefulSet{m.candidate.Readers, m.candidate.Voters} {
		if set == nil {
			continue
		}
		next := set.DeepCopy()
		metav1.SetMetaDataAnnotation(&next.ObjectMeta, constants.AnnotationPublicationFence, string(uuid.NewUUID()))
		if err := resourceapply.PatchVoterRollout(ctx, m.client, set, next); err != nil {
			return err
		}
		if set == m.candidate.Voters {
			in.VoterFence = next.Annotations[constants.AnnotationPublicationFence]
		}
	}
	id := "ondelete." + string(uuid.NewUUID())
	return m.commitProgress(ctx, c, func(live *api.OpenBaoCluster) error {
		if err := confirmRollingStart(c, live); err != nil {
			return err
		}
		if err := acceptRetry(c, live, request, id, *in); err != nil {
			return err
		}
		live.Status.Upgrade.CompletedPods = nil
		live.Status.Upgrade.CurrentPartition = in.Replicas
		return nil
	})
}

func acceptRetry(cluster, obj *api.OpenBaoCluster, retryRequest, executionID string, inputs api.RollingUpgradeInputs) error {
	expected := cluster.Status.Upgrade
	current := obj.Status.Upgrade
	if current == nil || current.CompletedAt != nil || current.TargetVersion != expected.TargetVersion ||
		obj.Spec.Version != expected.TargetVersion || obj.Generation != cluster.Generation ||
		upgrade.RetryRequest(obj) != retryRequest {
		return rollingAttemptChanged()
	}
	if retryAcknowledged(obj, retryRequest) {
		return nil
	}
	if !expected.Failed() || !equality.Semantic.DeepEqual(current, expected) {
		return rollingAttemptChanged()
	}
	if err := upgrade.RecordRetry(cluster.Status.UpgradeRequests, &obj.Status, retryRequest); err != nil {
		return rollingAttemptChanged()
	}
	clearUpgradeFailureForRetry(obj)
	bindAttempt(obj, executionID, inputs)
	return nil
}

func retryAcknowledged(cluster *api.OpenBaoCluster, request string) bool {
	return cluster.Status.UpgradeRequests != nil && cluster.Status.UpgradeRequests.LastHandledRetry == request
}

func clearUpgradeFailureForRetry(cluster *api.OpenBaoCluster) {
	if cluster == nil || cluster.Status.Upgrade == nil {
		return
	}

	now := metav1.Now()
	cluster.Status.Upgrade.Failure = nil
	cluster.Status.Upgrade.LastStepDownTime = nil
	cluster.Status.Upgrade.StartedAt = &now
}

func bindAttempt(cluster *api.OpenBaoCluster, id string, inputs api.RollingUpgradeInputs) {
	progress := cluster.Status.Upgrade
	progress.ExecutionID = id
	progress.Inputs = &inputs
}
