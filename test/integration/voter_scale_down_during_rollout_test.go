//go:build integration

package integration

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	bao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/configuration"
	"github.com/kubebao/openbao-operator/internal/service/workload"
)

const (
	scaleDownInitialVersion = "2.7.2"
	scaleDownTargetVersion  = "2.7.3"
)

type rolloutScaleDownRaft struct {
	voterScaleDownRecorder
	voters, readers int
	configReads     int
	index           uint64
}

func (r *rolloutScaleDownRaft) ReadRaftConfiguration(
	_ context.Context, _ logr.Logger, cluster *api.OpenBaoCluster,
) (*bao.RaftConfigurationResponse, error) {
	r.configReads++
	cfg := bao.RaftConfiguration{Index: 7}
	for i := range r.voters {
		id := fmt.Sprintf("%s-%d", cluster.Name, i)
		cfg.Servers = append(cfg.Servers, bao.RaftServer{
			NodeID: id, Voter: true, Leader: i == 0,
			Address: fmt.Sprintf("%s.%s.%s.svc:8201", id, cluster.Name, cluster.Namespace),
		})
	}
	for i := range r.readers {
		id := fmt.Sprintf("%s-%d", resourceidentity.ReadReplicaStatefulSetName(cluster), i)
		cfg.Servers = append(cfg.Servers, bao.RaftServer{
			NodeID: id, Address: fmt.Sprintf("%s.%s.%s.svc:8201", id, cluster.Name, cluster.Namespace),
		})
	}
	return &bao.RaftConfigurationResponse{Config: cfg}, nil
}

func (r *rolloutScaleDownRaft) ReadRaftAutopilotState(
	_ context.Context, _ logr.Logger, cluster *api.OpenBaoCluster,
) (*bao.RaftAutopilotStateResponse, error) {
	state := &bao.RaftAutopilotStateResponse{
		Leader: cluster.Name + "-0", Servers: map[string]bao.RaftAutopilotServerState{},
	}
	for i := range r.voters {
		id := fmt.Sprintf("%s-%d", cluster.Name, i)
		state.Voters = append(state.Voters, id)
		state.Servers[id] = bao.RaftAutopilotServerState{
			ID: id, NodeStatus: "alive", Healthy: true, LastContact: "1ms", LastIndex: r.index, LastTerm: 3,
			Address: fmt.Sprintf("%s.%s.%s.svc:8201", id, cluster.Name, cluster.Namespace),
		}
	}
	for i := range r.readers {
		id := fmt.Sprintf("%s-%d", resourceidentity.ReadReplicaStatefulSetName(cluster), i)
		state.Servers[id] = bao.RaftAutopilotServerState{
			ID: id, Healthy: true, Address: fmt.Sprintf("%s.%s.%s.svc:8201", id, cluster.Name, cluster.Namespace),
		}
	}
	return state, nil
}

// envtest has no StatefulSet controller. Give an initialized pool its
// retained data before reconciling its workload for the first time.
func createVoterClaims(t *testing.T, cluster *api.OpenBaoCluster) {
	t.Helper()
	createPoolClaims(t, cluster, cluster.Name, cluster.Spec.Replicas)
}

func createPoolClaims(t *testing.T, cluster *api.OpenBaoCluster, pool string, count int32) {
	t.Helper()
	c := cluster.DeepCopy()
	c.Status.Initialized = true
	opts := configuration.RenderOptions{}
	if pool == resourceidentity.ReadReplicaStatefulSetName(cluster) {
		opts.RetryJoinAsNonVoter = true
		opts.RetryJoinLabelSelector = labels.Set(resourceidentity.VoterPodSelectorLabelsWithRevision(cluster, portworkload.StableVoterRevision(cluster))).String()
	}
	content, err := configuration.Render(c, opts)
	require.NoError(t, err)
	createPoolClaimsWithConfig(t, c, pool, count, content)
	cluster.Status.ControllerState = c.Status.ControllerState
	cluster.ResourceVersion = c.ResourceVersion
}

