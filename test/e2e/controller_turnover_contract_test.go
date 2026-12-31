//go:build e2e

package e2e

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

type controllerFixture struct {
	deploy *appsv1.Deployment
	set    *appsv1.ReplicaSet
	pod    *corev1.Pod
	lease  *coordinationv1.Lease
}

func controllerFixtureFor(id string, generation int64, marker string) controllerFixture {
	const ns = "operator"
	labels := map[string]string{"app.kubernetes.io/name": "openbao-operator", "app.kubernetes.io/component": "controller"}
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: controllerDeploymentName, Namespace: ns, UID: "deployment",
			Generation: generation, ResourceVersion: "42", Labels: labels},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(int32(1)), Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "manager", Args: []string{"--leader-elect"}}}},
			},
		},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration: generation, Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1,
			Conditions: []appsv1.DeploymentCondition{{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue}},
		},
	}
	if marker != "" {
		deploy.Spec.Template.Annotations = map[string]string{controllerRestartAnnotation: marker}
	}
	rs := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{Name: id + "-rs", Namespace: ns, UID: types.UID(id + "-rs-uid"),
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(deploy, appsv1.SchemeGroupVersion.WithKind("Deployment"))}},
		Spec: appsv1.ReplicaSetSpec{Template: *deploy.Spec.Template.DeepCopy()},
	}
	pod := &corev1.Pod{ObjectMeta: *rs.Spec.Template.ObjectMeta.DeepCopy(), Spec: *rs.Spec.Template.Spec.DeepCopy()}
	pod.Name, pod.Namespace, pod.UID = id, ns, types.UID(id+"-uid")
	pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(rs, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	lease := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: controllerLeaderLease, Namespace: ns, UID: "lease"},
		Spec:       coordinationv1.LeaseSpec{HolderIdentity: ptr.To(id + "_leader")},
	}
	return controllerFixture{deploy: deploy, set: rs, pod: pod, lease: lease}
}

func (f controllerFixture) client(extra ...client.Object) client.WithWatch {
	builder := fake.NewClientBuilder().WithObjects(f.deploy, f.set, f.pod).WithObjects(extra...)
	if f.lease != nil {
		builder.WithObjects(f.lease)
	}
	return builder.Build()
}

// Switch the reads at the write boundary. The fake client has no Deployment
// controller and does not model API server generation increments.
type controllerPatchClient struct {
	client.Client
	patch func(*appsv1.Deployment, client.Patch) error
}

func (c *controllerPatchClient) Patch(_ context.Context, obj client.Object, patch client.Patch, _ ...client.PatchOption) error {
	return c.patch(obj.(*appsv1.Deployment), patch)
}

func TestE2EFixtureControllerRestartBoundaries(t *testing.T) {
	missed := errors.New("operation finished before replacement")
	for _, tt := range []struct {
		name     string
		after    error
		deleting bool
	}{
		{name: "both guards and operator availability"},
		{name: "replacement starts deleting after guard", deleting: true},
		{name: "missed fault preserves confirmed turnover", after: missed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			old := controllerFixtureFor("old", 4, "")
			terminating := old.pod.DeepCopy()
			terminating.Name, terminating.UID, terminating.Labels = "older", "older-uid", nil
			terminating.DeletionTimestamp, terminating.Finalizers = ptr.To(metav1.Now()), []string{"test/hold"}
			c := &controllerPatchClient{Client: old.client(terminating)}
			var steps, gets []string
			c.patch = func(deploy *appsv1.Deployment, p client.Patch) error {
				steps = append(steps, "patch")
				patch, err := p.Data(deploy)
				require.NoError(t, err)
				marker := deploy.Spec.Template.Annotations[controllerRestartAnnotation]
				_, err = time.Parse(time.RFC3339Nano, marker)
				require.NoError(t, err)
				require.JSONEq(t, fmt.Sprintf(`{"metadata":{"resourceVersion":"43"},"spec":{"template":{"metadata":{"annotations":{"e2e.openbao.org/restarted-at":%q}}}}}`, marker), string(patch))

				next := controllerFixtureFor("new", 5, marker)
				if tt.deleting {
					next.deploy.Finalizers = []string{"test/hold"}
				}
				*deploy = *next.deploy.DeepCopy()
				if tt.after != nil {
					// A Ready replacement can win the Lease before Deployment status catches up.
					next.deploy.Status.AvailableReplicas = 0
					next.deploy.Status.ReadyReplicas = 0
				}
				c.Client = interceptor.NewClient(next.client(), interceptor.Funcs{
					Get: func(ctx context.Context, base client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, ok := obj.(*corev1.Pod); ok {
							gets = append(gets, key.String())
						}
						return base.Get(ctx, key, obj, opts...)
					},
					List: func(ctx context.Context, base client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if _, ok := list.(*appsv1.DeploymentList); ok {
							steps = append(steps, "available")
						}
						return base.List(ctx, list, opts...)
					},
				})
				return nil
			}
			proof, err := restartControllerDeploymentWithGuards(ctx, c, "operator", controllerRestartGuards{
				BeforePatch: func(context.Context) error {
					steps = append(steps, "before")
					old.deploy.ResourceVersion = "43"
					old.lease.ResourceVersion = "44"
					c.Client = old.client(terminating)
					return nil
				},
				AfterReplacement: func(context.Context) error {
					steps = append(steps, "after")
					require.ElementsMatch(t, []string{"operator/old", "operator/older"}, gets)
					if tt.deleting {
						d, err := getControllerDeployment(ctx, c, "operator")
						require.NoError(t, err)
						require.NoError(t, c.Delete(ctx, d))
					}
					return tt.after
				},
			})
			if tt.after != nil {
				require.ErrorIs(t, err, missed)
				require.Equal(t, []string{"before", "patch", "after"}, steps)
			} else {
				if tt.deleting {
					require.ErrorContains(t, err, "deleting")
				} else {
					require.NoError(t, err)
				}
				require.Equal(t, []string{"before", "patch", "after", "available"}, steps)
			}
			require.Equal(t, int64(5), proof.PatchedGeneration)
			require.Equal(t, controllerObservation{
				DeploymentUID: "deployment", Generation: 4, LeaderElection: true, LeaseUID: "lease", HolderIdentity: "old_leader",
				Pods: map[string]controllerPodIdentity{
					"old":   {UID: "old-uid", ReplicaSetUID: "old-rs-uid"},
					"older": {UID: "older-uid", ReplicaSetUID: "old-rs-uid", Terminating: true},
				},
			}, proof.Before)
			require.Equal(t, controllerObservation{
				DeploymentUID: "deployment", Generation: 5, LeaderElection: true, LeaseUID: "lease", HolderIdentity: "new_leader",
				Pods: map[string]controllerPodIdentity{"new": {UID: "new-uid", ReplicaSetUID: "new-rs-uid"}},
			}, proof.After)
		})
	}
}

