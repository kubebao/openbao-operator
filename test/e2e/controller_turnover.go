//go:build e2e

package e2e

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kubebao/openbao-operator/test/e2e/framework"
)

const controllerRestartAnnotation = "e2e.openbao.org/restarted-at"

type controllerPodIdentity struct {
	UID, ReplicaSetUID types.UID
	Terminating        bool
}

type controllerObservation struct {
	DeploymentUID  types.UID
	Generation     int64
	Pods           map[string]controllerPodIdentity
	LeaderElection bool
	LeaseUID       types.UID
	HolderIdentity string
	LeaseRenewed   time.Time
	LeaseDuration  time.Duration
}

// controller-runtime uses <hostname>_<uuid>. Pod name prefixes can overlap.
func (o controllerObservation) leaderPodName() string {
	name, suffix, _ := strings.Cut(o.HolderIdentity, "_")
	if suffix == "" {
		return ""
	}
	return name
}

// A normal renewal changes the Lease timestamp without changing the actors.
func (o controllerObservation) sameActors(other controllerObservation) bool {
	return o.DeploymentUID == other.DeploymentUID && o.Generation == other.Generation &&
		o.LeaseUID == other.LeaseUID && o.HolderIdentity == other.HolderIdentity &&
		o.LeaderElection == other.LeaderElection && maps.Equal(o.Pods, other.Pods)
}

// RestartMarker records the attempt even if the patch response is lost.
// PatchedGeneration records acceptance. After records observed replacement.
// Only the caller can establish overlap with its operation.
type controllerTurnover struct {
	Before, After     controllerObservation
	RestartMarker     string
	PatchedGeneration int64
}

type controllerRestartGuards struct {
	// Each guard runs once. An error stops the operation and preserves the
	// observations already made, including any confirmed replacement.
	BeforePatch      func(context.Context) error
	AfterReplacement func(context.Context) error
}

var errControllerPending = errors.New("observation pending")

func restartControllerDeployment(ctx context.Context, c client.Client, namespace string) error {
	_, err := restartControllerDeploymentWithGuards(ctx, c, namespace, controllerRestartGuards{})
	return err
}

func restartControllerDeploymentWithGuards(
	ctx context.Context, c client.Client, namespace string, guards controllerRestartGuards,
) (controllerTurnover, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	var result controllerTurnover
	if namespace == "" {
		return result, fmt.Errorf("controller namespace is required")
	}
	deploy, err := getControllerDeployment(ctx, c, namespace)
	if err != nil {
		return result, err
	}
	result.Before, err = observeController(ctx, c, deploy)
	if err != nil {
		return result, fmt.Errorf("before controller restart: %w", err)
	}
	if guards.BeforePatch != nil {
		if err := guards.BeforePatch(ctx); err != nil {
			return result, fmt.Errorf("before controller restart patch: %w", err)
		}
	}

	patched, err := result.patchControllerRestart(ctx, c, namespace)
	if err != nil {
		return result, err
	}
	err = waitForController(ctx, func() error {
		after, err := observeControllerReplacement(ctx, c, patched, result.Before)
		if err == nil {
			result.After = after
		}
		return err
	})
	if err != nil {
		return result, fmt.Errorf("controller Deployment %s generation %d: %w", patched.UID, patched.Generation, err)
	}
	// Deployment counters and the provisioner can lag behind the new leader.
	if guards.AfterReplacement != nil {
		if err := guards.AfterReplacement(ctx); err != nil {
			return result, fmt.Errorf("after controller replacement: %w", err)
		}
	}
	if err := waitForController(ctx, func() error { return operatorDeploymentsAvailable(ctx, c, patched) }); err != nil {
		return result, fmt.Errorf("wait for operator deployments after controller restart: %w", err)
	}
	return result, nil
}