func createPoolClaimsWithConfig(t *testing.T, cluster *api.OpenBaoCluster, pool string, count int32, content string) {
	t.Helper()
	claims := createPoolClaimRange(t, cluster, pool, 0, count)
	spec := workload.StatefulSetSpec{Name: pool, Replicas: count}
	if pool == resourceidentity.ReadReplicaStatefulSetName(cluster) {
		spec.Pool = constants.LabelValueOpenBaoWorkloadPoolReadReplica
		spec.DisableSelfInit = true
	} else {
		spec.Revision = portworkload.StableVoterRevision(cluster)
	}
	proof := &api.InstalledPool{StatefulSetUID: "old-set", Generation: 1, RequestGeneration: cluster.Generation, RecoveryID: spec.PoolRecoveryID(cluster, content, constants.PlatformKubernetes, claims)}
	require.NotEmpty(t, proof.RecoveryID)
	record := func(s *api.OpenBaoClusterStatus) {
		if pool == resourceidentity.ReadReplicaStatefulSetName(cluster) {
			s.EnsureInstallation().Readers = proof
		} else {
			s.EnsureInstallation().Voters = proof
		}
	}
	// Some handoff fixtures model unpersisted fields of a past release.
	current := cluster.DeepCopy()
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), current))
	before := current.DeepCopy()
	record(&current.Status)
	require.NoError(t, app.PatchWorkloadOwnedFields(ctx, k8sClient, k8sClient, logr.Discard(), before, current, "installed pool fixture"))
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), current))
	record(&cluster.Status)
	cluster.ResourceVersion = current.ResourceVersion
}

func createPoolClaimRange(t *testing.T, cluster *api.OpenBaoCluster, pool string, start, count int32) []metav1.PartialObjectMetadata {
	t.Helper()
	var claims []metav1.PartialObjectMetadata
	creator := newPrivilegedImpersonatedClient(t, "system:serviceaccount:kube-system:statefulset-controller")
	for ordinal := start; ordinal < count; ordinal++ {
		claim := newManagedStatefulSetPVC(cluster.Namespace, cluster.Name, fmt.Sprintf("data-%s-%d", pool, ordinal))
		claim.Annotations[constants.AnnotationOpenBaoOwnerUID] = string(cluster.UID)
		claim.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse(cluster.Spec.Storage.Size)
		require.NoError(t, creator.Create(ctx, claim))
		claim.Status.Capacity = claim.Spec.Resources.Requests.DeepCopy()
		claim.Status.Phase = corev1.ClaimBound
		require.NoError(t, k8sClient.Status().Update(ctx, claim))
		claims = append(claims, metav1.PartialObjectMetadata{ObjectMeta: claim.ObjectMeta})
	}
	return claims
}

type voterScaleDownFixture struct {
	cluster  *api.OpenBaoCluster
	operator client.WithWatch
	raft     *rolloutScaleDownRaft
	deps     app.InfraDependencies
	original *appsv1.StatefulSet
}

func newVoterScaleDownFixture(t *testing.T, replicas int32) *voterScaleDownFixture {
	t.Helper()
	return newVoterScaleDownFixtureWithSetup(t, replicas, nil)
}

