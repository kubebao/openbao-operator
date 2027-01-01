package openbaocluster

import (
	"context"
	"fmt"
	"maps"
	"strconv"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	bao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"github.com/kubebao/openbao-operator/test/lifecycle/history"
	"github.com/kubebao/openbao-operator/test/simulation"
)

const (
	initialRevision = "original"
	editedRevision  = "edited"
	editKey         = "example.org/change"
)

// The API store and pending replacements outlive the controller process.
// Only the two test adapters below construct private production reconcilers.
type voterWorld struct {
	t              *testing.T
	store          client.Client
	req            reconcile.Request
	schedule       *simulation.Schedule
	start          time.Time
	lifecycleCalls int
	unavailable    int
	trace          history.Trace
	raft           history.Sample
	scenario       rolloutScenario
	committed      []int32
	faultUsed      bool
	restarted      bool
	caughtUp       bool
	settled        bool
	reference      struct {
		value  string
		sample int
	}
	availableObserved bool
	pending           bool
	published         bool
	online            []history.Finding
	cache             *simulation.View[*api.OpenBaoCluster]
	reader            *voterReader
	held              bool
	wakeDropped       bool
	subject           history.Subject
}

func newVoterWorld(t *testing.T) *voterWorld {
	t.Helper()
	return newServingWorld(t, 3)
}

func newServingWorld(t *testing.T, replicas int32) *voterWorld {
	t.Helper()
	t.Setenv(constants.EnvOperatorVersion, "1.2.3")
	cluster := &api.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name: "bao", Namespace: "default", UID: "cluster", Generation: 1, Finalizers: []string{api.OpenBaoClusterFinalizer},
		},
		Spec: api.OpenBaoClusterSpec{
			Profile: api.ProfileDevelopment, Replicas: replicas, Version: "2.7.2", Image: "openbao/openbao:2.7.2",
			Storage:       api.StorageConfig{Size: "10Gi"},
			InitContainer: &api.InitContainerConfig{Image: "openbao-init:test"},
			Network:       &api.NetworkConfig{APIServerCIDR: "10.43.0.1/32", APIServerEndpointIPs: []string{"192.0.2.10"}},
			Unseal:        &api.UnsealConfig{Type: "static"},
		},
	}
	owner := *metav1.NewControllerRef(cluster, api.GroupVersion.WithKind("OpenBaoCluster"))
	key := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: resourceidentity.UnsealSecretName(cluster), Namespace: cluster.Namespace, UID: "key",
		Labels:          resourceidentity.Labels(cluster),
		Annotations:     map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)},
		OwnerReferences: []metav1.OwnerReference{owner},
	}}
	tls := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: resourceidentity.TLSServerSecretName(cluster), Namespace: cluster.Namespace, UID: "server-tls",
	}}
	c := fake.NewClientBuilder().WithScheme(newOpenBaoClusterTestScheme(t)).WithReturnManagedFields().
		WithObjects(cluster, key, tls).WithStatusSubresource(cluster).Build()
	return &voterWorld{t: t, store: c, req: reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}}
}

// The StatefulSet controller creates claims only after the workload exists.
// Preexisting claims indicate retained data and require a recovery decision.
func (w *voterWorld) createClaim(cluster *api.OpenBaoCluster, i int32) {
	w.t.Helper()
	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: cluster.Namespace, Name: fmt.Sprintf("data-%s-%d", cluster.Name, i), UID: types.UID(fmt.Sprintf("claim-%d", i)),
			Labels:      resourceidentity.Labels(cluster),
			Annotations: map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)},
		},
		Spec: corev1.PersistentVolumeClaimSpec{Resources: corev1.VolumeResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")},
		}},
	}
	require.NoError(w.t, w.store.Create(w.t.Context(), claim))
	claim.Status.Capacity = claim.Spec.Resources.Requests.DeepCopy()
	claim.Status.Phase = corev1.ClaimBound
	require.NoError(w.t, w.store.Status().Update(w.t.Context(), claim))
}

func (w *voterWorld) cluster() *api.OpenBaoCluster {
	w.t.Helper()
	cluster := &api.OpenBaoCluster{}
	require.NoError(w.t, w.store.Get(w.t.Context(), w.req.NamespacedName, cluster))
	return cluster
}

func (w *voterWorld) set() *appsv1.StatefulSet {
	w.t.Helper()
	set := &appsv1.StatefulSet{}
	require.NoError(w.t, w.store.Get(w.t.Context(), w.req.NamespacedName, set))
	return set
}

