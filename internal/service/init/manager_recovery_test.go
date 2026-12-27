package init

import (
	"context"
	"errors"
	"maps"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	initmanagerport "github.com/kubebao/openbao-operator/internal/port/initmanager"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

type publishedInitFixture struct {
	cluster  *api.OpenBaoCluster
	input    *corev1.ConfigMap
	sts      *appsv1.StatefulSet
	pod      *corev1.Pod
	observed initmanagerport.PublishedSelfInit
}

func newPublishedInitFixture() *publishedInitFixture {
	cluster := &api.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: "tenant", UID: "cluster"},
		Spec:       api.OpenBaoClusterSpec{SelfInit: &api.SelfInitConfig{Enabled: true, OIDC: &api.SelfInitOIDCConfig{Enabled: true}}},
	}
	input := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name: resourceidentity.ConfigInitMapName(cluster), Namespace: cluster.Namespace, UID: "input", ResourceVersion: "10",
			Annotations:     map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cluster, api.GroupVersion.WithKind("OpenBaoCluster"))},
		},
		Data: map[string]string{constants.OpenBaoConfigFileName: `initialize "bootstrap" {}`},
	}
	pod := registeredBootstrapPod(cluster)
	pod.ResourceVersion = "11"
	pod.Spec.Volumes = []corev1.Volume{{
		Name:         constants.VolumeConfigInit,
		VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: input.Name}}},
	}}
	sts := bindBootstrapTestPod(cluster, pod)
	return &publishedInitFixture{
		cluster: cluster, input: input, sts: sts, pod: pod,
		observed: initmanagerport.PublishedSelfInit{
			VoterSetUID: sts.UID, ConfigMapUID: input.UID, ConfigMapVersion: input.ResourceVersion,
			CheckCurrent: func(context.Context) (bool, error) { return true, nil },
		},
	}
}