func (result *controllerTurnover) patchControllerRestart(
	ctx context.Context, c client.Client, namespace string,
) (*appsv1.Deployment, error) {
	// The guard can take time. Recheck the actors, allowing normal Lease renewals.
	deploy, err := getControllerDeployment(ctx, c, namespace)
	if err != nil {
		return nil, err
	}
	current, err := observeController(ctx, c, deploy)
	if err != nil {
		return nil, fmt.Errorf("recheck controller before patch: %w", err)
	}
	before := result.Before
	if !current.sameActors(before) {
		return nil, fmt.Errorf("controller identity changed before patch: before=%+v current=%+v", before, current)
	}
	if deploy.Status.UpdatedReplicas != *deploy.Spec.Replicas {
		return nil, fmt.Errorf("controller rollout still in progress before patch: updated=%d desired=%d",
			deploy.Status.UpdatedReplicas, *deploy.Spec.Replicas)
	}

	original := deploy.DeepCopy()
	if deploy.Spec.Template.Annotations == nil {
		deploy.Spec.Template.Annotations = make(map[string]string)
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("before controller restart patch: %w", err)
	}
	result.RestartMarker = time.Now().UTC().Format(time.RFC3339Nano)
	deploy.Spec.Template.Annotations[controllerRestartAnnotation] = result.RestartMarker
	patch := client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})
	if err := c.Patch(ctx, deploy, patch); err != nil {
		return nil, fmt.Errorf("patch controller deployment restart annotation: %w", err)
	}
	if deploy.UID != before.DeploymentUID || deploy.Generation != before.Generation+1 ||
		!ptr.Equal(deploy.Spec.Replicas, original.Spec.Replicas) ||
		deploy.Spec.Template.Annotations[controllerRestartAnnotation] != result.RestartMarker {
		return nil, fmt.Errorf("controller restart patch did not confirm Deployment %s generation %d",
			before.DeploymentUID, before.Generation+1)
	}
	result.PatchedGeneration = deploy.Generation
	return deploy, nil
}

func observeController(ctx context.Context, c client.Reader, deploy *appsv1.Deployment) (controllerObservation, error) {
	var observed controllerObservation
	if deploy.UID == "" || deploy.ResourceVersion == "" || deploy.Generation < 1 || deploy.DeletionTimestamp != nil ||
		deploy.Spec.Paused || ptr.Deref(deploy.Spec.Replicas, 0) < 1 {
		return observed, fmt.Errorf("controller Deployment %s is unidentified, deleting, paused or scaled down", deploy.Name)
	}
	if deploy.Generation != deploy.Status.ObservedGeneration {
		return observed, fmt.Errorf("%w: Deployment generation %d, observed %d",
			errControllerPending, deploy.Generation, deploy.Status.ObservedGeneration)
	}
	election, err := controllerLeaderElection(deploy.Spec.Template.Spec.Containers)
	if err != nil {
		return observed, err
	}
	pods, err := observeControllerPods(ctx, c, deploy, election)
	if err != nil {
		return observed, err
	}
	observed = controllerObservation{
		DeploymentUID: deploy.UID, Generation: deploy.Generation, Pods: pods, LeaderElection: election,
	}
	lease, err := getControllerLeaderLease(ctx, c, deploy.Namespace)
	if !election && apierrors.IsNotFound(err) {
		return observed, nil
	}
	if err != nil {
		return controllerObservation{}, err
	}
	if lease.UID == "" || lease.DeletionTimestamp != nil {
		return controllerObservation{}, fmt.Errorf("controller leader Lease has no UID or is deleting")
	}
	observed.LeaseUID = lease.UID
	observed.HolderIdentity = ptr.Deref(lease.Spec.HolderIdentity, "")
	if lease.Spec.RenewTime != nil {
		observed.LeaseRenewed = lease.Spec.RenewTime.Time
	}
	observed.LeaseDuration = time.Duration(ptr.Deref(lease.Spec.LeaseDurationSeconds, 0)) * time.Second
	name := observed.leaderPodName()
	if pod, found := pods[name]; election && (name == "" || !found || pod.Terminating) {
		return controllerObservation{}, fmt.Errorf("%w: Lease holder %q does not identify a Ready controller Pod",
			errControllerPending, observed.HolderIdentity)
	}
	return observed, nil
}