func TestE2EFixtureControllerRestartWaitsForHandoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old := controllerFixtureFor("old", 4, "")
		c := &controllerPatchClient{Client: old.client()}
		var steps []string
		c.patch = func(deploy *appsv1.Deployment, _ client.Patch) error {
			steps = append(steps, "patch")
			next := controllerFixtureFor("new", 5, deploy.Spec.Template.Annotations[controllerRestartAnnotation])
			*deploy = *next.deploy.DeepCopy()
			// The new Pod is Ready before the old Pod disappears. The Lease
			// and the Deployment's Available count each catch up later.
			pendingPod, pendingLease, pendingStatus := true, true, true
			c.Client = interceptor.NewClient(next.client(), interceptor.Funcs{
				Get: func(ctx context.Context, base client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					switch {
					case pendingPod && key == client.ObjectKeyFromObject(old.pod):
						pendingPod = false
						steps = append(steps, "terminating")
						old.pod.DeletionTimestamp = ptr.To(metav1.Now())
						old.pod.DeepCopyInto(obj.(*corev1.Pod))
						return nil
					case pendingLease && key == client.ObjectKeyFromObject(old.lease):
						pendingLease = false
						steps = append(steps, "old holder")
						old.lease.DeepCopyInto(obj.(*coordinationv1.Lease))
						return nil
					}
					return base.Get(ctx, key, obj, opts...)
				},
				List: func(ctx context.Context, base client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if err := base.List(ctx, list, opts...); err != nil {
						return err
					}
					if d, ok := list.(*appsv1.DeploymentList); ok {
						if pendingStatus {
							pendingStatus = false
							d.Items[0].Status.AvailableReplicas = 0
							steps = append(steps, "lagging")
						} else {
							steps = append(steps, "available")
						}
					}
					return nil
				},
			})
			return nil
		}
		proof, err := restartControllerDeploymentWithGuards(t.Context(), c, "operator", controllerRestartGuards{
			BeforePatch:      func(context.Context) error { steps = append(steps, "before"); return nil },
			AfterReplacement: func(context.Context) error { steps = append(steps, "after"); return nil },
		})
		require.NoError(t, err)
		require.Equal(t, "new_leader", proof.After.HolderIdentity)
		require.Equal(t, []string{"before", "patch", "terminating", "old holder", "after", "lagging", "available"}, steps)
	})
}

