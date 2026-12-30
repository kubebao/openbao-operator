package statusops

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
)

func stringPtr(s string) *string {
	return &s
}

func TestBuildUserAccessBootstrapCondition(t *testing.T) {
	tests := []struct {
		name          string
		cluster       *openbaov1alpha1.OpenBaoCluster
		wantStatus    metav1.ConditionStatus
		wantReason    string
		wantInMessage string
	}{
		{
			name:       "self init disabled",
			cluster:    &openbaov1alpha1.OpenBaoCluster{},
			wantStatus: metav1.ConditionFalse,
			wantReason: ReasonDisabled,
		},
		{
			name: "self init enabled but only operator oidc",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					SelfInit: &openbaov1alpha1.SelfInitConfig{
						Enabled: true,
						OIDC:    &openbaov1alpha1.SelfInitOIDCConfig{Enabled: true},
						Requests: []openbaov1alpha1.SelfInitRequest{
							{
								Name:      "operator-role",
								Operation: openbaov1alpha1.SelfInitOperationCreate,
								Path:      "auth/jwt-operator/role/openbao-operator",
							},
						},
					},
				},
			},
			wantStatus:    metav1.ConditionUnknown,
			wantReason:    ReasonUserAccessUnverified,
			wantInMessage: "spec.selfInit.oidc only bootstraps operator authentication",
		},
		{
			name: "structured auth method recognized",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					SelfInit: &openbaov1alpha1.SelfInitConfig{
						Enabled: true,
						Requests: []openbaov1alpha1.SelfInitRequest{
							{
								Name:      "enable-userpass",
								Operation: openbaov1alpha1.SelfInitOperationCreate,
								Path:      "sys/auth/userpass",
								AuthMethod: &openbaov1alpha1.SelfInitAuthMethod{
									Type: "userpass",
								},
							},
						},
					},
				},
			},
			wantStatus:    metav1.ConditionTrue,
			wantReason:    ReasonUserAccessConfigured,
			wantInMessage: "auth/userpass",
		},
		{
			name: "auth request path recognized",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					SelfInit: &openbaov1alpha1.SelfInitConfig{
						Enabled: true,
						Requests: []openbaov1alpha1.SelfInitRequest{
							{
								Name:      "configure-admin-role",
								Operation: openbaov1alpha1.SelfInitOperationCreate,
								Path:      "auth/jwt/role/admin",
							},
						},
					},
				},
			},
			wantStatus:    metav1.ConditionTrue,
			wantReason:    ReasonUserAccessConfigured,
			wantInMessage: "auth/jwt",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cond := buildUserAccessBootstrapCondition(tt.cluster.Spec.SelfInit)

			assert.Equal(t, string(openbaov1alpha1.ConditionUserAccessBootstrap), cond.Type)
			assert.Equal(t, tt.wantStatus, cond.Status)
			assert.Equal(t, tt.wantReason, cond.Reason)
			if tt.wantInMessage != "" {
				assert.Contains(t, cond.Message, tt.wantInMessage)
			}
		})
	}
}

func TestApplyUserAccessBootstrapCondition(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Generation: 7},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			SelfInit: &openbaov1alpha1.SelfInitConfig{Enabled: true},
		},
	}
	now := metav1.Date(2026, 9, 2, 10, 30, 0, 0, time.UTC)

	ApplyUserAccessBootstrapCondition(cluster, now)

	condition := meta.FindStatusCondition(cluster.Status.Conditions, string(openbaov1alpha1.ConditionUserAccessBootstrap))
	assert.NotNil(t, condition)
	assert.Equal(t, int64(7), condition.ObservedGeneration)
	assert.Equal(t, now, condition.LastTransitionTime)
}