func controllerLeaderElection(containers []corev1.Container) (bool, error) {
	for _, container := range containers {
		if container.Name != "manager" {
			continue
		}
		enabled := false
		for _, arg := range slices.Concat(container.Command, container.Args) {
			flag, value, assigned := strings.Cut(arg, "=")
			if flag != "--leader-elect" && flag != "-leader-elect" {
				continue
			}
			enabled = true
			if assigned {
				var err error
				enabled, err = strconv.ParseBool(value)
				if err != nil {
					return false, fmt.Errorf("parse controller leader election: %w", err)
				}
			}
		}
		return enabled, nil
	}
	return false, fmt.Errorf("missing controller manager container")
}

func controllerReplicaSets(
	ctx context.Context, c client.Reader, deploy *appsv1.Deployment,
) (map[types.UID]*appsv1.ReplicaSet, error) {
	var sets appsv1.ReplicaSetList
	if err := c.List(ctx, &sets, client.InNamespace(deploy.Namespace)); err != nil {
		return nil, fmt.Errorf("list controller ReplicaSets: %w", err)
	}
	owned := make(map[types.UID]*appsv1.ReplicaSet)
	for i := range sets.Items {
		rs := &sets.Items[i]
		if owner := metav1.GetControllerOfNoCopy(rs); owner != nil && owner.UID == deploy.UID &&
			owner.Kind == "Deployment" && owner.Name == deploy.Name && owner.APIVersion == appsv1.SchemeGroupVersion.String() {
			owned[rs.UID] = rs
		}
	}
	return owned, nil
}

func observeControllerPods(
	ctx context.Context, c client.Reader, deploy *appsv1.Deployment, election bool,
) (map[string]controllerPodIdentity, error) {
	// Include terminating and relabelled Pods. A selector alone cannot establish
	// which ReplicaSet and Deployment control a Pod.
	owned, err := controllerReplicaSets(ctx, c, deploy)
	if err != nil {
		return nil, err
	}
	selector, err := metav1.LabelSelectorAsSelector(deploy.Spec.Selector)
	if err != nil {
		return nil, fmt.Errorf("controller Deployment selector: %w", err)
	}
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(deploy.Namespace)); err != nil {
		return nil, fmt.Errorf("list controller Pods: %w", err)
	}
	result := make(map[string]controllerPodIdentity)
	ready := int32(0)
	for i := range pods.Items {
		pod := &pods.Items[i]
		ref := metav1.GetControllerOfNoCopy(pod)
		selected := selector.Matches(labels.Set(pod.Labels))
		if !selected && (ref == nil || owned[ref.UID] == nil) {
			continue
		}
		if ref == nil || ref.Kind != "ReplicaSet" || ref.APIVersion != appsv1.SchemeGroupVersion.String() ||
			ref.UID == "" || owned[ref.UID] == nil || owned[ref.UID].Name != ref.Name || pod.UID == "" {
			return nil, fmt.Errorf("cannot link controller Pod %s to Deployment %s through its ReplicaSet", pod.Name, deploy.UID)
		}
		result[pod.Name] = controllerPodIdentity{UID: pod.UID, ReplicaSetUID: ref.UID, Terminating: pod.DeletionTimestamp != nil}
		if pod.DeletionTimestamp != nil {
			continue
		}
		rs := owned[ref.UID]
		marker := deploy.Spec.Template.Annotations[controllerRestartAnnotation]
		if !selected || rs.DeletionTimestamp != nil || rs.Spec.Template.Annotations[controllerRestartAnnotation] != marker ||
			pod.Annotations[controllerRestartAnnotation] != marker {
			return nil, fmt.Errorf("controller Pod %s or ReplicaSet %s does not match the live restart template", pod.Name, rs.Name)
		}
		if !isPodReady(pod) {
			return nil, fmt.Errorf("%w: controller Pod %s (%s) is not Ready", errControllerPending, pod.Name, pod.UID)
		}
		enabled, err := controllerLeaderElection(pod.Spec.Containers)
		if err != nil {
			return nil, fmt.Errorf("controller Pod %s: %w", pod.Name, err)
		}
		if enabled != election {
			return nil, fmt.Errorf("controller Pod %s disagrees with Deployment leader election setting", pod.Name)
		}
		ready++
	}
	if ready != *deploy.Spec.Replicas {
		return nil, fmt.Errorf("%w: %d Ready controller Pods, expected %d", errControllerPending, ready, *deploy.Spec.Replicas)
	}
	return result, nil
}