func TestE2EFixtureControllerRestartRefusesUnstablePatch(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*controllerFixture)
		want   string
	}{
		{"caller refused", nil, "guard refused"},
		{"Deployment recreated", func(f *controllerFixture) {
			f.deploy.UID = "second-deployment"
			f.set.OwnerReferences[0].UID = "second-deployment"
		}, "identity changed"},
		{"new observed generation", func(f *controllerFixture) {
			f.deploy.Generation++
			f.deploy.Status.ObservedGeneration++
		}, "identity changed"},
		{"unobserved generation", func(f *controllerFixture) { f.deploy.Status.ObservedGeneration-- }, "generation 4, observed 3"},
		{"prior rollout still in progress", func(f *controllerFixture) { f.deploy.Status.UpdatedReplicas = 0 }, "updated=0 desired=1"},
		{"same name different Pod", func(f *controllerFixture) { f.pod.UID = "second-pod" }, "identity changed"},
		{"ReplicaSet replaced", func(f *controllerFixture) {
			f.set.UID = "second-set"
			f.pod.OwnerReferences[0].UID = "second-set"
		}, "identity changed"},
		{"same name different Lease", func(f *controllerFixture) { f.lease.UID = "second-lease" }, "identity changed"},
		{"new process on original Pod", func(f *controllerFixture) { f.lease.Spec.HolderIdentity = ptr.To("old_another") }, "identity changed"},
		{"no Lease despite election", func(f *controllerFixture) { f.lease = nil }, "get controller leader lease"},
		{"prefix is not a leader", func(f *controllerFixture) { f.lease.Spec.HolderIdentity = ptr.To("old-other_uid") }, "Lease holder"},
		{"no original Pod UID", func(f *controllerFixture) { f.pod.UID = "" }, "cannot link"},
		{"no live controller", func(f *controllerFixture) { f.deploy.Spec.Replicas = ptr.To(int32(0)) }, "scaled down"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			old := controllerFixtureFor("old", 4, "")
			c := &controllerPatchClient{Client: old.client(), patch: func(*appsv1.Deployment, client.Patch) error {
				t.Fatal("restart patch reached the client")
				return nil
			}}
			proof, err := restartControllerDeploymentWithGuards(t.Context(), c, "operator", controllerRestartGuards{
				BeforePatch: func(context.Context) error {
					if tt.change == nil {
						return errors.New("guard refused")
					}
					tt.change(&old)
					c.Client = old.client()
					return nil
				},
			})
			require.ErrorContains(t, err, tt.want)
			require.NotEmpty(t, proof.Before.Pods)
			require.Empty(t, proof.RestartMarker)
			require.Zero(t, proof.PatchedGeneration)
			require.Empty(t, proof.After)
		})
	}
}

func TestE2EFixtureControllerRestartPatchIsNeverRetried(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
	}{
		{"conflict", apierrors.NewConflict(appsv1.Resource("deployments"), controllerDeploymentName, errors.New("changed"))},
		{"unknown delivery", context.DeadlineExceeded},
		{"unconfirmed generation", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			c := &controllerPatchClient{
				Client: controllerFixtureFor("old", 4, "").client(),
				patch:  func(*appsv1.Deployment, client.Patch) error { calls++; return tt.err },
			}
			proof, err := restartControllerDeploymentWithGuards(t.Context(), c, "operator", controllerRestartGuards{})
			if tt.err != nil {
				require.ErrorIs(t, err, tt.err)
			} else {
				require.ErrorContains(t, err, "did not confirm")
			}
			require.Equal(t, 1, calls)
			require.NotEmpty(t, proof.RestartMarker)
			require.Zero(t, proof.PatchedGeneration)
			require.Empty(t, proof.After)
		})
	}
}

func controllerPairFor(id string, generation int64, marker string) (controllerFixture, *corev1.Pod) {
	f := controllerFixtureFor(id, generation, marker)
	f.deploy.Spec.Replicas = ptr.To(int32(2))
	status := &f.deploy.Status
	status.Replicas, status.UpdatedReplicas, status.ReadyReplicas, status.AvailableReplicas = 2, 2, 2, 2
	second := f.pod.DeepCopy()
	second.Name, second.UID = id+"-2", types.UID(id+"-2-uid")
	return f, second
}