func TestRecoverSelfInitRequiresPublishedRequests(t *testing.T) {
	for _, tc := range []struct {
		name              string
		change            func(*publishedInitFixture)
		pending, complete bool
	}{
		{name: "verified first voter", complete: true},
		{name: "no cluster check", change: func(f *publishedInitFixture) { f.observed.CheckCurrent = nil }},
		{name: "missing input version", change: func(f *publishedInitFixture) { f.observed.ConfigMapVersion = "" }},
		{name: "missing set UID", change: func(f *publishedInitFixture) { f.observed.VoterSetUID = "" }},
		{name: "missing input UID", change: func(f *publishedInitFixture) { f.observed.ConfigMapUID = "" }},
		{name: "disabled", change: func(f *publishedInitFixture) { f.cluster.Spec.SelfInit.Enabled = false }},
		{name: "withdrawn", change: func(f *publishedInitFixture) { f.cluster.Spec.SelfInit = nil }},
		{name: "OIDC withdrawn", change: func(f *publishedInitFixture) { f.cluster.Spec.SelfInit.OIDC = nil }},
		{name: "absent", change: func(f *publishedInitFixture) { f.input = nil }},
		{name: "removed content", change: func(f *publishedInitFixture) { f.input.Data = nil }},
		{name: "empty input", change: func(f *publishedInitFixture) { f.input.Data[constants.OpenBaoConfigFileName] = " " }},
		{name: "unexpected content", change: func(f *publishedInitFixture) { f.input.Data["extra"] = "untouched" }},
		{name: "binary content", change: func(f *publishedInitFixture) { f.input.BinaryData = map[string][]byte{"extra": {1}} }},
		{name: "deleting", change: func(f *publishedInitFixture) {
			now := metav1.Now()
			f.input.DeletionTimestamp = &now
			f.input.Finalizers = []string{"example.org/final"}
		}},
		{name: "foreign owner", change: func(f *publishedInitFixture) { f.input.OwnerReferences[0].UID = "former-cluster" }},
		{name: "missing protected owner UID", change: func(f *publishedInitFixture) { f.input.Annotations = nil }},
		{name: "changed request", pending: true, change: func(f *publishedInitFixture) { f.input.ResourceVersion = "12" }},
		{name: "replaced request", pending: true, change: func(f *publishedInitFixture) { f.input.UID = "another" }},
		{name: "completed during discovery", pending: true, change: func(f *publishedInitFixture) {
			f.input.Data[constants.OpenBaoConfigFileName] = constants.CompletedSelfInitConfig
		}},
		{name: "missing Pod", pending: true, change: func(f *publishedInitFixture) { f.pod = nil }},
		{name: "not initialized", pending: true, change: func(f *publishedInitFixture) {
			maps.Copy(f.pod.Labels, map[string]string{portopenbao.LabelInitialized: "false", portopenbao.LabelSealed: "true"})
		}},
		{name: "partial registration", pending: true, change: func(f *publishedInitFixture) { delete(f.pod.Labels, portopenbao.LabelSealed) }},
		{name: "startup pending", pending: true, change: func(f *publishedInitFixture) { f.pod.Status.ContainerStatuses[0].Started = nil }},
		{name: "no published volume", pending: true, change: func(f *publishedInitFixture) { f.pod.Spec.Volumes = nil }},
		{name: "remapped input", pending: true, change: func(f *publishedInitFixture) {
			f.pod.Spec.Volumes[0].ConfigMap.Items = []corev1.KeyToPath{{Key: constants.OpenBaoConfigFileName, Path: "ignored"}}
		}},
		{name: "foreign voter", pending: true, change: func(f *publishedInitFixture) { f.sts.OwnerReferences[0].UID = "former-cluster" }},
		{name: "new voter set", pending: true, change: func(f *publishedInitFixture) { f.observed.VoterSetUID = "previous" }},
		{name: "unverified origin", pending: true, change: func(f *publishedInitFixture) { f.pod.Annotations = nil }},
		{name: "other input", pending: true, change: func(f *publishedInitFixture) {
			f.pod.Spec.Volumes[0].ConfigMap.Name = "unrelated-input"
		}},
		{name: "cluster changed", pending: true, change: func(f *publishedInitFixture) {
			f.observed.CheckCurrent = func(context.Context) (bool, error) { return false, nil }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPublishedInitFixture()
			if tc.change != nil {
				tc.change(f)
			}
			objects := []runtime.Object{f.sts}
			if f.input != nil {
				objects = append(objects, f.input)
			}
			if f.pod != nil {
				objects = append(objects, f.pod)
			}
			clients := kubernetesfake.NewClientset(objects...)
			m := newTestManager(t, &rest.Config{}, clients, nil)
			res, err := m.RecoverSelfInit(t.Context(), logr.Discard(), f.cluster, f.observed)
			require.NoError(t, err)
			require.Equal(t, tc.complete, f.cluster.Status.Initialized)
			require.Equal(t, tc.complete, f.cluster.Status.SelfInitialized)
			if tc.pending || tc.complete {
				require.Equal(t, constants.RequeueShort, res.RequeueAfter)
			} else {
				require.Zero(t, res.RequeueAfter)
			}
			updates := 0
			for _, a := range clients.Actions() {
				if a.GetVerb() == "get" {
					continue
				}
				require.True(t, a.Matches("update", "configmaps"))
				updates++
			}
			if !tc.complete {
				require.Zero(t, updates)
				return
			}
			require.Equal(t, 1, updates)
			got, err := clients.CoreV1().ConfigMaps(f.cluster.Namespace).Get(t.Context(), f.input.Name, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, f.input.UID, got.UID)
			require.Equal(t, constants.CompletedSelfInitConfig, got.Data[constants.OpenBaoConfigFileName])
		})
	}
}