func newVoterScaleDownFixtureWithSetup(t *testing.T, replicas int32, setup func(*api.OpenBaoCluster)) *voterScaleDownFixture {
	t.Helper()
	ns := newTestNamespace(t)
	waitForOpenBaoClusterAdmissionPolicies(t, ns)
	cluster := newMinimalClusterObj(ns, "voters")
	cluster.Spec.Replicas = replicas
	cluster.Spec.Version = scaleDownInitialVersion
	cluster.Spec.Image = "openbao/openbao:" + cluster.Spec.Version
	if setup != nil {
		setup(cluster)
	}
	require.NoError(t, k8sClient.Create(ctx, cluster))
	createTLSSecret(t, ns, cluster.Name)
	createUnsealKey(t, cluster)
	createVoterClaims(t, cluster)
	updateClusterStatus(t, cluster, func(s *api.OpenBaoClusterStatus) {
		s.Initialized = true
		s.CurrentVersion = cluster.Spec.Version
	})
	operator := newControllerClient(t)
	raft := &rolloutScaleDownRaft{voters: int(replicas), index: 2000}
	deps := app.InfraDependencies{
		Kubernetes: app.InfraKubernetesRuntime{
			Client: operator, APIReader: operator, Scheme: k8sScheme, OperatorNamespace: "openbao-operator-system",
		},
		OIDC:      envtestOIDC(),
		ScaleDown: app.InfraScaleDownRuntime{Runtime: raft, Membership: raft},
	}

	f := &voterScaleDownFixture{cluster: cluster, operator: operator, raft: raft, deps: deps}
	f.original = f.reconcile(t)
	f.original.Status = appsv1.StatefulSetStatus{
		ObservedGeneration: f.original.Generation, Replicas: replicas, ReadyReplicas: replicas, CurrentReplicas: replicas,
		UpdatedReplicas: replicas, CurrentRevision: "old", UpdateRevision: "old",
	}
	require.NoError(t, k8sClient.Status().Update(ctx, f.original))
	return f
}

// reconcilePreparedPools simulates operation approval in the workload tests.
func reconcilePreparedPools(deps app.InfraDependencies, cluster *api.OpenBaoCluster) error {
	var next portworkload.UpgradeCandidate
	before := cluster.DeepCopy()
	_, err := app.NewInfraReconciler(deps).WithCandidate(&next).Reconcile(ctx, logr.Discard(), cluster)
	if err != nil {
		return err
	}
	// The production workload pass saves the recovered pool identity before
	// the next request can use the new StatefulSet.
	if next.PublishVoters == nil {
		if reflect.DeepEqual(before.Status.Installation(), cluster.Status.Installation()) {
			return nil
		}
		k := deps.Kubernetes
		if err := app.PatchWorkloadOwnedFields(ctx, k.APIReader, k.Client, logr.Discard(), before, cluster, "settled pool fixture"); err != nil {
			return err
		}
		return k.APIReader.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)
	}
	// Persist the same per-pool evidence used by the upgrade operation,
	// then obtain a new proposal against that checkpoint.
	if cluster.Status.Upgrade == nil {
		in := portworkload.RollingInputsFor(cluster).RollingUpgradeInputs
		in.Replicas = *next.Voters.Spec.Replicas
		in.TransitionHash, in.VoterUID, in.VoterTarget = next.TransitionHash, string(next.Voters.UID), next.VoterTarget
		in.ResolvedImage, in.ResolvedInitImage = next.ResolvedImage, next.ResolvedInitImage
		in.VoterSource, err = portworkload.RollingTarget(next.Voters)
		if err != nil {
			return err
		}
		in.ReaderTarget = next.ReaderTarget
		if next.Readers != nil && next.ReaderTarget != "" {
			in.ReaderUID = string(next.Readers.UID)
			in.ReaderSource, err = portworkload.RollingTarget(next.Readers)
			if err != nil {
				return err
			}
		}
		cluster.Status.OperationLock = &api.OperationLockStatus{Operation: api.ClusterOperationUpgrade, Holder: constants.UpgradeLockHolder}
		now := metav1.Now()
		cluster.Status.Upgrade = &api.UpgradeProgress{ExecutionID: "fixture", FromVersion: cluster.Status.CurrentVersion, TargetVersion: cluster.Spec.Version, StartedAt: &now, Inputs: &in}
		if err := k8sClient.Status().Update(ctx, cluster); err != nil {
			return err
		}
		next = portworkload.UpgradeCandidate{}
		if _, err := app.NewInfraReconciler(deps).WithCandidate(&next).Reconcile(ctx, logr.Discard(), cluster); err != nil || next.PublishVoters == nil {
			return err
		}
	}
	if next.PublishReaders != nil {
		if next.Readers == nil || next.Readers.Annotations[constants.AnnotationPoolAttempt] == "" {
			_, err = next.PublishReaders(ctx, logr.Discard(), cluster)
			return err
		}
		if next.Readers.Status.ObservedGeneration < next.Readers.Generation || next.Readers.Status.ReadyReplicas != *next.Readers.Spec.Replicas {
			return nil
		}
	}
	_, err = next.PublishVoters(ctx, logr.Discard(), cluster, func() error { return nil })
	return err
}

