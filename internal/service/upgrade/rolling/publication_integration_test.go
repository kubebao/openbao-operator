//go:build integration

package rolling

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/backup"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
)

func newRollingTestAPI(t *testing.T) client.WithWatch {
	t.Helper()
	env := &envtest.Environment{CRDDirectoryPaths: []string{"../../../../config/crd/bases"}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })
	scheme := newRollingEventTestScheme(t)
	live, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	return live
}

func TestRollingUpgradeRetainsPublishedTemplate(t *testing.T) {
	live := newRollingTestAPI(t)
	scheme := live.Scheme()
	ctx, logger := t.Context(), logr.Discard()
	_, _, _, observer := rollingRaftFixture(t, 2)
	workload := workloadsvc.NewManager(live, scheme, "").WithRaftMembershipReader(observer)
	newManager := func() *Manager {
		return newManagerWithClientFactory(live, scheme, nil, rollingTestClientFactory(), nil).
			WithVoterRolloutGuard(workload).WithAdminOpsStatusMutator(testAdminOpsMutator(live))
	}
	t.Run("prefix change releases the first voter after the snapshot", func(t *testing.T) {
		testPrefixUpgradeAfterSnapshot(t, live)
	})
	t.Run("pinning the published digest preserves the snapshot requirement", func(t *testing.T) {
		testPinnedLegacyVoterSnapshot(t, live)
	})
	t.Run("retry after reader timeout before release", func(t *testing.T) {
		testReaderTimeoutRetrySnapshot(t, live, 3)
	})
	t.Run("retry after reader timeout after release", func(t *testing.T) {
		testReaderTimeoutRetrySnapshot(t, live, 2)
	})
	t.Run("restart during an older controller's late snapshot", func(t *testing.T) {
		testLateSnapshotRestart(t, live, observedSnapshot)
	})
	t.Run("opt out before observing an older late snapshot", func(t *testing.T) {
		testLateSnapshotRestart(t, live, optedOutSnapshot)
	})
	t.Run("newer receipt cannot release a voter while an older snapshot runs", func(t *testing.T) {
		testLateSnapshotRestart(t, live, recordedSnapshot)
	})
	t.Run("older checkpoint cannot lose a late snapshot after opt out", func(t *testing.T) {
		testLateSnapshotRestart(t, live, legacySnapshot)
	})
	t.Run("a schedule edit retains a running snapshot but a new destination needs a fresh recovery point", func(t *testing.T) {
		testRollingSnapshotGeneration(t, live)
	})
	t.Run("legacy pull policy survives a steady publication", func(t *testing.T) {
		cluster, sts := publishInitialVoters(t, live, workload, "inherited-pull", 3)
		spec := workloadsvc.StatefulSetSpec{
			Name: sts.Name, Replicas: cluster.Spec.Replicas, Image: cluster.Spec.Image,
			Pool:               constants.LabelValueOpenBaoWorkloadPoolVoter,
			InitContainerImage: "example.com/config-init:new",
		}
		publish := func() {
			t.Helper()
			require.NoError(t, workload.EnsureStatefulSet(ctx, logger, cluster, "fixture", spec))
			require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(sts), sts))
		}
		publish()
		// Previous releases could retain Always from :latest after changing
		// the init image. All voters already use this revision.
		require.NotEmpty(t, sts.Annotations[constants.AnnotationVoterRolloutTemplate])
		var found bool
		for i, c := range sts.Spec.Template.Spec.InitContainers {
			if c.Image == spec.InitContainerImage {
				sts.Spec.Template.Spec.InitContainers[i].ImagePullPolicy = corev1.PullAlways
				found = true
			}
		}
		require.True(t, found)
		sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(int32(0))
		require.NoError(t, live.Update(ctx, sts))
		sts.Status.ObservedGeneration = sts.Generation
		require.NoError(t, live.Status().Update(ctx, sts))
		stored := sts.DeepCopy()
		publish()
		require.Equal(t, stored.Spec.Template, sts.Spec.Template, "reapplying unchanged images cannot restart voters at partition zero")
		require.Equal(t, stored.Generation, sts.Generation)
		observed, err := portworkload.RollingTarget(sts)
		require.NoError(t, err)
		target, err := workload.RollingTarget(ctx, logger, cluster, sts, spec, "fixture")
		require.NoError(t, err)
		require.Equal(t, observed, target)
	})
	t.Run("version change can replace the withheld template before activation", func(t *testing.T) {
		cluster, sts := publishRollingUpgrade(t, live, workload, "changed-version", 3)
		prior := newManager().WithCandidate(assessedPublication(t, live, workload, cluster, sts))
		_, err := prior.acquireUpgradeLock(ctx, logger, cluster)
		require.NoError(t, err)
		require.NoError(t, prior.acceptPreparation(ctx, cluster))
		first := cluster.Status.RollingPreparation().DeepCopy()
		require.NotNil(t, cluster.Status.Operations)
		require.NotNil(t, cluster.Status.Operations.Upgrade)
		require.NotNil(t, cluster.Status.Operations.Upgrade.Active)
		require.Equal(t, api.UpgradeStagePreparing, cluster.Status.Operations.Upgrade.Active.Stage)
		require.Equal(t, first.Attempt, cluster.Status.Operations.Upgrade.Active.ExecutionID)
		require.Zero(t, cluster.Status.Operations.Upgrade.Active.VoterReplicas)
		installed := cluster.Status.Installation().DeepCopy()
		cluster.Spec.Version, cluster.Spec.Image = "2.7.3", "openbao/openbao:2.7.3"
		require.NoError(t, live.Update(ctx, cluster))
		for i := range int(*sts.Spec.Replicas) {
			createRollingVoter(t, live, cluster, sts, i, oldRaftRevision)
		}
		request := func() *Manager {
			return newManager().WithCandidate(assessedPublication(t, live, workload, cluster, sts))
		}
		_, err = request().Reconcile(ctx, logger, cluster)

		require.NoError(t, err)
		require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
		require.Nil(t, cluster.Status.RollingPreparation())
		require.Equal(t, installed, cluster.Status.Installation())
		require.Nil(t, cluster.Status.Upgrade)
		manager := request()
		_, err = manager.acquireUpgradeLock(ctx, logger, cluster)
		require.NoError(t, err)
		require.NoError(t, manager.acceptPreparation(ctx, cluster))
		second := cluster.Status.RollingPreparation().DeepCopy()
		require.NotEqual(t, first.Attempt, second.Attempt)
		require.NotEqual(t, first.TargetHash, second.TargetHash)
		spec := workloadsvc.StatefulSetSpec{Name: sts.Name, Replicas: cluster.Spec.Replicas, Image: cluster.Spec.Image,
			Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, RollingTarget: second.TargetHash}
		require.NoError(t, workload.EnsureStatefulSet(ctx, logger, cluster, "fixture", spec))
		require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(sts), sts))
		require.Equal(t, cluster.Spec.Image, portworkload.OpenBaoContainerImage(&sts.Spec.Template.Spec))
		require.EqualValues(t, 3, portworkload.VoterPartition(sts))
		require.ErrorIs(t, manager.startUpgradeExecutionIfNeeded(ctx, logger, cluster, ""), errPartitionRetry)
		sts.Status.ObservedGeneration, sts.Status.UpdateRevision = sts.Generation, "second-target"
		require.NoError(t, live.Status().Update(ctx, sts))
		require.NoError(t, request().startUpgradeExecutionIfNeeded(ctx, logger, cluster, ""))
		require.NotNil(t, cluster.Status.Upgrade)
		require.Equal(t, manager.newRollingPublicationID(sts, cluster, second.Attempt), cluster.Status.Upgrade.ExecutionID)
		require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
		report := cluster.Status.Operations.Upgrade
		require.NotNil(t, report.Last)
		require.Equal(t, api.UpgradeCancelled, report.Last.Outcome)
		require.Equal(t, first.Attempt, report.Last.ExecutionID)
		require.NotNil(t, report.Active)
		require.Equal(t, second.Attempt, report.Active.ExecutionID)
		require.Equal(t, api.UpgradeStageUpdatingVoters, report.Active.Stage)
		require.NotNil(t, cluster.Status.Upgrade.Inputs)
		require.Positive(t, report.Active.VoterReplicas)
		require.Equal(t, cluster.Status.Upgrade.Inputs.Replicas, report.Active.VoterReplicas)
		require.Nil(t, cluster.Status.RollingPreparation())
		require.Equal(t, installed, cluster.Status.Installation())
		require.Equal(t, cluster.Spec.Version, cluster.Status.Upgrade.TargetVersion)
	})
	t.Run("restart with another default cannot approve the frozen template", func(t *testing.T) {
		cluster, sts := publishRollingUpgrade(t, live, workload, "changed-default", 3)
		next := assessedPublication(t, live, workload, cluster, sts)
		original := next.TargetHash
		spec := workloadsvc.StatefulSetSpec{
			Name: sts.Name, Replicas: cluster.Spec.Replicas, Image: cluster.Spec.Image,
			Pool:               constants.LabelValueOpenBaoWorkloadPoolVoter,
			InitContainerImage: "example.com/config-init:new",
		}
		var err error
		next.TargetHash, err = workload.RollingTarget(ctx, logger, cluster, sts, spec, "fixture")
		require.NoError(t, err)
		require.NotEqual(t, original, next.TargetHash)
		// The voter template remains under a full partition. The callback
		// can finish reader work even when it cannot stage the new default.
		require.ErrorIs(t, workload.EnsureStatefulSet(ctx, logger, cluster, "fixture", spec), portworkload.ErrVoterTemplateRolloutPending)
		manager := newManager().WithCandidate(next)
		_, err = manager.acquireUpgradeLock(ctx, logger, cluster)
		require.NoError(t, err)
		require.NoError(t, manager.acceptPreparation(ctx, cluster))
		p := cluster.Status.RollingPreparation().DeepCopy()
		require.NotNil(t, p)
		require.ErrorIs(t, newManager().WithCandidate(next).startUpgradeExecutionIfNeeded(ctx, logger, cluster, ""), errPartitionRetry)
		require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
		require.Nil(t, cluster.Status.Upgrade)
		require.Equal(t, p, cluster.Status.RollingPreparation())
		require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(sts), sts))
		require.EqualValues(t, 3, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
		// An accepted correction replaces the withheld template. Wait until
		// the StatefulSet controller observes it before starting any voter.
		spec.RollingTarget = p.TargetHash
		for _, change := range []func(*api.OpenBaoCluster){
			func(c *api.OpenBaoCluster) { c.Status.OperationLock = nil },
			func(c *api.OpenBaoCluster) { c.Status.RollingPreparation().Attempt = "" },
			func(c *api.OpenBaoCluster) { c.Status.RollingPreparation().SnapshotJob = "pending" },
		} {
			stale := cluster.DeepCopy()
			change(stale)
			require.ErrorIs(t, workload.EnsureStatefulSet(ctx, logger, stale, "fixture", spec), portworkload.ErrVoterRolloutWaiting)
		}
		// StatefulSet status can lag a replacement. Require every original
		// voter and confirm the reservation again before superseding a target.
		require.ErrorIs(t, workload.EnsureStatefulSet(ctx, logger, cluster, "fixture", spec), portworkload.ErrVoterTemplateRolloutPending)
		for i := range int(*sts.Spec.Replicas) {
			createRollingVoter(t, live, cluster, sts, i, oldRaftRevision)
		}
		stale := cluster.DeepCopy()
		stale.Status.RollingPreparation().Attempt = "superseded"
		require.ErrorIs(t, workload.EnsureStatefulSet(ctx, logger, stale, "fixture", spec), portworkload.ErrVoterTemplateRolloutPending)
		require.NoError(t, workload.EnsureStatefulSet(ctx, logger, cluster, "fixture", spec))
		require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(sts), sts))
		require.EqualValues(t, 3, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
		require.Greater(t, sts.Generation, sts.Status.ObservedGeneration)
		policies := map[string]corev1.PullPolicy{}
		for _, container := range sts.Spec.Template.Spec.InitContainers {
			policies[container.Image] = container.ImagePullPolicy
		}
		require.Equal(t, corev1.PullIfNotPresent, policies[spec.InitContainerImage])
		nextTarget, err := portworkload.RollingTarget(sts)
		require.NoError(t, err)
		require.Equal(t, p.TargetHash, nextTarget)

		require.ErrorIs(t, manager.startUpgradeExecutionIfNeeded(ctx, logger, cluster, ""), errPartitionRetry)
		sts.Status.ObservedGeneration, sts.Status.UpdateRevision = sts.Generation, "replacement-default"
		require.NoError(t, live.Status().Update(ctx, sts))
		require.NoError(t, newManager().WithCandidate(publishedCandidate(t, sts)).startUpgradeExecutionIfNeeded(ctx, logger, cluster, ""))
		require.NotNil(t, cluster.Status.Upgrade)
		require.Nil(t, cluster.Status.RollingPreparation())
	})
	t.Run("reader restart settles while voters wait for activation", func(t *testing.T) {
		cluster, sts := publishInitialVoters(t, live, workload, "restart-first", 3)
		cluster.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 1}
		cluster.Spec.Runtime = &api.RuntimeConfig{RestartAt: "2026-12-11T12:00:00Z"}
		cluster.Spec.Version, cluster.Spec.Image = "2.7.2", "openbao/openbao:2.7.2"
		require.NoError(t, live.Update(ctx, cluster))
		spec := workloadsvc.StatefulSetSpec{Name: sts.Name, Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: 3, Image: cluster.Spec.Image, RestartAt: ptr.To("")}
		prepare := func() *Manager {
			t.Helper()
			next := publishedCandidate(t, sts.DeepCopy())
			var err error
			next.TargetHash, err = workload.RollingTarget(ctx, logger, cluster, sts, spec, "fixture")
			require.NoError(t, err)
			manager := newManager().WithCandidate(next)
			_, err = manager.acquireUpgradeLock(ctx, logger, cluster)
			require.NoError(t, err)
			require.NoError(t, manager.acceptPreparation(ctx, cluster))
			spec.RollingTarget = next.TargetHash
			return manager
		}
		prepare()
		accepted := cluster.Status.RollingPreparation().DeepCopy()
		require.NoError(t, workload.EnsureStatefulSet(ctx, logger, cluster, "fixture", spec))
		require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(sts), sts))
		sts.Status.ObservedGeneration, sts.Status.UpdateRevision, sts.Status.UpdatedReplicas = sts.Generation, updatedRaftRevision, 0
		require.NoError(t, live.Status().Update(ctx, sts))
		spec.RestartAt = &cluster.Spec.Runtime.RestartAt
		manager := prepare()
		require.Equal(t, accepted, cluster.Status.RollingPreparation())
		require.NoError(t, workload.EnsureStatefulSet(ctx, logger, cluster, "fixture", spec))
		require.NoError(t, manager.startUpgradeExecutionIfNeeded(ctx, logger, cluster, ""))
		require.NotNil(t, cluster.Status.Upgrade)
		require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(sts), sts))
		require.Empty(t, portworkload.PublishedRestartAt(sts))
		require.EqualValues(t, 3, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	})
	t.Run("restore a frozen publication before starting", func(t *testing.T) {
		cluster, sts := publishRollingUpgrade(t, live, workload, "rolling-upgrade-growth", 1)
		key := client.ObjectKeyFromObject(sts)
		before := sts.DeepCopy()
		// A controller that predates both markers could leave the upgrade
		// frozen before it published the first checkpoint.
		delete(sts.Annotations, constants.AnnotationVoterTemplateVersion)
		delete(sts.Annotations, constants.AnnotationVoterRolloutTemplate)
		require.NoError(t, live.Update(ctx, sts))
		require.ErrorIs(t, newManager().startUpgradeExecutionIfNeeded(ctx, logger, cluster, ""), errPartitionRetry)
		require.Nil(t, cluster.Status.Upgrade)

		// Even a fully frozen upgrade must not accept a different template.
		changed := cluster.DeepCopy()
		changed.Spec.Probes = &api.ProbeConfig{Startup: &api.StartupProbeConfig{FailureThreshold: 61}}
		require.ErrorIs(t, publishAcceptedVoters(t, workload, changed), portworkload.ErrVoterTemplateRolloutPending)
		require.NoError(t, live.Get(ctx, key, sts))
		require.Empty(t, sts.Annotations[constants.AnnotationVoterRolloutTemplate])
		require.Equal(t, before.Spec, sts.Spec)
		require.ErrorIs(t, publishAcceptedVoters(t, workload, cluster), portworkload.ErrVoterTemplateRolloutPending)
		require.NoError(t, live.Get(ctx, key, sts))
		require.Equal(t, before.Spec, sts.Spec)
		require.Equal(t, before.Status.UpdateRevision, sts.Status.UpdateRevision)
		require.Equal(t, before.Annotations[constants.AnnotationVoterRolloutTemplate], sts.Annotations[constants.AnnotationVoterRolloutTemplate])
		require.NoError(t, publishAcceptedVoters(t, workload, cluster))
		require.NoError(t, newManager().startUpgradeExecutionIfNeeded(ctx, logger, cluster, ""))
		require.EqualValues(t, 3, cluster.Status.Upgrade.CurrentPartition)
	})

	t.Run("concurrent change after template comparison", func(t *testing.T) {
		cluster, sts := publishRollingUpgrade(t, live, workload, "rolling-marker-conflict", 3)
		delete(sts.Annotations, constants.AnnotationVoterRolloutTemplate)
		require.NoError(t, live.Update(ctx, sts))
		interleaved := interceptor.NewClient(live, interceptor.Funcs{
			Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
				if err := c.Apply(ctx, obj, opts...); err != nil {
					return err
				}
				if len((&client.ApplyOptions{}).ApplyOptions(opts).DryRun) > 0 {
					sts.Spec.Template.Spec.Containers[0].StartupProbe.FailureThreshold = 99
					return c.Update(ctx, sts)
				}
				return nil
			},
		})
		err := publishAcceptedVoters(t, workloadsvc.NewManager(interleaved, scheme, ""), cluster)
		require.True(t, apierrors.IsConflict(err), "expected a stale marker write to conflict, got %v", err)
		require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(sts), sts))
		require.Empty(t, sts.Annotations[constants.AnnotationVoterRolloutTemplate])
		require.EqualValues(t, 99, sts.Spec.Template.Spec.Containers[0].StartupProbe.FailureThreshold)
	})

	cluster, sts, stale := startPublishedRollingUpgrade(t, newManager(), workload)
	key := client.ObjectKeyFromObject(cluster)
	// A delayed start must not raise the partition after the first replacement.
	t.Run("stale start", func(t *testing.T) {
		require.ErrorIs(t, newManager().startUpgradeExecutionIfNeeded(ctx, logger, stale, ""), errPartitionRetry)
		require.Nil(t, stale.Status.Upgrade)
		require.NoError(t, live.Get(ctx, key, sts))
		require.EqualValues(t, 2, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	})

	// Pause and resume republish the same template under a later generation.
	beforeRefresh := sts.DeepCopy()
	cluster.Spec.Paused = true
	require.NoError(t, live.Update(ctx, cluster))
	cluster.Spec.Paused = false
	require.NoError(t, live.Update(ctx, cluster))
	require.NoError(t, publishAcceptedVoters(t, workload, cluster))
	require.NoError(t, live.Get(ctx, key, sts))
	require.Equal(t, beforeRefresh.Spec.Template, sts.Spec.Template)
	require.Equal(t, beforeRefresh.Status.UpdateRevision, sts.Status.UpdateRevision)
	require.Equal(t, strconv.FormatInt(cluster.Generation, 10), sts.Annotations[constants.AnnotationClusterGeneration])
	require.NotEqual(t, beforeRefresh.Annotations[constants.AnnotationClusterGeneration], sts.Annotations[constants.AnnotationClusterGeneration])
	accepted := sts.DeepCopy()
	execution := cluster.Status.Upgrade.ExecutionID
	require.NotEmpty(t, cluster.Status.Upgrade.ExecutionID)
	cluster.Spec.Probes = nil
	require.NoError(t, live.Update(ctx, cluster))
	require.NotEqual(t, accepted.Annotations[constants.AnnotationClusterGeneration], strconv.FormatInt(cluster.Generation, 10))

	t.Run("deferred edit with changed configuration", func(t *testing.T) {
		config := &corev1.ConfigMap{}
		configKey := client.ObjectKey{Namespace: cluster.Namespace, Name: resourceidentity.ConfigMapName(cluster)}
		require.NoError(t, live.Get(ctx, configKey, config))
		before := config.DeepCopy()
		source := "config-" + accepted.Spec.Template.Annotations[constants.AnnotationConfigHash] + ".hcl"
		require.Contains(t, config.Data, source)
		config.Data[source] = "unpublished"
		require.NoError(t, live.Update(ctx, config))
		t.Cleanup(func() {
			config.Data = before.Data
			require.NoError(t, live.Update(ctx, config))
		})
		target := &corev1.Pod{}
		targetKey := client.ObjectKey{Namespace: cluster.Namespace, Name: portworkload.StableVoterPodName(cluster, 1)}
		require.NoError(t, live.Get(ctx, targetKey, target))
		_, err := newManager().ensureTargetPodLeadershipTransferred(ctx, logger, cluster, accepted, target)
		require.ErrorIs(t, err, errPartitionRetry)
		require.ErrorIs(t, newManager().releaseUpgradeVoter(ctx, cluster, accepted, 1), errPartitionRetry)
		_, err = newManager().performPodByPodUpgrade(ctx, logger, cluster)
		require.ErrorIs(t, err, errPartitionRetry)
		require.NoError(t, live.Get(ctx, targetKey, &corev1.Pod{}))
	})

	// Resume after the default deadline. The published threshold still gives
	// these three voters an hour even though the pending edit removes it.
	observed := cluster.Status.Upgrade.DeepCopy()
	cluster.Status.Upgrade.StartedAt = ptr.To(metav1.NewTime(time.Now().Add(-12 * time.Minute)))
	require.NoError(t, newManager().patchUpgradeStatus(ctx, cluster, observed))
	require.Equal(t, time.Hour, rollingReadinessDeadline(cluster))
	require.NoError(t, markResumeUpgradeTimeout(cluster, "bao-1"))
	require.NoError(t, failUpgradeIfStartedTimeout(cluster, podHealthTimeout("voter rollout", cluster)))
	// Recreate the manager between samples. A repeated response cannot release a voter.
	for step, contact := range []string{"1ms", "1ms", refreshedRaftContact} {
		if step == 1 {
			// A Git edit arrives after one voter is running the accepted target.
			// Preserve the request and finish the active rollout on its original revision.
			cluster.Spec.Version, cluster.Spec.Image = "2.7.3", "openbao/openbao:2.7.3"
			require.NoError(t, live.Update(ctx, cluster))
		}
		require.NoError(t, live.Get(ctx, key, cluster))
		require.ErrorIs(t, publishAcceptedVoters(t, workload, cluster), portworkload.ErrVoterTemplateRolloutPending)
		_, err := workload.ReconcileVoterRollout(ctx, logger, cluster)
		require.NoError(t, err)
		require.NoError(t, live.Get(ctx, key, sts))
		require.EqualValues(t, 2, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
		for id, peer := range observer.state.Servers {
			peer.LastContact = contact
			observer.state.Servers[id] = peer
		}
		_, err = newManager().Reconcile(ctx, logger, cluster)
		require.NoError(t, err)
		require.NoError(t, live.Get(ctx, key, sts))
		require.NoError(t, live.Get(ctx, key, cluster))
		require.NotNil(t, cluster.Status.Upgrade)
		require.Equal(t, execution, cluster.Status.Upgrade.ExecutionID)
		if step > 0 {
			require.Equal(t, "2.7.3", cluster.Spec.Version)
			require.Equal(t, "2.7.2", cluster.Status.Upgrade.TargetVersion)
		}
		require.Equal(t, accepted.Spec.Template, sts.Spec.Template)
		require.Equal(t, accepted.Status.UpdateRevision, sts.Status.UpdateRevision)
		require.Equal(t, accepted.Annotations[constants.AnnotationClusterGeneration], sts.Annotations[constants.AnnotationClusterGeneration])
		require.Equal(t, []int32{2, 2, 1}[step], *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
		require.Equal(t, step+1, observer.observations)
	}
}

func publishAcceptedVoters(t *testing.T, workload *workloadsvc.Manager, cluster *api.OpenBaoCluster) error {
	t.Helper()
	return workload.EnsureStatefulSet(t.Context(), logr.Discard(), cluster, "fixture", workloadsvc.StatefulSetSpec{
		Name: portworkload.StableVoterStatefulSetName(cluster), Revision: portworkload.StableVoterRevision(cluster),
		Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: cluster.Spec.Replicas, Image: cluster.Spec.Image,
	})
}

func publishInitialVoters(
	t *testing.T, live client.Client, workload *workloadsvc.Manager, ns string, initial int32,
) (*api.OpenBaoCluster, *appsv1.StatefulSet) {
	t.Helper()
	return publishInitialVoterRevision(t, live, workload, ns, initial, "")
}

func publishInitialVoterRevision(
	t *testing.T, live client.Client, workload *workloadsvc.Manager, ns string, initial int32, revision string,
) (*api.OpenBaoCluster, *appsv1.StatefulSet) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, live.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}))
	require.NoError(t, live.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: ns}}))
	cluster := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: ns}, Spec: api.OpenBaoClusterSpec{
		Version: "2.7.1", Image: "openbao/openbao:2.7.1", Replicas: initial, Profile: api.ProfileDevelopment,
		ControllerJWTMode: api.ControllerJWTModeTarget, Storage: api.StorageConfig{Size: "10Gi"},
		InitContainer: &api.InitContainerConfig{Image: "openbao/openbao-init:latest"},
		TLS:           api.TLSConfig{Enabled: true, RotationPeriod: "720h"}, Upgrade: &api.UpgradeConfig{JWTAuthRole: "upgrade"},
	}}
	require.NoError(t, live.Create(ctx, cluster))
	for _, name := range []string{resourceidentity.TLSServerSecretName(cluster), cluster.Name + constants.SuffixTLSCA} {
		require.NoError(t, live.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Data: map[string][]byte{"ca.crt": []byte("test-ca")},
		}))
	}
	cluster.Status.Initialized, cluster.Status.CurrentVersion = true, cluster.Spec.Version
	if revision != "" {
		cluster.Status.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseIdle, BlueRevision: revision}
		cluster.Status.SetServingVoters(&api.VoterPoolIdentity{Revision: revision})
		cluster.Status.AcceptedUpgradeStrategy = api.UpdateStrategyRollingUpdate
	}
	require.NoError(t, live.Status().Update(ctx, cluster))
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: portworkload.StableVoterStatefulSetName(cluster)}
	var claims []metav1.PartialObjectMetadata
	for ordinal := range initial {
		claim := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "data-" + key.Name + "-" + strconv.Itoa(int(ordinal)), Namespace: ns, Annotations: map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)}},
			Spec:       corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(cluster.Spec.Storage.Size)}}},
		}
		require.NoError(t, live.Create(ctx, claim))
		claims = append(claims, metav1.PartialObjectMetadata{ObjectMeta: claim.ObjectMeta})
	}
	spec := workloadsvc.StatefulSetSpec{Name: key.Name, Revision: portworkload.StableVoterRevision(cluster), Replicas: initial, Image: cluster.Spec.Image}
	cluster.Status.EnsureInstallation().Voters = &api.InstalledPool{StatefulSetUID: "retired", Generation: 1, RequestGeneration: cluster.Generation, RecoveryID: spec.PoolRecoveryID(cluster, "fixture", "", claims)}
	require.NoError(t, live.Status().Update(ctx, cluster))
	require.NoError(t, publishAcceptedVoters(t, workload, cluster))
	sts := &appsv1.StatefulSet{}
	require.NoError(t, live.Get(ctx, key, sts))
	require.Equal(t, string(sts.UID), cluster.Status.Installation().Voters.StatefulSetUID)
	require.NoError(t, live.Status().Update(ctx, cluster))
	sts.Status = appsv1.StatefulSetStatus{
		ObservedGeneration: sts.Generation, CurrentRevision: oldRaftRevision, UpdateRevision: oldRaftRevision,
		Replicas: initial, ReadyReplicas: initial, CurrentReplicas: initial, UpdatedReplicas: initial,
	}
	require.NoError(t, live.Status().Update(ctx, sts))
	return cluster, sts
}

