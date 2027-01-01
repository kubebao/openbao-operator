//go:build integration

package rolling

import (
	"context"
	"errors"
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
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/workload"
)

func TestAuthorizationAcrossPublicationRestart(t *testing.T) {
	live := newRollingTestAPI(t)
	ctx, logger := t.Context(), logr.Discard()
	w := workload.NewManager(live, live.Scheme(), "")
	c, voters := publishInitialVoters(t, live, w, "reader-first", 1)
	require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, voters.Spec.UpdateStrategy.Type)
	createRollingVoter(t, live, c, voters, 0, oldRaftRevision)
	c.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 1}
	require.NoError(t, live.Update(ctx, c))
	readerSpec := workload.StatefulSetSpec{Name: resourceidentity.ReadReplicaStatefulSetName(c), Pool: constants.LabelValueOpenBaoWorkloadPoolReadReplica, Replicas: 1, DisableSelfInit: true, Image: c.Spec.Image, InitContainerImage: c.Spec.InitContainer.Image}
	require.NoError(t, w.EnsureStatefulSet(ctx, logger, c, "reader", readerSpec))
	readerKey := client.ObjectKey{Namespace: c.Namespace, Name: readerSpec.Name}
	readers := &appsv1.StatefulSet{}
	read := func() {
		t.Helper()
		require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(c), c))
		require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(voters), voters))
		require.NoError(t, live.Get(ctx, readerKey, readers))
	}
	read()
	require.Equal(t, appsv1.RollingUpdateStatefulSetStrategyType, readers.Spec.UpdateStrategy.Type)
	c.Spec.Backup = newPreUpgradeSnapshotCluster().Spec.Backup
	c.Spec.Backup.Schedule = "0 0 * * *"
	c.Spec.Upgrade.PreUpgradeSnapshot = true
	c.Spec.Version, c.Spec.Image = "2.7.2", "openbao/openbao:2.7.2"
	require.NoError(t, live.Update(ctx, c))
	lost := errors.New("publication reply lost")
	var finalReader client.Reader
	var verify func(*portworkload.UpgradeCandidate)
	reconcile := func(propose bool) error {
		t.Helper()
		read()
		m := newManagerWithClientFactory(live, live.Scheme(), snapshotBackups(live), rollingTestClientFactory(), nil).WithReader(finalReader).WithVoterRolloutGuard(w).WithAdminOpsStatusMutator(testAdminOpsMutator(live))
		n := &portworkload.UpgradeCandidate{}
		if propose {
			readerSpec.Image = c.Spec.Image
			v := workload.StatefulSetSpec{Name: c.Name, Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: 1, Image: c.Spec.Image, InitContainerImage: c.Spec.InitContainer.Image}
			n.Voters, n.Readers, n.ResolvedImage, n.ResolvedInitImage = voters, readers, c.Spec.Image, c.Spec.InitContainer.Image
			require.NoError(t, w.AssessTransition(ctx, logger, c, n, v, "fixture"))
			var err error
			n.ReaderTarget, err = w.RollingTarget(ctx, logger, c, readers, readerSpec, "reader")
			require.NoError(t, err)
			n.PublishReaders = func(ctx context.Context, l logr.Logger, current *api.OpenBaoCluster) (recon.Result, error) {
				r := readerSpec
				r.RollingTarget = n.ReaderTarget
				return recon.Result{}, w.EnsureStatefulSet(ctx, l, current, "reader", r)
			}
			n.PublishVoters = func(ctx context.Context, l logr.Logger, current *api.OpenBaoCluster, recheck func() error) (recon.Result, error) {
				v.RollingTarget, v.BeforePublish = n.VoterTarget, recheck
				if err := w.EnsureStatefulSet(ctx, l, current, "fixture", v); err != nil {
					return recon.Result{}, err
				}
				return recon.Result{}, lost
			}
		}
		if verify != nil {
			verify(n)
		}
		_, err := m.WithCandidate(n).Reconcile(ctx, logger, c)
		read()
		return err
	}
	require.NoError(t, reconcile(true))
	reservation := c.Status.RollingPreparation().DeepCopy()
	require.NotNil(t, reservation)
	job := &batchv1.Job{}
	require.NoError(t, live.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: reservation.SnapshotJob}, job))
	c.Spec.Resources = &corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")}}
	require.NoError(t, live.Update(ctx, c))
	require.NoError(t, reconcile(true))
	require.Equal(t, reservation.Attempt, c.Status.RollingPreparation().Attempt)
	require.Equal(t, string(job.UID), c.Status.RollingPreparation().SnapshotUID)
	completeRollingSnapshot(t, live, job)
	require.NoError(t, reconcile(true))
	require.NotNil(t, portworkload.Transition(c))
	require.Equal(t, string(job.UID), portworkload.Transition(c).SnapshotUID)
	accepted := c.Status.Upgrade.DeepCopy()
	require.NoError(t, reconcile(true))
	require.Equal(t, c.Spec.Image, portworkload.OpenBaoContainerImage(&readers.Spec.Template.Spec))
	originalReader := readers.Spec.Template.DeepCopy()
	c.Spec.Resources = &corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")}}
	require.NoError(t, live.Update(ctx, c))
	require.NoError(t, reconcile(true))
	require.Equal(t, accepted.ExecutionID, c.Status.Upgrade.ExecutionID)
	require.NotEqual(t, accepted.Inputs.VoterTarget, c.Status.Upgrade.Inputs.VoterTarget)
	require.Equal(t, accepted.StartedAt, c.Status.Upgrade.StartedAt)
	require.Equal(t, string(job.UID), portworkload.Transition(c).SnapshotUID)
	require.NoError(t, reconcile(true))
	require.Equal(t, accepted.FromVersion, voters.Annotations[constants.AnnotationVoterTemplateVersion])
	createReadyPod := func(sts *appsv1.StatefulSet) {
		t.Helper()
		pod := &corev1.Pod{ObjectMeta: *sts.Spec.Template.ObjectMeta.DeepCopy(), Spec: *sts.Spec.Template.Spec.DeepCopy()}
		pod.Name, pod.Namespace = sts.Name+"-0", sts.Namespace
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: "data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
		pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
		pod.Labels[appsv1.StatefulSetRevisionLabel] = "next"
		require.NoError(t, live.Create(ctx, pod))
		pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{
			Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(pod.CreationTimestamp.Add(17 * time.Second)),
		}}}
		require.NoError(t, live.Status().Update(ctx, pod))
	}
	settle := func(sts *appsv1.StatefulSet) {
		t.Helper()
		sts.Status = appsv1.StatefulSetStatus{ObservedGeneration: sts.Generation, CurrentRevision: "next", UpdateRevision: "next", Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1, CurrentReplicas: 1}
		if sts == voters {
			sts.Status.CurrentRevision, sts.Status.CurrentReplicas = oldRaftRevision, 0
		}
		require.NoError(t, live.Status().Update(ctx, sts))
		createReadyPod(sts)
	}
	settle(readers)
	require.ErrorIs(t, reconcile(true), lost)
	require.Equal(t, originalReader, &readers.Spec.Template)
	require.Equal(t, "100m", voters.Spec.Template.Spec.Containers[0].Resources.Requests.Cpu().String())
	acceptedVoters := voters.Spec.Template.DeepCopy()
	c.Spec.Version, c.Spec.Image, c.Spec.Resources = "2.7.3", "openbao/openbao:2.7.3", nil
	c.Spec.ImageVerification = &api.ImageVerificationConfig{Enabled: true, FailurePolicy: "Block", PublicKey: "test-key"}
	require.NoError(t, live.Update(ctx, c))
	voters.Status.ObservedGeneration, voters.Status.UpdateRevision, voters.Status.UpdatedReplicas = voters.Generation, "next", 0
	require.NoError(t, live.Status().Update(ctx, voters))
	// Operations still runs after a failed workload pass. Without this
	// pass's verification neither selection nor deletion can proceed.
	require.NoError(t, reconcile(false))
	require.Empty(t, voters.Annotations[constants.AnnotationVoterReplacement])
	verified := func(n *portworkload.UpgradeCandidate) { n.RecordImagePolicyApproval(c) }
	verify = verified
	require.NoError(t, reconcile(false))
	require.NotEmpty(t, voters.Annotations[constants.AnnotationVoterReplacement])
	verify = func(n *portworkload.UpgradeCandidate) {
		stale := c.DeepCopy()
		stale.Status.Upgrade.Inputs.ResolvedInitImage = "different"
		n.RecordImagePolicyApproval(stale)
	}
	require.NoError(t, reconcile(false))
	originalPod := &corev1.Pod{}
	require.NoError(t, live.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: c.Name + "-0"}, originalPod))
	require.Nil(t, originalPod.DeletionTimestamp)
	require.Equal(t, string(originalPod.UID), voters.Annotations[constants.AnnotationVoterReplacement])
	verify = verified
	require.NoError(t, reconcile(false))
	old := &corev1.Pod{}
	key := client.ObjectKey{Namespace: c.Namespace, Name: c.Name + "-0"}
	if err := live.Get(ctx, key, old); err == nil {
		require.NotNil(t, old.DeletionTimestamp)
		require.NoError(t, live.Delete(ctx, old, client.GracePeriodSeconds(0)))
	} else {
		require.NoError(t, client.IgnoreNotFound(err))
	}
	duration := func() float64 { return lifecycleMetric(t, "openbao_upgrade_pod_duration_seconds", c.Namespace) }
	previous := duration()
	settle(voters)
	// Replace the fully Ready voter between the workload's Raft check and
	// the final UID confirmation. The revision and StatefulSet stay fixed.
	var replaced bool
	finalReader = interceptor.NewClient(live, interceptor.Funcs{
		Get: func(ctx context.Context, base client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Pod); ok && k == key && !replaced {
				previous := &corev1.Pod{}
				require.NoError(t, base.Get(ctx, k, previous))
				require.NoError(t, base.Delete(ctx, previous, client.GracePeriodSeconds(0)))
				createReadyPod(voters)
				replaced = true
			}
			return base.Get(ctx, k, obj, opts...)
		},
	})
	for range 3 {
		require.NoError(t, reconcile(false))
		require.Equal(t, accepted.FromVersion, c.Status.CurrentVersion)
		require.Nil(t, c.Status.Upgrade.CompletedAt)
		if replaced {
			break
		}
	}
	require.True(t, replaced)
	require.Equal(t, previous, duration(), "a stale Pod UID cannot confirm a completed voter")
	require.NoError(t, reconcile(false))
	require.Equal(t, accepted.TargetVersion, c.Status.CurrentVersion)
	require.Equal(t, previous+17, duration())
	require.Equal(t, acceptedVoters, &voters.Spec.Template)
	require.Equal(t, originalReader, &readers.Spec.Template)

	// Retirement of A cannot make its receipt available to B.
	verify = nil
	require.NoError(t, reconcile(false))
	require.Nil(t, c.Status.Upgrade)
	require.Equal(t, previous+17, duration(), "retirement must not report the same voter twice")
	require.NoError(t, reconcile(true))
	require.Nil(t, c.Status.Upgrade)
	queued := c.Status.RollingPreparation()
	require.NotNil(t, queued)
	require.Equal(t, accepted.TargetVersion, queued.FromVersion)
	require.Equal(t, c.Spec.Version, queued.TargetVersion)
	require.NotEqual(t, job.Name, queued.SnapshotJob)
	require.NotEqual(t, string(job.UID), queued.SnapshotUID)
	require.False(t, queued.SnapshotComplete)
	require.Equal(t, acceptedVoters, &voters.Spec.Template)
}

