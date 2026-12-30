package networking

import (
	"context"
	"errors"
	"fmt"
	"maps"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func committedSwitch(c *api.OpenBaoCluster) bool {
	bg, serving, lock := c.Status.BlueGreen, c.Status.ServingVoters(), c.Status.OperationLock
	return bg != nil && bg.Phase == api.PhaseCleanup && bg.Commitment != nil && bg.OperationID != "" &&
		portworkload.EffectiveStrategy(c) == api.UpdateStrategyBlueGreen && bg.BlueRevision != bg.GreenRevision &&
		serving != nil && serving.Revision != "" && serving.Revision == bg.GreenRevision &&
		lock != nil && lock.Operation == api.ClusterOperationUpgrade && lock.Holder == constants.UpgradeLockHolder &&
		c.Annotations[constants.AnnotationRestoreOrigin] == ""
}

func (m *Manager) repairCutover(ctx context.Context, c *api.OpenBaoCluster, voters *appsv1.StatefulSet) error {
	var failures error
	for _, route := range portworkload.RevisionServices(c) {
		if route.Required {
			failures = errors.Join(failures, m.switchSelector(ctx, c, voters, route.Name))
		}
	}
	return failures
}

// A rejected proposal must not leave an established endpoint on demoted voters.
// Only switch an existing, owned Service from the recorded source. Keep all
// other settings, including the Service type, ports and annotations.
func (m *Manager) switchSelector(ctx context.Context, c *api.OpenBaoCluster, voters *appsv1.StatefulSet, name string) error {
	key := client.ObjectKey{Namespace: c.Namespace, Name: name}
	svc := &corev1.Service{}
	if err := m.reader.Get(ctx, key, svc); err != nil {
		return client.IgnoreNotFound(err)
	}
	bg := c.Status.BlueGreen
	source := portworkload.VoterTopology{BlueGreen: true, ActiveRevision: bg.BlueRevision, ControllerRevision: bg.BlueControllerRevision}
	if svc.DeletionTimestamp != nil || svc.UID == "" || !resourceownership.HasManagedControllerOwnerProof(svc, c, api.GroupVersion.WithKind("OpenBaoCluster")) ||
		!maps.Equal(svc.Spec.Selector, source.ServiceSelector(c)) {
		return nil
	}
	live, err := m.repairTarget(ctx, c, voters)
	if err != nil || live == nil {
		return err
	}
	if !committedSwitch(live) || !c.Status.OperationLock.SameReservation(live.Status.OperationLock) ||
		live.Status.BlueGreen.OperationID != bg.OperationID || live.Status.BlueGreen.BlueControllerRevision != bg.BlueControllerRevision {
		return nil
	}
	patch := client.MergeFromWithOptions(svc.DeepCopy(), client.MergeFromWithOptimisticLock{})
	svc.Spec.Selector = portworkload.RecordedVoterTopology(live).ServiceSelector(live)
	if err := m.client.Patch(ctx, svc, patch, client.FieldOwner(constants.FieldOwnerOpenBaoOperator)); err != nil {
		return fmt.Errorf("switch Service %s to the committed voters: %w", name, err)
	}
	return nil
}
