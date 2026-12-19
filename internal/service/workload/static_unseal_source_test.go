package workload

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

const priorStaticClusterUID = "previous-cluster"

func TestStaticUnsealSourceKeepsGeneratedKey(t *testing.T) {
	tests := []struct {
		name        string
		ref         string
		generated   bool
		owned       bool
		retained    bool
		wantMounted string
	}{
		{name: "generated key without reference", generated: true, owned: true},
		{name: "reference without generated key", ref: "original-key", wantMounted: "original-key"},
		{name: "legacy reference keeps generated key", ref: "stale-key", generated: true, owned: true},
		{name: "unowned generated name keeps reference", ref: "original-key", generated: true, wantMounted: "original-key"},
		{name: "retained key from previous cluster", ref: "original-key", generated: true, retained: true, wantMounted: "original-key"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster := workloadOwnershipCluster()
			cluster.Spec.Unseal = &openbaov1alpha1.UnsealConfig{Type: "static"}
			if tt.ref != "" {
				cluster.Spec.Unseal.CredentialsSecretRef = &corev1.LocalObjectReference{Name: tt.ref}
			}
			generatedName := resourceidentity.UnsealSecretName(cluster)
			if tt.wantMounted == "" {
				tt.wantMounted = generatedName
			}

			var objects []client.Object
			if tt.generated {
				secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: generatedName, Namespace: cluster.Namespace}}
				if tt.owned {
					secret.OwnerReferences = []metav1.OwnerReference{*workloadOwnershipRef(cluster)}
					secret.Annotations = map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)}
				}
				if tt.retained {
					secret.Annotations = map[string]string{constants.AnnotationOpenBaoOwnerUID: priorStaticClusterUID}
				}
				objects = append(objects, secret)
			}
			mgr := workloadOwnershipManager(cluster, objects...)

			override, err := mgr.staticUnsealSecretName(context.Background(), logr.Discard(), cluster)
			if err != nil {
				t.Fatalf("staticUnsealSecretName() error = %v", err)
			}
			volumes := buildStatefulSetVolumes(cluster, StatefulSetSpec{staticUnsealSecret: override})
			mounted := ""
			for _, volume := range volumes {
				if volume.Name == unsealVolumeName && volume.Secret != nil {
					mounted = volume.Secret.SecretName
				}
			}
			if mounted != tt.wantMounted {
				t.Fatalf("mounted unseal Secret = %q, want %q", mounted, tt.wantMounted)
			}
			// During cleanup, a new reader must agree with the promoted voter
			// even after the original StatefulSet has been removed.
			cluster.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{
				Phase: openbaov1alpha1.PhaseCleanup, BlueRevision: "blue", GreenRevision: "green",
			}
			active := workloadOwnershipStatefulSet(cluster.Name+"-green", cluster.Namespace, workloadOwnershipRef(cluster), 1)
			active.Spec.Template.Spec.Volumes = volumes
			require.NoError(t, mgr.client.Create(t.Context(), active))
			reader := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolReadReplica, staticUnsealSecret: override}
			require.NoError(t, mgr.checkStaticUnsealMount(t.Context(), cluster, &appsv1.StatefulSet{}, reader))
		})
	}
}

func TestStaticUnsealSourceRejectsIncompleteProofBeforePublication(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*corev1.Secret)
	}{
		{"controller only", func(s *corev1.Secret) { s.Annotations = nil }},
		{"annotation only", func(s *corev1.Secret) { s.OwnerReferences = nil }},
		{"wrong controller type", func(s *corev1.Secret) { s.OwnerReferences[0].Kind = "Other" }},
		{"stale controller", func(s *corev1.Secret) { s.OwnerReferences[0].UID = priorStaticClusterUID }},
		{"stale annotation", func(s *corev1.Secret) { s.Annotations[constants.AnnotationOpenBaoOwnerUID] = priorStaticClusterUID }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := workloadOwnershipCluster()
			cluster.Spec.Unseal = &openbaov1alpha1.UnsealConfig{
				Type: "static", CredentialsSecretRef: &corev1.LocalObjectReference{Name: "other-key"},
			}
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
				Name: resourceidentity.UnsealSecretName(cluster), Namespace: cluster.Namespace,
				OwnerReferences: []metav1.OwnerReference{*workloadOwnershipRef(cluster)},
				Annotations:     map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)},
			}}
			tt.change(secret)
			mgr := workloadOwnershipManager(cluster, secret)
			err := mgr.EnsureStatefulSet(t.Context(), logr.Discard(), cluster, "", StatefulSetSpec{Replicas: 1})
			require.ErrorContains(t, err, "requires managed controller owner")
			sets := &appsv1.StatefulSetList{}
			require.NoError(t, mgr.client.List(t.Context(), sets))
			require.Empty(t, sets.Items)
		})
	}
}

