//go:build integration

package integration

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	bao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

const (
	scaleDownFixtureVersion     = "2.7.2"
	scaleDownReader             = "reader"
	scaleDownBeforeRead         = "before-read"
	scaleDownMaintenanceRestore = "maintenance-with-restore"
	scaleDownPaused             = "paused"
	scaleDownAnnotation         = "annotation"
)

type scaleDownMembership struct {
	voterScaleDownRecorder
	voters, readers int
	configReads     int
	index           uint64
}

func (r *scaleDownMembership) ReadRaftConfiguration(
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

func (r *scaleDownMembership) ReadRaftAutopilotState(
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

type voterScaleDownFixture struct {
	cluster  *api.OpenBaoCluster
	operator client.WithWatch
	raft     *scaleDownMembership
	deps     app.InfraDependencies
	original *appsv1.StatefulSet
}

func newVoterScaleDownFixture(t *testing.T, replicas int32) *voterScaleDownFixture {
	t.Helper()
	return newVoterScaleDownFixtureWithSetup(t, replicas, nil)
}

func newVoterScaleDownFixtureWithSetup(
	t *testing.T, replicas int32, setup func(*api.OpenBaoCluster),
) *voterScaleDownFixture {
	t.Helper()
	ns := newTestNamespace(t)
	waitForOpenBaoClusterAdmissionPolicies(t, ns)
	cluster := newMinimalClusterObj(ns, "voters")
	cluster.Spec.Replicas = replicas
	cluster.Spec.Version = scaleDownFixtureVersion
	cluster.Spec.Image = "openbao/openbao:" + cluster.Spec.Version
	if setup != nil {
		setup(cluster)
	}
	require.NoError(t, k8sClient.Create(ctx, cluster))
	createTLSSecret(t, ns, cluster.Name)
	bootstrapBeforeInitialization(t, cluster)
	updateClusterStatus(t, cluster, func(s *api.OpenBaoClusterStatus) {
		s.Initialized = true
		s.CurrentVersion = cluster.Spec.Version
	})
	operator := newControllerClient(t)
	raft := &scaleDownMembership{voters: int(replicas), index: 2000}
	deps := app.InfraDependencies{
		Kubernetes: app.InfraKubernetesRuntime{
			Client: operator, APIReader: operator, Scheme: k8sScheme, OperatorNamespace: "openbao-operator-system",
		},
		OIDC: app.InfraOIDCRuntime{
			OIDCIssuer: cfg.Host, OIDCDiscoveryURL: cfg.Host, OIDCDiscoveryCAPEM: string(cfg.CAData),
		},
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

func (f *voterScaleDownFixture) reconcile(t *testing.T) *appsv1.StatefulSet {
	t.Helper()
	key := client.ObjectKeyFromObject(f.cluster)
	require.NoError(t, k8sClient.Get(ctx, key, f.cluster))
	_, err := app.NewInfraReconciler(f.deps).Reconcile(ctx, logr.Discard(), f.cluster)
	require.NoError(t, err)
	sts := &appsv1.StatefulSet{}
	require.NoError(t, k8sClient.Get(ctx, key, sts))
	return sts
}

func installStatefulSetMutationPolicy(t *testing.T) {
	t.Helper()
	for name, object := range map[string]client.Object{
		"openbao-lock-controller-statefulset-mutations.yaml":         &admissionv1.ValidatingAdmissionPolicy{},
		"openbao-lock-controller-statefulset-mutations-binding.yaml": &admissionv1.ValidatingAdmissionPolicyBinding{},
	} {
		data, err := os.ReadFile(filepath.Join("..", "..", "config", "policy", name))
		require.NoError(t, err)
		require.NoError(t, yaml.Unmarshal(data, object))
		require.NoError(t, k8sClient.Create(ctx, object))
		t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), object) })
	}
}

func (f *voterScaleDownFixture) reportReadyReadPool(t *testing.T) *appsv1.StatefulSet {
	t.Helper()
	cluster := f.cluster
	reader := &appsv1.StatefulSet{}
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: resourceidentity.ReadReplicaStatefulSetName(cluster)}
	require.NoError(t, k8sClient.Get(ctx, key, reader))
	require.Equal(t, cluster.Spec.Image, reader.Annotations[constants.AnnotationResolvedMainImage])
	f.reportSettledPool(t, reader)
	return reader
}

func (f *voterScaleDownFixture) reportSettledPool(t *testing.T, sts *appsv1.StatefulSet) {
	t.Helper()
	reportScaleDownPods(t, sts, f.cluster.Spec.Version)
	sts.Status.CurrentRevision, sts.Status.CurrentReplicas = sts.Status.UpdateRevision, *sts.Spec.Replicas
	require.NoError(t, k8sClient.Status().Update(ctx, sts))
}

func markDepartingPodUnavailable(t *testing.T, sts *appsv1.StatefulSet) {
	t.Helper()
	key := client.ObjectKey{Namespace: sts.Namespace, Name: fmt.Sprintf("%s-%d", sts.Name, *sts.Spec.Replicas-1)}
	victim := &corev1.Pod{}
	require.NoError(t, k8sClient.Get(ctx, key, victim))
	victim.Status.Conditions[0].Status = corev1.ConditionFalse
	require.NoError(t, k8sClient.Status().Update(ctx, victim))
	sts.Status.ObservedGeneration = sts.Generation
	sts.Status.ReadyReplicas--

	require.NoError(t, k8sClient.Status().Update(ctx, sts))
}

func reportScaleDownPods(t *testing.T, sts *appsv1.StatefulSet, version string) {
	t.Helper()
	replicas := *sts.Spec.Replicas
	sts.Status = appsv1.StatefulSetStatus{
		ObservedGeneration: sts.Generation, Replicas: replicas, ReadyReplicas: replicas, CurrentReplicas: replicas,
		UpdatedReplicas: replicas, CurrentRevision: "old", UpdateRevision: "new",
	}
	require.NoError(t, k8sClient.Status().Update(ctx, sts))
	creator := newPrivilegedImpersonatedClient(t, "system:serviceaccount:kube-system:statefulset-controller")
	owner := metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))
	for ordinal := range replicas {
		template := sts.Spec.Template.DeepCopy()
		name := fmt.Sprintf("%s-%d", sts.Name, ordinal)
		template.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.UpdateRevision
		template.Labels[bao.LabelVersion] = version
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

type voterScaleDownRecorder struct {
	steps         [][2]int32
	afterPrepare  func()
	beforeChange  func()
	alreadyAbsent bool
}

func (r *voterScaleDownRecorder) PrepareScaleDown(
	callCtx context.Context, _ logr.Logger, _ *api.OpenBaoCluster, _ string, from, to int32,
	check func(context.Context) error,
) (bool, error) {
	if r.beforeChange != nil {
		r.beforeChange()
	}
	if err := check(callCtx); err != nil {
		return false, err
	}
	r.steps = append(r.steps, [2]int32{from, to})
	if r.afterPrepare != nil {
		r.afterPrepare()
	}
	return !r.alreadyAbsent, nil
}