func publishRollingUpgrade(
	t *testing.T, live client.Client, workload *workloadsvc.Manager, ns string, initial int32,
) (*api.OpenBaoCluster, *appsv1.StatefulSet) {
	t.Helper()
	ctx := t.Context()
	cluster, sts := publishInitialVoters(t, live, workload, ns, initial)
	key := client.ObjectKeyFromObject(sts)
	cluster.Spec.Replicas = 3
	cluster.Spec.Version, cluster.Spec.Image = "2.7.2", "openbao/openbao:2.7.2"
	cluster.Spec.Probes = &api.ProbeConfig{Startup: &api.StartupProbeConfig{FailureThreshold: 180}}
	require.NoError(t, live.Update(ctx, cluster))
	require.NoError(t, publishAcceptedVoters(t, workload, cluster))
	require.NoError(t, live.Get(ctx, key, sts))
	require.Equal(t, strconv.FormatInt(cluster.Generation, 10), sts.Annotations[constants.AnnotationClusterGeneration])
	require.NotEmpty(t, sts.Annotations[constants.AnnotationVoterRolloutTemplate])
	require.EqualValues(t, 3, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	sts.Status.Replicas, sts.Status.ReadyReplicas, sts.Status.CurrentReplicas = 3, 3, 3
	sts.Status.ObservedGeneration, sts.Status.UpdateRevision, sts.Status.UpdatedReplicas = sts.Generation, updatedRaftRevision, 0
	require.NoError(t, live.Status().Update(ctx, sts))
	return cluster, sts
}

func startPublishedRollingUpgrade(
	t *testing.T, m *Manager, workload *workloadsvc.Manager,
) (*api.OpenBaoCluster, *appsv1.StatefulSet, *api.OpenBaoCluster) {
	t.Helper()
	ctx, live := t.Context(), m.client
	cluster, sts := publishRollingUpgrade(t, live, workload, "rolling-publication", 3)
	key := client.ObjectKeyFromObject(cluster)
	stale := cluster.DeepCopy()
	require.NoError(t, m.startUpgradeExecutionIfNeeded(ctx, logr.Discard(), cluster, ""))
	require.NotEmpty(t, cluster.Status.Upgrade.ExecutionID)
	require.NoError(t, live.Get(ctx, key, sts))
	// Model the first successful replacement before interleaving a new request.
	sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(int32(2))
	require.NoError(t, live.Update(ctx, sts))
	sts.Status.ObservedGeneration, sts.Status.CurrentReplicas, sts.Status.UpdatedReplicas = sts.Generation, 2, 1
	require.NoError(t, live.Status().Update(ctx, sts))
	observed := cluster.Status.Upgrade.DeepCopy()
	cluster.Status.Upgrade.CurrentPartition, cluster.Status.Upgrade.CompletedPods = 2, []int32{2}
	require.NoError(t, m.patchUpgradeStatus(ctx, cluster, observed))

	for ordinal := 0; ordinal < 3; ordinal++ {
		revision := oldRaftRevision
		if ordinal == 2 {
			revision = updatedRaftRevision
		}
		createRollingVoter(t, live, cluster, sts, ordinal, revision)
	}
	return cluster, sts, stale
}

func createRollingVoter(t *testing.T, live client.Client, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, ordinal int, revision string) {
	t.Helper()
	ctx := t.Context()
	pod := readyRollingTestPod(cluster, ordinal, ordinal == 0)
	pod.Name = sts.Name + "-" + strconv.Itoa(ordinal)
	pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
	pod.Labels[appsv1.StatefulSetRevisionLabel] = revision
	container := corev1.Container{Name: constants.ContainerBao, Image: "openbao/openbao:2.7.1"}
	if revision != oldRaftRevision {
		container.Image = cluster.Spec.Image
		container.StartupProbe = sts.Spec.Template.Spec.Containers[0].StartupProbe.DeepCopy()
	}
	pod.Spec.Containers = []corev1.Container{container}
	status := pod.Status
	require.NoError(t, live.Create(ctx, pod))
	pod.Status = status
	require.NoError(t, live.Status().Update(ctx, pod))
}

func completeRollingSnapshot(t *testing.T, live client.Client, job *batchv1.Job) {
	t.Helper()
	now := metav1.Now()
	start := ptr.Deref(job.Status.StartTime, now)
	job.Status = batchv1.JobStatus{Succeeded: 1, StartTime: &start, CompletionTime: &now, Conditions: []batchv1.JobCondition{
		{Type: batchv1.JobSuccessCriteriaMet, Status: corev1.ConditionTrue, LastTransitionTime: now},
		{Type: batchv1.JobComplete, Status: corev1.ConditionTrue, LastTransitionTime: now},
	}}
	require.NoError(t, live.Status().Update(t.Context(), job))
}

func testReaderTimeoutRetrySnapshot(t *testing.T, live client.WithWatch, partition int32) {
	t.Helper()
	ctx, logger := t.Context(), logr.Discard()
	_, _, _, observer := rollingRaftFixture(t, 3)
	workload := workloadsvc.NewManager(live, live.Scheme(), "").WithRaftMembershipReader(observer)
	newManager := func() *Manager {
		return newManagerWithClientFactory(live, live.Scheme(), backup.NewUpgradeStrategyRuntime(live, live.Scheme()), rollingTestClientFactory(), nil).
			WithVoterRolloutGuard(workload).WithAdminOpsStatusMutator(testAdminOpsMutator(live))
	}
	cluster, sts := publishRollingUpgrade(t, live, workload, "reader-timeout-"+strconv.Itoa(int(partition)), 3)
	key := client.ObjectKeyFromObject(cluster)
	cluster.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 1}
	require.NoError(t, live.Update(ctx, cluster))
	require.NoError(t, publishAcceptedVoters(t, workload, cluster))
	require.NoError(t, live.Get(ctx, key, sts))
	sts.Status.ObservedGeneration = sts.Generation
	require.NoError(t, live.Status().Update(ctx, sts))
	for i := range 3 {
		createRollingVoter(t, live, cluster, sts, i, oldRaftRevision)
	}
	manager := newManager()
	require.NoError(t, manager.startUpgradeExecutionIfNeeded(ctx, logger, cluster, ""))
	require.NoError(t, live.Get(ctx, key, cluster))
	cluster.Status.Upgrade.StartedAt = ptr.To(metav1.NewTime(time.Now().Add(-2 * time.Hour)))
	require.NoError(t, live.Status().Update(ctx, cluster))
	_, err := manager.Reconcile(ctx, logger, cluster)
	require.ErrorContains(t, err, "read replicas did not converge")
	require.NoError(t, live.Get(ctx, key, cluster))
	require.NotNil(t, cluster.Status.Upgrade.Failure)
	require.NoError(t, live.Get(ctx, key, sts))
	require.EqualValues(t, 3, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	if partition < 3 {
		// A concurrent partition release can land before the status update.
		sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(partition)
		require.NoError(t, live.Update(ctx, sts))
	}
	cluster.Spec.Image = "mirror.example/bao:2.7.2"
	cluster.Spec.Upgrade.PreUpgradeSnapshot = true
	cluster.Spec.Backup = newPreUpgradeSnapshotCluster().Spec.Backup
	cluster.Spec.Backup.Schedule = "0 0 * * *"
	cluster.Spec.Upgrade.Requests = &api.UpgradeRequestConfig{Retry: "corrected"}
	require.NoError(t, live.Update(ctx, cluster))
	require.NoError(t, publishAcceptedVoters(t, workload, cluster))
	require.NoError(t, live.Get(ctx, key, sts))
	require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
	require.Equal(t, cluster.Spec.Image, portworkload.OpenBaoContainerImage(&sts.Spec.Template.Spec))
	sts.Status.ObservedGeneration, sts.Status.UpdateRevision = sts.Generation, "corrected"
	require.NoError(t, live.Status().Update(ctx, sts))
	// A restarted controller can only use the persisted hold and live Pods.
	require.NoError(t, live.Get(ctx, key, cluster))
	manager = newManager()
	name, ready, err := manager.prepareRollingSnapshot(ctx, logger, cluster)
	require.NoError(t, err)
	require.Empty(t, name)
	require.Equal(t, partition < 3, ready)
	job := &batchv1.Job{}
	err = live.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: manager.backupJobName(cluster)}, job)
	if partition < 3 {
		require.True(t, apierrors.IsNotFound(err))
		return
	}
	require.NoError(t, err)
	require.ErrorIs(t, manager.prepareFailedUpgradeRetry(ctx, logger, cluster, "corrected"), errSnapshotPending)
	require.NoError(t, live.Get(ctx, key, cluster))
	require.NotNil(t, cluster.Status.RollingPreparation())
	require.Equal(t, string(job.UID), cluster.Status.RollingPreparation().SnapshotUID)
	require.NoError(t, live.Get(ctx, key, sts))
	require.Empty(t, sts.Annotations[constants.AnnotationVoterRetryReset])
	completeRollingSnapshot(t, live, job)
	name, ready, err = newManager().prepareRollingSnapshot(ctx, logger, cluster)
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, job.Name, name)
	failed := cluster.Status.Operations.Upgrade.Last.DeepCopy()
	require.Equal(t, api.UpgradeFailed, failed.Outcome)
	require.NoError(t, manager.recordResumedSnapshot(ctx, cluster, name))
	require.NoError(t, live.Get(ctx, key, cluster))
	require.Equal(t, name, cluster.Status.Upgrade.PreUpgradeSnapshotJobName)
	require.Equal(t, failed, cluster.Status.Operations.Upgrade.Last, "a late snapshot does not change the previous failure")
}