func TestStaticUnsealSourcePreservesPublishedKey(t *testing.T) {
	cluster := workloadOwnershipCluster()
	cluster.Spec.Unseal = &openbaov1alpha1.UnsealConfig{
		Type: "static", CredentialsSecretRef: &corev1.LocalObjectReference{Name: "other-key"},
	}
	cluster.Status.Initialized = true
	voter := workloadOwnershipStatefulSet(cluster.Name, cluster.Namespace, workloadOwnershipRef(cluster), 1)
	generated := resourceidentity.UnsealSecretName(cluster)
	voter.Spec.Template.Spec.Volumes = buildStatefulSetVolumes(cluster, StatefulSetSpec{staticUnsealSecret: generated})
	for _, tt := range []struct {
		name string
		spec StatefulSetSpec
	}{
		{"existing voter", StatefulSetSpec{Replicas: 1}},
		{"new revision", StatefulSetSpec{Replicas: 1, Revision: "green"}},
		{"new reader", StatefulSetSpec{Replicas: 1, Pool: constants.LabelValueOpenBaoWorkloadPoolReadReplica}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// A missing generated Secret must not cause the other key to be selected.
			mgr := workloadOwnershipManager(cluster, voter.DeepCopy())
			err := mgr.EnsureStatefulSet(t.Context(), logr.Discard(), cluster, "", tt.spec)
			require.ErrorContains(t, err, "cannot verify the selected static unseal Secret")
			sets := &appsv1.StatefulSetList{}
			require.NoError(t, mgr.client.List(t.Context(), sets))
			require.Len(t, sets.Items, 1)
			require.Equal(t, voter.Spec.Template.Spec.Volumes, sets.Items[0].Spec.Template.Spec.Volumes)
		})
	}
}

func TestStaticUnsealVoterRecoveryChecksSurvivingReader(t *testing.T) {
	for _, tt := range []struct {
		name        string
		readerKey   string
		previousUID bool
		hold        bool
	}{
		{name: "generated key still mounted", hold: true},
		{name: "same administrator key", readerKey: "original-key"},
		{name: "reader of earlier cluster", previousUID: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := workloadOwnershipCluster()
			cluster.Status.Initialized = true
			cluster.Spec.TLS.Enabled = false
			cluster.Spec.Unseal = &openbaov1alpha1.UnsealConfig{
				Type: "static", CredentialsSecretRef: &corev1.LocalObjectReference{Name: "original-key"},
			}
			reader := staticKeyReader(cluster, tt.readerKey)
			if tt.previousUID {
				reader.OwnerReferences[0].UID = priorStaticClusterUID
				reader.Annotations[constants.AnnotationOpenBaoOwnerUID] = priorStaticClusterUID
			}
			mgr := workloadOwnershipManager(cluster, reader)
			spec := StatefulSetSpec{Replicas: cluster.Spec.Replicas}
			err := mgr.EnsureStatefulSet(t.Context(), logr.Discard(), cluster, "fixture", spec)
			if !tt.hold {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, "cannot verify the selected static unseal Secret")
			require.True(t, apierrors.IsNotFound(mgr.client.Get(t.Context(), client.ObjectKeyFromObject(cluster), &appsv1.StatefulSet{})))
		})
	}
}

func staticKeyReader(cluster *openbaov1alpha1.OpenBaoCluster, key string) *appsv1.StatefulSet {
	reader := workloadOwnershipStatefulSet(resourceidentity.ReadReplicaStatefulSetName(cluster), cluster.Namespace, workloadOwnershipRef(cluster), 1)
	reader.UID = "reader-uid"
	reader.Labels = resourceidentity.ReadReplicaPodSelectorLabels(cluster)
	reader.Annotations = map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)}
	if key == "" {
		key = resourceidentity.UnsealSecretName(cluster)
	}
	reader.Spec.Template.Spec.Volumes = buildStatefulSetVolumes(cluster, StatefulSetSpec{staticUnsealSecret: key})
	return reader
}