func (f *voterScaleDownFixture) reconcile(t *testing.T) *appsv1.StatefulSet {
	t.Helper()
	key := client.ObjectKeyFromObject(f.cluster)
	require.NoError(t, k8sClient.Get(ctx, key, f.cluster))
	require.NoError(t, reconcilePreparedPools(f.deps, f.cluster))
	sts := &appsv1.StatefulSet{}
	require.NoError(t, k8sClient.Get(ctx, key, sts))
	return sts
}

func TestScaleDownWaitsForPublishedVoterRollout(t *testing.T) {
	t.Parallel()
	const mirror = "mirror.example.com/openbao/openbao"
	const taggedMirror = mirror + ":" + scaleDownInitialVersion
	for _, tt := range []struct {
		name        string
		partition   int32
		voters      int
		loseConfig  bool
		pendingEdit bool
		mirror      string
		version     string
		image       string
		maintenance bool
		want        int32
	}{
		{name: "before first replacement", partition: 3, voters: 3, want: 2},
		{name: "after first replacement", partition: 2, voters: 3, want: 1},
		{name: "defer a later configuration", partition: 2, voters: 3, pendingEdit: true, want: 1},
		{name: "defer a version upgrade", partition: 2, voters: 3, version: scaleDownTargetVersion,
			image: "openbao/openbao:" + scaleDownTargetVersion, want: 1},
		{name: "defer a new image", partition: 3, voters: 3, image: taggedMirror, want: 2},
		{name: "first mirror release before upgrade", partition: 3, voters: 3,
			mirror:  mirror + "@sha256:" + strings.Repeat("a", 64),
			version: scaleDownTargetVersion, image: "openbao/openbao:" + scaleDownTargetVersion, want: 2},
		{name: "first mirror release before another image", partition: 3, voters: 3, mirror: mirror + ":stable",
			image: "other.example.com/openbao/openbao:" + scaleDownInitialVersion, want: 2},
		{name: "finish mirror rollout before upgrade", partition: 2, voters: 3, mirror: taggedMirror,
			version: scaleDownTargetVersion, image: "openbao/openbao:" + scaleDownTargetVersion, want: 1},
		{name: "finish mirror rollout before another image", partition: 1, voters: 3, mirror: taggedMirror,
			image: "other.example.com/openbao/openbao:" + scaleDownInitialVersion, want: 0},
		{name: "maintenance during an audit storage change", partition: 3, voters: 3, maintenance: true},
		{name: "departing voter missing from Raft", partition: 2, voters: 2, want: 2},
		{name: "recover mounted configuration", partition: 2, voters: 3, loseConfig: true, want: 1},
		{name: "unrecoverable configuration", partition: 2, voters: 3, loseConfig: true, pendingEdit: true, want: 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newVoterScaleDownFixture(t, 3)
			cluster, operator, raft := f.cluster, f.operator, f.raft
			raft.voters = tt.voters
			key := client.ObjectKeyFromObject(cluster)
			reconcile := func() *appsv1.StatefulSet { return f.reconcile(t) }
			if tt.mirror != "" {
				cluster.Spec.Image = tt.mirror
			} else {
				cluster.Spec.Configuration = &api.OpenBaoConfiguration{LogLevel: "debug"}
			}
			require.NoError(t, k8sClient.Update(ctx, cluster))
			published := reconcile()
			simulateVoterRollout(t, operator, f.original, published, tt.partition, cluster.Status.CurrentVersion)
			if tt.mirror != "" {
				require.Equal(t, cluster.Spec.Image, published.Annotations[constants.AnnotationResolvedMainImage])
				require.Equal(t, scaleDownInitialVersion, published.Annotations[constants.AnnotationVoterTemplateVersion])
			}

			configKey := client.ObjectKey{Namespace: cluster.Namespace, Name: resourceidentity.ConfigMapName(cluster)}
			config := &corev1.ConfigMap{}
			require.NoError(t, k8sClient.Get(ctx, configKey, config))
			if tt.loseConfig {
				require.NoError(t, operator.Delete(ctx, config))
			}
			if tt.pendingEdit {
				cluster.Spec.Configuration.LogLevel = "warn"
			}
			cluster.Spec.Replicas = 1
			if tt.version != "" {
				cluster.Spec.Version = tt.version
			}
			if tt.image != "" {
				cluster.Spec.Image = tt.image
			}
			if tt.maintenance {
				cluster.Spec.AuditFileStorage = &api.AuditFileStorageConfig{
					Mode: api.AuditFileStorageModeExistingPVC, ExistingClaimName: "audit-data",
				}
				checkMaintenanceDuringVoterHold(t, cluster, published, reconcile)
				require.Empty(t, raft.steps)
				return
			}
			require.NoError(t, k8sClient.Update(ctx, cluster))
			// A repeated Autopilot response cannot authorize the next replacement.
			for pass, want := range []int32{tt.partition, tt.partition, tt.want} {
				if pass == 2 {
					raft.index++
				}
				got := reconcile()
				require.Empty(t, raft.steps)
				require.Equal(t, published.Spec.Template, got.Spec.Template)
				require.EqualValues(t, 3, *got.Spec.Replicas)
				require.Equal(t, want < tt.partition && tt.partition > 1, got.Annotations[constants.AnnotationVoterReplacement] != "")
			}
			observed := &corev1.ConfigMap{}
			err := k8sClient.Get(ctx, configKey, observed)
			if tt.loseConfig && tt.pendingEdit {
				require.True(t, apierrors.IsNotFound(err))
				return
			}
			require.NoError(t, err)
			if tt.loseConfig {
				require.Equal(t, voterStartupSource(t, published, config), voterStartupSource(t, published, observed))
				require.Len(t, observed.Data, 1, "cannot reconstruct the previous revision")
			} else {
				require.Equal(t, config.Data, observed.Data)
			}
			if tt.voters != 3 {
				return
			}
			// Envtest has no StatefulSet controller. Report completion and
			// verify the next workload selected after that observation.
			settled := &appsv1.StatefulSet{}
			require.NoError(t, k8sClient.Get(ctx, key, settled))
			creator := newPrivilegedImpersonatedClient(t, "system:serviceaccount:kube-system:statefulset-controller")
			for ordinal := range *settled.Spec.Replicas {
				pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-%d", settled.Name, ordinal), Namespace: settled.Namespace}}
				require.NoError(t, creator.Delete(ctx, pod, client.GracePeriodSeconds(0)))
			}
			settled.Status = appsv1.StatefulSetStatus{
				ObservedGeneration: settled.Generation, Replicas: 3, ReadyReplicas: 3, CurrentReplicas: 0,
				UpdatedReplicas: 3, CurrentRevision: "old", UpdateRevision: "new",
			}
			require.NoError(t, k8sClient.Status().Update(ctx, settled))
			createVoterPodsFrom(t, settled, settled, 0, cluster.Status.CurrentVersion)
			for range 4 {
				raft.index++
				if reconcile().Annotations[constants.AnnotationVoterRolloutPending] == "" {
					break
				}
			}
			next := reconcile()
			if tt.version != "" {
				require.Empty(t, raft.steps)
				require.EqualValues(t, 3, *next.Spec.Replicas)
				require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, next.Spec.UpdateStrategy.Type)
				require.Equal(t, tt.image, next.Annotations[constants.AnnotationResolvedMainImage])
				return
			}
			require.Equal(t, [][2]int32{{3, 2}}, raft.steps)
			require.EqualValues(t, 2, *next.Spec.Replicas)
			require.Equal(t, settled.Spec.Template, next.Spec.Template)
			if tt.image != "" {
				// Each reduction commits before the pending image can be published.
				for _, count := range []int32{2, 1} {
					require.Equal(t, count, *next.Spec.Replicas)
					require.Equal(t, settled.Spec.Template, next.Spec.Template)
					next.Status.ObservedGeneration = next.Generation
					next.Status.Replicas, next.Status.ReadyReplicas = count, count
					next.Status.UpdatedReplicas, next.Status.CurrentReplicas = count, count
					require.NoError(t, k8sClient.Status().Update(ctx, next))
					raft.voters = int(count)
					next = reconcile()
				}
				require.Equal(t, tt.image, next.Annotations[constants.AnnotationResolvedMainImage])
				require.Equal(t, [][2]int32{{3, 2}, {2, 1}}, raft.steps)
			}
		})
	}
}

