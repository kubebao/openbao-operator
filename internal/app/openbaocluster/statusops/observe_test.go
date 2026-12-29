package statusops

import (
	"context"
	"fmt"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

func TestGatherStateConfirmsPublicationWithDirectReader(t *testing.T) {
	t.Parallel()
	c, fixture := activePool()
	c.Status.ReadyReplicas = 3
	c.Status.Voters = &openbaov1alpha1.VoterStatus{ReadyReplicas: ptr.To(int32(3))}
	objects := make([]client.Object, 1, 1+len(fixture.Pods))
	objects[0] = fixture.StatefulSet
	for i := range fixture.Pods {
		objects = append(objects, &fixture.Pods[i])
	}
	cached := fake.NewClientBuilder().WithObjects(objects...).Build()
	var reads, lists int
	direct := fake.NewClientBuilder().WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, k client.WithWatch, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
			require.NoError(t, k.Get(ctx, key, o, opts...))
			reads++
			if reads == 2 {
				o.SetResourceVersion("new-publication")
			}
			return nil
		},
		List: func(ctx context.Context, k client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			require.IsType(t, &corev1.PodList{}, list)
			lists++
			return k.List(ctx, list, opts...)
		},
	}).Build()
	state, err := GatherState(t.Context(), logr.Discard(), cached, nil, nil, c, direct)
	require.NoError(t, err)
	require.Equal(t, 2, reads)
	require.Equal(t, 1, lists)
	require.False(t, state.Available())
	result := ApplyPolicy(logr.Discard(), PolicyInput{Cluster: c, Original: c.DeepCopy(), State: state, Now: metav1.Now()})
	require.Equal(t, constants.RequeueShort, result.RequeueAfter)
	require.Nil(t, c.Status.Voters.ReadyReplicas)
	require.Nil(t, c.Status.Voters.UpdatedReplicas)
	require.Equal(t, metav1.ConditionUnknown, findCondition(t, c, openbaov1alpha1.ConditionAvailable).Status)
}

func TestGatherState_CollectsDataPVCStorageClasses(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))

	className := "gp3"
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "example",
			Namespace: "default",
		},
	}
	dataPVC := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "data-example-0",
			Namespace: "default",
			Labels: map[string]string{
				"openbao.org/cluster": "example",
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: &className,
		},
	}
	otherPVC := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "scratch-volume",
			Namespace: "default",
			Labels: map[string]string{
				"openbao.org/cluster": "example",
			},
		},
	}

	cluster.UID = "current"
	require.NoError(t, resourceownership.SetOwnerUIDAnnotation(dataPVC, cluster))
	pending := dataPVC.DeepCopy()
	pending.Name = "data-example-read-0"
	pending.Status.Phase = corev1.ClaimPending
	bound := pending.DeepCopy()
	bound.Name = "data-example-read-1"
	bound.Status.Phase = corev1.ClaimBound
	foreign := bound.DeepCopy()
	foreign.Name = "data-example-read-2"
	foreign.Annotations = nil
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, dataPVC, otherPVC, pending, bound, foreign).Build()
	state, err := GatherState(context.Background(), logr.Discard(), reader, nil, nil, cluster, nil)
	require.NoError(t, err)
	require.Equal(t, 1, state.DataPVCCount)
	require.Equal(t, 2, state.ReadReplicaDataPVCCount)
	require.Equal(t, int32(1), state.ReadReplicaBoundPVCs)
	require.Equal(t, []string{"gp3"}, state.DataPVCStorageClassNames)
	require.False(t, state.DataPVCStorageClassUnset)
}

func TestGatherState_ObservesReadServingAndMembership(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "example",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Replicas: 3,
			ReadReplicas: &openbaov1alpha1.ReadReplicaConfig{
				Replicas: 2,
			},
		},
	}

	readStatefulSet := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "example-read",
			Namespace: "default",
		},
		Status: appsv1.StatefulSetStatus{
			ReadyReplicas: 2,
		},
	}
	voterStatefulSet := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "example",
			Namespace: "default",
		},
		Status: appsv1.StatefulSetStatus{
			ReadyReplicas: 3,
		},
	}

	readPod0 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "example-read-0",
			Namespace: "default",
			Labels: map[string]string{
				"app.kubernetes.io/instance":   "example",
				"app.kubernetes.io/name":       "openbao",
				"app.kubernetes.io/managed-by": "openbao-operator",
				"openbao.org/cluster":          "example",
				"openbao.org/workload-pool":    constants.LabelValueOpenBaoWorkloadPoolReadReplica,
			},
		},
		Status: corev1.PodStatus{
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
	readPod1 := readPod0.DeepCopy()
	readPod1.Name = "example-read-1"

	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, voterStatefulSet, readStatefulSet, readPod0, readPod1).Build()
	factory := func(_ context.Context, _ *openbaov1alpha1.OpenBaoCluster, podName string) (PodObserver, error) {
		return fakePodObserver{
			health: map[string]*portopenbao.HealthStatus{
				"example-read-0": {Initialized: true, Sealed: false, Standby: true},
				"example-read-1": {Initialized: true, Sealed: false, Standby: true},
			},
			podName: podName,
		}, nil
	}
	membership := fakeMembershipRuntime{
		config: &portopenbao.RaftConfigurationResponse{
			Config: portopenbao.RaftConfiguration{
				Servers: []portopenbao.RaftServer{
					{NodeID: "example-0", Voter: true},
					{NodeID: "example-read-0", Voter: false},
					{NodeID: "example-read-1", Voter: false},
				},
			},
		},
		autopilot: &portopenbao.RaftAutopilotStateResponse{
			Servers: map[string]portopenbao.RaftAutopilotServerState{
				"example-read-0": {ID: "example-read-0", Healthy: true},
				"example-read-1": {ID: "example-read-1", Healthy: false},
			},
		},
	}

	state, err := GatherState(context.Background(), logr.Discard(), reader, factory, membership, cluster, nil)
	require.NoError(t, err)
	require.True(t, state.ReadServingKnown)
	require.True(t, state.ReadServingAvailable)
	require.True(t, state.ReadReplicaMembershipKnown)
	require.EqualValues(t, 2, state.ReadReplicaRegisteredReplicas)
	require.True(t, state.ReadReplicaAutopilotKnown)
	require.EqualValues(t, 1, state.ReadReplicaHealthyReplicas)
}