func (w *voterWorld) pod(set *appsv1.StatefulSet, i int32, revision string) {
	w.t.Helper()
	name := fmt.Sprintf("%s-%d", set.Name, i)
	template := set.Spec.Template.DeepCopy()
	labels := maps.Clone(template.Labels)
	labels[appsv1.StatefulSetRevisionLabel] = revision
	labels[bao.LabelVersion] = "2.7.2"
	labels[bao.LabelActive] = strconv.FormatBool(i == 0)
	labels[bao.LabelSealed] = "false"
	labels[bao.LabelInitialized] = "true"
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: set.Namespace, UID: types.UID(name + "-" + revision),
			Labels: labels, Annotations: template.Annotations,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
		},
		Spec:   template.Spec,
		Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
	pod.Spec.NodeName = "simulated-node"
	pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
		Name: "data", VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data-" + name},
		},
	})
	require.NoError(w.t, w.store.Create(w.t.Context(), pod))
}

// Lifecycle chooses the initial population and when to grow it. The actors
// supply Kubernetes status and report initialization after the first voter.
func (w *voterWorld) install(lifecycle reconcile.Reconciler) {
	w.t.Helper()
	ctx := w.t.Context()

	var ready int32
	for range 8 {
		_, err := lifecycle.Reconcile(ctx, w.req)
		require.NoError(w.t, err)
		set := &appsv1.StatefulSet{}
		if err := w.store.Get(ctx, w.req.NamespacedName, set); err != nil {
			require.NoError(w.t, client.IgnoreNotFound(err))
			continue
		}
		cluster := w.cluster()
		require.NotNil(w.t, set.Spec.Replicas)
		replicas := *set.Spec.Replicas
		require.GreaterOrEqual(w.t, replicas, ready)
		require.LessOrEqual(w.t, replicas, cluster.Spec.Replicas)
		if replicas == ready {
			continue
		}
		if ready == 0 {
			set.UID = "voters"
			// The fake client omits the API server's default on creation.
			if set.Spec.UpdateStrategy.Type == "" {
				set.Spec.UpdateStrategy.Type = appsv1.RollingUpdateStatefulSetStrategyType
			}
		}
		set.Generation++
		require.NoError(w.t, w.store.Update(ctx, set))
		for i := ready; i < replicas; i++ {
			w.createClaim(cluster, i)
			w.pod(set, i, initialRevision)
		}
		set.Status = appsv1.StatefulSetStatus{
			ObservedGeneration: set.Generation, Replicas: replicas, ReadyReplicas: replicas,
			CurrentReplicas: replicas, UpdatedReplicas: replicas, AvailableReplicas: replicas,
			CurrentRevision: initialRevision, UpdateRevision: initialRevision,
		}
		require.NoError(w.t, w.store.Status().Update(ctx, set))
		if ready == 0 {
			cluster.Status.Initialized = true
			require.NoError(w.t, w.store.Status().Update(ctx, cluster))
		}
		ready = replicas
		if ready == cluster.Spec.Replicas {
			return
		}
	}
	w.t.Fatalf("initial workload did not converge, ready %d", ready)
}

func (w *voterWorld) edit() error {
	cluster := w.cluster()
	cluster.Generation++
	cluster.Spec.PodMetadata = &api.PodMetadataConfig{Annotations: map[string]string{editKey: editedRevision}}
	if err := w.store.Update(w.t.Context(), cluster); err != nil {
		return err
	}
	return w.schedule.Trigger(0, string(history.Lifecycle))
}

// The external StatefulSet actor acknowledges the published template only
// after the API has stored it under OnDelete.
func (w *voterWorld) observePublication() error {
	w.t.Helper()
	set := w.set()
	require.Equal(w.t, editedRevision, set.Spec.Template.Annotations[editKey])
	require.Equal(w.t, appsv1.OnDeleteStatefulSetStrategyType, set.Spec.UpdateStrategy.Type)
	set.Generation++
	ctx := w.t.Context()
	require.NoError(w.t, w.store.Update(ctx, set))
	set.Status.ObservedGeneration = set.Generation
	set.Status.UpdateRevision = editedRevision
	set.Status.UpdatedReplicas = 0
	require.NoError(w.t, w.store.Status().Update(ctx, set))
	w.published = true
	require.NoError(w.t, w.schedule.After(time.Second, "replicate", w.replicate))
	require.NoError(w.t, w.schedule.Trigger(0, string(history.Health)))
	return w.schedule.Trigger(0, string(history.Lifecycle))
}

