package bluegreen

import (
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
)

func executionTestStatefulSet(cluster *openbaov1alpha1.OpenBaoCluster, revision string, replicas int32, image string) *appsv1.StatefulSet {
	sts := newManagedCleanupStatefulSet(cluster, revision)
	sts.Spec.Replicas = &replicas
	sts.Spec.Template.Spec.Containers[0].Image = image
	return sts
}

func TestEnsureExecutionStateClearsOnlyAnIdleRollbackCheckpoint(t *testing.T) {
	t.Parallel()
	manager := &Manager{}
	started := metav1.Now()
	for _, phase := range []openbaov1alpha1.BlueGreenPhase{
		openbaov1alpha1.PhaseIdle, openbaov1alpha1.PhaseRollingBack, openbaov1alpha1.PhaseRollbackCleanup,
	} {
		t.Run(string(phase), func(t *testing.T) {
			cluster := newPhaseMachineCluster()
			bg := cluster.Status.BlueGreen
			bg.Phase = phase
			bg.BlueReplicas, bg.GreenReplicas, bg.GreenImage = 3, 3, "openbao:2.5.0"
			if phase == openbaov1alpha1.PhaseIdle {
				bg.GreenRevision, bg.GreenImage, bg.GreenReplicas = "", "", 0
			}
			expected := bg.DeepCopy()
			bg.RollbackStartTime, bg.RollbackReason, bg.RollbackAttempt = &started, "discard candidate", 3
			if phase != openbaov1alpha1.PhaseIdle {
				expected = bg.DeepCopy()
			}
			require.NoError(t, manager.ensureExecutionState(t.Context(), cluster))
			require.Equal(t, expected, cluster.Status.BlueGreen)
		})
	}
}

func TestEnsureExecutionStateRecoversLegacyWorkloads(t *testing.T) {
	for _, phase := range []openbaov1alpha1.BlueGreenPhase{
		openbaov1alpha1.PhasePromoting, openbaov1alpha1.PhaseCleanup, openbaov1alpha1.PhaseRestoringReadReplicas,
	} {
		t.Run(string(phase), func(t *testing.T) {
			cluster := newPhaseMachineCluster()
			cluster.Status.BlueGreen.Phase = phase
			blue := executionTestStatefulSet(cluster, "blue", 3, "openbao:2.4.4")
			green := executionTestStatefulSet(cluster, deploymentNameSuffix, 3, "openbao:2.5.0")
			if phase == openbaov1alpha1.PhaseRestoringReadReplicas {
				cluster.Status.BlueGreen.BlueRevision = deploymentNameSuffix
				cluster.Status.BlueGreen.GreenRevision = ""
			}
			cluster.Spec.Replicas = 7
			cluster.Spec.Image = "openbao:2.6.2"
			manager := &Manager{client: fake.NewClientBuilder().WithScheme(newBlueGreenTestScheme(t)).WithObjects(blue, green).Build()}
			require.NoError(t, manager.ensureExecutionState(t.Context(), cluster))
			require.EqualValues(t, 3, cluster.Status.BlueGreen.BlueReplicas)
			require.EqualValues(t, 3, cluster.Status.BlueGreen.GreenReplicas)
			require.Equal(t, "openbao:2.5.0", cluster.Status.BlueGreen.GreenImage)
			cluster.Spec.Replicas = 9
			require.NoError(t, manager.ensureExecutionState(t.Context(), cluster))
			require.EqualValues(t, 3, cluster.Status.BlueGreen.BlueReplicas)
		})
	}
}

func TestEnsureExecutionStateDoesNotRecoverDriftedTargetFromSpec(t *testing.T) {
	cluster := newPhaseMachineCluster()
	cluster.Status.BlueGreen.Phase = openbaov1alpha1.PhaseCleanup
	manager := &Manager{client: fake.NewClientBuilder().WithScheme(newBlueGreenTestScheme(t)).Build()}
	require.ErrorContains(t, manager.ensureExecutionState(t.Context(), cluster), "recover Green target")
	require.Zero(t, cluster.Status.BlueGreen.GreenReplicas)
}

func TestHandlePhaseIdleWaitsForBlueReplicaReconciliation(t *testing.T) {
	for _, tt := range []struct {
		name     string
		replicas int32
	}{
		{name: "bootstrap replica count", replicas: 1},
		{name: "unfinished scale down", replicas: 5},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := newPhaseMachineCluster()
			cluster.Spec.Replicas = 3
			cluster.Status.BlueGreen.Phase = openbaov1alpha1.PhaseIdle
			cluster.Status.BlueGreen.GreenRevision = ""
			blue := executionTestStatefulSet(cluster, cluster.Status.BlueGreen.BlueRevision, tt.replicas, "openbao:2.4.4")
			c := fake.NewClientBuilder().WithScheme(newBlueGreenTestScheme(t)).WithObjects(blue).Build()
			manager := &Manager{client: c}

			outcome, err := manager.handlePhaseIdle(t.Context(), logr.Discard(), cluster)
			require.NoError(t, err)
			require.Equal(t, phaseOutcomeRequeueAfter, outcome.kind)
			require.Zero(t, cluster.Status.BlueGreen.BlueReplicas)
			require.Empty(t, cluster.Status.BlueGreen.GreenRevision)

			// Infra remains free to finish scaling while the upgrade stays Idle.
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(blue), blue))
			*blue.Spec.Replicas = cluster.Spec.Replicas
			require.NoError(t, c.Update(t.Context(), blue))
			outcome, err = manager.handlePhaseIdle(t.Context(), logr.Discard(), cluster)
			require.NoError(t, err)
			require.Equal(t, phaseOutcomeAdvance, outcome.kind)
			require.Equal(t, openbaov1alpha1.PhaseDeployingGreen, outcome.nextPhase)
			require.EqualValues(t, 3, cluster.Status.BlueGreen.BlueReplicas)
			require.EqualValues(t, 3, cluster.Status.BlueGreen.GreenReplicas)
		})
	}
}
