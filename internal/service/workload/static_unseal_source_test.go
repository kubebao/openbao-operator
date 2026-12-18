package workload

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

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
					secret.Annotations = map[string]string{constants.AnnotationOpenBaoOwnerUID: "previous-cluster"}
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
		{"stale controller", func(s *corev1.Secret) { s.OwnerReferences[0].UID = "previous" }},
		{"stale annotation", func(s *corev1.Secret) { s.Annotations[constants.AnnotationOpenBaoOwnerUID] = "previous" }},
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
