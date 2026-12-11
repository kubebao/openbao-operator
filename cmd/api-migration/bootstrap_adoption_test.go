package main

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestStatefulSetAdoptionPermit(t *testing.T) {
	for _, tt := range []struct {
		name        string
		original    types.UID
		target      types.UID
		retained    types.UID
		interrupted bool
		wantError   string
	}{
		{name: "forward", original: "source-set", target: "destination-set", retained: "original-pod"},
		{name: "rollback", original: "destination-set", target: "restored-set", retained: "original-pod"},
		{name: "resume", original: "source-set", target: "destination-set", retained: "original-pod", interrupted: true},
		{name: "replacement Pod", original: "source-set", target: "destination-set", retained: "other-pod",
			wantError: "was replaced during adoption"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			scheme := runtime.NewScheme()
			require.NoError(t, corev1.AddToScheme(scheme))
			require.NoError(t, appsv1.AddToScheme(scheme))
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
			permits := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "permits", Namespace: "operator"}}
			key := client.ObjectKeyFromObject(permits)
			expected := "tenant/bao-0/bao/" + string(tt.target)
			var writes []map[string]string
			k := &Kube{timeout: time.Second, adoptionPermits: &key}
			k.client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(permits, pod, target).
				WithInterceptorFuncs(interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch,
					obj client.Object, options ...client.UpdateOption) error {
					if cm, ok := obj.(*corev1.ConfigMap); ok {
						writes = append(writes, cm.DeepCopy().Data)
					}
					return c.Update(ctx, obj, options...)
				}}).Build()
			path := filepath.Join(t.TempDir(), "set.json")
			require.NoError(t, writePrivateJSON(path, saved))
			require.NoError(t, k.recordBootstrapAdoption(ctx, path, saved))
			require.NoError(t, k.client.Get(ctx, client.ObjectKeyFromObject(pod), pod))
			pod.UID = tt.retained
			pod.OwnerReferences[0].UID = tt.target
			require.NoError(t, k.client.Update(ctx, pod))
			if tt.interrupted {
				permits.Data = map[string]string{"original-pod": expected}
				require.NoError(t, k.client.Update(ctx, permits))
			}
			err := k.waitStatefulSetAdoption(ctx, path, target)
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
			} else {
				require.NoError(t, err)
			}
			require.Len(t, writes, 2)
			require.Equal(t, map[string]string{"original-pod": expected}, writes[0])
			require.Empty(t, writes[1])
			if tt.wantError == "" {
				require.NoError(t, k.waitStatefulSetAdoption(ctx, path, target))
				require.Len(t, writes, 2, "resume must not grant a permit after adoption was recorded")
			}
		})
	}
}
