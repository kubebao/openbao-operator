package openbaocluster

import (
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func TestRegisterBlueGreenBootstrap(t *testing.T) {
	const version = "2.7.3"
	image := constants.GetOpenBaoImage(version)
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	for _, tc := range []struct {
		name       string
		accepted   api.UpdateStrategyType
		prepare    func(*appsv1.StatefulSet, *corev1.Pod) client.Object
		registered bool
	}{
		{"before first strategy write", "", nil, true},
		{"after strategy write", api.UpdateStrategyBlueGreen, nil, true},
		{"already rolling", api.UpdateStrategyRollingUpdate, nil, false},
		{"missing owner marker", "", func(s *appsv1.StatefulSet, _ *corev1.Pod) client.Object {
			delete(s.Annotations, constants.AnnotationOpenBaoOwnerUID)
			return nil
		}, false},
		{"foreign pod", "", func(s *appsv1.StatefulSet, p *corev1.Pod) client.Object {
			s.Status.ReadyReplicas = 0
			p.OwnerReferences[0].UID = "older-set"
			return nil
		}, false},
		{"settled without an owned Pod", api.UpdateStrategyBlueGreen, func(_ *appsv1.StatefulSet, p *corev1.Pod) client.Object {
			p.OwnerReferences[0].UID = "older-set"
			return nil
		}, false},
		{"ambiguous revision", api.UpdateStrategyBlueGreen, func(s *appsv1.StatefulSet, _ *corev1.Pod) client.Object {
			other := s.DeepCopy()
			other.Name = "bao-previous-pool"
			other.UID = "old"
			other.Spec.Template.Labels[constants.LabelOpenBaoRevision] = "previous-pool"
			return other
		}, false},
		{"ignore reader", "", func(s *appsv1.StatefulSet, _ *corev1.Pod) client.Object {
			read := s.DeepCopy()
			read.Name = "bao-read"
			read.UID = "reader"
			return read
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: "test", UID: "cluster", Generation: 2}}
			c.Spec.Upgrade = &api.UpgradeConfig{Strategy: api.UpdateStrategyBlueGreen}
			c.Spec.Version = "2.7.8" // A later edit must not select a different revision.
			c.Spec.Replicas = 3
			c.Status.Initialized = true
			c.Status.AcceptedUpgradeStrategy = tc.accepted
			set, p := registrationPool(c, "original", version)
			objs := []client.Object{c, set, p}
			if tc.prepare != nil {
				if extra := tc.prepare(set, p); extra != nil {
					objs = append(objs, extra)
				}
			}
			k := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithStatusSubresource(c).Build()
			apps := NewApplications(ApplicationsConfig{Client: k, APIReader: k})
			registered, err := apps.RegisterVersion(t.Context(), c)
			switch tc.name {
			case "settled without an owned Pod", "foreign pod":
				require.ErrorContains(t, err, "no owned Pods")
			case "ambiguous revision":
				require.ErrorContains(t, err, "multiple voter StatefulSets")
			case "missing owner marker":
				require.ErrorContains(t, err, "unverified voter StatefulSet")
			default:
				require.NoError(t, err)
			}
			require.Equal(t, tc.registered, registered)
			var after api.OpenBaoCluster
			require.NoError(t, k.Get(t.Context(), client.ObjectKeyFromObject(c), &after))
			if !tc.registered {
				require.Empty(t, after.Status.CurrentVersion)
				require.Nil(t, after.Status.BlueGreen)
				return
			}
			require.Equal(t, version, after.Status.CurrentVersion)
			require.Equal(t, api.UpdateStrategyBlueGreen, portworkload.EffectiveStrategy(&after))
			require.Equal(t, set.Name, portworkload.StableVoterStatefulSetName(&after))
			require.Equal(t, image, after.Status.BlueGreen.BlueImage)
			require.False(t, awaitingVersion(&after))
		})
	}
}

func registrationPool(c *api.OpenBaoCluster, revision, version string) (*appsv1.StatefulSet, *corev1.Pod) {
	image := constants.GetOpenBaoImage(version)
	set := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
		Name: resourceidentity.VoterStatefulSetName(c, revision), Namespace: c.Namespace, UID: "set", Labels: resourceidentity.Labels(c),
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(c, api.GroupVersion.WithKind("OpenBaoCluster"))},
		Annotations:     map[string]string{constants.AnnotationOpenBaoOwnerUID: string(c.UID), constants.AnnotationVoterTemplateVersion: version, constants.AnnotationResolvedMainImage: image},
	}}
	set.Spec.Template.Labels = map[string]string{constants.LabelOpenBaoRevision: revision}
	set.Spec.Replicas = ptr.To(int32(1))
	set.Spec.UpdateStrategy.Type = appsv1.OnDeleteStatefulSetStrategyType
	set.Spec.Template.Spec.Containers = []corev1.Container{{Name: constants.ContainerBao, Image: image}}
	set.Status = appsv1.StatefulSetStatus{CurrentRevision: "r1", UpdateRevision: "r1", Replicas: 1, ReadyReplicas: 1}
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: set.Name + "-0", UID: "pod", Namespace: c.Namespace,
		Labels:          resourceidentity.VoterPodSelectorLabelsWithRevision(c, revision),
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
	}}

	p.Labels[portopenbao.LabelVersion] = version
	return set, p
}