func (f *voterScaleDownFixture) startVoterRepair(t *testing.T) *corev1.Pod {
	t.Helper()
	cluster := f.cluster
	cluster.Spec.Configuration = &api.OpenBaoConfiguration{LogLevel: "debug"}
	require.NoError(t, k8sClient.Update(ctx, cluster))
	published := f.reconcile(t)
	simulateVoterRollout(t, f.operator, f.original, published, 2, cluster.Status.CurrentVersion)

	// One replacement failed. Request a correction while both revisions are live.
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: "voters-2"}
	pod := &corev1.Pod{}
	require.NoError(t, k8sClient.Get(ctx, key, pod))
	pod.Status.Conditions[0].Status = corev1.ConditionFalse
	require.NoError(t, k8sClient.Status().Update(ctx, pod))
	published.Status.ReadyReplicas = 2
	require.NoError(t, k8sClient.Status().Update(ctx, published))
	cluster.Spec.Configuration.LogLevel = "warn"
	require.NoError(t, k8sClient.Update(ctx, cluster))
	return pod
}

func TestScaleDownContinuesPublishedRepair(t *testing.T) {
	f := newVoterScaleDownFixture(t, 3)
	cluster := f.cluster
	pod := f.startVoterRepair(t)
	key := client.ObjectKeyFromObject(pod)
	repair := f.reconcile(t)
	require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, repair.Spec.UpdateStrategy.Type)
	require.NotEmpty(t, repair.Annotations[constants.AnnotationVoterRolloutPending])
	require.Equal(t, repair.Annotations[constants.AnnotationVoterRolloutTemplate],
		repair.Annotations[constants.AnnotationVoterRolloutPending])
	repair.Status.ObservedGeneration = repair.Generation
	repair.Status.UpdateRevision = "corrected"
	repair.Status.UpdatedReplicas = 0
	require.NoError(t, k8sClient.Status().Update(ctx, repair))

	cluster.Spec.Replicas = 1
	require.NoError(t, k8sClient.Update(ctx, cluster))
	for pass := range 5 {
		if pass == 2 {
			// Even with fresh Raft evidence, a missing startup input must
			// delay OnDelete repair until the next pass verifies the marker.
			f.raft.index++
			marker := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
				Namespace: cluster.Namespace, Name: resourceidentity.ConfigInitMapName(cluster),
			}}
			require.NoError(t, f.operator.Delete(ctx, marker))
		}
		got := f.reconcile(t)
		require.Empty(t, f.raft.steps)
		require.Equal(t, repair.Spec, got.Spec)
		current := &corev1.Pod{}
		err := k8sClient.Get(ctx, key, current)
		if pass == 4 {
			require.True(t, apierrors.IsNotFound(err) || current.DeletionTimestamp != nil,
				"fresh Raft evidence must allow the repair")
		} else {
			require.NoError(t, err)
			require.Nil(t, current.DeletionTimestamp)
			require.Equal(t, pod.UID, current.UID)
		}
	}
}