func TestRecoverSelfInitRechecksVoterBeforeWriting(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*corev1.Pod)
	}{
		{"same name, new UID", func(p *corev1.Pod) { p.UID = "new-pod" }},
		{"new resource version", func(p *corev1.Pod) { p.ResourceVersion = "12" }},
		{"lost ownership", func(p *corev1.Pod) { p.OwnerReferences = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPublishedInitFixture()
			clients := kubernetesfake.NewClientset(f.sts, f.pod, f.input)
			f.observed.CheckCurrent = func(context.Context) (bool, error) {
				current := f.pod.DeepCopy()
				tc.change(current)
				return true, clients.Tracker().Update(corev1.SchemeGroupVersion.WithResource("pods"), current, current.Namespace)
			}
			m := newTestManager(t, &rest.Config{}, clients, nil)
			res, err := m.RecoverSelfInit(t.Context(), logr.Discard(), f.cluster, f.observed)
			require.NoError(t, err)
			require.Equal(t, constants.RequeueShort, res.RequeueAfter)
			require.False(t, f.cluster.Status.Initialized || f.cluster.Status.SelfInitialized)
			for _, action := range clients.Actions() {
				require.Equal(t, "get", action.GetVerb())
			}
		})
	}
}

func TestRecoverSelfInitRejectsStaleRetirement(t *testing.T) {
	f := newPublishedInitFixture()
	clients := kubernetesfake.NewClientset(f.sts, f.pod, f.input)
	resource := corev1.SchemeGroupVersion.WithResource("configmaps")
	changed := f.input.DeepCopy()
	changed.ResourceVersion = "12"
	changed.Data[constants.OpenBaoConfigFileName] = `initialize "replacement" {}`
	f.observed.CheckCurrent = func(context.Context) (bool, error) {
		// A new publication arrives after the manager reads the active requests.
		return true, clients.Tracker().Update(resource, changed, changed.Namespace)
	}

	// The fake tracker does not enforce the API server's resourceVersion check.
	clients.PrependReactor("update", "configmaps", func(action clienttesting.Action) (bool, runtime.Object, error) {
		update, ok := action.(clienttesting.UpdateAction)
		require.True(t, ok)
		put, ok := update.GetObject().(*corev1.ConfigMap)
		require.True(t, ok)
		require.Equal(t, f.observed.ConfigMapUID, put.UID)
		require.Equal(t, f.observed.ConfigMapVersion, put.ResourceVersion)
		require.Equal(t, constants.CompletedSelfInitConfig, put.Data[constants.OpenBaoConfigFileName])
		stored, err := clients.Tracker().Get(action.GetResource(), action.GetNamespace(), put.Name)
		require.NoError(t, err)
		current, ok := stored.(*corev1.ConfigMap)
		require.True(t, ok)
		if put.ResourceVersion != current.ResourceVersion {
			return true, nil, apierrors.NewConflict(resource.GroupResource(), put.Name, errors.New("publication changed"))
		}
		return false, nil, nil
	})

	m := newTestManager(t, &rest.Config{}, clients, nil)
	_, err := m.RecoverSelfInit(t.Context(), logr.Discard(), f.cluster, f.observed)
	require.True(t, apierrors.IsConflict(err), "stale retirement must conflict: %v", err)
	require.False(t, f.cluster.Status.Initialized || f.cluster.Status.SelfInitialized)
	got, err := clients.CoreV1().ConfigMaps(changed.Namespace).Get(t.Context(), changed.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, changed.ResourceVersion, got.ResourceVersion)
	require.Equal(t, changed.Data, got.Data)
}

func TestRecoverSelfInitPropagatesFailures(t *testing.T) {
	failure := apierrors.NewTooManyRequests("retry", 0)
	for _, tc := range []struct{ name, verb, resource string }{
		{"input read", "get", "configmaps"},
		{"voter read", "get", "pods"},
		{"cluster recheck", "", ""},
		{"marker update", "update", "configmaps"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPublishedInitFixture()
			clients := kubernetesfake.NewClientset(f.sts, f.pod, f.input)
			if tc.verb == "" {
				f.observed.CheckCurrent = func(context.Context) (bool, error) { return false, failure }
			} else {
				clients.PrependReactor(tc.verb, tc.resource, func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, failure
				})
			}
			m := newTestManager(t, &rest.Config{}, clients, nil)
			_, err := m.RecoverSelfInit(t.Context(), logr.Discard(), f.cluster, f.observed)
			require.ErrorIs(t, err, failure)
			require.False(t, f.cluster.Status.Initialized || f.cluster.Status.SelfInitialized)
		})
	}
}
