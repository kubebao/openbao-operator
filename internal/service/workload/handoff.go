package workload

import (
	"context"
	"fmt"
	"maps"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// CheckRollingHandoff verifies the old controller's handoff before the new
// controller adopts a pool. Use an uncached reader. A strategy edit alone
// cannot establish which voters hold the data.
func CheckRollingHandoff(ctx context.Context, reader client.Reader, c *api.OpenBaoCluster) (*appsv1.StatefulSet, error) {
	if err := portworkload.RequireRollingUpdate(c); err != nil {
		return nil, err
	}
	set, err := resourceownership.SoleVoterSet(ctx, reader, c)
	if err != nil {
		return nil, err
	}
	if set == nil {
		if c.Status.BlueGreen != nil || c.Status.ServingVoters() != nil || portworkload.InstallationStarted(&c.Status) {
			return nil, fmt.Errorf("cannot verify the installed voter StatefulSet")
		}
		return nil, nil
	}
	if !resourceownership.IsVoterSet(c, set) || set.Name != portworkload.StableVoterStatefulSetName(c) ||
		set.Spec.UpdateStrategy.Type != appsv1.RollingUpdateStatefulSetStrategyType {
		return nil, fmt.Errorf("verify ownership and RollingUpdate on voter StatefulSet %s with the previous operator", set.Name)
	}
	if c.Status.BlueGreen == nil || c.Status.ServingVoters() != nil {
		return set, nil
	}
	if err := checkSwitchedCluster(c); err != nil {
		return nil, err
	}
	if err := checkSwitchedVoters(ctx, reader, c, set); err != nil {
		return nil, err
	}
	if err := checkSwitchedServices(ctx, reader, c); err != nil {
		return nil, err
	}
	// A concurrent replacement or strategy change invalidates all preceding
	// observations. The status writer also checks the cluster on each retry.
	current, err := resourceownership.SoleVoterSet(ctx, reader, c)
	if err != nil {
		return nil, err
	}
	if current == nil || current.UID != set.UID || current.ResourceVersion != set.ResourceVersion {
		return nil, fmt.Errorf("voter StatefulSet changed while verifying the handoff")
	}
	return set, nil
}

func checkSwitchedCluster(c *api.OpenBaoCluster) error {
	s := &c.Status
	if c.Spec.Paused || c.DeletionTimestamp != nil || c.Annotations[constants.AnnotationRestoreHold] != "" ||
		s.Upgrade != nil || s.RollingPreparation() != nil || (s.BreakGlass != nil && s.BreakGlass.Active) {
		return fmt.Errorf("finish or recover operations and resume the previous controller before upgrading")
	}
	// A scheduled backup can start after preflight. It cannot change which
	// voters serve traffic. Register the verified pool without changing the
	// reservation so the backup manager can observe and finalize its Job.
	if lock := s.OperationLock; lock != nil && (lock.Operation != api.ClusterOperationBackup ||
		lock.Holder != constants.BackupLockHolder || lock.RequestUID != "") {
		return fmt.Errorf("finish or recover the operation on the previous controller before upgrading")
	}
	available := meta.FindStatusCondition(s.Conditions, string(api.ConditionAvailable))
	if !s.Initialized || s.CurrentVersion == "" || s.CurrentVersion != c.Spec.Version || s.ReadyReplicas != c.Spec.Replicas ||
		s.ObservedGeneration != c.Generation || available == nil || available.Status != metav1.ConditionTrue || available.ObservedGeneration != c.Generation ||
		meta.IsStatusConditionTrue(s.Conditions, string(api.ConditionDegraded)) {
		return fmt.Errorf("wait for the previous operator to report the current generation available with every voter Ready")
	}
	return nil
}

func checkSwitchedVoters(ctx context.Context, reader client.Reader, c *api.OpenBaoCluster, set *appsv1.StatefulSet) error {
	n := c.Spec.Replicas
	if n < 1 || set.Spec.Replicas == nil || *set.Spec.Replicas != n || set.Status.ObservedGeneration != set.Generation ||
		set.Status.CurrentRevision == "" || set.Status.Replicas != n || set.Status.ReadyReplicas != n {
		return fmt.Errorf("wait for the previous controller to observe all voters on %s", set.Name)
	}
	// On a completed switch the old controller can intentionally hold a new
	// template above all voters. Do not force a restart to lower that partition.
	held := portworkload.SettledVoterPromotion(c, set)
	// A completed switch can omit the ControllerRevision. If present,
	// it must identify the Pods that the partition still protects.
	if pin := portworkload.ServingVoterPool(&c.Status).ControllerRevision; held && pin != "" && pin != set.Status.CurrentRevision {
		return fmt.Errorf("verify the retained controller revision on %s with the previous operator", set.Name)
	}
	if !held && (portworkload.VoterPartition(set) != 0 || set.Status.CurrentRevision != set.Status.UpdateRevision || set.Status.UpdatedReplicas != n) {
		return fmt.Errorf("wait for the previous operator to settle the partition on %s", set.Name)
	}
	selector := resourceidentity.VoterPodSelectorLabels(c)
	var pods corev1.PodList
	if err := reader.List(ctx, &pods, client.InNamespace(c.Namespace), client.MatchingLabels(selector)); err != nil {
		return fmt.Errorf("list handoff voters: %w", err)
	}
	if pods.Continue != "" || (pods.RemainingItemCount != nil && *pods.RemainingItemCount != 0) ||
		!completeVoterPool(set, labels.SelectorFromSet(selector), pods.Items) {
		return fmt.Errorf("verify that exactly one set of voter Pods belongs to %s", set.Name)
	}
	for i := range pods.Items {
		p := &pods.Items[i]
		if voterReadiness(p) != corev1.ConditionTrue || p.Labels[constants.LabelOpenBaoRevision] != portworkload.StableVoterRevision(c) ||
			!portworkload.MatchesPromotedVoter(set, p) {
			return fmt.Errorf("verify the serving revision, image and readiness of voter %s", p.Name)
		}
	}
	return nil
}

func checkSwitchedServices(ctx context.Context, reader client.Reader, c *api.OpenBaoCluster) error {
	for _, route := range portworkload.RevisionServices(c) {
		var svc corev1.Service
		err := reader.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: route.Name}, &svc)
		if !route.Required && apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read Service %s during handoff: %w", route.Name, err)
		}
		if svc.DeletionTimestamp != nil || !resourceownership.HasManagedControllerOwnerProof(&svc, c, api.GroupVersion.WithKind("OpenBaoCluster")) ||
			!maps.Equal(svc.Spec.Selector, resourceidentity.ServicePodSelector(c)) {
			return fmt.Errorf("wait for the previous operator to set the RollingUpdate selector on Service %s", route.Name)
		}
	}
	return nil
}