func TestScaleDownWaitClearsOnlyItsOwnError(t *testing.T) {
	f := newVoterScaleDownFixture(t, 3)
	cluster := f.cluster
	cluster.Spec.Configuration = &api.OpenBaoConfiguration{LogLevel: "debug"}
	require.NoError(t, k8sClient.Update(ctx, cluster))
	simulateVoterRollout(t, f.operator, f.original, f.reconcile(t), 2, cluster.Status.CurrentVersion)
	cluster.Spec.Replicas = 1
	require.NoError(t, k8sClient.Update(ctx, cluster))

	failure := errors.New("injected mounted ConfigMap read failure")
	f.deps.Kubernetes.APIReader = interceptor.NewClient(f.operator, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
			obj client.Object, opts ...client.GetOption,
		) error {
			if _, ok := obj.(*corev1.ConfigMap); ok && key.Name == resourceidentity.ConfigMapName(cluster) {
				return failure
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	run := func() error {
		t.Helper()
		_, err := app.RunWorkloadReconcilers(ctx, f.operator, f.operator, logr.Discard(), cluster.DeepCopy(), cluster,
			[]app.SubReconciler{app.NewInfraReconciler(f.deps)}, nil, nil, app.DefaultWorkloadResultPolicy())
		require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
		return err
	}
	require.ErrorIs(t, run(), failure)
	require.NotNil(t, cluster.Status.Workload)
	require.NotNil(t, cluster.Status.Workload.LastError)
	require.Equal(t, constants.ReasonVoterScaleDownCheckFailed, cluster.Status.Workload.LastError.Reason)
	f.deps.Kubernetes.APIReader = f.operator
	require.NoError(t, run())
	if status := cluster.Status.Workload; status != nil {
		require.Nil(t, status.LastError)
	}
	updateClusterStatus(t, cluster, func(status *api.OpenBaoClusterStatus) {
		status.Workload = &api.WorkloadControllerStatus{
			LastError: &api.ControllerErrorStatus{Reason: "OtherStep", Message: "unrelated error"},
		}
	})
	require.NoError(t, run())
	require.NotNil(t, cluster.Status.Workload)
	require.NotNil(t, cluster.Status.Workload.LastError)
	require.Equal(t, "OtherStep", cluster.Status.Workload.LastError.Reason)
	require.Empty(t, f.raft.steps)
}

func checkMaintenanceDuringVoterHold(
	t *testing.T, cluster *api.OpenBaoCluster, published *appsv1.StatefulSet, reconcile func() *appsv1.StatefulSet,
) {
	t.Helper()
	for _, enabled := range []bool{true, false} {
		cluster.Spec.Maintenance = &api.MaintenanceConfig{Enabled: enabled}
		require.NoError(t, k8sClient.Update(ctx, cluster))
		got := reconcile()
		require.Equal(t, published.Spec, got.Spec)
		check := func(annotations map[string]string) {
			t.Helper()
			if enabled {
				require.Equal(t, "true", annotations[constants.AnnotationMaintenance])
			} else {
				require.NotContains(t, annotations, constants.AnnotationMaintenance)
			}
		}
		check(got.Annotations)
		for i := range *got.Spec.Replicas {
			key := client.ObjectKey{Namespace: cluster.Namespace, Name: fmt.Sprintf("%s-%d", got.Name, i)}
			pod := &corev1.Pod{}
			require.NoError(t, k8sClient.Get(ctx, key, pod))
			check(pod.Annotations)
		}
	}
}

func simulateVoterRollout(
	t *testing.T, operator client.Client, old, sts *appsv1.StatefulSet, partition int32, version string,
) {
	t.Helper()
	require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
	reportVoterRollout(t, old, sts, partition, version)
}

func reportVoterRollout(t *testing.T, old, sts *appsv1.StatefulSet, partition int32, version string) {
	t.Helper()
	reportVoterRolloutRevision(t, old, sts, partition, version, "new")
}

func reportVoterRolloutRevision(t *testing.T, old, sts *appsv1.StatefulSet, partition int32, version, updateRevision string) {
	t.Helper()
	replicas := *sts.Spec.Replicas
	sts.Status = appsv1.StatefulSetStatus{
		ObservedGeneration: sts.Generation, Replicas: replicas, ReadyReplicas: replicas, CurrentReplicas: partition,
		UpdatedReplicas: replicas - partition, CurrentRevision: "old", UpdateRevision: updateRevision,
	}
	require.NoError(t, k8sClient.Status().Update(ctx, sts))
	createVoterPodsFrom(t, old, sts, 0, version)
}

func createVoterPodsFrom(t *testing.T, old, sts *appsv1.StatefulSet, first int32, version string) {
	t.Helper()
	creator := newPrivilegedImpersonatedClient(t, "system:serviceaccount:kube-system:statefulset-controller")
	owner := metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))
	for ordinal := first; ordinal < *sts.Spec.Replicas; ordinal++ {
		template, revision, registered := old.Spec.Template.DeepCopy(), sts.Status.CurrentRevision, scaleDownInitialVersion
		if ordinal >= sts.Status.CurrentReplicas {
			template, revision, registered = sts.Spec.Template.DeepCopy(), sts.Status.UpdateRevision, version
		}
		name := fmt.Sprintf("%s-%d", sts.Name, ordinal)
		template.Labels[appsv1.StatefulSetRevisionLabel] = revision
		template.Labels[bao.LabelVersion] = registered
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: sts.Namespace, Labels: template.Labels, Annotations: template.Annotations,
				OwnerReferences: []metav1.OwnerReference{*owner},
			},
			Spec: template.Spec,
		}
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
			Name: constants.VolumeData,
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data-" + name},
			},
		})
		require.NoError(t, creator.Create(ctx, pod))
		pod.Status.Phase = corev1.PodRunning
		pod.Status.Conditions = []corev1.PodCondition{{
			Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now(),
		}}
		require.NoError(t, k8sClient.Status().Update(ctx, pod))
	}
}