func TestBuildStorageConfiguredCondition(t *testing.T) {
	const className = "fast-ssd"

	tests := []struct {
		name       string
		cluster    *openbaov1alpha1.OpenBaoCluster
		state      *clusterState
		wantStatus metav1.ConditionStatus
		wantReason string
		wantInMsg  string
	}{
		{
			name: "explicit storage class before pvc creation",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Storage: openbaov1alpha1.StorageConfig{
						StorageClassName: stringPtr(className),
					},
				},
			},
			state:      &clusterState{},
			wantStatus: metav1.ConditionTrue,
			wantReason: ReasonStorageClassConfigured,
			wantInMsg:  "Configured to request",
		},
		{
			name: "default storage class pending",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{},
			},
			state:      &clusterState{},
			wantStatus: metav1.ConditionUnknown,
			wantReason: ReasonStorageClassPending,
			wantInMsg:  "rely on the default StorageClass",
		},
		{
			name: "default storage class resolved from pvcs",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{},
			},
			state: &clusterState{
				voterClaims: claimInventory{count: 3, classes: []string{"gp3"}},
			},
			wantStatus: metav1.ConditionTrue,
			wantReason: ReasonStorageClassDefaulted,
			wantInMsg:  "Using default StorageClass",
		},
		{
			name: "configured storage class mismatch",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Storage: openbaov1alpha1.StorageConfig{
						StorageClassName: stringPtr(className),
					},
				},
			},
			state: &clusterState{
				voterClaims: claimInventory{count: 1, classes: []string{"gp3"}},
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: ReasonStorageClassMismatch,
			wantInMsg:  "does not match",
		},
		{
			name: "inconsistent storage classes across pvcs",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{},
			},
			state: &clusterState{
				voterClaims: claimInventory{count: 3, classes: []string{"fast", "slow"}},
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: ReasonStorageClassInconsistent,
			wantInMsg:  "inconsistent StorageClass values",
		},
		{
			name: "pvcs created without storage class",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{},
			},
			state: &clusterState{
				voterClaims: claimInventory{count: 2, unset: true},
			},
			wantStatus: metav1.ConditionTrue,
			wantReason: ReasonStorageClassUnset,
			wantInMsg:  "without a StorageClass",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cond := buildStorageConfiguredCondition(&tt.cluster.Spec, tt.state)

			assert.Equal(t, string(openbaov1alpha1.ConditionStorageConfigured), cond.Type)
			assert.Equal(t, tt.wantStatus, cond.Status)
			assert.Equal(t, tt.wantReason, cond.Reason)
			assert.Contains(t, cond.Message, tt.wantInMsg)
		})
	}
}

func TestBuildReadReplicaStorageConfiguredCondition(t *testing.T) {
	const className = "fast-ssd"

	tests := []struct {
		name       string
		cluster    *openbaov1alpha1.OpenBaoCluster
		state      *clusterState
		wantStatus metav1.ConditionStatus
		wantReason string
		wantInMsg  string
	}{
		{
			name: "no read replicas configured",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{},
			},
			state:      &clusterState{},
			wantStatus: metav1.ConditionFalse,
			wantReason: ReasonNoReadReplicasConfigured,
			wantInMsg:  "No steady-state read replicas are configured",
		},
		{
			name: "explicit read storage class before pvc creation",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					ReadReplicas: &openbaov1alpha1.ReadReplicaConfig{
						Replicas: 2,
						Storage: &openbaov1alpha1.ReadReplicaStorageConfig{
							StorageClassName: stringPtr(className),
						},
					},
				},
			},
			state:      &clusterState{},
			wantStatus: metav1.ConditionTrue,
			wantReason: ReasonStorageClassConfigured,
			wantInMsg:  "Configured to request",
		},
		{
			name: "default read storage class pending",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					ReadReplicas: &openbaov1alpha1.ReadReplicaConfig{
						Replicas: 2,
					},
				},
			},
			state:      &clusterState{},
			wantStatus: metav1.ConditionUnknown,
			wantReason: ReasonStorageClassPending,
			wantInMsg:  "rely on the default StorageClass",
		},
		{
			name: "inherited read storage class mismatch",
			cluster: &openbaov1alpha1.OpenBaoCluster{Spec: openbaov1alpha1.OpenBaoClusterSpec{
				Storage:      openbaov1alpha1.StorageConfig{StorageClassName: stringPtr(className)},
				ReadReplicas: &openbaov1alpha1.ReadReplicaConfig{Replicas: 2},
			}},
			state:      &clusterState{readerClaims: claimInventory{count: 2, classes: []string{"gp3"}}},
			wantStatus: metav1.ConditionFalse, wantReason: ReasonStorageClassMismatch, wantInMsg: "spec.storage.storageClassName",
		}, {
			name: "read storage class mismatch",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					ReadReplicas: &openbaov1alpha1.ReadReplicaConfig{
						Replicas: 2,
						Storage: &openbaov1alpha1.ReadReplicaStorageConfig{
							StorageClassName: stringPtr(className),
						},
					},
				},
			},
			state: &clusterState{
				readerClaims: claimInventory{count: 2, classes: []string{"gp3"}},
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: ReasonStorageClassMismatch,
			wantInMsg:  "does not match",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cond := buildReadReplicaStorageConfiguredCondition(&tt.cluster.Spec, tt.state)

			assert.Equal(t, string(openbaov1alpha1.ConditionReadReplicaStorageConfigured), cond.Type)
			assert.Equal(t, tt.wantStatus, cond.Status)
			assert.Equal(t, tt.wantReason, cond.Reason)
			assert.Contains(t, cond.Message, tt.wantInMsg)
		})
	}
}

