package upgrade

import (
	"testing"

	"github.com/stretchr/testify/require"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

func TestExecutorJobPinsBothReplicaPopulations(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		Spec: openbaov1alpha1.OpenBaoClusterSpec{Replicas: 7},
		Status: openbaov1alpha1.OpenBaoClusterStatus{BlueGreen: &openbaov1alpha1.BlueGreenStatus{
			Phase: openbaov1alpha1.PhaseRollingBack, BlueReplicas: 3, GreenReplicas: 5,
		}},
	}
	variables := buildUpgradeExecutorEnv(cluster, ExecutorActionBlueGreenRepairConsensus, "upgrade", "blue", "green", portopenbao.ClientConfig{}, portopenbao.TrustBundleSource{})
	env := map[string]string{}
	for _, variable := range variables {
		env[variable.Name] = variable.Value
	}
	require.Equal(t, "5", env[constants.EnvClusterReplicas])
	require.Equal(t, "3", env[constants.EnvUpgradeBlueReplicas])
}

func TestRollingExecutorIgnoresCompletedBlueGreenPopulation(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		Spec: openbaov1alpha1.OpenBaoClusterSpec{Replicas: 7},
		Status: openbaov1alpha1.OpenBaoClusterStatus{BlueGreen: &openbaov1alpha1.BlueGreenStatus{
			Phase: openbaov1alpha1.PhaseIdle, BlueReplicas: 3,
		}},
	}
	variables := buildUpgradeExecutorEnv(cluster, ExecutorActionRollingStepDownLeader, "upgrade", "blue", "", portopenbao.ClientConfig{}, portopenbao.TrustBundleSource{})
	env := map[string]string{}
	for _, variable := range variables {
		env[variable.Name] = variable.Value
	}
	require.Equal(t, "7", env[constants.EnvClusterReplicas])
	require.NotContains(t, env, constants.EnvUpgradeBlueReplicas)
}

func TestRecoveryBoundaryFollowsMembership(t *testing.T) {
	t.Parallel()
	for phase, want := range map[openbaov1alpha1.BlueGreenPhase]BlueGreenRecovery{
		openbaov1alpha1.PhaseIdle:                  RecoveryIdle,
		openbaov1alpha1.PhaseDeployingGreen:        DiscardCandidate,
		openbaov1alpha1.PhaseJoiningMesh:           DiscardCandidate,
		openbaov1alpha1.PhaseSyncing:               DiscardCandidate,
		openbaov1alpha1.PhasePromoting:             RestoreSource,
		openbaov1alpha1.PhaseDemotingBlue:          RestoreSource,
		openbaov1alpha1.PhaseCleanup:               CompleteTarget,
		openbaov1alpha1.PhaseRestoringReadReplicas: CompleteTarget,
		openbaov1alpha1.PhaseRollingBack:           RecoveryUnderway,
		openbaov1alpha1.PhaseRollbackCleanup:       RecoveryUnderway,
		"Future":                                   RecoveryUnknown,
	} {
		require.Equal(t, want, RecoveryForPhase(phase), "%s", phase)
	}
}

func TestRollingExecutorDiscoversAllAcceptedVoters(t *testing.T) {
	c := &openbaov1alpha1.OpenBaoCluster{}
	c.Spec.Replicas = 3
	c.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{ExecutionID: "active", Inputs: &openbaov1alpha1.RollingUpgradeInputs{Replicas: 5}}
	variables := buildUpgradeExecutorEnv(c, ExecutorActionRollingStepDownLeader, "upgrade", "", "", portopenbao.ClientConfig{}, portopenbao.TrustBundleSource{})
	for _, v := range variables {
		if v.Name == constants.EnvClusterReplicas {
			require.Equal(t, "5", v.Value)
			return
		}
	}
	t.Fatal("missing voter count for leader discovery")
}
