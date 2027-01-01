package statusops

import (
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func TestApplyPolicyProjectsObservedState(t *testing.T) {
	t.Parallel()

	now := metav1.NewTime(time.Unix(1_700_000_000, 0))
	original := &openbaov1alpha1.OpenBaoCluster{
		Status: openbaov1alpha1.OpenBaoClusterStatus{ReadyReplicas: 1},
	}
	cluster, state := activePool()
	cluster.Status.CurrentVersion = "2.4.3"

	result := ApplyPolicy(logr.Discard(), PolicyInput{
		Original: original,
		Cluster:  cluster,
		State:    state,
		Now:      now,
	})

	assert.Equal(t, int32(3), cluster.Status.ReadyReplicas)
	assert.Nil(t, cluster.Status.ReadReplicas)
	assert.Equal(t, "vaults-0", cluster.Status.ActiveLeader)
	assert.Equal(t, openbaov1alpha1.ClusterPhaseRunning, cluster.Status.Phase)
	assert.Equal(t, "2.4.3", cluster.Status.CurrentVersion, "the observed leader cannot advance the accepted version")
	assert.Equal(t, constants.RequeueShort, result.RequeueAfter)

	available := findCondition(t, cluster, openbaov1alpha1.ConditionAvailable)
	assert.Equal(t, metav1.ConditionTrue, available.Status)
	assert.Equal(t, cluster.Generation, available.ObservedGeneration)
	assert.Equal(t, now, available.LastTransitionTime)
}

func TestApplyPolicyPreservesOtherControllerStatus(t *testing.T) {
	t.Parallel()

	cluster := &openbaov1alpha1.OpenBaoCluster{
		Spec: openbaov1alpha1.OpenBaoClusterSpec{Replicas: 1},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			AcceptedUpgradeStrategy: openbaov1alpha1.UpdateStrategyRollingUpdate,
			Initialized:             true,
			SelfInitialized:         true,
			Upgrade:                 &openbaov1alpha1.UpgradeProgress{TargetVersion: "2.4.4"},
			UpgradeRequests:         &openbaov1alpha1.UpgradeRequestStatus{LastHandledRetry: "retry-1"},
			Backup:                  &openbaov1alpha1.BackupStatus{LastBackupName: "backup-1"},
			Restore:                 &openbaov1alpha1.ClusterRestoreStatus{Name: "restore-1"},
			BlueGreen: &openbaov1alpha1.BlueGreenStatus{
				Phase:       openbaov1alpha1.PhaseDeployingGreen,
				OperationID: "upgrade-1",
			},
			OperationLock: &openbaov1alpha1.OperationLockStatus{
				Operation: openbaov1alpha1.ClusterOperationUpgrade,
				Holder:    "upgrade-1",
			},
			BreakGlass: &openbaov1alpha1.BreakGlassStatus{
				Active:  true,
				Reason:  openbaov1alpha1.BreakGlassReasonRollbackConsensusRepairFailed,
				Message: "repair required",
			},
			Workload: &openbaov1alpha1.WorkloadControllerStatus{
				LastError: &openbaov1alpha1.ControllerErrorStatus{Reason: "WorkloadFailed", Message: "workload detail"},
			},
			AdminOps: &openbaov1alpha1.AdminOpsControllerStatus{
				LastError: &openbaov1alpha1.ControllerErrorStatus{Reason: "AdminOpsFailed", Message: "admin detail"},
			},
		},
	}
	original := cluster.DeepCopy()
	statusBefore := cluster.DeepCopy().Status

	ApplyPolicy(logr.Discard(), PolicyInput{
		Original: original,
		Cluster:  cluster,
		State:    &StatusState{},
		Now:      metav1.Now(),
	})

	assert.Equal(t, statusBefore.AcceptedUpgradeStrategy, cluster.Status.AcceptedUpgradeStrategy)
	assert.Equal(t, statusBefore.Initialized, cluster.Status.Initialized)
	assert.Equal(t, statusBefore.SelfInitialized, cluster.Status.SelfInitialized)
	assert.Equal(t, statusBefore.Upgrade, cluster.Status.Upgrade)
	assert.Equal(t, statusBefore.UpgradeRequests, cluster.Status.UpgradeRequests)
	assert.Equal(t, statusBefore.Backup, cluster.Status.Backup)
	assert.Equal(t, statusBefore.Restore, cluster.Status.Restore)
	assert.Equal(t, statusBefore.BlueGreen, cluster.Status.BlueGreen)
	assert.Equal(t, statusBefore.OperationLock, cluster.Status.OperationLock)
	assert.Equal(t, statusBefore.BreakGlass, cluster.Status.BreakGlass)
	assert.Equal(t, statusBefore.Workload, cluster.Status.Workload)
	assert.Equal(t, statusBefore.AdminOps, cluster.Status.AdminOps)
}

