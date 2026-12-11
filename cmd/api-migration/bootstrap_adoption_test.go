package main

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func TestStatefulSetAdoptionPermit(t *testing.T) {
	for _, tt := range []struct {
		name        string
		original    types.UID
		target      types.UID
		retained    types.UID
		interrupted bool
		rollback    bool
		foreign     bool
		wantError   string
	}{
		{name: "forward", original: "source-set", target: "destination-set", retained: "original-pod"},
		{name: "rollback already owned", original: "destination-set", target: "restored-set", retained: "original-pod",
			rollback: true},
		{name: "resume", original: "source-set", target: "destination-set", retained: "original-pod", interrupted: true},
		{name: "replacement Pod", original: "source-set", target: "destination-set", retained: "other-pod",
			wantError: "was replaced during adoption"},
		{name: "rollback with settled replacement", original: "source-set", target: "destination-set", retained: "other-pod",
			interrupted: true, rollback: true},
		{name: "rollback rejects foreign replacement", original: "source-set", target: "destination-set",
			retained: "other-pod", rollback: true, foreign: true, wantError: "not controlled by the recreated StatefulSet"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			scheme := runtime.NewScheme()
			require.NoError(t, corev1.AddToScheme(scheme))
			require.NoError(t, appsv1.AddToScheme(scheme))
			require.NoError(t, admissionv1.AddToScheme(scheme))
			saved := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: "tenant", UID: tt.original,
					OwnerReferences: []metav1.OwnerReference{{APIVersion: "openbao.org/v1alpha1",
						Kind: "OpenBaoCluster", Name: "bao", UID: "cluster", Controller: ptr.To(true)}}},
				Spec:   appsv1.StatefulSetSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "bao"}}},
				Status: appsv1.StatefulSetStatus{ReadyReplicas: 1},
			}
			target := saved.DeepCopy()
			target.UID = tt.target
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name: "bao-0", Namespace: "tenant", UID: "original-pod", Labels: map[string]string{"app": "bao"},
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(saved, appsv1.SchemeGroupVersion.WithKind(statefulSetKind))},
			}}
			policy := bootstrapAdoptionPolicyFixture()
			key := client.ObjectKeyFromObject(policy)
			expected := "tenant/bao-0/bao/" + string(tt.target)
			var writes []map[string]string
			k := &Kube{timeout: time.Second, adoptionPolicy: &key}
			k.client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(policy, pod, target).
				WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch,
					obj client.Object, patch client.Patch, options ...client.PatchOption) error {
					_, permits, err := readBootstrapAdoptionData(obj.(*admissionv1.ValidatingAdmissionPolicy))
					require.NoError(t, err)
					if len((&client.PatchOptions{}).ApplyOptions(options).DryRun) > 0 {
						return nil
					}
					writes = append(writes, permits)
					return c.Patch(ctx, obj, patch, options...)
				}}).Build()
			path := filepath.Join(t.TempDir(), "set.json")
			require.NoError(t, writePrivateJSON(path, saved))
			require.NoError(t, k.recordBootstrapAdoption(ctx, path, saved))
			require.NoError(t, k.client.Get(ctx, client.ObjectKeyFromObject(pod), pod))
			pod.UID = tt.retained
			pod.OwnerReferences[0].UID = tt.target
			if tt.foreign {
				pod.OwnerReferences[0].Name = "unrelated-set"
			}
			require.NoError(t, k.client.Update(ctx, pod))
			if tt.interrupted {
				require.NoError(t, k.client.Get(ctx, key, policy))
				expression, err := json.Marshal(map[string]string{"original-pod": expected})
				require.NoError(t, err)
				policy.Spec.Variables[0].Expression = string(expression)
				require.NoError(t, k.client.Update(ctx, policy))
			}
			err := k.waitStatefulSetAdoption(ctx, path, target, tt.rollback)
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
			} else {
				require.NoError(t, err)
			}
			switch {
			case tt.interrupted:
				require.Len(t, writes, 1, "resume must only revoke the persisted permit")
			case tt.rollback:
				require.Empty(t, writes, "rollback never grants a permit to a replacement or a controlled Pod")
			default:
				require.Len(t, writes, 2)
				require.Equal(t, map[string]string{"original-pod": expected}, writes[0])
			}
			if len(writes) != 0 {
				require.Empty(t, writes[len(writes)-1])
			}
			if tt.wantError == "" {
				written := len(writes)
				require.NoError(t, k.waitStatefulSetAdoption(ctx, path, target, tt.rollback))
				require.Len(t, writes, written, "resume must not grant a permit after adoption was recorded")
			}
		})
	}
}

func bootstrapAdoptionPolicyFixture() *admissionv1.ValidatingAdmissionPolicy {
	return &admissionv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: bootstrapAdoptionPolicy},
		Spec: admissionv1.ValidatingAdmissionPolicySpec{
			Variables: []admissionv1.Variable{{Name: bootstrapAdoptionVariable, Expression: "{}"}},
		},
	}
}