type lateRestart string

const (
	observedSnapshot lateRestart = "late-snapshot"
	optedOutSnapshot lateRestart = "opt-out"
	legacySnapshot   lateRestart = "late-snapshot-legacy"
	recordedSnapshot lateRestart = "newer-receipt"
)

func testLateSnapshotRestart(t *testing.T, live client.WithWatch, restart lateRestart) {
	ns, legacy := string(restart), restart == legacySnapshot
	adopted := restart == observedSnapshot || legacy
	t.Helper()
	ctx, logger := t.Context(), logr.Discard()
	_, _, _, observer := rollingRaftFixture(t, 3)
	workload := workloadsvc.NewManager(live, live.Scheme(), "").WithRaftMembershipReader(observer)
	newManager := func() *Manager {
		return newManagerWithClientFactory(live, live.Scheme(), backup.NewUpgradeStrategyRuntime(live, live.Scheme()), rollingTestClientFactory(), nil).
			WithVoterRolloutGuard(workload).WithAdminOpsStatusMutator(testAdminOpsMutator(live))
	}
	cluster, sts := publishRollingUpgrade(t, live, workload, ns, 3)
	for i := range 3 {
		createRollingVoter(t, live, cluster, sts, i, oldRaftRevision)
	}
	manager := newManager()
	require.NoError(t, manager.startUpgradeExecutionIfNeeded(ctx, logger, cluster, ""))
	key := client.ObjectKeyFromObject(cluster)
	require.NoError(t, live.Get(ctx, key, cluster))
	if legacy {
		require.NotNil(t, cluster.Status.Upgrade.StartedAt)
		cluster.Status.Upgrade.ExecutionID = ""
		cluster.Status.Upgrade.Inputs = nil
		require.NoError(t, live.Status().Update(ctx, cluster))
		require.NoError(t, live.Get(ctx, key, cluster))
		require.Empty(t, cluster.Status.Upgrade.ExecutionID)
	}
	prior := cluster.Generation
	cluster.Spec.Upgrade.PreUpgradeSnapshot = true
	cluster.Spec.Backup = newPreUpgradeSnapshotCluster().Spec.Backup
	cluster.Spec.Backup.Schedule = "0 0 * * *"
	require.NoError(t, live.Update(ctx, cluster))
	require.Equal(t, prior+1, cluster.Generation)
	oldName := "pre-upgrade-backup-" + cluster.Name + "-gen" + strconv.FormatInt(cluster.Generation, 10)
	require.NotEqual(t, oldName, manager.backupJobName(cluster))
	// Simulate the worker created by the previous controller without a reservation.
	job, err := manager.buildPreUpgradeBackupJob(ctx, cluster, oldName, "")
	require.NoError(t, err)
	require.NoError(t, live.Create(ctx, job))
	jobKey := client.ObjectKey{Namespace: cluster.Namespace, Name: oldName}
	require.NoError(t, live.Get(ctx, jobKey, job))
	uid := job.UID
	now := metav1.Now()
	job.Status = batchv1.JobStatus{StartTime: &now, Active: 1}
	require.NoError(t, live.Status().Update(ctx, job))

	if adopted {
		_, err = newManager().Reconcile(ctx, logger, cluster)
		require.NoError(t, err)
		require.NoError(t, live.Get(ctx, key, cluster))
		require.NotNil(t, cluster.Status.RollingPreparation())
		require.Equal(t, string(uid), cluster.Status.RollingPreparation().SnapshotUID)
	}
	if restart == recordedSnapshot {
		// A previous controller could record the latest successful Job while an older one was still draining.
		cluster.Spec.Backup.Schedule = "30 0 * * *"
		require.NoError(t, live.Update(ctx, cluster))
		nextName := manager.backupJobName(cluster)
		next, err := manager.buildPreUpgradeBackupJob(ctx, cluster, nextName, "")
		require.NoError(t, err)
		require.NoError(t, live.Create(ctx, next))
		completeRollingSnapshot(t, live, next)
		cluster.Status.Upgrade.PreUpgradeSnapshotJobName = nextName
		require.NoError(t, live.Status().Update(ctx, cluster))
		require.NoError(t, live.Get(ctx, key, cluster))
		require.Equal(t, nextName, cluster.Status.Upgrade.PreUpgradeSnapshotJobName)
	} else {
		cluster.Spec.Upgrade.PreUpgradeSnapshot = false
		require.NoError(t, live.Update(ctx, cluster))
	}
	require.NoError(t, publishAcceptedVoters(t, workload, cluster), "an active late snapshot must still permit reconciliation of the published revision")
	if !adopted {
		again := func(contact string) {
			t.Helper()
			for id, peer := range observer.state.Servers {
				peer.LastContact = contact
				observer.state.Servers[id] = peer
			}
			require.NoError(t, live.Get(ctx, key, cluster))
			_, err := newManager().Reconcile(ctx, logger, cluster)
			require.NoError(t, err)
			require.NoError(t, live.Get(ctx, key, cluster))
			require.NoError(t, live.Get(ctx, key, sts))
		}
		for _, contact := range []string{"1ms", refreshedRaftContact} {
			again(contact)
			require.EqualValues(t, 3, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
			require.NotNil(t, cluster.Status.OperationLock)
			require.NoError(t, live.Get(ctx, jobKey, job))
			require.Equal(t, uid, job.UID)
			require.Equal(t, ptr.To(int64(1)), job.Spec.ActiveDeadlineSeconds)
		}
		completeRollingSnapshot(t, live, job)
		again("1ms")
		again(refreshedRaftContact)
		require.EqualValues(t, 2, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
		return
	}
	for range 2 {
		name, ready, err := newManager().prepareRollingSnapshot(ctx, logger, cluster)
		require.NoError(t, err)
		require.Empty(t, name)
		require.False(t, ready)
		require.True(t, apierrors.IsNotFound(live.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: manager.backupJobName(cluster)}, &batchv1.Job{})))
	}
	require.NoError(t, live.Get(ctx, jobKey, job))
	require.Equal(t, uid, job.UID)
	require.Equal(t, resumedSnapshotPrefix(cluster, cluster.Status.Upgrade)+strconv.FormatInt(prior+1, 10), job.Annotations[constants.AnnotationSnapshotTransition])
	if !legacy {
		now = metav1.Now()
		job.Status = batchv1.JobStatus{StartTime: job.Status.StartTime, Failed: 1, Conditions: []batchv1.JobCondition{
			{Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue, LastTransitionTime: now},
			{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, LastTransitionTime: now},
		}}
		require.NoError(t, live.Status().Update(ctx, job))
		_, err = newManager().Reconcile(ctx, logger, cluster)
		require.ErrorContains(t, err, "failed")
		require.NoError(t, live.Get(ctx, key, cluster))
		require.Nil(t, cluster.Status.Upgrade.Failure)
		cluster.Spec.Upgrade.Requests = &api.UpgradeRequestConfig{Retry: "storage-repaired"}
		require.NoError(t, live.Update(ctx, cluster))
		_, err = newManager().Reconcile(ctx, logger, cluster)
		require.NoError(t, err)
		require.NoError(t, live.Get(ctx, key, cluster))
		p := cluster.Status.RollingPreparation()
		require.NotNil(t, p)
		require.NotEqual(t, oldName, p.SnapshotJob)
		require.Equal(t, "storage-repaired", p.SnapshotRetry)
		oldName = p.SnapshotJob
		jobKey.Name = oldName
		require.NoError(t, live.Get(ctx, jobKey, job))
		require.NotEqual(t, uid, job.UID)
		require.Equal(t, string(job.UID), p.SnapshotUID)
	}
	completeRollingSnapshot(t, live, job)
	name, ready, err := newManager().prepareRollingSnapshot(ctx, logger, cluster)
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, oldName, name)
	require.NoError(t, newManager().recordResumedSnapshot(ctx, cluster, name))
	require.NoError(t, live.Get(ctx, key, cluster))
	require.Equal(t, oldName, cluster.Status.Upgrade.PreUpgradeSnapshotJobName)
	require.Nil(t, cluster.Status.RollingPreparation())
	require.NoError(t, live.Get(ctx, key, sts))
	require.EqualValues(t, 3, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	require.NoError(t, newManager().ScheduleSnapshotCleanup(ctx, cluster))
	require.NoError(t, live.Get(ctx, jobKey, job))
	require.NotNil(t, job.Spec.TTLSecondsAfterFinished)
}