func TestGatherState_FollowsVotersAcrossStrategyChanges(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "default", UID: "cluster"},
		Spec:       openbaov1alpha1.OpenBaoClusterSpec{Replicas: 3},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			AcceptedUpgradeStrategy: openbaov1alpha1.UpdateStrategyBlueGreen,
			BlueGreen: &openbaov1alpha1.BlueGreenStatus{
				BlueControllerRevision: "blue-controller-revision",
				GreenRevision:          "green-revision",
				GreenReplicas:          5,
				Phase:                  openbaov1alpha1.PhaseDemotingBlue,
			},
		},
	}
	labelsForPod := func(controllerRevision, revision string) map[string]string {
		podLabels := resourceidentity.VoterPodSelectorLabelsWithRevision(cluster, revision)
		podLabels[appsv1.ControllerRevisionHashLabelKey] = controllerRevision
		return podLabels
	}
	bluePod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "example-0", Namespace: cluster.Namespace,
		Labels: labelsForPod("blue-controller-revision", ""),
	}}
	greenPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "example-green-revision-0", Namespace: cluster.Namespace,
		Labels: labelsForPod("green-controller-revision", "green-revision"),
	}}
	ownedSet := func(name string, pod *corev1.Pod, ready int32) *appsv1.StatefulSet {
		sts := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cluster.Namespace, UID: types.UID(name), Generation: 1,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))},
				Annotations:     map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)}},
			Spec:   appsv1.StatefulSetSpec{Replicas: ptr.To(int32(1))},
			Status: appsv1.StatefulSetStatus{ObservedGeneration: 1, Replicas: 1, ReadyReplicas: ready},
		}
		sts.Spec.Template.Labels = pod.Labels
		pod.UID = types.UID(pod.Name)
		pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
		condition := corev1.ConditionFalse
		if ready == 1 {
			condition = corev1.ConditionTrue
		}
		pod.Status.Phase = corev1.PodRunning
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: condition}}
		return sts
	}
	blue := ownedSet("example", bluePod, 0)
	green := ownedSet("example-green-revision", greenPod, 1)
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(blue, green, bluePod, greenPod).Build()
	checkVoters := func(t *testing.T, want *appsv1.StatefulSet, wantPod *corev1.Pod) {
		t.Helper()
		state, err := GatherState(t.Context(), logr.Discard(), reader, nil, nil, cluster, nil)
		require.NoError(t, err)
		require.NotNil(t, state.StatefulSet)
		require.Equal(t, want.Name, state.StatefulSet.Name)
		require.Equal(t, *want.Spec.Replicas, state.PublishedReplicas)
		require.Equal(t, &want.Status.ReadyReplicas, state.ReadyReplicas)
		require.Equal(t, want == green, state.Available())
		require.Len(t, state.Pods, 1)
		require.Equal(t, wantPod.Name, state.Pods[0].Name)
		require.NotNil(t, state.Pod0)
		require.Equal(t, wantPod.Name, state.Pod0.Name)
	}

	// Before cleanup, Green cannot replace the original Blue voters.
	checkVoters(t, blue, bluePod)
	cluster.Status.BlueGreen.BlueControllerRevision = ""
	checkVoters(t, blue, bluePod)
	cluster.Status.BlueGreen.BlueControllerRevision = "stale"
	unconfirmed, err := GatherState(t.Context(), logr.Discard(), reader, nil, nil, cluster, nil)
	require.NoError(t, err)
	require.Nil(t, unconfirmed.ReadyReplicas)
	require.Empty(t, unconfirmed.Pods)
	cluster.Status.BlueGreen.Phase = openbaov1alpha1.PhaseCleanup
	checkVoters(t, green, greenPod)

	// A switch to RollingUpdate keeps the promoted StatefulSet and its Pods.
	cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyRollingUpdate
	cluster.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{
		Phase: openbaov1alpha1.PhaseIdle, BlueRevision: "green-revision",
	}
	checkVoters(t, green, greenPod)
}

type fakePodObserver struct {
	health  map[string]*portopenbao.HealthStatus
	podName string
}

func (f fakePodObserver) Health(context.Context) (*portopenbao.HealthStatus, error) {
	health, ok := f.health[f.podName]
	if !ok {
		return nil, fmt.Errorf("missing health for pod %s", f.podName)
	}
	return health, nil
}

type fakeMembershipRuntime struct {
	config    *portopenbao.RaftConfigurationResponse
	autopilot *portopenbao.RaftAutopilotStateResponse
	err       error
}

func (f fakeMembershipRuntime) ReadRaftConfiguration(context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster) (*portopenbao.RaftConfigurationResponse, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.config, nil
}

func (f fakeMembershipRuntime) ReadRaftAutopilotState(context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster) (*portopenbao.RaftAutopilotStateResponse, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.autopilot, nil
}