func TestStaticUnsealHoldUpdatesMaintenanceOnly(t *testing.T) {
	cluster := workloadOwnershipCluster()
	cluster.Status.Initialized = true
	cluster.Spec.Unseal = &openbaov1alpha1.UnsealConfig{
		Type: "static", CredentialsSecretRef: &corev1.LocalObjectReference{Name: "other-key"},
	}
	reader := staticKeyReader(cluster, "other-key")
	key := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: resourceidentity.UnsealSecretName(cluster), Namespace: cluster.Namespace,
		OwnerReferences: []metav1.OwnerReference{*workloadOwnershipRef(cluster)},
		Annotations:     map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)},
	}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: reader.Name + "-0", Namespace: cluster.Namespace, Labels: reader.Labels,
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(reader, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
	}}
	foreign := pod.DeepCopy()
	foreign.Name = reader.Name + "-1"
	foreign.OwnerReferences[0].UID = "earlier-reader"
	retired := reader.DeepCopy()
	retired.Name, retired.UID = cluster.Name+"-retired", "retired-uid"
	unverified := reader.DeepCopy()
	unverified.Name, unverified.UID, unverified.Annotations = cluster.Name, "legacy-uid", nil
	mgr := workloadOwnershipManager(cluster, reader, key, pod, foreign, retired, unverified)
	spec := StatefulSetSpec{Replicas: 2, Pool: constants.LabelValueOpenBaoWorkloadPoolReadReplica}
	for _, enabled := range []bool{true, false} {
		cluster.Spec.Maintenance = &openbaov1alpha1.MaintenanceConfig{Enabled: enabled}
		err := mgr.EnsureStatefulSet(t.Context(), logr.Discard(), cluster, "fixture", spec)
		require.ErrorContains(t, err, "cannot verify the selected static unseal Secret")
		assertMaintenanceAnnotation(t, mgr, reader, pod, enabled)
		stored := &appsv1.StatefulSet{}
		require.NoError(t, mgr.client.Get(t.Context(), client.ObjectKeyFromObject(reader), stored))
		require.Equal(t, reader.Spec, stored.Spec)
		unrelated := &corev1.Pod{}
		require.NoError(t, mgr.client.Get(t.Context(), client.ObjectKeyFromObject(foreign), unrelated))
		require.NotContains(t, unrelated.Annotations, constants.AnnotationMaintenance)
		for _, set := range []*appsv1.StatefulSet{retired, unverified} {
			untouched := &appsv1.StatefulSet{}
			require.NoError(t, mgr.client.Get(t.Context(), client.ObjectKeyFromObject(set), untouched))
			require.NotContains(t, untouched.Annotations, constants.AnnotationMaintenance)
		}
	}
}

func TestStaticUnsealHoldReportsMaintenanceConflict(t *testing.T) {
	cluster := workloadOwnershipCluster()
	cluster.Spec.Unseal = &openbaov1alpha1.UnsealConfig{
		Type: "static", CredentialsSecretRef: &corev1.LocalObjectReference{Name: "other-key"},
	}
	cluster.Spec.Maintenance = &openbaov1alpha1.MaintenanceConfig{Enabled: true}
	reader := staticKeyReader(cluster, "")
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: reader.Name + "-0", Namespace: cluster.Namespace, Labels: reader.Labels,
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(reader, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
	}}
	stale := workloadOwnershipManager(cluster, reader.DeepCopy(), pod.DeepCopy())
	mgr := workloadOwnershipManager(cluster, reader, pod).WithReader(stale.client)
	require.NoError(t, mgr.client.Get(t.Context(), client.ObjectKeyFromObject(reader), reader))
	reader.OwnerReferences[0].UID = "other-cluster"
	require.NoError(t, mgr.client.Update(t.Context(), reader))

	err := mgr.EnsureStatefulSet(t.Context(), logr.Discard(), cluster, "fixture", StatefulSetSpec{Replicas: 1})
	require.ErrorContains(t, err, "cannot verify the selected static unseal Secret")
	require.True(t, apierrors.IsConflict(err), "stale StatefulSet patch returned %v", err)
	assertMaintenanceAnnotation(t, mgr, reader, pod, false)
}