func observeControllerPair(ctx context.Context, c client.Reader, namespace string) (controllerObservation, error) {
	var empty controllerObservation
	deploy, err := getControllerDeployment(ctx, c, namespace)
	if err != nil {
		return empty, err
	}
	if ptr.Deref(deploy.Spec.Replicas, 0) != 2 {
		return empty, fmt.Errorf("controller failover requires two replicas")
	}
	current, err := observeController(ctx, c, deploy)
	if err != nil {
		return empty, err
	}
	if !current.LeaderElection {
		return empty, fmt.Errorf("controller failover requires leader election")
	}
	if len(current.Pods) != 2 || !controllerRolloutComplete(deploy.Status, 2) {
		return empty, fmt.Errorf("%w: controller pair is still rolling out", errControllerPending)
	}
	leader := current.leaderPodName()
	for name, pod := range current.Pods {
		if name != leader && pod.UID == current.Pods[leader].UID {
			return empty, fmt.Errorf("controller Pods %s and %s share UID %s", name, leader, pod.UID)
		}
	}
	if age := time.Since(current.LeaseRenewed); age < 0 || age >= current.LeaseDuration {
		return empty, fmt.Errorf("%w: controller Lease %s has no current renewal (age %s, duration %s)",
			errControllerPending, current.LeaseUID, age, current.LeaseDuration)
	}
	return current, nil
}

// A Lease can still name a Ready Pod after its manager stopped renewing it.
// Observe a renewal by the same process on the same pair of Pods.
func waitForControllerPair(ctx context.Context, c client.Reader, namespace string) (controllerObservation, error) {
	var last controllerObservation
	err := waitForController(ctx, func() error {
		current, err := observeControllerPair(ctx, c, namespace)
		if err != nil {
			last = controllerObservation{}
			return err
		}
		renewed := current.sameActors(last) && current.LeaseRenewed.After(last.LeaseRenewed)
		last = current
		if !renewed {
			return fmt.Errorf("%w: waiting for controller %q to renew Lease %s", errControllerPending,
				current.HolderIdentity, current.LeaseUID)
		}
		return nil
	})
	return last, err
}

func deleteControllerLeader(
	ctx context.Context, c client.Client, namespace string, before controllerObservation,
) error {
	current, err := observeControllerPair(ctx, c, namespace)
	if err != nil {
		return fmt.Errorf("recheck controller before leader deletion: %w", err)
	}
	if !current.sameActors(before) || current.LeaseRenewed.Before(before.LeaseRenewed) {
		return fmt.Errorf("controller changed before leader deletion: before=%+v current=%+v", before, current)
	}
	name := before.leaderPodName()
	uid := before.Pods[name].UID
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := c.Delete(ctx, pod, client.Preconditions{UID: &uid}); err != nil {
		return fmt.Errorf("delete controller leader Pod %s (%s): %w", name, uid, err)
	}
	return nil
}

func waitForControllerFailover(
	ctx context.Context, c client.Reader, namespace string, before controllerObservation,
) error {
	leader := before.leaderPodName()
	uid := before.Pods[leader].UID
	if err := waitForController(ctx, func() error {
		return controllerPodGone(ctx, c, namespace, leader, uid)
	}); err != nil {
		return err
	}
	after, err := waitForControllerPair(ctx, c, namespace)
	if err != nil {
		return err
	}
	if after.DeploymentUID != before.DeploymentUID || after.Generation != before.Generation ||
		after.LeaseUID != before.LeaseUID || after.leaderPodName() == leader {
		return fmt.Errorf("expected a different leader on the original Deployment and Lease: before=%+v after=%+v",
			before, after)
	}
	// A single leader deletion must leave the other replica in place.
	for name, pod := range before.Pods {
		if name != leader && after.Pods[name] != pod {
			return fmt.Errorf("controller follower %s (%s) changed during failover", name, pod.UID)
		}
	}
	for name, pod := range after.Pods {
		if pod.UID == uid {
			return fmt.Errorf("controller Pod %s still has leader UID %s", name, uid)
		}
	}
	return nil
}

