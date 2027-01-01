package openbaocluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/admission"
)

func TestLifecycleEstablishesFinalizerBeforeRepair(t *testing.T) {
	t.Parallel()

	scheme := newOpenBaoClusterTestScheme(t)
	cluster := &api.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "wait-for-finalizer", Namespace: "default", UID: "wait-uid"},
		Spec:       api.OpenBaoClusterSpec{Profile: api.ProfileDevelopment},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cluster).WithObjects(cluster).Build()
	tracker := admission.NewTracker(nil, nil, nil, 0)
	tracker.MarkReadyForUnsafeMode()
	// No applications are configured. Entering repair on this pass would fail.
	parent := &OpenBaoClusterReconciler{
		Client:            c,
		ControllerRuntime: ControllerRuntime{APIReader: c, AdmissionTracker: tracker, SingleTenantMode: true},
	}
	key := client.ObjectKeyFromObject(cluster)
	result, err := (&lifecycleReconciler{parent: parent}).Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
	require.NoError(t, err)
	require.Zero(t, result)

	var stored api.OpenBaoCluster
	require.NoError(t, c.Get(t.Context(), key, &stored))
	require.Equal(t, cluster.UID, stored.UID)
	require.Contains(t, stored.Finalizers, api.OpenBaoClusterFinalizer)
}

const (
	firstSiblingFinalizer = "example.com/first"
	lastSiblingFinalizer  = "example.com/last"
)

func TestLifecycleReconciler_FinalizerAddUsesMergePatch(t *testing.T) {
	t.Parallel()

	cluster := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{
		Name: "finalizer-patch", Namespace: "default", UID: "finalizer-add-uid", ResourceVersion: "17",
	}}
	t.Run("first finalizer", func(t *testing.T) {
		checkFinalizerWrite(t, cluster, []string{api.OpenBaoClusterFinalizer})
	})
	t.Run("preserve siblings", func(t *testing.T) {
		cluster.Finalizers = []string{firstSiblingFinalizer, lastSiblingFinalizer}
		checkFinalizerWrite(t, cluster, []string{firstSiblingFinalizer, lastSiblingFinalizer, api.OpenBaoClusterFinalizer})
	})
}

func TestLifecycleReconciler_FinalizerRemoveUsesMergePatch(t *testing.T) {
	t.Parallel()

	now := metav1.Now()
	cluster := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{
		Name: "finalizer-remove-patch", Namespace: "default", UID: "finalizer-remove-uid", ResourceVersion: "31",
		DeletionTimestamp: &now, Finalizers: []string{api.OpenBaoClusterFinalizer},
	}}
	t.Run("last finalizer", func(t *testing.T) {
		checkFinalizerWrite(t, cluster, nil)
	})
	t.Run("preserve siblings", func(t *testing.T) {
		cluster.Finalizers = []string{firstSiblingFinalizer, api.OpenBaoClusterFinalizer, lastSiblingFinalizer}
		checkFinalizerWrite(t, cluster, []string{firstSiblingFinalizer, lastSiblingFinalizer})
	})
}

func checkFinalizerWrite(t *testing.T, cluster *api.OpenBaoCluster, want []string) {
	t.Helper()

	scheme := newOpenBaoClusterTestScheme(t)
	store := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cluster).WithObjects(cluster.DeepCopy()).Build()
	var writes finalizerWrites
	c := writes.observe(store)
	parent := &OpenBaoClusterReconciler{
		Client:            c,
		ControllerRuntime: ControllerRuntime{APIReader: c, SingleTenantMode: true},
		Applications:      newStatusTestApplications(c, scheme),
	}
	key := client.ObjectKeyFromObject(cluster)
	result, err := (&lifecycleReconciler{parent: parent}).Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
	writes.requirePatch(t, cluster, want)
	require.NoError(t, err)
	require.Zero(t, result)

	var stored api.OpenBaoCluster
	err = store.Get(t.Context(), key, &stored)
	if want == nil {
		require.True(t, apierrors.IsNotFound(err), "after removing the last finalizer, Get returned %v", err)
		return
	}
	require.NoError(t, err)
	require.Equal(t, cluster.UID, stored.UID)
	require.Equal(t, want, stored.Finalizers)
}

type finalizerPatch struct {
	key             client.ObjectKey
	uid             types.UID
	resourceVersion string
	subresource     string
	patchType       types.PatchType
	data            string
}

type finalizerWrites struct {
	readVersions []string
	patches      []finalizerPatch
	updates      int
}

// Freeze the request before forwarding it, including attempts the client rejects.
// Forward the same bytes so the client never evaluates patch.Data a second time.
func (w *finalizerWrites) observe(base client.WithWatch) client.WithWatch {
	record := func(sub string, obj client.Object, patch client.Patch) (client.Patch, error) {
		data, err := patch.Data(obj)
		kind := patch.Type()
		w.patches = append(w.patches, finalizerPatch{
			key: client.ObjectKeyFromObject(obj), uid: obj.GetUID(), resourceVersion: obj.GetResourceVersion(),
			subresource: sub, patchType: kind, data: string(data),
		})
		return client.RawPatch(kind, data), err
	}
	rejectUpdate := func() error {
		w.updates++
		return errors.New("unexpected update for finalizer")
	}
	return interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			err := c.Get(ctx, key, obj, opts...)
			if _, ok := obj.(*api.OpenBaoCluster); ok && err == nil {
				w.readVersions = append(w.readVersions, obj.GetResourceVersion())
			}
			return err
		},
		Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
			return rejectUpdate()
		},
		SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
			return rejectUpdate()
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			raw, err := record("", obj, patch)
			if err != nil {
				return err
			}
			return c.Patch(ctx, obj, raw, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			raw, err := record(sub, obj, patch)
			if err != nil {
				return err
			}
			return c.SubResource(sub).Patch(ctx, obj, raw, opts...)
		},
	})
}

func (w *finalizerWrites) requirePatch(tb testing.TB, before *api.OpenBaoCluster, want []string) {
	tb.Helper()

	require.Zero(tb, w.updates, "Update calls")
	require.Len(tb, w.patches, 1, "Patch calls")
	p := w.patches[0]
	require.Equal(tb, client.ObjectKeyFromObject(before), p.key)
	require.Equal(tb, before.UID, p.uid)
	require.NotEmpty(tb, before.ResourceVersion)
	require.NotEmpty(tb, w.readVersions, "cluster reads before finalization")
	require.Equal(tb, before.ResourceVersion, w.readVersions[0])
	require.Equal(tb, before.ResourceVersion, p.resourceVersion)
	require.Empty(tb, p.subresource)
	require.Equal(tb, types.MergePatchType, p.patchType)
	finalizers, err := json.Marshal(want)
	require.NoError(tb, err)
	require.JSONEq(tb, fmt.Sprintf(`{"metadata":{"resourceVersion":%q,"finalizers":%s}}`, before.ResourceVersion, finalizers), p.data)
}