// These restart cases begin with the target already published under a
// full partition. Reassess it before each pass that can start a snapshot.
func assessedPublication(t *testing.T, live client.Client, workload *workloadsvc.Manager, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) *portworkload.UpgradeCandidate {
	t.Helper()
	if cluster.Status.Upgrade != nil {
		return nil
	}
	require.NoError(t, live.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	spec := workloadsvc.StatefulSetSpec{Replicas: cluster.Spec.Replicas, Image: cluster.Spec.Image}
	plan, err := workload.AssessVoters(t.Context(), cluster, sts, spec)
	require.NoError(t, err)
	require.True(t, plan.Upgrade(), "expected the published target to need an upgrade, got %+v", plan)
	require.Equal(t, *sts.Spec.Replicas, plan.Replicas)
	spec.Name = portworkload.StableVoterStatefulSetName(cluster)
	spec.Revision = portworkload.StableVoterRevision(cluster)
	spec.Pool = constants.LabelValueOpenBaoWorkloadPoolVoter
	next := publishedCandidate(t, sts.DeepCopy())
	next.TargetHash, err = workload.RollingTarget(t.Context(), logr.Discard(), cluster, sts, spec, "fixture")
	require.NoError(t, err)
	return next
}

func testRollingSnapshotGeneration(t *testing.T, live client.WithWatch) {
	t.Helper()
	ctx := t.Context()
	_, _, _, observer := rollingRaftFixture(t, 3)
	workload := workloadsvc.NewManager(live, live.Scheme(), "").WithRaftMembershipReader(observer)
	cluster, sts := publishRollingUpgrade(t, live, workload, "rolling-snapshot-generation", 3)
	for i := range 3 {
		createRollingVoter(t, live, cluster, sts, i, oldRaftRevision)
	}
	cluster.Spec.Upgrade.PreUpgradeSnapshot = true
	cluster.Spec.Backup = newPreUpgradeSnapshotCluster().Spec.Backup
	cluster.Spec.Backup.Schedule = "0 0 * * *"
	key := client.ObjectKeyFromObject(cluster)
	reconcile := func() {
		t.Helper()
		runtime := backup.NewUpgradeStrategyRuntime(live, live.Scheme())
		manager := newManagerWithClientFactory(live, live.Scheme(), runtime, rollingTestClientFactory(), nil).
			WithVoterRolloutGuard(workload).WithAdminOpsStatusMutator(testAdminOpsMutator(live))
		result, err := manager.WithCandidate(assessedPublication(t, live, workload, cluster, sts)).Reconcile(ctx, logr.Discard(), cluster)
		require.NoError(t, err)
		require.Equal(t, constants.RequeueShort, result.RequeueAfter)
		require.NoError(t, live.Get(ctx, key, cluster))
		require.NoError(t, live.Get(ctx, key, sts))
	}
	updateAndWaitForSnapshot := func() *batchv1.Job {
		t.Helper()
		require.NoError(t, live.Update(ctx, cluster))
		require.NoError(t, publishAcceptedVoters(t, workload, cluster))
		reconcile()
		require.Nil(t, cluster.Status.Upgrade)
		require.EqualValues(t, 3, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
		job := &batchv1.Job{}
		accepted := cluster.Status.RollingPreparation()
		require.NotNil(t, accepted)
		require.Equal(t, string(sts.UID), accepted.PoolUID)
		require.NoError(t, live.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: accepted.SnapshotJob}, job))
		require.Equal(t, string(job.UID), accepted.SnapshotUID)
		require.Nil(t, job.Spec.ActiveDeadlineSeconds)
		return job
	}

	first := updateAndWaitForSnapshot()
	now := metav1.Now()
	first.Status = batchv1.JobStatus{Active: 1, StartTime: &now}
	require.NoError(t, live.Status().Update(ctx, first))

	// A label changes the resource version but leaves the snapshot request intact.
	cluster.Labels = map[string]string{"team": "platform"}
	same := updateAndWaitForSnapshot()
	require.Equal(t, first.UID, same.UID)

	cluster.Spec.Backup.Schedule = "0 1 * * *"
	schedule := updateAndWaitForSnapshot()
	require.Equal(t, first.UID, schedule.UID)
	original := cluster.Spec.Backup.Target.Bucket

	cluster.Spec.Backup.Target.Bucket = "replacement"
	require.NoError(t, live.Update(ctx, cluster))
	require.NoError(t, publishAcceptedVoters(t, workload, cluster))
	reconcile()
	require.Nil(t, cluster.Status.Upgrade)
	require.Equal(t, first.Name, cluster.Status.RollingPreparation().SnapshotJob, "wait for the old worker to settle")
	require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(first), first))
	require.Equal(t, ptr.To(int64(1)), first.Spec.ActiveDeadlineSeconds)

	// A restart or a return to the original destination cannot revive a
	// cancelled Job. Keep its identity until the worker has stopped.
	require.Nil(t, first.Spec.TTLSecondsAfterFinished)
	cluster.Spec.Backup.Target.Bucket = original
	require.NoError(t, live.Update(ctx, cluster))
	require.NoError(t, publishAcceptedVoters(t, workload, cluster))
	reconcile()
	require.Nil(t, cluster.Status.Upgrade)
	require.Equal(t, first.Name, cluster.Status.RollingPreparation().SnapshotJob)
	// The old worker can report success before Kubernetes enforces the deadline.
	completeRollingSnapshot(t, live, first)
	reconcile()
	require.Nil(t, cluster.Status.Upgrade)
	current := &batchv1.Job{}
	next := cluster.Status.RollingPreparation()
	require.NotNil(t, next)
	require.NotEqual(t, first.Name, next.SnapshotJob)
	require.NoError(t, live.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: next.SnapshotJob}, current))
	require.Equal(t, string(current.UID), next.SnapshotUID)
	require.EqualValues(t, 3, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	completeRollingSnapshot(t, live, current)
	reconcile()
	require.True(t, upgrade.RollingPublicationBound(cluster.Status.Upgrade))
	require.Nil(t, cluster.Status.RollingPreparation())
	require.Equal(t, current.Name, cluster.Status.Upgrade.PreUpgradeSnapshotJobName)
}