func TestE2EFixtureControllerRestartWithoutElectionReplacesBothReplicas(t *testing.T) {
	pair := func(id string, generation int64, marker string) (controllerFixture, *corev1.Pod) {
		f, second := controllerPairFor(id, generation, marker)
		f.deploy.Spec.Template.Spec.Containers[0].Args = nil
		f.pod.Spec.Containers[0].Args = nil
		second.Spec.Containers[0].Args = nil
		f.set.Spec.Template.Spec.Containers[0].Args = nil
		f.lease = nil
		return f, second
	}
	for _, tt := range []struct {
		name    string
		foreign bool
	}{
		{"both replicas replaced", false},
		{"wrapper reports foreign second replica", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			old, second := pair("old", 4, "previous")
			c := &controllerPatchClient{Client: old.client(second)}
			calls := 0
			c.patch = func(deploy *appsv1.Deployment, _ client.Patch) error {
				calls++
				marker := deploy.Spec.Template.Annotations[controllerRestartAnnotation]
				require.NotEqual(t, "previous", marker)
				next, other := pair("new", 5, marker)
				if tt.foreign {
					other.OwnerReferences[0].UID = "stray-set"
				}
				*deploy = *next.deploy.DeepCopy()
				c.Client = next.client(other)
				return nil
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			err := restartControllerDeployment(ctx, c, "operator")
			require.Equal(t, 1, calls)
			if tt.foreign {
				require.ErrorContains(t, err, "cannot link controller Pod new-2")
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestE2EFixtureControllerReplacementRequiresOwnedReadySuccessor(t *testing.T) {
	before := controllerObservation{
		DeploymentUID: "deployment", Generation: 4, LeaderElection: true, LeaseUID: "lease", HolderIdentity: "old_leader",
		Pods: map[string]controllerPodIdentity{"old": {UID: "old-uid", ReplicaSetUID: "old-rs-uid"}},
	}
	for _, tt := range []struct {
		name   string
		change func(*controllerFixture)
		want   string
	}{
		{"same name different UID and process", func(f *controllerFixture) {
			f.pod.Name = "old"
			f.lease.Spec.HolderIdentity = ptr.To("old_newprocess")
		}, ""},
		{"original Deployment gone", func(f *controllerFixture) { f.deploy.UID = "another" }, "superseded"},
		{"different rollout", func(f *controllerFixture) { f.deploy.Generation++ }, "superseded"},
		{"stale status", func(f *controllerFixture) { f.deploy.Status.ObservedGeneration-- }, "generation 5, observed 4"},
		{"election disabled during restart", func(f *controllerFixture) {
			f.deploy.Spec.Template.Spec.Containers[0].Args = nil
			f.pod.Spec.Containers[0].Args = nil
		}, "election setting changed"},
		{"Pod disables election", func(f *controllerFixture) { f.pod.Spec.Containers[0].Args = nil }, "disagrees"},
		{"Ready Pod lacks manager", func(f *controllerFixture) { f.pod.Spec.Containers = nil }, "missing controller manager"},
		{"replacement not Ready", func(f *controllerFixture) { f.pod.Status.Conditions = nil }, "not Ready"},
		{"terminating replacement", func(f *controllerFixture) {
			f.pod.DeletionTimestamp, f.pod.Finalizers = ptr.To(metav1.Now()), []string{"test/hold"}
		}, "0 Ready"},
		{"unowned Pod", func(f *controllerFixture) { f.pod.OwnerReferences = nil }, "cannot link"},
		{"Pod owner UID mismatch", func(f *controllerFixture) { f.pod.OwnerReferences[0].UID = "wrong-owner" }, "cannot link"},
		{"foreign Deployment", func(f *controllerFixture) { f.set.OwnerReferences[0].UID = "unrelated-deployment" }, "cannot link"},
		{"noncontrolling Deployment", func(f *controllerFixture) { f.set.OwnerReferences[0].Controller = ptr.To(false) }, "cannot link"},
		{"same UID wrong owner kind", func(f *controllerFixture) { f.set.OwnerReferences[0].Kind = "Other" }, "cannot link"},
		{"wrong Pod restart annotation", func(f *controllerFixture) { f.pod.Annotations = nil }, "restart template"},
		{"wrong ReplicaSet restart annotation", func(f *controllerFixture) { f.set.Spec.Template.Annotations = nil }, "restart template"},
		{"original Pod UID", func(f *controllerFixture) { f.pod.UID = "old-uid" }, "original Pod or ReplicaSet"},
		{"original ReplicaSet UID", func(f *controllerFixture) {
			f.set.UID = "old-rs-uid"
			f.pod.OwnerReferences[0].UID = f.set.UID
		}, "original Pod or ReplicaSet"},
		{"no replacement leader", func(f *controllerFixture) { f.lease.Spec.HolderIdentity = nil }, "Lease holder"},
		{"stale leader", func(f *controllerFixture) { f.lease.Spec.HolderIdentity = ptr.To("old_leader") }, "Lease holder"},
		{"leader contains Pod name", func(f *controllerFixture) { f.lease.Spec.HolderIdentity = ptr.To("xnew_id") }, "Lease holder"},
		{"Lease replaced", func(f *controllerFixture) { f.lease.UID = "different" }, "original Lease"},
		{"same name same holder", func(f *controllerFixture) {
			f.pod.Name = "old"
			f.lease.Spec.HolderIdentity = ptr.To("old_leader")
		}, "original Lease"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			next := controllerFixtureFor("new", 5, "restart")
			patched := next.deploy.DeepCopy()
			tt.change(&next)
			after, err := observeControllerReplacement(t.Context(), next.client(), patched, before)
			if tt.want == "" {
				require.NoError(t, err)
				require.Equal(t, types.UID("new-uid"), after.Pods["old"].UID)
				return
			}
			require.ErrorContains(t, err, tt.want)
			require.Empty(t, after)
		})
	}
}

func TestE2EFixtureControllerRestartChecksOriginalPodEvenWhenAbsentFromList(t *testing.T) {
	for _, tt := range []struct {
		name    string
		readErr error
	}{
		{"terminating Pod lost labels", nil},
		{"unavailable direct read", errors.New("GET failed")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			old := controllerFixtureFor("old", 4, "")
			hidden := old.pod.DeepCopy()
			hidden.Name, hidden.UID = "older", "older-uid"
			hidden.DeletionTimestamp, hidden.Finalizers = ptr.To(metav1.Now()), []string{"test/hold"}
			c := &controllerPatchClient{Client: old.client(hidden)}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c.patch = func(deploy *appsv1.Deployment, _ client.Patch) error {
				next := controllerFixtureFor("new", 5, deploy.Spec.Template.Annotations[controllerRestartAnnotation])
				*deploy = *next.deploy.DeepCopy()
				c.Client = interceptor.NewClient(next.client(), interceptor.Funcs{
					Get: func(ctx context.Context, base client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if key == client.ObjectKeyFromObject(hidden) {
							if tt.readErr != nil {
								return tt.readErr
							}
							hidden.Labels = nil
							hidden.DeepCopyInto(obj.(*corev1.Pod))
							cancel()
							return nil
						}
						return base.Get(ctx, key, obj, opts...)
					},
				})
				return nil
			}
			proof, err := restartControllerDeploymentWithGuards(ctx, c, "operator", controllerRestartGuards{
				AfterReplacement: func(context.Context) error { t.Fatal("original Pod disappearance was not proven"); return nil },
			})
			if tt.readErr != nil {
				require.ErrorIs(t, err, tt.readErr)
			} else {
				require.ErrorIs(t, err, context.Canceled)
			}
			require.ErrorContains(t, err, "older (older-uid)")
			require.Equal(t, int64(5), proof.PatchedGeneration)
			require.Empty(t, proof.After)
		})
	}
}

func TestE2EFixtureControllerElectionFollowsManagerFlags(t *testing.T) {
	for _, tt := range []struct {
		name      string
		args      []string
		lease     bool
		wantError string
	}{
		{"disabled by default", nil, false, ""},
		{"disabled with residual Lease", []string{"--leader-elect", "--leader-elect=false"}, true, ""},
		{"enabled without Lease", []string{"--leader-elect=true"}, false, "get controller leader lease"},
		{"single dash enabled", []string{"-leader-elect"}, false, "get controller leader lease"},
		{"invalid value", []string{"--leader-elect=maybe"}, false, "parse controller leader election"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := controllerFixtureFor("old", 4, "")
			f.deploy.Spec.Template.Spec.Containers[0].Args = tt.args
			f.pod.Spec.Containers[0].Args = tt.args
			if tt.lease {
				f.lease.Spec.HolderIdentity = ptr.To("previous_instance")
			} else {
				f.lease = nil
			}
			observation, err := observeController(t.Context(), f.client(), f.deploy)
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
				return
			}
			require.NoError(t, err)
			require.False(t, observation.LeaderElection)
			require.Equal(t, tt.lease, observation.LeaseUID != "")
			if tt.lease {
				require.Equal(t, "previous_instance", observation.HolderIdentity)
			}
		})
	}
}

func TestE2EFixtureControllerRestartRetainsOperatorAvailability(t *testing.T) {
	next := controllerFixtureFor("new", 5, "restart")
	other := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Namespace: "operator", Name: "provisioner", UID: "provisioner",
		Labels: map[string]string{"app.kubernetes.io/name": "openbao-operator"},
	}}
	err := operatorDeploymentsAvailable(t.Context(), next.client(other), next.deploy)
	require.ErrorIs(t, err, errControllerPending)
	require.ErrorContains(t, err, "provisioner")
	other.Generation = 2
	other.Status.ObservedGeneration = 1
	other.Status.Conditions = next.deploy.Status.Conditions
	require.ErrorIs(t, operatorDeploymentsAvailable(t.Context(), next.client(other), next.deploy), errControllerPending)
	other.Status.ObservedGeneration = other.Generation
	other.Finalizers = []string{"test/hold"}
	other.DeletionTimestamp = ptr.To(metav1.Now())
	require.ErrorContains(t, operatorDeploymentsAvailable(t.Context(), next.client(other), next.deploy), "deleting")
	other.Labels = nil
	require.NoError(t, operatorDeploymentsAvailable(t.Context(), next.client(other), next.deploy))

	for _, tt := range []struct {
		name   string
		change func(*appsv1.DeploymentStatus)
		want   string
	}{
		{"Available with old and pending replicas", func(s *appsv1.DeploymentStatus) { s.Replicas++ }, "replicas=2"},
		{"terminating replica count", func(s *appsv1.DeploymentStatus) { s.TerminatingReplicas = ptr.To(int32(1)) }, "terminating=1"},
		{"no Available condition", func(s *appsv1.DeploymentStatus) { s.Conditions = nil }, "not Available"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := controllerFixtureFor("new", 5, "restart")
			tt.change(&f.deploy.Status)
			err := operatorDeploymentsAvailable(t.Context(), f.client(), next.deploy)
			require.ErrorIs(t, err, errControllerPending)
			require.ErrorContains(t, err, tt.want)
		})
	}
}