// Race the durable snapshot receipt against an unrelated status update and
// against replacement of its authorization. A retry of the status write
// must recheck the original attempt.
func TestRollingSnapshotReceiptConflict(t *testing.T) {
	live := newRollingTestAPI(t)
	ctx, logger := t.Context(), logr.Discard()
	for _, change := range []string{"superseded", "unchanged", "failed", "policy"} {
		t.Run(change, func(t *testing.T) {
			w := workload.NewManager(live, live.Scheme(), "")
			c, sts := publishInitialVoters(t, live, w, "snapshot-"+change, 1)
			createRollingVoter(t, live, c, sts, 0, oldRaftRevision)
			c.Spec.Version, c.Spec.Image = "2.7.2", "openbao/openbao:2.7.2"
			c.Spec.Backup = newPreUpgradeSnapshotCluster().Spec.Backup
			c.Spec.Backup.Schedule = "0 0 * * *"
			c.Spec.Upgrade.PreUpgradeSnapshot = true
			require.NoError(t, live.Update(ctx, c))
			n := publishedCandidate(t, sts)
			n.VoterTarget = "proposed"
			n.PublishVoters = func(context.Context, logr.Logger, *api.OpenBaoCluster, func() error) (recon.Result, error) {
				t.Fatal("cannot publish while recording a receipt")
				return recon.Result{}, nil
			}
			read := func() { require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(c), c)) }
			reconcile := func(writer client.Client) error {
				read()
				m := newManagerWithClientFactory(writer, live.Scheme(), snapshotBackups(live), rollingTestClientFactory(), nil).WithVoterRolloutGuard(w).WithAdminOpsStatusMutator(testAdminOpsMutator(writer))
				_, err := m.WithCandidate(n).Reconcile(ctx, logger, c)
				read()
				return err
			}
			require.NoError(t, reconcile(live))
			p := c.Status.RollingPreparation().DeepCopy()
			require.NotNil(t, p)
			job := &batchv1.Job{}
			require.NoError(t, live.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: p.SnapshotJob}, job))
			if change == "failed" {
				now := metav1.Now()
				job.Status = batchv1.JobStatus{Failed: 1, StartTime: &now, Conditions: []batchv1.JobCondition{
					{Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue, LastTransitionTime: now},
					{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, LastTransitionTime: now},
				}}
				require.NoError(t, live.Status().Update(ctx, job))
				require.Error(t, reconcile(live))
				require.False(t, c.Status.RollingPreparation().SnapshotComplete)
				c.Spec.Upgrade.Requests = &api.UpgradeRequestConfig{Retry: "new-worker"}
				require.NoError(t, live.Update(ctx, c))
			} else {
				completeRollingSnapshot(t, live, job)
			}
			if change == "policy" {
				c.Spec.Backup.Target.Bucket = "new-bucket"
				require.NoError(t, live.Update(ctx, c))
			}
			if change == "policy" || change == "failed" {
				require.NoError(t, reconcile(live))
				require.NoError(t, reconcile(live))
				next := c.Status.RollingPreparation()
				require.NotNil(t, next)
				require.NotEqual(t, job.Name, next.SnapshotJob)
				require.NotEmpty(t, next.SnapshotUID)
				require.NotEqual(t, string(job.UID), next.SnapshotUID)
				require.False(t, next.SnapshotComplete)
				require.Nil(t, c.Status.Upgrade)
				return
			}
			conflicted := false
			racing := interceptor.NewClient(live, interceptor.Funcs{SubResourcePatch: func(ctx context.Context, base client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				next, ok := obj.(*api.OpenBaoCluster)
				if conflicted || sub != "status" || !ok || next.Status.RollingPreparation() == nil || !next.Status.RollingPreparation().SnapshotComplete {
					return base.SubResource(sub).Patch(ctx, obj, patch, opts...)
				}
				concurrent := &api.OpenBaoCluster{}
				require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(c), concurrent))
				concurrent.Status.Phase = api.ClusterPhaseRunning
				if change == "superseded" {
					concurrent.Status.RollingPreparation().Attempt = "new-attempt"
				}
				require.NoError(t, live.Status().Update(ctx, concurrent))
				err := base.SubResource(sub).Patch(ctx, obj, patch, opts...)
				require.True(t, apierrors.IsConflict(err))
				conflicted = true
				return err
			}})
			err := reconcile(racing)
			require.True(t, conflicted)
			require.Equal(t, api.ClusterPhaseRunning, c.Status.Phase)
			if change == "superseded" {
				require.Error(t, err)
				require.Nil(t, c.Status.Upgrade)
				require.False(t, c.Status.RollingPreparation().SnapshotComplete)
				require.Equal(t, "new-attempt", c.Status.RollingPreparation().Attempt)
			} else {
				require.NoError(t, err)
				require.Nil(t, c.Status.RollingPreparation())
				require.Equal(t, string(job.UID), c.Status.Upgrade.Inputs.SnapshotUID)
				require.Equal(t, job.Name, c.Status.Upgrade.PreUpgradeSnapshotJobName)
			}
		})
	}
}