func TestRegisterLegacyBluePublication(t *testing.T) {
	const version = "2.7.3"
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	for _, tc := range []struct {
		name, revision, current, candidate string
		recorded, noPod, ambiguous         bool
		wantError                          string
	}{
		{name: "adopt a revisioned pool without a baseline", revision: "observed"},
		{name: "unpromoted candidate", revision: "pending", candidate: "pending", wantError: "candidate"},
		{name: "spelling change", current: version},
		{name: "no pod", current: version, noPod: true, wantError: "no owned Pods"},
		{name: "another pool", current: version, ambiguous: true, wantError: "multiple voter StatefulSets"},
		{name: "recorded original name", current: version, ambiguous: true, recorded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: "test", UID: "cluster", Generation: 2}}
			c.Spec.Upgrade = &api.UpgradeConfig{Strategy: api.UpdateStrategyBlueGreen}
			c.Spec.Version = "v" + version
			c.Status.Initialized = true
			c.Status.AcceptedUpgradeStrategy = api.UpdateStrategyBlueGreen
			c.Status.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseIdle, BlueImage: "outdated", GreenRevision: tc.candidate, PreUpgradeSnapshotJobName: "saved"}
			c.Status.CurrentVersion = tc.current
			if tc.recorded {
				c.Status.SetServingVoters(&api.VoterPoolIdentity{})
				c.Status.BlueGreen.BlueImage = constants.GetOpenBaoImage(version)
			}
			s, p := registrationPool(c, tc.revision, version)
			objs := []client.Object{c, s}
			if !tc.noPod {
				objs = append(objs, p)
			}
			if tc.ambiguous {
				other, _ := registrationPool(c, "second", version)
				other.UID = "second-set"
				objs = append(objs, other)
			}
			k := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithStatusSubresource(c).Build()
			apps := NewApplications(ApplicationsConfig{Client: k, APIReader: k})
			registered, err := apps.RegisterVersion(t.Context(), c)
			var after api.OpenBaoCluster
			require.NoError(t, k.Get(t.Context(), client.ObjectKeyFromObject(c), &after))
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				require.False(t, registered)
				require.Nil(t, after.Status.ServingVoters())
				require.Equal(t, tc.current, after.Status.CurrentVersion)
				return
			}
			require.NoError(t, err)
			require.True(t, registered)
			want := c.Spec.Version
			if tc.current == "" {
				want = version
			}
			require.Equal(t, want, after.Status.CurrentVersion)
			require.Equal(t, &api.VoterPoolIdentity{Revision: tc.revision}, after.Status.ServingVoters())
			require.Equal(t, tc.revision, after.Status.BlueGreen.BlueRevision)
			require.Equal(t, constants.GetOpenBaoImage(version), after.Status.BlueGreen.BlueImage)
			require.Equal(t, "saved", after.Status.BlueGreen.PreUpgradeSnapshotJobName)
		})
	}
}

func TestRegisterOriginalBeforeOwnerMigration(t *testing.T) {
	const version = "2.7.3"
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	for _, tc := range []struct {
		name   string
		change func(*appsv1.StatefulSet, *corev1.Pod)
	}{
		{name: "original rolling installation"},
		{"unidentified workload", func(s *appsv1.StatefulSet, _ *corev1.Pod) { s.Labels = nil }},
		{"conflicting owner", func(s *appsv1.StatefulSet, _ *corev1.Pod) {
			s.Annotations[constants.AnnotationOpenBaoOwnerUID] = "prior-cluster-uid"
		}},
		{"empty provenance", func(s *appsv1.StatefulSet, _ *corev1.Pod) { s.Annotations[constants.AnnotationOpenBaoOwnerUID] = "" }},
		{"wrong controller", func(s *appsv1.StatefulSet, _ *corev1.Pod) { s.OwnerReferences[0].Name = "different-cluster" }},
		{"replaced Pod", func(_ *appsv1.StatefulSet, p *corev1.Pod) { p.OwnerReferences[0].UID = "retired-set" }},
		{"on delete", func(s *appsv1.StatefulSet, _ *corev1.Pod) {
			s.Spec.UpdateStrategy.Type = appsv1.OnDeleteStatefulSetStrategyType
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: "test", UID: "cluster", Generation: 2}}
			c.Status.Initialized = true
			c.Spec.Version = "2.7.8" // The requested upgrade cannot establish the installed version.
			s, p := registrationPool(c, "", version)
			s.Spec.UpdateStrategy.Type = appsv1.RollingUpdateStatefulSetStrategyType
			delete(s.Annotations, constants.AnnotationOpenBaoOwnerUID)
			if tc.change != nil {
				tc.change(s, p)
			}
			k := fake.NewClientBuilder().WithScheme(scheme).WithObjects(c, s, p).WithStatusSubresource(c).Build()
			registered, err := NewApplications(ApplicationsConfig{Client: k, APIReader: k}).RegisterVersion(t.Context(), c)
			var after api.OpenBaoCluster
			require.NoError(t, k.Get(t.Context(), client.ObjectKeyFromObject(c), &after))
			if tc.change != nil {
				if s.Labels == nil {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
				}
				require.False(t, registered)
				require.Empty(t, after.Status.CurrentVersion)
				require.Nil(t, after.Status.ServingVoters())
				return
			}
			require.NoError(t, err)
			require.True(t, registered)
			require.Equal(t, version, after.Status.CurrentVersion)
			require.Equal(t, &api.VoterPoolIdentity{}, after.Status.ServingVoters())
			require.Nil(t, after.Status.BlueGreen)
			var unchanged appsv1.StatefulSet
			require.NoError(t, k.Get(t.Context(), client.ObjectKeyFromObject(s), &unchanged))
			require.NotContains(t, unchanged.Annotations, constants.AnnotationOpenBaoOwnerUID)
		})
	}
}