func testPrefixUpgradeAfterSnapshot(t *testing.T, live client.WithWatch) {
	t.Helper()
	ctx, logger := t.Context(), logr.Discard()
	_, _, _, observer := rollingRaftFixture(t, 3)
	workload := workloadsvc.NewManager(live, live.Scheme(), "").WithRaftMembershipReader(observer)
	cluster, sts := publishInitialVoters(t, live, workload, "rolling-prefix", 3)
	prior := managedRollingJob(&batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name:      snapshotJobPrefix(cluster) + strconv.FormatInt(cluster.Generation, 10),
		Namespace: cluster.Namespace, Labels: snapshotLabels(cluster),
	}}, cluster)
	// Earlier controllers set the TTL on creation. It only starts after termination.
	prior.Spec.TTLSecondsAfterFinished = ptr.To(int32(600))
	prior.Spec.Template.Spec = corev1.PodSpec{
		RestartPolicy: corev1.RestartPolicyNever,
		Containers:    []corev1.Container{{Name: "snapshot", Image: "test-image:latest"}},
	}
	require.NoError(t, live.Create(ctx, prior))
	key := client.ObjectKeyFromObject(sts)
	for i := range 3 {
		createRollingVoter(t, live, cluster, sts, i, oldRaftRevision)
	}
	cluster.Spec.Version = "v" + cluster.Status.CurrentVersion
	cluster.Spec.Image = "openbao/openbao:" + cluster.Spec.Version
	cluster.Spec.Upgrade.PreUpgradeSnapshot = true
	cluster.Spec.Backup = newPreUpgradeSnapshotCluster().Spec.Backup
	cluster.Spec.Backup.Schedule = "0 0 * * *"
	require.NoError(t, live.Update(ctx, cluster))
	require.NoError(t, publishAcceptedVoters(t, workload, cluster))
	require.NoError(t, live.Get(ctx, key, sts))
	sts.Status.ObservedGeneration, sts.Status.UpdateRevision, sts.Status.UpdatedReplicas = sts.Generation, updatedRaftRevision, 0
	require.NoError(t, live.Status().Update(ctx, sts))

	// Recreate the manager between passes. Only the stored publication and
	// the result of the snapshot Job survive a restart.
	attempt := func(c client.WithWatch) error {
		t.Helper()
		require.NoError(t, live.Get(ctx, key, cluster))
		manager := newManagerWithClientFactory(c, live.Scheme(), backup.NewUpgradeStrategyRuntime(live, live.Scheme()), rollingTestClientFactory(), nil).
			WithVoterRolloutGuard(workload).WithAdminOpsStatusMutator(testAdminOpsMutator(live))
		_, err := manager.WithCandidate(assessedPublication(t, live, workload, cluster, sts)).Reconcile(ctx, logger, cluster)
		require.NoError(t, live.Get(ctx, key, sts))
		require.NoError(t, live.Get(ctx, key, cluster))
		return err
	}
	reconcile := func(c client.WithWatch) {
		t.Helper()
		require.NoError(t, attempt(c))
	}
	// A failed deadline patch must not release the lock. After the patch
	// succeeds, wait for the worker to stop before starting a replacement.
	conflict := false
	reconcile(interceptor.NewClient(live, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if obj.GetUID() != prior.UID {
				return c.Patch(ctx, obj, patch, opts...)
			}
			prior.Annotations["test"] = "concurrent edit"
			require.NoError(t, live.Update(ctx, prior))
			err := c.Patch(ctx, obj, patch, opts...)
			conflict = apierrors.IsConflict(err)
			return err
		},
	}))
	require.True(t, conflict)
	jobs := &batchv1.JobList{}
	require.NoError(t, live.List(ctx, jobs, client.InNamespace(cluster.Namespace)))
	require.Len(t, jobs.Items, 1)
	require.NotNil(t, cluster.Status.OperationLock)
	require.Nil(t, cluster.Status.Upgrade)
	reconcile(live)
	require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(prior), prior))
	require.Equal(t, ptr.To(int64(1)), prior.Spec.ActiveDeadlineSeconds)
	require.NoError(t, live.List(ctx, jobs, client.InNamespace(cluster.Namespace)))
	require.Len(t, jobs.Items, 1, "the deadline is a request, not a terminal result")
	require.EqualValues(t, 3, portworkload.VoterPartition(sts))
	completeRollingSnapshot(t, live, prior)
	reconcile(live)
	require.NoError(t, live.List(ctx, jobs, client.InNamespace(cluster.Namespace)))
	require.Len(t, jobs.Items, 2, "a terminal worker from an earlier request cannot authorize this publication")
	job := &batchv1.Job{}
	name := snapshotJobPrefix(cluster) + strconv.FormatInt(cluster.Generation, 10)
	require.NoError(t, live.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: name}, job))
	require.Nil(t, job.Spec.TTLSecondsAfterFinished)
	require.Nil(t, cluster.Status.Upgrade)
	require.EqualValues(t, 3, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	require.NotNil(t, cluster.Status.Operations)
	require.NotNil(t, cluster.Status.Operations.Upgrade)
	snapshot := cluster.Status.Operations.Upgrade.Active.DeepCopy()
	require.NotNil(t, snapshot)
	require.Equal(t, api.UpgradeStageTakingSnapshot, snapshot.Stage)
	require.Equal(t, cluster.Status.RollingPreparation().Attempt, snapshot.ExecutionID)
	require.Nil(t, snapshot.StartedAt)
	_, err := workload.ReconcileVoterRollout(ctx, logger, cluster)
	require.NoError(t, err)
	require.NoError(t, live.Get(ctx, key, sts))
	require.EqualValues(t, 3, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)

	completeRollingSnapshot(t, live, job)
	reconcile(live)
	require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(prior), prior))
	require.Equal(t, ptr.To(int32(600)), prior.Spec.TTLSecondsAfterFinished)
	require.Equal(t, ptr.To(int64(1)), prior.Spec.ActiveDeadlineSeconds)
	require.Equal(t, "concurrent edit", prior.Annotations["test"])
	require.True(t, upgrade.RollingPublicationBound(cluster.Status.Upgrade))
	require.Equal(t, job.Name, cluster.Status.Upgrade.PreUpgradeSnapshotJobName)
	rollout := cluster.Status.Operations.Upgrade.Active.DeepCopy()
	require.NotNil(t, rollout)
	require.Equal(t, snapshot.ExecutionID, rollout.ExecutionID)
	require.NotEqual(t, cluster.Status.Upgrade.ExecutionID, rollout.ExecutionID)
	require.NotNil(t, rollout.StartedAt)
	require.Equal(t, api.UpgradeStageUpdatingVoters, rollout.Stage)
	require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(job), job))
	require.NotNil(t, job.Spec.TTLSecondsAfterFinished)
	require.EqualValues(t, 3, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	// Simulate a checkpoint saved without the receipt before the first
	// partition change. Time spent waiting for the new CRD does not count
	// against the first Pod's readiness deadline.
	old := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	cluster.Status.Upgrade.StartedAt = &old
	cluster.Status.Upgrade.PreUpgradeSnapshotJobName = ""
	require.NoError(t, live.Status().Update(ctx, cluster))
	sts.Status.ReadyReplicas = 1
	require.NoError(t, live.Status().Update(ctx, sts))
	blocked := attempt(live)
	require.ErrorContains(t, blocked, "quorum-ready replicas")
	require.True(t, operatorerrors.IsTransientClusterState(blocked), "%v", blocked)
	require.Nil(t, cluster.Status.Upgrade.Failure)
	require.Empty(t, cluster.Status.Upgrade.PreUpgradeSnapshotJobName)
	require.True(t, cluster.Status.Upgrade.StartedAt.Equal(&old))
	require.EqualValues(t, 3, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	sts.Status.ReadyReplicas = 3
	require.NoError(t, live.Status().Update(ctx, sts))
	reconcile(live)
	require.Equal(t, job.Name, cluster.Status.Upgrade.PreUpgradeSnapshotJobName)
	require.True(t, cluster.Status.Upgrade.StartedAt.After(old.Time))
	require.EqualValues(t, 3, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	for id, peer := range observer.state.Servers {
		peer.LastContact = refreshedRaftContact
		observer.state.Servers[id] = peer
	}
	reconcile(live)
	require.EqualValues(t, 2, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)

	// Simulate Job expiry and restart the manager after releasing one voter.
	// This execution has already satisfied the pre-upgrade snapshot requirement.
	require.Equal(t, job.Name, cluster.Status.Upgrade.PreUpgradeSnapshotJobName)
	require.NoError(t, live.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)))
	require.True(t, apierrors.IsNotFound(live.Get(ctx, client.ObjectKeyFromObject(job), &batchv1.Job{})), "snapshot Job must be gone before resume")
	reconcile(live)
	err = live.Get(ctx, client.ObjectKeyFromObject(job), &batchv1.Job{})
	require.True(t, apierrors.IsNotFound(err), "the active upgrade recreated its successful snapshot Job: %v", err)
	require.Equal(t, rollout, cluster.Status.Operations.Upgrade.Active, "resuming after Job expiry preserves the public attempt")
}