func TestReadReplicaInheritsStorageClass(t *testing.T) {
	name := "fast"
	c := &openbaov1alpha1.OpenBaoCluster{Spec: openbaov1alpha1.OpenBaoClusterSpec{
		Storage:      openbaov1alpha1.StorageConfig{StorageClassName: &name},
		ReadReplicas: &openbaov1alpha1.ReadReplicaConfig{Replicas: 2},
	}}
	require.Equal(t, name, buildReadReplicaStatus(&c.Spec, nil).Storage.StorageClassName)
	state := &StatusState{readerClaims: claimInventory{count: 2}}
	got := buildReadReplicaStatus(&c.Spec, state)
	require.Equal(t, name, got.Storage.StorageClassName)
	require.Zero(t, got.Storage.BoundPVCs)
}

func TestBuildReadReplicaStatusProjectsStorage(t *testing.T) {
	t.Parallel()

	configuredStorageClass := "configured"
	cluster := &openbaov1alpha1.OpenBaoCluster{
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			ReadReplicas: &openbaov1alpha1.ReadReplicaConfig{
				Replicas: 2,
				Storage: &openbaov1alpha1.ReadReplicaStorageConfig{
					StorageClassName: &configuredStorageClass,
				},
			},
		},
	}
	state := &StatusState{
		ReadReplicaReadinessKnown:     true,
		ReadReplicaMembershipKnown:    true,
		ReadReplicaAutopilotKnown:     true,
		ReadReplicaReadyReplicas:      2,
		ReadReplicaRegisteredReplicas: 2,
		ReadReplicaHealthyReplicas:    1,
		readerClaims:                  claimInventory{count: 2, bound: 1, classes: []string{"observed"}},
	}

	got := buildReadReplicaStatus(&cluster.Spec, state)

	require.NotNil(t, got)
	assert.Equal(t, int32(2), got.DesiredReplicas)
	assert.Equal(t, new(int32(2)), got.ReadyReplicas)
	assert.Equal(t, new(int32(2)), got.RegisteredReplicas)
	assert.Equal(t, new(int32(1)), got.HealthyReplicas)
	assert.Equal(t, int32(2), got.Storage.DesiredPVCs)
	assert.Equal(t, int32(1), got.Storage.BoundPVCs)
	assert.Equal(t, "observed", got.Storage.StorageClassName)
}

func findCondition(
	t *testing.T,
	cluster *openbaov1alpha1.OpenBaoCluster,
	conditionType openbaov1alpha1.ConditionType,
) metav1.Condition {
	t.Helper()

	for i := range cluster.Status.Conditions {
		if cluster.Status.Conditions[i].Type == string(conditionType) {
			return cluster.Status.Conditions[i]
		}
	}

	t.Fatalf("condition %q not found", conditionType)
	return metav1.Condition{}
}

func TestObservedReaderCounts(t *testing.T) {
	c, set := readerFixture()
	state := &StatusState{ReadReplicaStatefulSet: set, ReadReplicaReadyReplicas: 2, ReadReplicaRegisteredReplicas: 2, ReadReplicaHealthyReplicas: 2}
	wantUnknown := func(got *openbaov1alpha1.ReadReplicaStatus) {
		t.Helper()
		require.NotNil(t, got)
		assert.Nil(t, got.ReadyReplicas)
		assert.Nil(t, got.RegisteredReplicas)
		assert.Nil(t, got.HealthyReplicas)
	}
	wantUnknown(buildReadReplicaStatus(&c.Spec, state))
	assert.Equal(t, metav1.ConditionUnknown, buildReadReplicasReadyCondition(2, state).Status)
	assert.Equal(t, metav1.ConditionUnknown, buildRaftMembershipReadyCondition(2, state).Status)
	assert.Equal(t, metav1.ConditionUnknown, buildReadReplicasAutopilotHealthyCondition(2, state).Status)
	state = &StatusState{}
	assert.Equal(t, metav1.ConditionUnknown, buildReadServingAvailableCondition(2, state).Status)
	state.ReadReplicaReadinessKnown = true
	got := buildReadReplicaStatus(&c.Spec, state)
	assert.Equal(t, new(int32), got.ReadyReplicas)
	assert.Nil(t, got.RegisteredReplicas)
	assert.Nil(t, got.HealthyReplicas)
	assert.Equal(t, metav1.ConditionFalse, buildReadServingAvailableCondition(2, state).Status)
	state.ReadReplicaMembershipKnown, state.ReadReplicaAutopilotKnown = true, true
	got = buildReadReplicaStatus(&c.Spec, state)
	assert.Equal(t, new(int32), got.RegisteredReplicas)
	assert.Equal(t, new(int32), got.HealthyReplicas)
	state.ReadReplicaReadyReplicas = 2
	state.ReadReplicaStatefulSet = set
	*set.Spec.Replicas = 3
	assert.Equal(t, metav1.ConditionFalse, buildReadReplicasReadyCondition(2, state).Status)
	c.Spec.ReadReplicas.Replicas = 0
	wantUnknown(buildReadReplicaStatus(&c.Spec, state))
	c.Spec.ReadReplicas = nil
	assert.Nil(t, buildReadReplicaStatus(&c.Spec, state))
}
