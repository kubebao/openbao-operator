package workload

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// A new repair needs an unavailable voter. Keep any existing repair or
// deferred promotion active even if all voters have since become Ready.
func (m *Manager) requireVoterTemplateRepair(ctx context.Context, template voterTemplate) error {
	if template.repair != "" || template.deferred {
		return nil
	}
	sts := template.sts
	for ordinal := range *sts.Spec.Replicas {
		pod, err := m.poolPod(ctx, sts.Namespace, fmt.Sprintf("%s-%d", sts.Name, ordinal))
		if err != nil {
			return err
		}
		if pod == nil || pod.UID == "" || !resourceownership.IsStatefulSetPod(pod, sts) {
			return portworkload.ErrVoterTemplateRolloutPending
		}
		if pod.DeletionTimestamp != nil || !portworkload.PodReady(pod) {
			return nil
		}
	}
	return portworkload.ErrVoterTemplateRolloutPending
}

// Keep OnDelete until all repaired voters pass the final Raft check.
func (m *Manager) finishVoterTemplateRepair(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet,
) (recon.Result, error) {
	if err := m.checkActivation(ctx, logger, cluster, sts, nil); err != nil {
		return m.voterRolloutHeld(logger, cluster, nil, err)
	}
	updated := portworkload.WithPartition(sts, 0)
	delete(updated.Annotations, constants.AnnotationVoterTemplateRepair)
	delete(updated.Annotations, constants.AnnotationVoterRolloutObservation)
	if err := resourceapply.PatchVoterRollout(ctx, m.client, sts, updated); err != nil {
		return recon.Result{}, err
	}
	return recon.Result{RequeueAfter: constants.RequeueShort}, nil
}