func testPinnedLegacyVoterSnapshot(t *testing.T, live client.WithWatch) {
	t.Helper()
	for _, tc := range []struct {
		name                                     string
		voters                                   int32
		interrupt, addReader, retained, withdraw bool
		revision                                 string
	}{
		{name: "single", voters: 1},
		{name: "multi", voters: 3},
		{name: "lock", voters: 3, interrupt: true},
		{name: "retained", voters: 3, interrupt: true, retained: true},
		{name: "promoted", voters: 3, interrupt: true, retained: true, revision: "blue"},
		{name: "withdraw", voters: 3, interrupt: true, retained: true, withdraw: true},
		{name: "readers", voters: 3, addReader: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, logger := t.Context(), logr.Discard()
			_, _, _, observer := rollingRaftFixture(t, 3)
			workload := workloadsvc.NewManager(live, live.Scheme(), "").WithRaftMembershipReader(observer)
			initial := tc.voters
			if tc.retained && tc.revision == "" {
				initial = 1
			}
			cluster, sts := publishInitialVoterRevision(t, live, workload, "rolling-legacy-pin-"+tc.name, initial, tc.revision)
			key := client.ObjectKeyFromObject(sts)
			original := "openbao/openbao@sha256:" + strings.Repeat("a", 64)
			target := "openbao/openbao@sha256:" + strings.Repeat("b", 64)

			publishLegacyVoterDigest(t, live, cluster, sts, original)
			if tc.retained {
				if tc.revision == "" {
					cluster.Status.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseIdle}
					cluster.Status.AcceptedUpgradeStrategy = api.UpdateStrategyRollingUpdate
					cluster.Status.SetServingVoters(&api.VoterPoolIdentity{})
					require.NoError(t, live.Status().Update(ctx, cluster))
				}
				// A compatible controller leaves the fingerprint of the deferred template
				// when it switches an installed voter pool to RollingUpdate.
				if tc.revision != "" {
					fingerprint, err := portworkload.TemplateFingerprint(&sts.Spec.Template)
					require.NoError(t, err)
					sts.Annotations[constants.AnnotationVoterRolloutTemplate] = portworkload.DeferredVoterTemplatePrefix + fingerprint
				}
				sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(initial)
				require.NoError(t, live.Update(ctx, sts))
				sts.Status.ObservedGeneration, sts.Status.UpdateRevision, sts.Status.UpdatedReplicas = sts.Generation, "promoted", 0
				require.NoError(t, live.Status().Update(ctx, sts))
				cluster.Spec.Replicas = tc.voters
			}
			cluster.Spec.Image = ""
			cluster.Spec.Upgrade.PreUpgradeSnapshot = true
			cluster.Spec.Backup = newPreUpgradeSnapshotCluster().Spec.Backup
			cluster.Spec.Backup.Schedule = "0 0 * * *"
			require.NoError(t, live.Update(ctx, cluster))
			spec := workloadsvc.StatefulSetSpec{
				Name: sts.Name, Revision: tc.revision, Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: tc.voters, Image: target,
			}
			if tc.interrupt {
				writer := losePartitionResponse(live, sts)
				first := workloadsvc.NewManager(writer, live.Scheme(), "")
				require.ErrorIs(t, first.EnsureStatefulSet(ctx, logger, cluster, "fixture", spec), context.Canceled)
				require.NoError(t, live.Get(ctx, key, sts))
				require.Equal(t, !tc.retained, portworkload.HasVoterPrefixHold(sts))
				require.Equal(t, original, portworkload.OpenBaoContainerImage(&sts.Spec.Template.Spec))
				require.Equal(t, tc.voters, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
				require.Equal(t, initial, *sts.Spec.Replicas)
				require.Equal(t, original, sts.Annotations[constants.AnnotationVoterDigestSource])
			} else {
				require.NoError(t, workload.EnsureStatefulSet(ctx, logger, cluster, "fixture", spec))
				require.NoError(t, live.Get(ctx, key, sts))
				require.Equal(t, original, sts.Annotations[constants.AnnotationVoterDigestSource])
				sts.Status.UpdateRevision, sts.Status.UpdatedReplicas = updatedRaftRevision, 0
			}
			sts.Status.ObservedGeneration = sts.Generation
			require.NoError(t, live.Status().Update(ctx, sts))

			if tc.withdraw {
				cluster.Spec.Image = original
				require.NoError(t, live.Update(ctx, cluster))
				writer := conflictDigestCleanup(t, live, sts)
				first := workloadsvc.NewManager(writer, live.Scheme(), "").WithRaftMembershipReader(observer)
				require.True(t, apierrors.IsConflict(publishAcceptedVoters(t, first, cluster)))
				require.NoError(t, live.Get(ctx, key, sts))
				require.Equal(t, original, sts.Annotations[constants.AnnotationVoterDigestSource])
				require.NoError(t, publishAcceptedVoters(t, workload, cluster))
				require.NoError(t, live.Get(ctx, key, sts))
				require.Equal(t, tc.voters, *sts.Spec.Replicas, "growth resumes after cleanup")
				require.Equal(t, original, portworkload.OpenBaoContainerImage(&sts.Spec.Template.Spec))
				require.Equal(t, initial, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
				require.False(t, portworkload.HasVoterPrefixHold(sts))
				require.NotContains(t, sts.Annotations, constants.AnnotationVoterDigestSource)
				return
			}

			// Pin the target before AdminOps has recorded the upgrade.
			cluster.Spec.Image = target
			if tc.revision != "" {
				// A second template edit must stay behind the snapshot.
				cluster.Spec.Probes = &api.ProbeConfig{Startup: &api.StartupProbeConfig{FailureThreshold: 179}}
			}
			if tc.addReader {
				cluster.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 1}
			}
			require.NoError(t, live.Update(ctx, cluster))
			if tc.addReader {
				plan, err := workload.AssessVoters(ctx, cluster, sts, spec)
				require.NoError(t, err)
				require.True(t, plan.RefreshOnly(), "refresh the voter generation before creating readers")
			}
			require.NoError(t, publishAcceptedVoters(t, workload, cluster))
			require.NoError(t, live.Get(ctx, key, sts))
			require.Equal(t, appsv1.RollingUpdateStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
			require.Empty(t, sts.Annotations[constants.AnnotationVoterTemplateRepair])
			require.Equal(t, target, portworkload.OpenBaoContainerImage(&sts.Spec.Template.Spec))
			require.Equal(t, original, sts.Annotations[constants.AnnotationVoterDigestSource])
			require.Equal(t, strconv.FormatInt(cluster.Generation, 10), sts.Annotations[constants.AnnotationClusterGeneration])
			require.Equal(t, tc.voters, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
			if tc.retained {
				require.False(t, portworkload.HasVoterPrefixHold(sts))
				require.Equal(t, tc.voters, *sts.Spec.Replicas)
				createLegacyVoters(t, live, cluster, sts, original, initial)
				sts.Status.Replicas, sts.Status.ReadyReplicas, sts.Status.CurrentReplicas = tc.voters, tc.voters, tc.voters
			}
			sts.Status.ObservedGeneration, sts.Status.UpdateRevision, sts.Status.UpdatedReplicas = sts.Generation, updatedRaftRevision, 0
			require.NoError(t, live.Status().Update(ctx, sts))
			if tc.addReader {
				// The next pass must let the reader pool start. The resolved
				// image identifies a return to the original digest.
				plan, err := workload.AssessVoters(ctx, cluster, sts, spec)
				require.NoError(t, err)
				require.False(t, plan.RefreshOnly())
				spec.Image = original
				plan, err = workload.AssessVoters(ctx, cluster, sts, spec)
				require.NoError(t, err)
				require.True(t, plan.RefreshOnly())
				return
			}
			stale := cluster.DeepCopy()
			require.Nil(t, stale.Status.Upgrade)
			manager := confirmPinnedSnapshot(t, live, workload, cluster, sts)
			if tc.voters > 1 {
				require.True(t, upgrade.RollingPublicationBound(cluster.Status.Upgrade))
				for _, partition := range []int32{tc.voters, tc.voters - 1, 0} {
					if partition != tc.voters {
						sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(partition)
						require.NoError(t, live.Update(ctx, sts))
						sts.Status.ObservedGeneration, sts.Status.CurrentReplicas, sts.Status.UpdatedReplicas = sts.Generation, partition, tc.voters-partition
						require.NoError(t, live.Status().Update(ctx, sts))
						// Replay the Workload pass that read the cluster before
						// AdminOps bound the publication and lowered the partition.
						require.Equal(t, stale.Generation, cluster.Generation)
						require.NoError(t, publishAcceptedVoters(t, workload, stale))
						require.NoError(t, live.Get(ctx, key, sts))
						require.Equal(t, original, sts.Annotations[constants.AnnotationVoterDigestSource], "a stale status must preserve the bound digest")
						require.True(t, manager.executionTemplateObserved(sts, cluster))
					}
					require.NoError(t, publishAcceptedVoters(t, workload, cluster))
					require.NoError(t, live.Get(ctx, key, sts))
					require.Equal(t, partition, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
					require.Equal(t, original, sts.Annotations[constants.AnnotationVoterDigestSource])
					require.True(t, manager.executionTemplateObserved(sts, cluster))
				}

				// Once AdminOps retires the checkpoint, a fresh pass must
				// release the source so it cannot authorize a future upgrade.
				cluster.Status.Upgrade = nil
				require.NoError(t, live.Status().Update(ctx, cluster))
				require.NoError(t, publishAcceptedVoters(t, workload, cluster))
				require.NoError(t, live.Get(ctx, key, sts))
				require.NotContains(t, sts.Annotations, constants.AnnotationVoterDigestSource)
			}
		})
	}
}

func publishLegacyVoterDigest(t *testing.T, live client.Client, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, original string) {
	t.Helper()
	ctx := t.Context()
	// The previous controller recorded the digest but not the original tag.
	delete(sts.Annotations, constants.AnnotationVoterTemplateVersion)
	sts.Annotations[constants.AnnotationResolvedMainImage] = original
	sts.Spec.Template.Spec.Containers[0].Image = original
	require.NoError(t, live.Update(ctx, sts))
	sts.Status.ObservedGeneration = sts.Generation
	require.NoError(t, live.Status().Update(ctx, sts))
	createLegacyVoters(t, live, cluster, sts, original, 0)
}

func createLegacyVoters(t *testing.T, live client.Client, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, image string, start int32) {
	t.Helper()
	ctx := t.Context()
	for ordinal := int(start); ordinal < int(cluster.Spec.Replicas); ordinal++ {
		createRollingVoter(t, live, cluster, sts, ordinal, oldRaftRevision)
		pod := &corev1.Pod{}
		name := sts.Name + "-" + strconv.Itoa(ordinal)
		require.NoError(t, live.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: name}, pod))
		pod.Spec.Containers[0].Image = image
		require.NoError(t, live.Update(ctx, pod))
	}
}