func (w *voterWorld) bind() (*lifecycleReconciler, *healthReconciler) {
	reader := &voterReader{Reader: w.store, world: w}
	c := &rolloutClient{Client: w.store, world: w, cache: simulation.NewView((*api.OpenBaoCluster).DeepCopy)}
	w.cache = c.cache
	w.reader = reader
	applications := app.NewRuntimeApplications(app.RuntimeApplicationsConfig{
		Kubernetes: app.RuntimeKubernetesConfig{Client: c, APIReader: reader, Scheme: c.Scheme(), OperatorNamespace: "openbao-operator-system"},
		OpenBao:    app.RuntimeOpenBaoConfig{Raft: &rolloutRaft{world: w, reader: reader}},
	})
	parent := &OpenBaoClusterReconciler{
		Client: c, ControllerRuntime: ControllerRuntime{SingleTenantMode: true, APIReader: reader},
		Applications: applications,
	}
	return &lifecycleReconciler{parent: parent}, &healthReconciler{parent: parent}
}

func (w *voterWorld) seedRaft(replicas int) {
	w.t.Helper()
	w.raft = history.Sample{Authenticated: true, Leader: "bao-0", Configuration: 7, Term: 3}
	for i := range replicas {
		name := fmt.Sprintf("bao-%d", i)
		w.raft.Voters = append(w.raft.Voters, history.Peer{
			Name: name, PodUID: name + "-original", Healthy: true, Index: 2000, Contact: time.Millisecond,
		})
	}
}

// This installation is already initialized. No scale-down or administrative
// Raft action is part of an ordinary three-voter template change.
type rolloutRaft struct {
	app.RuntimeRaft
	world         *voterWorld
	reader        *voterReader
	configuration *bao.RaftConfiguration
}

func (r *rolloutRaft) PrepareVoterStepDown(_ context.Context, _ *api.OpenBaoCluster, name string) (bao.LeaderStepDown, error) {
	require.Equal(r.world.t, r.world.raft.Leader, name)
	return r, nil
}

func (r *rolloutRaft) StepDownLeader(context.Context) error {
	w := r.world
	require.Equal(w.t, []int32{2, 1}, w.committed)
	w.raft.Leader = "bao-1"
	w.raft.Term++
	return w.schedule.After(6*time.Second, "observe election", w.replicate)
}

func (r *rolloutRaft) ReadRaftConfiguration(
	_ context.Context, _ logr.Logger, cluster *api.OpenBaoCluster,
) (*bao.RaftConfigurationResponse, error) {
	s := r.world.raft
	cfg := bao.RaftConfiguration{Index: s.Configuration}
	for _, peer := range s.Voters {
		cfg.Servers = append(cfg.Servers, bao.RaftServer{
			NodeID: peer.Name, Voter: true, Leader: peer.Name == s.Leader,
			Address: fmt.Sprintf("%s.%s.%s.svc:8201", peer.Name, cluster.Name, cluster.Namespace),
		})
	}
	if r.world.recording() {
		r.configuration = &cfg
	}
	return &bao.RaftConfigurationResponse{Config: cfg}, nil
}

func (r *rolloutRaft) ReadRaftAutopilotState(context.Context, logr.Logger, *api.OpenBaoCluster) (*bao.RaftAutopilotStateResponse, error) {
	s := r.world.raft

	state := &bao.RaftAutopilotStateResponse{Leader: s.Leader, Healthy: true, Servers: make(map[string]bao.RaftAutopilotServerState)}
	for _, peer := range s.Voters {
		state.Voters = append(state.Voters, peer.Name)
		state.Servers[peer.Name] = bao.RaftAutopilotServerState{
			ID: peer.Name, Healthy: peer.Healthy, NodeStatus: "alive", LastContact: peer.Contact.String(), LastTerm: s.Term, LastIndex: peer.Index,
		}
		state.Healthy = state.Healthy && peer.Healthy
	}
	if r.world.recording() {
		r.reader.record()
		r.recordSample(state, s)
		r.configuration = nil
	}
	return state, nil
}