func TestBootstrapAdoptionRequiresPolicyWriteAccessBeforeMoving(t *testing.T) {
	for _, tt := range []struct {
		name      string
		denyWrite bool
	}{
		{name: "writable"},
		{name: "read only", denyWrite: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			scheme := runtime.NewScheme()
			require.NoError(t, admissionv1.AddToScheme(scheme))
			require.NoError(t, corev1.AddToScheme(scheme))
			require.NoError(t, appsv1.AddToScheme(scheme))
			owner := (ClusterPlan{Namespace: "tenant", Name: "bao", SourceUID: "cluster-uid"}).source()
			set := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: owner.Namespace, UID: "original",
					OwnerReferences: []metav1.OwnerReference{{APIVersion: owner.APIVersion,
						Kind: owner.Kind, Name: owner.Name, UID: owner.UID, Controller: ptr.To(true)}},
				},
				Spec:   appsv1.StatefulSetSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "bao"}}},
				Status: appsv1.StatefulSetStatus{ReadyReplicas: 1},
			}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name: set.Name + "-0", Namespace: set.Namespace, UID: "retained-pod", Labels: map[string]string{"app": "bao"},
				OwnerReferences: []metav1.OwnerReference{
					*metav1.NewControllerRef(set, appsv1.SchemeGroupVersion.WithKind(statefulSetKind)),
				},
			}}

			lock := &admissionv1.ValidatingAdmissionPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: lockPolicySuffix},
				Spec: admissionv1.ValidatingAdmissionPolicySpec{
					Variables: []admissionv1.Variable{{Name: "operator_namespace", Expression: "'operator'"}},
				},
			}
			adoption := bootstrapAdoptionPolicyFixture()
			binding := &admissionv1.ValidatingAdmissionPolicyBinding{
				ObjectMeta: metav1.ObjectMeta{Name: adoption.Name + "-binding"},
				Spec:       admissionv1.ValidatingAdmissionPolicyBindingSpec{PolicyName: adoption.Name},
			}
			p := &Procedure{plan: &Plan{Config: Config{OperatorNamespace: "operator"}}, kube: &Kube{}}
			p.kube.client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(lock, adoption, binding, set, pod).
				WithInterceptorFuncs(interceptor.Funcs{Patch: func(_ context.Context, _ client.WithWatch,
					obj client.Object, _ client.Patch, options ...client.PatchOption) error {
					require.Equal(t, []string{metav1.DryRunAll}, (&client.PatchOptions{}).ApplyOptions(options).DryRun)
					_, data, err := readBootstrapAdoptionData(obj.(*admissionv1.ValidatingAdmissionPolicy))
					require.NoError(t, err)
					require.Equal(t, "dry-run", data["bootstrap-adoption-preflight"])
					if tt.denyWrite {
						return assert.AnError
					}
					return nil
				}}).Build()
			path := filepath.Join(t.TempDir(), "set.json")
			_, err := p.withBootstrapAdoptions(ctx, func() (string, error) {
				changed, err := recreateStatefulSet(ctx, p.kube, path, set.Namespace, set.Name, owner, false, true, "")
				require.False(t, changed)
				return "", errors.Join(err, p.requireNoBootstrapAdoptions(ctx))
			})
			require.NoError(t, err, "rollback with nothing to adopt needs read access only")

			_, err = p.withBootstrapAdoptions(ctx, func() (string, error) {
				return "", p.kube.recordBootstrapAdoption(ctx, path, set)
			})
			if tt.denyWrite {
				require.Error(t, err)
				require.NoFileExists(t, path+".adoption", "preflight must fail before recording an orphan")
				return
			}
			require.NoError(t, err)
			require.FileExists(t, path+".adoption")
			require.NoError(t, p.kube.client.Get(ctx, client.ObjectKeyFromObject(adoption), adoption))
			_, data, err := readBootstrapAdoptionData(adoption)
			require.NoError(t, err)
			require.Empty(t, data, "preflight must not persist a permit")
		})
	}
}

func TestRecordBootstrapAdoptionWaitsForMissingActiveVoter(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	k := &Kube{client: fake.NewClientBuilder().WithScheme(scheme).Build(), adoptionPolicy: &client.ObjectKey{}}
	set := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: "tenant", UID: "original", Generation: 2},
		Spec:       appsv1.StatefulSetSpec{Replicas: ptr.To(int32(1))},
	}
	path := filepath.Join(t.TempDir(), "set.json")
	require.ErrorContains(t, k.recordBootstrapAdoption(t.Context(), path, set), "before orphaning")
	require.NoFileExists(t, path+".adoption")
	set.Spec.Replicas = ptr.To(int32(0))
	require.ErrorContains(t, k.recordBootstrapAdoption(t.Context(), path, set), "before orphaning")
	set.Status.ObservedGeneration = set.Generation
	require.NoError(t, k.recordBootstrapAdoption(t.Context(), path, set))
	require.FileExists(t, path+".adoption")
}

func TestSourceBootstrapRejectsExistingUnfinishedLegacyVoter(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	source := &unstructured.Unstructured{Object: map[string]any{
		"status": map[string]any{"initialized": false},
	}}
	cluster := ClusterPlan{Namespace: "tenant", Name: "bao", SourceUID: "cluster-uid"}
	k := &Kube{client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	require.NoError(t, requireSourceBootstrap(t.Context(), k, cluster, source), "paused before any voter exists")
	owner := cluster.source()
	legacy := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
		Name: "bao", Namespace: "tenant", UID: "voter-uid",
		Labels: map[string]string{constants.LabelOpenBaoCluster: cluster.Name},
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: owner.APIVersion, Kind: owner.Kind, Name: owner.Name, UID: owner.UID, Controller: ptr.To(true),
		}},
	}}
	require.NoError(t, k.client.Create(t.Context(), legacy))
	require.ErrorContains(t, requireSourceBootstrap(t.Context(), k, cluster, source), "finish initialization")
	require.NoError(t, unstructured.SetNestedField(source.Object, true, "status", "initialized"))
	require.NoError(t, requireSourceBootstrap(t.Context(), k, cluster, source))
}