const replacementControllerUID = "other-uid"

func failoverFixture() (controllerFixture, *corev1.Pod) {
	f, leader := controllerPairFor("ctrl", 4, "")
	f.lease.Spec.HolderIdentity = ptr.To("ctrl-2_process")
	f.lease.Spec.LeaseDurationSeconds = ptr.To(int32(15))
	f.lease.Spec.RenewTime = ptr.To(metav1.NewMicroTime(time.Now().Add(-time.Second)))
	return f, leader
}

func TestE2EFixtureControllerFailoverDeletesExactLeaderOnce(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
	}{
		{"overlapping Pod names", nil},
		{"target vanished", apierrors.NewNotFound(corev1.Resource("pods"), "ctrl-2")},
		{"replacement won race", apierrors.NewConflict(corev1.Resource("pods"), "ctrl-2", errors.New("UID changed"))},
		{"unknown delivery", context.DeadlineExceeded},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, leader := failoverFixture()
			before, err := observeControllerPair(t.Context(), f.client(leader), "operator")
			require.NoError(t, err)
			f.lease.Spec.RenewTime = ptr.To(metav1.NewMicroTime(time.Now()))
			calls := 0
			c := interceptor.NewClient(f.client(leader), interceptor.Funcs{
				Delete: func(_ context.Context, _ client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					calls++
					require.IsType(t, &corev1.Pod{}, obj)
					require.Equal(t, "operator/ctrl-2", client.ObjectKeyFromObject(obj).String())
					// The fake client does not enforce UID preconditions.
					pre := (&client.DeleteOptions{}).ApplyOptions(opts).Preconditions
					require.NotNil(t, pre)
					require.Equal(t, ptr.To(types.UID("ctrl-2-uid")), pre.UID)
					return tt.err
				},
			})
			err = deleteControllerLeader(t.Context(), c, "operator", before)
			require.ErrorIs(t, err, tt.err)
			require.Equal(t, 1, calls)
		})
	}
}