// Autopilot identifies a member by name. Keep the synthetic source UID
// attached to the response separately from the workload the controller
// observed. A delayed response still belongs to the old Pod. The UID is
// provenance for the verifier and is never sent to the controller.
func (r *rolloutRaft) recordSample(state *bao.RaftAutopilotStateResponse, source history.Sample) {
	sample := history.Sample{Authenticated: source.Authenticated, Leader: state.Leader, Term: state.Servers[state.Leader].LastTerm}
	if r.configuration != nil {
		sample.Configuration = r.configuration.Index
		for _, member := range r.configuration.Servers {
			peer := state.Servers[member.NodeID]
			age, err := time.ParseDuration(peer.LastContact)
			require.NoError(r.world.t, err)
			observed := history.Peer{Name: peer.ID, Index: peer.LastIndex, Contact: age, Healthy: peer.Healthy}
			for _, origin := range source.Voters {
				if origin.Name == member.NodeID {
					observed.PodUID = origin.PodUID
				}
			}
			sample.Voters = append(sample.Voters, observed)
		}
	}
	r.reader.lastSample = r.world.record(history.Event{Kind: history.Sampled, Actor: history.Lifecycle, Sample: sample})
}

// The recorder uses the resource reads delivered to Lifecycle. A read by
// Health or the scenario itself cannot justify a release.
type voterReader struct {
	client.Reader
	world      *voterWorld
	view       history.View
	lastSample int
	readSet    bool
	readPods   [3]bool
}

func (r *voterReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := r.Reader.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	if !r.world.recording() {
		return nil
	}
	switch v := obj.(type) {
	case *api.OpenBaoCluster:
		r.world.subject.ClusterUID = string(v.UID)
		r.view.ClusterGeneration = v.Generation
	case *appsv1.StatefulSet:
		if key == r.world.req.NamespacedName && v.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType {
			r.readSet = true
			r.world.subject.SetUID = string(v.UID)
			r.view.SetGeneration = v.Generation
			r.view.ObservedGeneration = v.Status.ObservedGeneration
			r.view.ResourceVersion = v.ResourceVersion
			// Only a live read can link this process to a stored reference.
			// The trace carries the source event ID, never annotation data.
			ref := r.world.reference
			r.view.RecoveredSample = 0
			if ref.value != "" && v.Annotations[constants.AnnotationVoterRolloutObservation] == ref.value &&
				r.world.trace.Events[ref.sample-1].Process != r.world.schedule.Process() {
				r.view.RecoveredSample = ref.sample
			}
			r.world.subject.Revision = v.Status.UpdateRevision
			// In this schedule the old voters form a contiguous prefix.
			r.view.Partition = *v.Spec.Replicas - v.Status.UpdatedReplicas
			if r.view.Pods == nil {
				r.view.Pods = make([]history.Pod, *v.Spec.Replicas)
			}
		}
	case *corev1.Pod:
		for i := range r.view.Pods {
			if v.Name != fmt.Sprintf("%s-%d", r.world.req.Name, i) {
				continue
			}
			p := history.Pod{Name: v.Name, UID: string(v.UID), Revision: v.Labels[appsv1.StatefulSetRevisionLabel]}
			for _, c := range v.Status.Conditions {
				if c.Type == corev1.PodReady {
					p.Ready = c.Status == corev1.ConditionTrue
				}
			}
			r.readPods[i] = true
			r.view.Pods[i] = p
		}
	}
	return nil
}

func (r *voterReader) record() {
	if !r.readSet || r.readPods != [3]bool{true, true, true} {
		return
	}
	r.world.record(history.Event{Kind: history.Observed, Actor: history.Lifecycle, View: r.view})
	r.readSet = false
	r.readPods = [3]bool{}
}

type rolloutClient struct {
	client.Client
	world *voterWorld
	cache *simulation.View[*api.OpenBaoCluster]
}

// Health receives a snapshot of the cluster for each independent dispatch.
// Lifecycle reads the live object through voterReader.
func (c *rolloutClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if cluster, ok := obj.(*api.OpenBaoCluster); ok && key == c.world.req.NamespacedName &&
		c.world.schedule != nil && c.world.schedule.Current().Name == string(history.Health) {
		if snapshot, ok := c.cache.Read(); ok {
			*cluster = *snapshot
			return nil
		}
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func (w *voterWorld) recording() bool {
	return w.schedule != nil && w.schedule.Current().Name == string(history.Lifecycle)
}

func (w *voterWorld) record(e history.Event) int {
	e.Subject = w.subject
	e.Process = w.schedule.Process()
	e.At = w.schedule.Now().Sub(w.start)
	return w.trace.Record(e)
}