// Race the cleanup after the template commits. The retry must observe the
// new resource version and preserve the retained partition.
func conflictDigestCleanup(t *testing.T, live client.WithWatch, sts *appsv1.StatefulSet) client.WithWatch {
	t.Helper()
	return interceptor.NewClient(live, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if obj.GetUID() == sts.UID && obj.GetAnnotations()[constants.AnnotationVoterDigestSource] == "" {
				current := &appsv1.StatefulSet{}
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sts), current))
				require.Equal(t, *sts.Spec.Replicas, *current.Spec.Replicas, "cleanup precedes growth")
				current.Status.ObservedGeneration = current.Generation
				require.NoError(t, c.Status().Update(ctx, current))
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
}

// Commit the partition but lose the response before the template write.
func losePartitionResponse(live client.WithWatch, sts *appsv1.StatefulSet) client.WithWatch {
	return interceptor.NewClient(live, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if err := c.Patch(ctx, obj, patch, opts...); err != nil {
				return err
			}
			if obj.GetUID() == sts.UID {
				return context.Canceled
			}
			return nil
		},
	})
}

func confirmPinnedSnapshot(
	t *testing.T, live client.WithWatch, workload *workloadsvc.Manager, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet,
) *Manager {
	t.Helper()
	ctx, logger := t.Context(), logr.Discard()
	key := client.ObjectKeyFromObject(sts)
	manager := newManagerWithClientFactory(live, live.Scheme(), backup.NewUpgradeStrategyRuntime(live, live.Scheme()), rollingTestClientFactory(), nil).
		WithVoterRolloutGuard(workload).WithAdminOpsStatusMutator(testAdminOpsMutator(live))
	_, err := manager.WithCandidate(assessedPublication(t, live, workload, cluster, sts)).Reconcile(ctx, logger, cluster)
	require.NoError(t, err)
	require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	require.Nil(t, cluster.Status.Upgrade)
	require.NoError(t, live.Get(ctx, key, sts))
	require.Equal(t, cluster.Spec.Replicas, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	job := &batchv1.Job{}
	require.NoError(t, live.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: manager.backupJobName(cluster)}, job))
	completeRollingSnapshot(t, live, job)
	_, err = manager.WithCandidate(assessedPublication(t, live, workload, cluster, sts)).Reconcile(ctx, logger, cluster)
	require.NoError(t, err)
	require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	require.NotNil(t, cluster.Status.Upgrade)
	require.Equal(t, job.Name, cluster.Status.Upgrade.PreUpgradeSnapshotJobName)
	return manager
}