func observeControllerReplacement(
	ctx context.Context, c client.Reader, patched *appsv1.Deployment, before controllerObservation,
) (controllerObservation, error) {
	var empty controllerObservation
	current, err := getControllerDeployment(ctx, c, patched.Namespace)
	if err != nil {
		return empty, err
	}
	if current.UID != patched.UID || current.Generation != patched.Generation ||
		current.Spec.Template.Annotations[controllerRestartAnnotation] != patched.Spec.Template.Annotations[controllerRestartAnnotation] {
		return empty, fmt.Errorf("controller restart superseded by Deployment %s generation %d", current.UID, current.Generation)
	}
	for _, name := range slices.Sorted(maps.Keys(before.Pods)) {
		if err := controllerPodGone(ctx, c, patched.Namespace, name, before.Pods[name].UID); err != nil {
			return empty, err
		}
	}
	after, err := observeController(ctx, c, current)
	if err != nil {
		return empty, err
	}
	for name, pod := range after.Pods {
		if pod.Terminating {
			return empty, fmt.Errorf("%w: controller Pod %s is terminating", errControllerPending, name)
		}
		for _, old := range before.Pods {
			if pod.UID == old.UID || pod.ReplicaSetUID == old.ReplicaSetUID {
				return empty, fmt.Errorf("controller Pod %s reuses an original Pod or ReplicaSet UID", name)
			}
		}
	}
	if after.LeaderElection != before.LeaderElection {
		return empty, fmt.Errorf("controller leader election setting changed during restart")
	}
	if before.LeaderElection && (after.LeaseUID != before.LeaseUID || after.HolderIdentity == before.HolderIdentity) {
		return empty, fmt.Errorf("controller leader did not change on the original Lease %s", before.LeaseUID)
	}
	return after, nil
}

// Preserve the suite's Available check for every operator Deployment, including
// the provisioner, with the same client and deadline as the restart.
func operatorDeploymentsAvailable(ctx context.Context, c client.Reader, patched *appsv1.Deployment) error {
	var deployments appsv1.DeploymentList
	if err := c.List(ctx, &deployments, client.InNamespace(patched.Namespace),
		client.MatchingLabels{"app.kubernetes.io/name": "openbao-operator"}); err != nil {
		return fmt.Errorf("list operator Deployments after controller restart: %w", err)
	}
	found := false
	for i := range deployments.Items {
		deploy := &deployments.Items[i]
		if deploy.DeletionTimestamp != nil {
			return fmt.Errorf("operator Deployment %s is deleting", deploy.Name)
		}
		if deploy.UID == patched.UID && deploy.Generation == patched.Generation {
			found = true
			if !controllerRolloutComplete(deploy.Status, *patched.Spec.Replicas) {
				s := deploy.Status
				return fmt.Errorf("%w: desired=%d replicas=%d updated=%d ready=%d available=%d terminating=%d",
					errControllerPending, *patched.Spec.Replicas, s.Replicas, s.UpdatedReplicas,
					s.ReadyReplicas, s.AvailableReplicas, ptr.Deref(s.TerminatingReplicas, 0))
			}
		}
		available := slices.ContainsFunc(deploy.Status.Conditions, func(cond appsv1.DeploymentCondition) bool {
			return cond.Type == appsv1.DeploymentAvailable && cond.Status == corev1.ConditionTrue
		})
		if !available || deploy.Status.ObservedGeneration < deploy.Generation {
			return fmt.Errorf("%w: operator Deployment %s is not Available", errControllerPending, deploy.Name)
		}
	}
	if !found {
		return fmt.Errorf("patched controller Deployment missing from operator availability check")
	}
	return nil
}

func waitForController(ctx context.Context, check func() error) error {
	var last error
	err := wait.PollUntilContextCancel(ctx, framework.DefaultPollInterval, true, func(context.Context) (bool, error) {
		err := check()
		if errors.Is(err, errControllerPending) {
			last = err
			return false, nil
		}
		return err == nil, err
	})
	if err != nil && last != nil {
		return fmt.Errorf("%w (last observation: %v)", err, last)
	}
	return err
}