func TestE2EFixtureControllerFailoverRechecksBeforeDeletion(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(controllerFixture, *corev1.Pod)
		want   string
	}{
		{"changed leader", func(f controllerFixture, _ *corev1.Pod) { f.lease.Spec.HolderIdentity = ptr.To("ctrl_process") }, "changed"},
		{"new process", func(f controllerFixture, _ *corev1.Pod) { f.lease.Spec.HolderIdentity = ptr.To("ctrl-2_next") }, "changed"},
		{"substring only", func(f controllerFixture, _ *corev1.Pod) { f.lease.Spec.HolderIdentity = ptr.To("xctrl-2_id") }, "Lease holder"},
		{"new Lease", func(f controllerFixture, _ *corev1.Pod) { f.lease.UID = replacementControllerUID }, "changed"},
		{"renewal regressed", func(f controllerFixture, _ *corev1.Pod) {
			f.lease.Spec.RenewTime.Time = time.Now().Add(-3 * time.Second)
		}, "changed"},
		{"same UID twice", func(f controllerFixture, p *corev1.Pod) { p.UID = f.pod.UID }, "share UID"},
		{"expired", func(f controllerFixture, _ *corev1.Pod) {
			// Keep the renewal unchanged so a timestamp regression cannot mask expiration.
			f.lease.Spec.LeaseDurationSeconds = ptr.To(int32(1))
		}, "no current renewal"},
		{"never renewed", func(f controllerFixture, _ *corev1.Pod) { f.lease.Spec.RenewTime = nil }, "no current renewal"},
		{"missing duration", func(f controllerFixture, _ *corev1.Pod) { f.lease.Spec.LeaseDurationSeconds = nil }, "no current renewal"},
		{"leader replaced", func(_ controllerFixture, p *corev1.Pod) { p.UID = replacementControllerUID }, "changed"},
		{"follower replaced", func(f controllerFixture, _ *corev1.Pod) { f.pod.UID = replacementControllerUID }, "changed"},
		{"follower unready", func(f controllerFixture, _ *corev1.Pod) { f.pod.Status.Conditions = nil }, "not Ready"},
		{"foreign leader", func(_ controllerFixture, p *corev1.Pod) { p.OwnerReferences[0].UID = replacementControllerUID }, "cannot link"},
		{"foreign Deployment", func(f controllerFixture, _ *corev1.Pod) { f.set.OwnerReferences[0].UID = replacementControllerUID }, "cannot link"},
		{"rollout started", func(f controllerFixture, _ *corev1.Pod) { f.deploy.Status.UpdatedReplicas-- }, "rolling out"},
		{"one desired", func(f controllerFixture, _ *corev1.Pod) { f.deploy.Spec.Replicas = ptr.To(int32(1)) }, "two replicas"},
		{"manager opts out", func(_ controllerFixture, p *corev1.Pod) { p.Spec.Containers[0].Args = nil }, "disagrees"},
		{"disabled with residual Lease", func(f controllerFixture, p *corev1.Pod) {
			f.deploy.Spec.Template.Spec.Containers[0].Args = nil
			f.pod.Spec.Containers[0].Args = nil
			p.Spec.Containers[0].Args = nil
		}, "requires leader election"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, leader := failoverFixture()
			before, err := observeControllerPair(t.Context(), f.client(leader), "operator")
			require.NoError(t, err)
			tt.change(f, leader)
			c := interceptor.NewClient(f.client(leader), interceptor.Funcs{
				Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
					t.Fatal("leader deletion reached the client")
					return nil
				},
			})
			require.ErrorContains(t, deleteControllerLeader(t.Context(), c, "operator", before), tt.want)
		})
	}
}

func TestE2EFixtureControllerFailoverRequiresRenewal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, leader := failoverFixture()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		_, err := waitForControllerPair(ctx, f.client(leader), "operator")
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "to renew Lease")
	})
}

