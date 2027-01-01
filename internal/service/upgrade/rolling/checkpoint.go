package rolling

import (
	"context"
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/api/equality"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

// commitProgress records the outcome in the same write as the checkpoint.
// Derive it again from each fresh read by the writer.
func (m *Manager) commitProgress(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, mutate func(*openbaov1alpha1.OpenBaoCluster) error) error {
	if m.adminOpsMutator == nil {
		return fmt.Errorf("adminops status mutator is required")
	}
	return m.adminOpsMutator(ctx, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
		before := obj.Status.Upgrade.DeepCopy()
		prepared := obj.Status.RollingPreparation().DeepCopy()
		if err := mutate(obj); err != nil {
			return err
		}
		upgrade.RecordOutcome(&obj.Status, before, prepared)
		return nil
	}, adminops.PatchUpgradeCheckpoint)
}

var errFailureAlreadySaved = errors.New("rolling failure checkpoint already saved")

// Only start may create a checkpoint. Recheck the entire observed checkpoint
// on every write attempt, including advances within the same execution.
func (m *Manager) patchUpgradeStatus(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, observed *openbaov1alpha1.UpgradeProgress,
) error {
	var attempted bool
	if err := m.commitProgress(ctx, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
		if observed == nil || obj.Status.Upgrade == nil || cluster.Status.Upgrade == nil ||
			cluster.Status.Upgrade.ExecutionID != observed.ExecutionID {
			return rollingAttemptChanged()
		}
		// A replay of a committed apply can return a conflict. The retry's
		// fresh read can confirm the failure without another write.
		if attempted && sameFailureCheckpoint(cluster, obj) {
			return errFailureAlreadySaved
		}
		if equality.Semantic.DeepEqual(obj.Status.Upgrade, cluster.Status.Upgrade) {
			return nil
		}
		if !equality.Semantic.DeepEqual(obj.Status.Upgrade, observed) {
			return rollingAttemptChanged()
		}
		attempted = true
		obj.Status.Upgrade = cluster.Status.Upgrade
		return nil
	}); err != nil {
		if errors.Is(err, errFailureAlreadySaved) {
			return nil
		}
		return fmt.Errorf("failed to apply adminops status plane for rolling upgrade status: %w", err)
	}

	return nil
}

func rollingAttemptChanged() error {
	return operatorerrors.WrapTransientKubernetesAPI(fmt.Errorf("rolling upgrade attempt changed; reconcile current progress before continuing"))
}

func (m *Manager) failUnpersistedExecution(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	cause := fmt.Errorf("rolling execution identity was not persisted; install the matching OpenBaoCluster CRD and submit a new retry request")
	observed := cluster.Status.Upgrade.DeepCopy()
	core.SetUpgradeFailed(&cluster.Status, upgrade.ReasonUpgradeFailed, cause.Error())
	if err := m.patchUpgradeStatus(ctx, cluster, observed); err != nil {
		return fmt.Errorf("%w: failed to hold rolling upgrade: %w", cause, err)
	}
	return cause
}
