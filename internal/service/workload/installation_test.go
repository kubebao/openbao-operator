package workload

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

// The fake client and envtest do not run the StatefulSet controller.
// Seed the retained claims of an initialized pool before testing publication.
func seedVoterClaims(t *testing.T, c client.Client, cluster *api.OpenBaoCluster, pool string, replicas int32) {
	t.Helper()
	for ordinal := range replicas {
		pvc, err := resolveDataClaim(cluster, constants.LabelValueOpenBaoWorkloadPoolVoter)
		require.NoError(t, err)
		pvc.Namespace = cluster.Namespace
		pvc.Name = fmt.Sprintf("data-%s-%d", pool, ordinal)
		require.NoError(t, c.Create(t.Context(), &pvc))
	}
}

func TestRetainedClaimRecreation(t *testing.T) {
	f := newStaticKeyFixture(true)
	f.cluster.Status.CurrentVersion = f.cluster.Spec.Version
	claim := func(ordinal int) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Namespace: f.cluster.Namespace, Name: fmt.Sprintf("data-%s-%d", f.cluster.Name, ordinal),
			Annotations: map[string]string{constants.AnnotationOpenBaoOwnerUID: string(f.cluster.UID)},
		}}
	}
	stale := claim(1)
	stale.Annotations[constants.AnnotationOpenBaoOwnerUID] = "previous-incarnation"
	terminating := claim(1)
	now := metav1.Now()
	terminating.DeletionTimestamp = &now
	terminating.Finalizers = []string{"kubernetes.io/pvc-protection"}
	for _, tt := range []struct {
		name   string
		claims []client.Object
		change func(*api.OpenBaoCluster)
		allow  bool
	}{
		{name: "same pool", claims: []client.Object{claim(1), claim(0), claim(2)}, allow: true},
		{name: "different cluster", claims: []client.Object{claim(0), stale, claim(2)}},
		{name: "terminating", claims: []client.Object{claim(0), terminating, claim(2)}},
		{name: "missing", claims: []client.Object{claim(0), claim(2)}},
		{name: "wrong ordinal", claims: []client.Object{claim(1), claim(2), claim(3)}},
		{name: "pending upgrade", claims: []client.Object{claim(0), claim(1), claim(2)}, change: func(c *api.OpenBaoCluster) { c.Spec.Version = "9.9.9" }},
		{name: "unresolved operation", claims: []client.Object{claim(0), claim(1), claim(2)}, change: func(c *api.OpenBaoCluster) {
			c.Status.OperationLock = &api.OperationLockStatus{Operation: api.ClusterOperationRestore}
		}},
		{name: "interrupted transition", claims: []client.Object{claim(0), claim(1), claim(2)}, change: func(c *api.OpenBaoCluster) { c.Status.Upgrade = &api.UpgradeProgress{ExecutionID: "accepted"} }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := f.cluster.DeepCopy()
			if tt.change != nil {
				tt.change(c)
			}
			mgr := workloadOwnershipManager(c, tt.claims...)
			err := mgr.checkPoolRecreation(t.Context(), c, c.Name, StatefulSetSpec{Replicas: 3})
			if tt.allow {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "retained")
			}
		})
	}
}

func TestMissingDataForExistingVoters(t *testing.T) {
	f := newStaticKeyFixture(true)
	c := f.cluster
	c.Status.CurrentVersion = c.Spec.Version
	mgr := workloadOwnershipManager(c)
	spec := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: 1}
	err := mgr.checkPoolRecreation(t.Context(), c, c.Name, spec)
	require.ErrorIs(t, err, ErrStatefulSetPrerequisitesMissing)
	require.ErrorContains(t, err, "missing data claims")
	spec.DisableSelfInit = true
	require.NoError(t, mgr.checkPoolRecreation(t.Context(), c, c.Name+"-green", spec))
}

func TestRetainedClaimLookup(t *testing.T) {
	f := newStaticKeyFixture(true)
	c := f.cluster
	c.Status = api.OpenBaoClusterStatus{}
	claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data-" + c.Name + "-other-0", Namespace: c.Namespace}}
	mgr := workloadOwnershipManager(c, claim)
	require.NoError(t, mgr.checkPoolRecreation(t.Context(), c, c.Name, StatefulSetSpec{Replicas: 3}))
	seedVoterClaims(t, mgr.client, c, c.Name, 1)
	readerSpec := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolReadReplica, Replicas: 1}
	require.NoError(t, mgr.checkPoolRecreation(t.Context(), c, c.Name+"-read", readerSpec))
	mgr.WithReader(interceptor.NewClient(mgr.client.(client.WithWatch), interceptor.Funcs{
		List: func(_ context.Context, _ client.WithWatch, list client.ObjectList, _ ...client.ListOption) error {
			require.IsType(t, &metav1.PartialObjectMetadataList{}, list)
			return apierrors.NewForbidden(corev1.Resource("persistentvolumeclaims"), "", nil)
		},
	}))
	require.True(t, apierrors.IsForbidden(mgr.checkPoolRecreation(t.Context(), c, c.Name, StatefulSetSpec{Replicas: 3})))
}