// Registration runs before workload reconciliation can stamp the previous
// operator's original RollingUpdate set. Neither pass may replace its template.
func TestOriginalRegistrationBeforeOwnerMigration(t *testing.T) {
	f := newVoterScaleDownFixture(t, 3)
	live := f.original.DeepCopy()
	createVoterPodsFrom(t, f.original, live, 0, scaleDownInitialVersion)
	live.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType}
	delete(live.Annotations, constants.AnnotationOpenBaoOwnerUID)
	require.NoError(t, f.operator.Patch(ctx, live, client.MergeFrom(f.original)))
	live.Status.ObservedGeneration = live.Generation
	require.NoError(t, k8sClient.Status().Update(ctx, live))
	updateClusterStatus(t, f.cluster, func(s *api.OpenBaoClusterStatus) {
		s.CurrentVersion = ""
		s.AcceptedUpgradeStrategy = ""
		s.ControllerState = nil
	})
	key := client.ObjectKeyFromObject(f.cluster)
	require.NoError(t, f.operator.Get(ctx, key, f.cluster))
	apps := app.NewApplications(app.ApplicationsConfig{Client: f.operator, APIReader: f.operator})
	changed, err := apps.RegisterVersion(ctx, f.cluster)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, scaleDownInitialVersion, f.cluster.Status.CurrentVersion)
	require.Equal(t, &api.VoterPoolIdentity{}, f.cluster.Status.ServingVoters())
	require.Nil(t, f.cluster.Status.BlueGreen)
	require.NoError(t, f.operator.Get(ctx, key, live))
	require.NotContains(t, live.Annotations, constants.AnnotationOpenBaoOwnerUID)
	stamped := f.reconcile(t)
	require.Equal(t, string(f.cluster.UID), stamped.Annotations[constants.AnnotationOpenBaoOwnerUID])
	require.Equal(t, live.UID, stamped.UID)
	require.Equal(t, live.Spec.Template, stamped.Spec.Template)
	require.Equal(t, live.Spec.Replicas, stamped.Spec.Replicas)
	stamped = f.reconcile(t)
	require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, stamped.Spec.UpdateStrategy.Type)
}
