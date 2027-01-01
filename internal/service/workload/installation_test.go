package workload

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func TestMissingClaimCannotConfirmCapacity(t *testing.T) {
	t.Parallel()
	require.False(t, DataClaim{}.ReadyFor(portworkload.DataStorage{}))
}

// The fake client and envtest do not run the StatefulSet controller.
// Seed the retained claims of an initialized pool before testing publication.
func seedVoterClaims(t *testing.T, c client.Client, cluster *api.OpenBaoCluster, pool string, replicas int32) {
	t.Helper()
	seedVotersWithContent(t, c, cluster, pool, replicas, "", "fixture")
}

func seedVotersWithContent(t *testing.T, c client.Client, cluster *api.OpenBaoCluster, pool string, replicas int32, key, content string) {
	t.Helper()
	claims := make([]metav1.PartialObjectMetadata, 0, replicas)
	for ordinal := range replicas {
		pvc, err := resolveDataClaim(cluster, constants.LabelValueOpenBaoWorkloadPoolVoter)
		require.NoError(t, err)
		pvc.Namespace = cluster.Namespace
		pvc.Name = fmt.Sprintf("data-%s-%d", pool, ordinal)
		require.NoError(t, c.Create(t.Context(), &pvc))
		if pvc.UID == "" {
			pvc.UID = types.UID("claim-" + pvc.Name)
			require.NoError(t, c.Update(t.Context(), &pvc))
		}
		claims = append(claims, metav1.PartialObjectMetadata{ObjectMeta: pvc.ObjectMeta})
	}
	spec := StatefulSetSpec{Name: pool, Replicas: replicas, staticUnsealSecret: key}
	if pool != cluster.Name {
		spec.Revision = strings.TrimPrefix(pool, cluster.Name+"-")
	}
	cluster.Status.EnsureInstallation().Voters = &api.InstalledPool{StatefulSetUID: "previous", Generation: 1, RequestGeneration: cluster.Generation, RecoveryID: spec.PoolRecoveryID(cluster, content, "", claims)}
}

func TestRetainedClaimRecreation(t *testing.T) {
	f := newStaticKeyFixture(true)
	f.cluster.Status.CurrentVersion = f.cluster.Spec.Version
	claim := func(ordinal int) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Namespace: f.cluster.Namespace, Name: fmt.Sprintf("data-%s-%d", f.cluster.Name, ordinal), UID: types.UID(fmt.Sprintf("claim-%d", ordinal)),
			Annotations: map[string]string{constants.AnnotationOpenBaoOwnerUID: string(f.cluster.UID)},
		}}
	}
	spec := StatefulSetSpec{Replicas: 3}
	baseline := make([]metav1.PartialObjectMetadata, 0, 3)
	for i := range 3 {
		baseline = append(baseline, metav1.PartialObjectMetadata{ObjectMeta: claim(i).ObjectMeta})
	}
	id := spec.PoolRecoveryID(f.cluster, "fixture", "", baseline)
	require.NotEmpty(t, id)
	f.cluster.Status.EnsureInstallation().Voters = &api.InstalledPool{StatefulSetUID: "previous", Generation: 1, RequestGeneration: f.cluster.Generation, RecoveryID: id}
	replacement := claim(1)
	replacement.UID = "new-claim"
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
		{name: "new PVC with same name", claims: []client.Object{claim(0), replacement, claim(2)}},
		{name: "unrelated edit while missing", allow: true, claims: []client.Object{claim(0), claim(1), claim(2)}, change: func(c *api.OpenBaoCluster) { c.Generation++ }},
		{name: "switched static seal", claims: []client.Object{claim(0), claim(1), claim(2)}, change: func(c *api.OpenBaoCluster) { c.Spec.Unseal.CredentialsSecretRef.Name = "alternate-seal" }},
		{name: "different cluster", claims: []client.Object{claim(0), stale, claim(2)}},
		{name: "terminating", claims: []client.Object{claim(0), terminating, claim(2)}},
		{name: "missing", claims: []client.Object{claim(0), claim(2)}},
		{name: "wrong ordinal", claims: []client.Object{claim(1), claim(2), claim(3)}},
		{name: "no baseline", claims: []client.Object{claim(0), claim(1), claim(2)}, change: func(c *api.OpenBaoCluster) { c.Status.ControllerState = nil }},
		{name: "same version different repository", claims: []client.Object{claim(0), claim(1), claim(2)}, change: func(c *api.OpenBaoCluster) { c.Spec.Image = "mirror.invalid/openbao:" + c.Spec.Version }},
		{name: "new init image", claims: []client.Object{claim(0), claim(1), claim(2)}, change: func(c *api.OpenBaoCluster) { c.Spec.InitContainer.Image = "mirror.invalid/openbao-init:other" }},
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
			err := mgr.checkPoolRecreation(t.Context(), c, c.Name, StatefulSetSpec{Replicas: 3}, "fixture")
			if tt.allow {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "retained")
			}
		})
	}
}