func TestRollingTimeoutAndRetry(t *testing.T) {
	live := newRollingTestAPI(t)
	ctx, logger := t.Context(), logr.Discard()
	w := workload.NewManager(live, live.Scheme(), "")
	c, sts := publishInitialVoters(t, live, w, "timeout-retry", 1)
	createRollingVoter(t, live, c, sts, 0, oldRaftRevision)
	c.Spec.Version, c.Spec.Image = "2.7.2", "openbao/openbao:broken"
	c.Spec.Probes = &api.ProbeConfig{Startup: &api.StartupProbeConfig{FailureThreshold: 180}}
	require.NoError(t, live.Update(ctx, c))
	read := func() {
		t.Helper()
		require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(c), c))
		require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(sts), sts))
	}
	var recorder *events.FakeRecorder
	reconcile := func() error {
		t.Helper()
		read()
		m := newManagerWithClientFactory(live, live.Scheme(), snapshotBackups(live), rollingTestClientFactory(), nil).WithVoterRolloutGuard(w).WithAdminOpsStatusMutator(testAdminOpsMutator(live))
		if recorder != nil {
			m.recorder = recorder
		}
		n := &portworkload.UpgradeCandidate{Voters: sts}
		spec := workload.StatefulSetSpec{Name: c.Name, Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: 1, Image: c.Spec.Image, InitContainerImage: c.Spec.InitContainer.Image}
		require.NoError(t, w.AssessTransition(ctx, logger, c, n, spec, "fixture"))
		n.PublishVoters = func(ctx context.Context, l logr.Logger, current *api.OpenBaoCluster, recheck func() error) (recon.Result, error) {
			spec.RollingTarget, spec.BeforePublish = n.VoterTarget, recheck
			return recon.Result{}, w.EnsureStatefulSet(ctx, l, current, "fixture", spec)
		}
		_, err := m.WithCandidate(n).Reconcile(ctx, logger, c)
		read()
		return err
	}
	require.NoError(t, reconcile())
	require.NoError(t, reconcile())
	require.Equal(t, c.Spec.Image, portworkload.OpenBaoContainerImage(&sts.Spec.Template.Spec))
	old := c.Status.Upgrade.ExecutionID
	require.EqualValues(t, 1200, c.Status.Upgrade.Inputs.ReadinessSeconds)
	sts.Status.ObservedGeneration, sts.Status.UpdateRevision, sts.Status.ReadyReplicas = sts.Generation, "broken", 0
	require.NoError(t, live.Status().Update(ctx, sts))
	pod := &corev1.Pod{}
	key := client.ObjectKey{Namespace: c.Namespace, Name: c.Name + "-0"}
	require.NoError(t, live.Get(ctx, key, pod))
	require.NoError(t, live.Delete(ctx, pod, client.GracePeriodSeconds(0)))
	createRollingVoter(t, live, c, sts, 0, "broken")
	require.NoError(t, live.Get(ctx, key, pod))
	pod.Status = corev1.PodStatus{Phase: corev1.PodPending}
	require.NoError(t, live.Status().Update(ctx, pod))
	// Removing the startup override cannot shorten an accepted attempt.
	c.Spec.Probes = nil
	require.NoError(t, live.Update(ctx, c))
	c.Status.Upgrade.StartedAt = &metav1.Time{Time: time.Now().Add(-11 * time.Minute)}
	require.NoError(t, live.Status().Update(ctx, c))
	require.NoError(t, reconcile())
	require.Equal(t, old, c.Status.Upgrade.ExecutionID)
	require.Nil(t, c.Status.Upgrade.Failure)
	require.Empty(t, c.Status.Upgrade.CompletedPods)
	require.Empty(t, sts.Annotations[constants.AnnotationVoterReplacement])
	c.Status.Upgrade.StartedAt = &metav1.Time{Time: time.Now().Add(-21 * time.Minute)}
	require.NoError(t, live.Status().Update(ctx, c))
	recorder = events.NewFakeRecorder(4)
	failures := func() float64 { return lifecycleMetric(t, "openbao_upgrade_failure_total", c.Namespace) }
	before := failures()
	require.ErrorContains(t, reconcile(), "did not become ready within 20m")
	require.NotNil(t, c.Status.Upgrade.Failure)
	require.Equal(t, upgrade.ReasonPodNotReady, c.Status.Upgrade.Failure.Reason)
	require.Contains(t, c.Status.Upgrade.Failure.Message, "20m")
	expectEventContains(t, recorder, corev1.EventTypeWarning, upgrade.ReasonPodNotReady)
	require.NoError(t, reconcile())
	require.Empty(t, recorder.Events)
	require.Equal(t, before+1, failures())
	require.Empty(t, sts.Annotations[constants.AnnotationVoterReplacement])
	c.Spec.Image = "openbao/openbao:2.7.2"
	c.Spec.Upgrade.Requests = &api.UpgradeRequestConfig{Retry: "correct"}
	require.NoError(t, live.Update(ctx, c))
	require.NoError(t, reconcile())
	require.NotEqual(t, old, c.Status.Upgrade.ExecutionID)
	require.EqualValues(t, 600, c.Status.Upgrade.Inputs.ReadinessSeconds)
	require.Nil(t, c.Status.Upgrade.Failure)
	require.True(t, c.Status.Upgrade.Inputs.VoterCorrection)
	require.Equal(t, "correct", c.Status.UpgradeRequests.LastHandledRetry)
	require.NoError(t, reconcile())
	require.Equal(t, c.Spec.Image, portworkload.OpenBaoContainerImage(&sts.Spec.Template.Spec))
	sts.Status.ObservedGeneration, sts.Status.UpdateRevision = sts.Generation, "corrected"
	require.NoError(t, live.Status().Update(ctx, sts))
	require.NoError(t, reconcile())
	require.Equal(t, string(pod.UID), sts.Annotations[constants.AnnotationVoterReplacement])
}