func TestE2EFixtureControllerFailoverRequiresSameProcessRenewal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, leader := failoverFixture()
		reads := 0
		c := interceptor.NewClient(f.client(leader), interceptor.Funcs{
			Get: func(ctx context.Context, base client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := base.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				if lease, ok := obj.(*coordinationv1.Lease); ok {
					reads++
					lease.Spec.RenewTime = ptr.To(metav1.NewMicroTime(time.Now()))
					if reads > 1 {
						lease.Spec.HolderIdentity = ptr.To("ctrl-2_newprocess")
					}
				}
				return nil
			},
		})
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		after, err := waitForControllerPair(ctx, c, "operator")
		require.NoError(t, err)
		require.Equal(t, "ctrl-2_newprocess", after.HolderIdentity)
		require.GreaterOrEqual(t, reads, 3, "the new process acquired the Lease but never renewed it")
	})
}

func TestE2EFixtureControllerFailoverRequiresLiveSuccessor(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(controllerFixture, *corev1.Pod)
		want   string
	}{
		{"follower leads", nil, ""},
		{"replacement with overlapping name leads", func(f controllerFixture, _ *corev1.Pod) {
			f.lease.Spec.HolderIdentity = ptr.To("ctrl-20_process")
		}, ""},
		{"old UID in new list", func(_ controllerFixture, p *corev1.Pod) { p.UID = "ctrl-2-uid" }, "still has leader UID"},
		{"old holder", func(f controllerFixture, _ *corev1.Pod) { f.lease.Spec.HolderIdentity = ptr.To("ctrl-2_process") }, "Lease holder"},
		{"same name different process", func(f controllerFixture, p *corev1.Pod) {
			p.Name = "ctrl-2"
			f.lease.Spec.HolderIdentity = ptr.To("ctrl-2_new")
		}, "different leader"},
		{"lease replaced", func(f controllerFixture, _ *corev1.Pod) { f.lease.UID = replacementControllerUID }, "original Deployment and Lease"},
		{"Deployment replaced", func(f controllerFixture, _ *corev1.Pod) {
			f.deploy.UID, f.set.OwnerReferences[0].UID = replacementControllerUID, replacementControllerUID
		}, "original Deployment and Lease"},
		{"Deployment rolled", func(f controllerFixture, _ *corev1.Pod) {
			f.deploy.Generation++
			f.deploy.Status.ObservedGeneration++
		}, "original Deployment and Lease"},
		{"both replicas replaced", func(f controllerFixture, _ *corev1.Pod) { f.pod.UID = replacementControllerUID }, "follower"},
		{"foreign successor", func(_ controllerFixture, p *corev1.Pod) { p.OwnerReferences[0].UID = replacementControllerUID }, "cannot link"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f, leader := failoverFixture()
				before, err := observeControllerPair(t.Context(), f.client(leader), "operator")
				require.NoError(t, err)
				next := leader.DeepCopy()
				next.Name, next.UID = "ctrl-20", "ctrl-20-uid"
				f.lease.Spec.HolderIdentity = ptr.To("ctrl_next")
				if tt.change != nil {
					tt.change(f, next)
				}
				// The list already has two Ready Pods. A direct GET still finds
				// the original terminating leader until the second read.
				originalReads := 0
				c := interceptor.NewClient(f.client(next), interceptor.Funcs{
					Get: func(ctx context.Context, base client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if key == client.ObjectKeyFromObject(leader) {
							originalReads++
							if originalReads == 1 {
								leader.Labels, leader.DeletionTimestamp = nil, ptr.To(metav1.Now())
								leader.DeepCopyInto(obj.(*corev1.Pod))
								return nil
							}
						}
						if err := base.Get(ctx, key, obj, opts...); err != nil {
							return err
						}
						if lease, ok := obj.(*coordinationv1.Lease); ok {
							lease.Spec.RenewTime = ptr.To(metav1.NewMicroTime(time.Now()))
						}
						return nil
					},
				})
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				err = waitForControllerFailover(ctx, c, "operator", before)
				require.GreaterOrEqual(t, originalReads, 2, "leader UID disappearance was never confirmed")
				if tt.want == "" {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, tt.want)
				}
			})
		})
	}
}

func TestE2EFixtureControllerScaleChecksCurrentDeployment(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(controllerFixture)
		want   string
	}{
		{"already ready", func(controllerFixture) {}, ""},
		{"replacement", func(f controllerFixture) { f.deploy.UID = replacementControllerUID }, "replaced"},
		{"ready counts but unready Pod", func(f controllerFixture) { f.pod.Status.Conditions = nil }, "is not Ready"},
		{"old status", func(f controllerFixture) { f.deploy.Status.ObservedGeneration-- }, "controller rollout"},
		{"foreign Pod", func(f controllerFixture) { f.pod.OwnerReferences[0].UID = replacementControllerUID }, "cannot link"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := controllerFixtureFor("controller", 4, "")
				original := f.deploy.DeepCopy()
				tt.change(f)
				c := &controllerPatchClient{Client: f.client(), patch: func(*appsv1.Deployment, client.Patch) error {
					t.Fatal("unexpected scale patch")
					return nil
				}}
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				_, err := scaleControllerDeployment(ctx, c, original, 1)
				if tt.want == "" {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, tt.want)
				}
			})
		})
	}
}