func TestGrowthWaitsForVacantDataOrdinal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name             string
		ordinal          int
		sameOwner, allow bool
	}{
		{"unlabelled previous installation", 1, false, false},
		{"scale down still retiring a member", 2, true, false},
		{"existing member", 0, true, true},
		{"outside growth range", 3, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newStaticKeyFixture(true).cluster
			sts := workloadOwnershipStatefulSet(c.Name, c.Namespace, workloadOwnershipRef(c), 1)
			sts.UID = "original-workload"
			owner := "other-uid"
			if tc.sameOwner {
				owner = string(c.UID)
			}
			claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
				Name: fmt.Sprintf("data-%s-%d", c.Name, tc.ordinal), Namespace: c.Namespace, UID: "retained",
				Annotations: map[string]string{constants.AnnotationOpenBaoOwnerUID: owner},
			}}
			mgr := workloadOwnershipManager(c, sts, claim)
			current := &appsv1.StatefulSet{}
			require.NoError(t, mgr.client.Get(t.Context(), client.ObjectKeyFromObject(sts), current))
			err := mgr.growPool(t.Context(), c, current, current.DeepCopy(), 3)
			if tc.allow {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, ErrStatefulSetPrerequisitesMissing)
			}
			require.NoError(t, mgr.client.Get(t.Context(), client.ObjectKeyFromObject(sts), current))
			require.EqualValues(t, map[bool]int{true: 3, false: 1}[tc.allow], *current.Spec.Replicas)
			observed := &corev1.PersistentVolumeClaim{}
			require.NoError(t, mgr.client.Get(t.Context(), client.ObjectKeyFromObject(claim), observed))
			require.Equal(t, claim.UID, observed.UID)
			require.Nil(t, observed.DeletionTimestamp)
		})
	}
}
func TestMissingDataForExistingVoters(t *testing.T) {
	f := newStaticKeyFixture(true)
	c := f.cluster
	c.Status.CurrentVersion = c.Spec.Version
	mgr := workloadOwnershipManager(c)
	spec := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: 1}
	err := mgr.checkPoolRecreation(t.Context(), c, c.Name, spec, "fixture")
	require.ErrorIs(t, err, ErrStatefulSetPrerequisitesMissing)
	require.ErrorContains(t, err, "missing data claims")
	spec.DisableSelfInit = true
	require.ErrorIs(t, mgr.checkPoolRecreation(t.Context(), c, c.Name, spec, "fixture"), ErrStatefulSetPrerequisitesMissing)
	require.NoError(t, mgr.checkPoolRecreation(t.Context(), c, c.Name+"-green", spec, "fixture"))
}

func TestRetainedClaimLookup(t *testing.T) {
	f := newStaticKeyFixture(true)
	c := f.cluster
	c.Status = api.OpenBaoClusterStatus{}
	claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data-" + c.Name + "-other-0", Namespace: c.Namespace}}
	mgr := workloadOwnershipManager(c, claim)
	require.NoError(t, mgr.checkPoolRecreation(t.Context(), c, c.Name, StatefulSetSpec{Replicas: 3}, "fixture"))
	seedVoterClaims(t, mgr.client, c, c.Name, 1)
	readerSpec := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolReadReplica, Replicas: 1}
	require.NoError(t, mgr.checkPoolRecreation(t.Context(), c, c.Name+"-read", readerSpec, "fixture"))
	mgr.WithReader(interceptor.NewClient(mgr.client.(client.WithWatch), interceptor.Funcs{
		List: func(_ context.Context, _ client.WithWatch, list client.ObjectList, _ ...client.ListOption) error {
			require.IsType(t, &metav1.PartialObjectMetadataList{}, list)
			return apierrors.NewForbidden(corev1.Resource("persistentvolumeclaims"), "", nil)
		},
	}))
	require.True(t, apierrors.IsForbidden(mgr.checkPoolRecreation(t.Context(), c, c.Name, StatefulSetSpec{Replicas: 3}, "fixture")))
}