func TestIncompleteClassInventoryIsUnknown(t *testing.T) {
	t.Parallel()
	spec := &openbaov1alpha1.OpenBaoClusterSpec{
		Storage:      openbaov1alpha1.StorageConfig{StorageClassName: stringPtr("fast")},
		ReadReplicas: &openbaov1alpha1.ReadReplicaConfig{Replicas: 1},
	}
	state := &StatusState{voterClaims: claimInventory{count: 1}, readerClaims: claimInventory{count: 1}}
	for _, cond := range []metav1.Condition{buildStorageConfiguredCondition(spec, state), buildReadReplicaStorageConfiguredCondition(spec, state)} {
		assert.Equal(t, metav1.ConditionUnknown, cond.Status, cond.Type)
		assert.Equal(t, reasonUnknown, cond.Reason, cond.Type)
	}
}

func TestDataStorageReadiness(t *testing.T) {
	t.Parallel()
	c := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "tenant", UID: "current", Generation: 4},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Replicas: 2,
			Storage:  openbaov1alpha1.StorageConfig{Size: "2Gi", StorageClassName: stringPtr("fast")},
			ReadReplicas: &openbaov1alpha1.ReadReplicaConfig{Replicas: 1, Storage: &openbaov1alpha1.ReadReplicaStorageConfig{
				Size: resource.NewQuantity(3<<30, resource.BinarySI),
			}},
		},
	}
	claim := func(name, size string) *corev1.PersistentVolumeClaim {
		pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Name: "data-db-" + name, Namespace: c.Namespace, Labels: map[string]string{constants.LabelOpenBaoCluster: c.Name},
		}}
		require.NoError(t, resourceownership.SetOwnerUIDAnnotation(pvc, c))
		pvc.Spec.Resources.Requests = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(size)}
		pvc.Spec.StorageClassName = stringPtr("fast")
		pvc.Status.Phase, pvc.Status.Capacity = corev1.ClaimBound, pvc.Spec.Resources.Requests.DeepCopy()
		return pvc
	}
	const yes, no = metav1.ConditionTrue, metav1.ConditionFalse
	for _, tc := range []struct {
		name            string
		mutate          func(*corev1.PersistentVolumeClaim)
		voters, readers metav1.ConditionStatus
	}{
		{"settled", nil, yes, yes},
		{"foreign ordinal", func(p *corev1.PersistentVolumeClaim) { p.Annotations = nil }, no, yes},
		{"previous request", func(p *corev1.PersistentVolumeClaim) {
			p.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("1Gi")
		}, no, yes},
		{"pending attach", func(p *corev1.PersistentVolumeClaim) { p.Status.Phase = corev1.ClaimPending }, no, yes},
		{"pending expansion", func(p *corev1.PersistentVolumeClaim) {
			p.Status.Capacity[corev1.ResourceStorage] = resource.MustParse("1Gi")
		}, no, yes},
		{"filesystem restart", func(p *corev1.PersistentVolumeClaim) {
			p.Status.Conditions = []corev1.PersistentVolumeClaimCondition{{Type: corev1.PersistentVolumeClaimFileSystemResizePending, Status: corev1.ConditionTrue}}
		}, no, yes},
		{"reader override", nil, yes, no},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := c.DeepCopy()
			voter := claim("1", "2Gi")
			if tc.mutate != nil {
				tc.mutate(voter)
			}
			reader := claim("read-0", "3Gi")
			if tc.readers == no {
				reader = claim("read-0", "2Gi")
			}
			// Retained claims cannot substitute for a missing or pending ordinal.
			r := fake.NewClientBuilder().WithObjects(claim("0", "2Gi"), voter, claim("2", "2Gi"), reader, claim("read-1", "3Gi")).Build()
			state := &StatusState{}
			require.NoError(t, gatherPVCState(t.Context(), r, cluster, state))
			applyAllConditions(cluster, state, nil, metav1.Now())
			for kind, want := range map[string]metav1.ConditionStatus{
				"StorageConfigured": yes, "VoterStorageReady": tc.voters, "ReadReplicaStorageReady": tc.readers,
			} {
				got := meta.FindStatusCondition(cluster.Status.Conditions, kind)
				require.NotNil(t, got, kind)
				require.Equal(t, want, got.Status, kind)
				require.Equal(t, cluster.Generation, got.ObservedGeneration, kind)
			}
		})
	}
}
