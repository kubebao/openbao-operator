package workload

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
)

func TestServingVoterIdentityOutlivesStrategy(t *testing.T) {
	const promoted = "promoted"
	c := &openbaov1alpha1.OpenBaoCluster{}
	c.Name = "bao"
	c.Status.Initialized = true
	c.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyRollingUpdate
	c.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{Revision: promoted, ControllerRevision: "controller"})
	if got := StableVoterStatefulSetName(c); got != "bao-promoted" || !IdlePromotion(c) {
		t.Fatalf("rolling after promotion selected %s", got)
	}
	c.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{Phase: openbaov1alpha1.PhaseIdle, BlueRevision: promoted}
	if !ServingPoolKnown(c) || StableVoterPodName(c, 1) != "bao-promoted-1" {
		t.Fatal("failed to retain the serving identity")
	}
	c.Status.BlueGreen.GreenRevision = "candidate"
	if ServingPoolKnown(c) || StableVoterRevision(c) != promoted {
		t.Fatal("an incomplete switch cannot redirect traffic or permit reconciliation")
	}
}

func TestReaderObservationDoesNotAuthorizeRecovery(t *testing.T) {
	c := &openbaov1alpha1.OpenBaoCluster{}
	c.Namespace, c.Name, c.UID = "ns", "reader-proof", "cluster"
	sts := &appsv1.StatefulSet{}
	sts.Namespace, sts.Name = c.Namespace, resourceidentity.ReadReplicaStatefulSetName(c)
	sts.UID, sts.ResourceVersion = "readers", "1"
	sts.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(c, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))}
	sts.Annotations = map[string]string{constants.AnnotationOpenBaoOwnerUID: string(c.UID)}
	sts.Spec.ServiceName = resourceidentity.HeadlessServiceName(c)
	const pool = constants.LabelValueOpenBaoWorkloadPoolReadReplica
	sts.Spec.Template.Labels = map[string]string{constants.LabelOpenBaoWorkloadPool: pool}
	for _, size := range []int32{-1, 0, 1} {
		sts.Spec.Replicas = &size
		if IsReaderSet(c, sts) != (size >= 0) || InstalledPool(c, sts, pool) != (size > 0) {
			t.Fatalf("unexpected reader identity or recovery decision at size %d", size)
		}
	}
	sts.Spec.Replicas = new(int32)
	sts.Status.Replicas = 2
	if ObservedReaders(c, sts) != 2 {
		t.Fatal("the last running readers still need their identities")
	}
	sts.Status.Replicas = 0
	if ObservedReaders(c, sts) != 0 {
		t.Fatal("an observed empty pool must release old reader names")
	}
	sts.Status.Replicas = 2
	sts.Annotations = nil
	if IsReaderSet(c, sts) || ObservedReaders(c, sts) != 0 {
		t.Fatal("an empty set without the owner annotation cannot establish reader readiness")
	}
}
