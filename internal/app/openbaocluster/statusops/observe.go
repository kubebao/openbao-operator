package statusops

import (
	"cmp"
	"context"
	"fmt"
	"net"
	"slices"
	"strings"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/workload"
)

// PodObserver exposes pod-local health observation used for read-serving state.
type PodObserver interface {
	Health(ctx context.Context) (*portopenbao.HealthStatus, error)
}

// PodObserverFactory constructs pod-local observers for OpenBao pods.
type PodObserverFactory func(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, podName string) (PodObserver, error)

// MembershipRuntime exposes authenticated raft membership reads.
type MembershipRuntime interface {
	ReadRaftConfiguration(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (*portopenbao.RaftConfigurationResponse, error)
	ReadRaftAutopilotState(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (*portopenbao.RaftAutopilotStateResponse, error)
}

// Dependencies supplies the readers for one Health observation.
type Dependencies struct {
	Reader client.Reader
	// PoolReader bypasses the cache for serving pools and their Pods.
	// If unset, Health uses Reader for all Kubernetes observations.
	PoolReader         client.Reader
	PodObserverFactory PodObserverFactory
	MembershipRuntime  MembershipRuntime
}

// GatherState observes the cluster before the status policy runs.
func (d Dependencies) GatherState(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
) (*StatusState, error) {
	if d.Reader == nil {
		return nil, fmt.Errorf("status reader dependency is required")
	}
	state := &StatusState{}

	if err := gatherBackupState(ctx, d.Reader, cluster, state); err != nil {
		return nil, err
	}

	pools := cmp.Or(d.PoolReader, d.Reader)
	if err := gatherReadReplicaSet(ctx, pools, cluster, state); err != nil {
		logger.Info("Failed to observe read-replica readiness", "error", err)
	}

	if err := gatherPVCState(ctx, d.Reader, cluster, state); err != nil {
		return nil, err
	}

	gatherReadServingState(ctx, logger, pools, d.PodObserverFactory, cluster, state)
	gatherRaftMembershipState(ctx, logger, d.MembershipRuntime, cluster, state)
	gatherReadReplicaAutopilotHealthState(ctx, logger, d.MembershipRuntime, cluster, state)

	// A repeated cache read cannot confirm the publication across a Pod list.
	voters, err := workload.ObserveServingVoters(ctx, pools, cluster)
	if err != nil {
		return nil, fmt.Errorf("observe serving voters for %s/%s: %w", cluster.Namespace, cluster.Name, err)
	}
	state.ServingVoters = voters
	observeVoterLabels(state)
	return state, nil
}

func gatherBackupState(
	ctx context.Context,
	reader client.Reader,
	cluster *openbaov1alpha1.OpenBaoCluster,
	state *StatusState,
) error {
	jobList := &batchv1.JobList{}
	if err := reader.List(ctx, jobList, client.InNamespace(cluster.Namespace), client.MatchingLabels{
		constants.LabelAppInstance:      cluster.Name,
		constants.LabelAppManagedBy:     constants.LabelValueAppManagedByOpenBaoOperator,
		constants.LabelOpenBaoCluster:   cluster.Name,
		constants.LabelOpenBaoComponent: constants.ComponentBackup,
	}); err != nil {
		return fmt.Errorf("failed to list backup Jobs for OpenBaoCluster %s/%s: %w", cluster.Namespace, cluster.Name, err)
	}

	selectedActiveJobName := ""
	for i := range jobList.Items {
		job := &jobList.Items[i]
		if job.Status.Succeeded != 0 || job.Status.Failed != 0 {
			continue
		}
		if selectedActiveJobName == "" || job.Name < selectedActiveJobName {
			selectedActiveJobName = job.Name
		}
	}
	if selectedActiveJobName != "" {
		state.BackupJobName = selectedActiveJobName
		state.BackupInProgress = true
	}

	return nil
}

func gatherPVCState(ctx context.Context, reader client.Reader, cluster *openbaov1alpha1.OpenBaoCluster, state *StatusState) error {
	claims, err := workload.ListDataClaims(ctx, reader, cluster)
	if err != nil {
		return err
	}
	spec := &cluster.Spec
	state.voterClaims = observeClaims(spec, claims, constants.LabelValueOpenBaoWorkloadPoolVoter, spec.Replicas)
	state.readerClaims = observeClaims(spec, claims, constants.LabelValueOpenBaoWorkloadPoolReadReplica, portworkload.DesiredReaders(spec.ReadReplicas))
	return nil
}

type claimInventory struct {
	count   int
	classes []string
	unset   bool
	bound   int32
	ready   *int32
}

// Include retained claims in the storage class check. Only the requested
// ordinals can demonstrate that an expansion has finished.
func observeClaims(spec *openbaov1alpha1.OpenBaoClusterSpec, claims []workload.DataClaim, pool string, desired int32) claimInventory {
	var inv claimInventory
	storage, err := portworkload.ResolveDataStorage(spec, pool)
	if err == nil && desired > 0 {
		inv.ready = new(int32)
	}
	for _, claim := range claims {
		if claim.Reader != (pool == constants.LabelValueOpenBaoWorkloadPoolReadReplica) {
			continue
		}
		inv.count++
		name := strings.TrimSpace(ptr.Deref(claim.PVC.Spec.StorageClassName, ""))
		if name == "" {
			inv.unset = true
		} else if !slices.Contains(inv.classes, name) {
			inv.classes = append(inv.classes, name)
		}
		if claim.PVC.Status.Phase == corev1.ClaimBound {
			inv.bound++
		}
		if inv.ready != nil && claim.Ordinal < int64(desired) && claim.ReadyFor(storage) {
			(*inv.ready)++
		}
	}
	slices.Sort(inv.classes)
	return inv
}

func gatherReadReplicaSet(
	ctx context.Context,
	reader client.Reader,
	cluster *openbaov1alpha1.OpenBaoCluster,
	state *StatusState,
) error {
	desired := portworkload.DesiredReaders(cluster.Spec.ReadReplicas)
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: resourceidentity.ReadReplicaStatefulSetName(cluster)}
	installed := cluster.Status.Installation()
	var set appsv1.StatefulSet
	if err := reader.Get(ctx, key, &set); err != nil {
		if !apierrors.IsNotFound(err) {
			state.readerPool = readersUnconfirmed
			return fmt.Errorf("get read StatefulSet %s: %w", key, err)
		}
		if installed != nil && installed.Readers != nil {
			state.readerPool = readersPresent
		}
		state.ReadReplicaReadinessKnown = true
		return nil
	}
	state.readerPool = readersUnconfirmed
	// A replacement can be Ready before recovery accepts its identity.
	if installed != nil && installed.Readers != nil && installed.Readers.StatefulSetUID != string(set.UID) {
		return nil
	}
	if !portworkload.IsReaderSet(cluster, &set) {
		return nil
	}
	// Even if the controller has yet to observe a reduction, readers can
	// still answer an ACME challenge until the last Pod stops.
	if max(*set.Spec.Replicas, set.Status.Replicas, set.Status.CurrentReplicas, set.Status.UpdatedReplicas) > 0 {
		state.readerPool = readersPresent
	}
	if !currentReaderSet(&set) {
		return nil
	}
	state.ReadReplicaStatefulSet = &set
	if state.readerPool == readersUnconfirmed {
		state.readerPool = readersAbsent
	} else if desired == 0 {
		state.readerTemplate = metav1.ConditionFalse
	}

	// While the pool drains, a partial total can include readers outside
	// the request. Only the serving observation can identify those Pods.
	if set.Status.Replicas <= desired || set.Status.ReadyReplicas == 0 || set.Status.ReadyReplicas == set.Status.Replicas {
		state.ReadReplicaReadyReplicas = min(desired, set.Status.ReadyReplicas)
		state.ReadReplicaReadinessKnown = true
	}
	return nil
}

func currentReaderSet(set *appsv1.StatefulSet) bool {
	return (set.Spec.Ordinals == nil || set.Spec.Ordinals.Start == 0) &&
		set.Generation > 0 && set.Status.ObservedGeneration == set.Generation && set.Status.Replicas == *set.Spec.Replicas &&
		set.Status.ReadyReplicas >= 0 && set.Status.ReadyReplicas <= set.Status.Replicas
}

func observeVoterLabels(state *StatusState) {
	for i := range state.Pods {
		pod := &state.Pods[i]
		if pod.Name == state.StatefulSet.Name+"-0" {
			state.Pod0 = pod

			initialized, present, err := portopenbao.ParseBoolLabel(pod.Labels, portopenbao.LabelInitialized)
			if err == nil {
				state.Initialized = initialized
				state.InitializedKnown = present
			}

			sealed, present, err := portopenbao.ParseBoolLabel(pod.Labels, portopenbao.LabelSealed)
			if err == nil {
				state.Sealed = sealed
				state.SealedKnown = present
			}
		}

		active, present, err := portopenbao.ParseBoolLabel(pod.Labels, portopenbao.LabelActive)
		if err == nil && present && active {
			state.LeaderCount++
			if state.LeaderCount == 1 {
				state.LeaderName = pod.Name
			} else {
				state.LeaderName = ""
			}
		}
	}
}

func gatherReadServingState(
	ctx context.Context,
	logger logr.Logger,
	reader client.Reader,
	podObserverFactory PodObserverFactory,
	cluster *openbaov1alpha1.OpenBaoCluster,
	state *StatusState,
) {
	if cluster == nil || state == nil {
		return
	}
	set := state.ReadReplicaStatefulSet
	desired := portworkload.DesiredReaders(cluster.Spec.ReadReplicas)
	if desired <= 0 || set == nil {
		return
	}
	candidate := readersOnRequest(cluster, set, desired)
	probe := podObserverFactory != nil && set.Status.ReadyReplicas > 0
	if !candidate {
		state.readerTemplate = metav1.ConditionFalse
	}
	if !candidate && !probe {
		return
	}
	pods, ok := listReaderPods(ctx, logger, reader, cluster, state)
	if !ok {
		return
	}
	ready, complete, current := readyReaders(set, desired, pods)
	if candidate {
		state.readerTemplate = current
	}
	if !probe {
		return
	}
	state.ReadReplicaReadinessKnown = complete
	state.ReadReplicaReadyReplicas = 0
	if complete {
		state.ReadReplicaReadyReplicas = int32(len(ready))
	}

	available, observed := observeReaderHealth(ctx, logger, podObserverFactory, cluster, ready)
	state.ReadServingAvailable = available
	state.ReadServingKnown = available || complete && observed
}

// One healthy reader establishes availability. A negative observation
// requires a response from every Ready reader.
func observeReaderHealth(
	ctx context.Context, logger logr.Logger, factory PodObserverFactory,
	cluster *openbaov1alpha1.OpenBaoCluster, ready []string,
) (available, observed bool) {
	observed = len(ready) > 0
	for _, name := range ready {
		observer, err := factory(ctx, cluster, name)
		if err != nil || observer == nil {
			logger.Info("Failed to create pod observer for read-replica pod", "pod", name, "error", err)
			observed = false
			continue
		}
		health, err := observer.Health(ctx)
		if err != nil || health == nil {
			logger.Info("Failed to read pod-local health for read-replica pod", "pod", name, "error", err)
			observed = false
			continue
		}
		if health.Initialized && !health.Sealed {
			return true, true
		}
	}
	return false, observed
}

// Reader adoption is independent of readiness. A complete rolling update
// needs both the request generation on the set and the revision on each Pod.
func readersOnRequest(c *openbaov1alpha1.OpenBaoCluster, set *appsv1.StatefulSet, desired int32) bool {
	gen, ok := portworkload.RecordedGeneration(c, set)
	if !ok || gen != c.Generation || set.Status.Replicas != desired || set.Status.UpdatedReplicas != desired ||
		set.Status.CurrentRevision == "" || set.Status.CurrentRevision != set.Status.UpdateRevision {
		return false
	}
	image := portworkload.OpenBaoContainerImage(&set.Spec.Template.Spec)
	// A resumed publication uses the accepted voter probe budget even
	// when the user has since changed the requested startup probe.
	return image != "" && image == set.Annotations[constants.AnnotationResolvedMainImage] &&
		portworkload.StartupProbeFailureThreshold(portworkload.PublishedProbes(set)) == portworkload.StartupProbeFailureThreshold(c.Spec.Probes) &&
		portworkload.PublishedRestartAt(set) == portworkload.RequestedRestartAt(c)
}

// A failed or partial list says nothing about adoption. Readiness from
// the StatefulSet remains usable until a conflicting observation arrives.
func listReaderPods(
	ctx context.Context, logger logr.Logger, reader client.Reader,
	cluster *openbaov1alpha1.OpenBaoCluster, state *StatusState,
) ([]corev1.Pod, bool) {
	var pods corev1.PodList
	if err := reader.List(ctx, &pods,
		client.InNamespace(cluster.Namespace),
		client.MatchingLabels(resourceidentity.ReadReplicaPodSelectorLabels(cluster)),
	); err != nil {
		logger.Info("Failed to list read-replica pods for read-serving observation", "error", err)
		return nil, false
	}
	if pods.Continue != "" || ptr.Deref(pods.RemainingItemCount, 0) != 0 {
		return nil, false
	}
	set := state.ReadReplicaStatefulSet
	var live appsv1.StatefulSet
	if reader.Get(ctx, client.ObjectKeyFromObject(set), &live) != nil || live.UID != set.UID || live.ResourceVersion != set.ResourceVersion {
		state.ReadReplicaReadinessKnown = false
		state.ReadReplicaReadyReplicas = 0
		state.ReadReplicaStatefulSet = nil
		state.readerTemplate = metav1.ConditionUnknown
		state.readerPool = readersUnconfirmed
		return nil, false
	}
	return pods.Items, true
}

func readyReaders(set *appsv1.StatefulSet, desired int32, pods []corev1.Pod) ([]string, bool, metav1.ConditionStatus) {
	updated := int32(0)
	ready := make([]string, 0, len(pods))
	names := make(map[string]bool)
	uids := make(map[types.UID]bool)
	observed := int32(0)
	for i := range pods {
		pod := &pods[i]
		if !currentReaderPod(set, desired, pod) {
			continue
		}
		if names[pod.Name] || uids[pod.UID] {
			return nil, false, metav1.ConditionUnknown
		}
		names[pod.Name], uids[pod.UID] = true, true
		if portworkload.AtPublishedRevision(set, pod) {
			updated++
		}
		status := workload.PodReadiness(pod)
		if status != corev1.ConditionTrue && status != corev1.ConditionFalse {
			continue
		}
		observed++
		if status == corev1.ConditionTrue {
			ready = append(ready, pod.Name)
		}
	}
	// The aggregate may include departing ordinals, but cannot contradict
	// the readiness of the readers still requested.
	expected := min(set.Status.Replicas, desired)
	other := set.Status.Replicas - expected
	count := int32(len(ready))
	consistent := count <= set.Status.ReadyReplicas && count+other >= set.Status.ReadyReplicas
	adoption := metav1.ConditionUnknown
	if len(names) == int(desired) && len(pods) == len(names) {
		adoption = metav1.ConditionFalse
		if updated == desired {
			adoption = metav1.ConditionTrue
		}
	}
	return ready, observed == expected && consistent, adoption
}

func currentReaderPod(set *appsv1.StatefulSet, desired int32, pod *corev1.Pod) bool {
	ordinal, ok := resourceidentity.StatefulSetPodOrdinal(set.Name, pod.Name)
	return ok && ordinal < int64(desired) && resourceownership.IsStatefulSetPod(pod, set) &&
		pod.UID != "" && pod.DeletionTimestamp == nil && pod.Labels[constants.LabelOpenBaoRevision] == "" &&
		pod.Status.Phase != corev1.PodFailed && pod.Status.Phase != corev1.PodSucceeded
}

func gatherRaftMembershipState(
	ctx context.Context,
	logger logr.Logger,
	membershipRuntime MembershipRuntime,
	cluster *openbaov1alpha1.OpenBaoCluster,
	state *StatusState,
) {
	if cluster == nil || state == nil || membershipRuntime == nil ||
		portworkload.DesiredReaders(cluster.Spec.ReadReplicas) <= 0 {
		return
	}
	config, err := membershipRuntime.ReadRaftConfiguration(ctx, logger, cluster)
	if err != nil {
		logger.Info("Failed to observe Raft membership for read replicas", "error", err)
		return
	}
	if config == nil || config.Config.Servers == nil {
		return
	}

	peers := make(readerPeers)
	for _, server := range config.Config.Servers {
		pod, ok := readerPeerPod(cluster, server.Address, server.NodeID)
		if !ok || (pod != "" && server.Leader && !server.Voter) {
			return
		}
		// Record other node IDs too. An opaque ID cannot belong both to a
		// reader and to an unrelated server in the same configuration.
		peer := readerPeer{pod: pod, id: cmp.Or(server.NodeID, pod), counted: pod != "" && !server.Voter}
		if !peers.observe(peer) {
			return
		}
	}
	state.ReadReplicaRegisteredReplicas = peers.count()
	state.ReadReplicaMembershipKnown = true
}

func gatherReadReplicaAutopilotHealthState(
	ctx context.Context,
	logger logr.Logger,
	membershipRuntime MembershipRuntime,
	cluster *openbaov1alpha1.OpenBaoCluster,
	state *StatusState,
) {
	if cluster == nil || state == nil || membershipRuntime == nil ||
		portworkload.DesiredReaders(cluster.Spec.ReadReplicas) <= 0 {
		return
	}
	health, err := membershipRuntime.ReadRaftAutopilotState(ctx, logger, cluster)
	if err != nil {
		logger.Info("Failed to observe Raft Autopilot health for read replicas", "error", err)
		return
	}
	if health == nil || health.Servers == nil || missingReaderHealth(cluster, health) {
		return
	}

	peers := make(readerPeers)
	for key, server := range health.Servers {
		pod, ok := readerPeerPod(cluster, server.Address, key, server.ID, server.Name)
		if !ok {
			return
		}
		if pod == "" {
			continue
		}
		nonVoter, known := autopilotReaderRole(health, key, server)
		peer := readerPeer{pod: pod, id: key, counted: nonVoter && server.Healthy}
		if !known || !peers.observe(peer) {
			return
		}
	}
	state.ReadReplicaHealthyReplicas = peers.count()
	state.ReadReplicaAutopilotKnown = true
}

// A missing sample can belong to a requested reader, even if the server
// ID is opaque. Only a known departing ordinal is safe to exclude.
func missingReaderHealth(cluster *openbaov1alpha1.OpenBaoCluster, health *portopenbao.RaftAutopilotStateResponse) bool {
	set := resourceidentity.ReadReplicaStatefulSetName(cluster)
	desired := int64(portworkload.DesiredReaders(cluster.Spec.ReadReplicas))
	for _, id := range health.NonVoters {
		if _, ok := health.Servers[id]; ok {
			continue
		}
		if ordinal, ok := resourceidentity.StatefulSetPodOrdinal(set, id); !ok || ordinal < desired {
			return true
		}
	}
	return false
}

func autopilotReaderRole(
	health *portopenbao.RaftAutopilotStateResponse, id string, server portopenbao.RaftAutopilotServerState,
) (nonVoter, known bool) {
	if id == "" || (server.ID != "" && server.ID != id) {
		return false, false
	}
	voter := id == health.Leader || slices.Contains(health.Voters, id) ||
		server.Status == "leader" || server.Status == "voter"
	nonVoter = slices.Contains(health.NonVoters, id) ||
		server.Status == "non-voter" || server.Status == "non_voter" || server.Status == "nonvoter"
	return nonVoter, voter != nonVoter
}

// IDs can be opaque. A reader needs an exact Pod identity from the
// server ID, name or address. Only conflicts involving a requested reader
// invalidate the count.
func readerPeerPod(cluster *openbaov1alpha1.OpenBaoCluster, address string, names ...string) (string, bool) {
	set := resourceidentity.ReadReplicaStatefulSetName(cluster)
	desired := int64(portworkload.DesiredReaders(cluster.Spec.ReadReplicas))
	pod, consistent := readerPeerHost(cluster, address)
	expected := false
	for _, name := range append(names, pod) {
		ordinal, ok := resourceidentity.StatefulSetPodOrdinal(set, name)
		if !ok {
			continue
		}
		if pod != "" && pod != name {
			consistent = false
		}
		pod = name
		expected = expected || ordinal < desired
	}
	if !expected {
		return "", true
	}
	return pod, consistent
}

func readerPeerHost(cluster *openbaov1alpha1.OpenBaoCluster, address string) (string, bool) {
	if address == "" {
		return "", true
	}
	host, err := portopenbao.RaftMemberHost(address)
	if err != nil {
		return "", false
	}
	if net.ParseIP(host) != nil {
		return "", true
	}
	if !strings.Contains(host, ".") {
		return host, true
	}
	suffix := "." + resourceidentity.HeadlessServiceName(cluster) + "." + cluster.Namespace + ".svc"
	return strings.CutSuffix(host, suffix)
}

type readerPeer struct {
	pod, id string
	counted bool
}

// Index by both names so repeated rows count once and neither a Pod nor a
// server ID can contribute conflicting evidence.
type readerPeers map[string]readerPeer

func (peers readerPeers) observe(peer readerPeer) bool {
	for _, name := range []string{peer.pod, peer.id} {
		if name == "" {
			continue
		}
		if old, seen := peers[name]; seen && old != peer {
			return false
		}
		peers[name] = peer
	}
	return true
}

func (peers readerPeers) count() int32 {
	var count int32
	for key, peer := range peers {
		if key == peer.pod && peer.counted {
			count++
		}
	}
	return count
}