func TestE2EFixtureControllerStop(t *testing.T) {
	for _, tt := range []struct {
		name, want string
	}{
		{"stopped", ""},
		{"unknown delivery", "deadline exceeded"},
		{"wrong response UID", "unexpected response"},
		{"wrong response count", "unexpected response"},
		{"stale generation", "unexpected response"},
		{"recreated", "replaced"},
		{"rescaled", "changed while scaling"},
		{"terminating", "found 1 controller Pods"},
		{"lost labels and owner", "has not disappeared"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := controllerFixtureFor("controller", 4, "")
				original := f.deploy.DeepCopy()
				original.ResourceVersion = "10"
				c := &controllerPatchClient{Client: f.client()}
				calls := 0
				c.patch = func(deploy *appsv1.Deployment, p client.Patch) error {
					calls++
					body, err := p.Data(deploy)
					require.NoError(t, err)
					require.Equal(t, types.MergePatchType, p.Type())
					require.JSONEq(t, `{"metadata":{"resourceVersion":"42"},"spec":{"replicas":0}}`, string(body))
					deploy.Generation = 5
					deploy.ResourceVersion = "43"
					current := deploy.DeepCopy()
					current.Status = appsv1.DeploymentStatus{ObservedGeneration: 5}
					after := fake.NewClientBuilder().WithObjects(current, f.set)
					switch tt.name {
					case "unknown delivery":
						return context.DeadlineExceeded
					case "wrong response UID":
						deploy.UID = replacementControllerUID
					case "wrong response count":
						*deploy.Spec.Replicas = 1
					case "stale generation":
						deploy.Generation = 4
					case "recreated":
						current.UID = replacementControllerUID
					case "rescaled":
						current.Generation++
					case "terminating", "lost labels and owner":
						f.pod.Labels = nil
						f.pod.DeletionTimestamp, f.pod.Finalizers = ptr.To(metav1.Now()), []string{"test/hold"}
						if tt.name == "lost labels and owner" {
							f.pod.OwnerReferences = nil
						} else {
							// A new terminating Pod was never in the captured name set.
							f.pod.Name, f.pod.UID = "other-controller", replacementControllerUID
						}
						after.WithObjects(f.pod)
					}
					c.Client = after.Build()
					return nil
				}
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				stopped, err := scaleControllerDeployment(ctx, c, original, 0)
				require.Equal(t, 1, calls)
				if tt.want == "" {
					require.NoError(t, err)
					require.Equal(t, original.UID, stopped.UID)
					require.Equal(t, int64(5), stopped.Generation)
					require.Zero(t, *stopped.Spec.Replicas)
				} else {
					require.ErrorContains(t, err, tt.want)
				}
			})
		})
	}
}

func TestE2EFixtureControllerRestartAfterStop(t *testing.T) {
	for _, tt := range []struct {
		name       string
		generation int64
		live, want int32
		failure    string
	}{
		{"status update", 5, 0, 1, ""},
		{"external start", 6, 1, 1, "changed during outage"},
		{"external start and stop", 7, 0, 1, "changed during outage"},
		{"not stopped", 5, 1, 1, "changed during outage"},
		{"already stopped", 5, 0, 0, "was already stopped"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			original := controllerFixtureFor("old", 5, "").deploy
			if tt.want > 0 {
				original.Spec.Replicas = ptr.To(int32(0))
				original.Status = appsv1.DeploymentStatus{ObservedGeneration: 5}
			}
			f := controllerFixtureFor("old", tt.generation, "")
			f.deploy.ResourceVersion = "57"
			f.deploy.Spec.Replicas = ptr.To(tt.live)
			c := &controllerPatchClient{}
			if tt.live == 0 {
				f.deploy.Status = appsv1.DeploymentStatus{ObservedGeneration: tt.generation}
				c.Client = fake.NewClientBuilder().WithObjects(f.deploy, f.set).Build()
			} else {
				c.Client = f.client()
			}
			calls := 0
			c.patch = func(deploy *appsv1.Deployment, p client.Patch) error {
				calls++
				require.Empty(t, tt.failure, "unexpected restart")
				body, err := p.Data(deploy)
				require.NoError(t, err)
				require.JSONEq(t, `{"metadata":{"resourceVersion":"57"},"spec":{"replicas":1}}`, string(body))
				deploy.Generation = 6
				deploy.ResourceVersion = "58"
				c.Client = controllerFixtureFor("new", 6, "").client()
				return nil
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			_, err := scaleControllerDeployment(ctx, c, original, tt.want)
			if tt.failure != "" {
				require.ErrorContains(t, err, tt.failure)
				require.Zero(t, calls)
				return
			}
			require.NoError(t, err)
			require.Equal(t, 1, calls)
		})
	}
}
