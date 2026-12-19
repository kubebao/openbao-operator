package bootstrap

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

func TestPublishedSelfInitRequiresCompletionAndOwnership(t *testing.T) {
	cluster := newMinimalCluster("voters", "default")
	name := resourceidentity.ConfigInitMapName(cluster)
	pod := &corev1.PodSpec{Volumes: []corev1.Volume{{
		Name: constants.VolumeConfigInit,
		VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: name},
		}},
	}}}
	c := newTestClient(t)
	m := NewManager(c, testScheme, "operator")
	check := func() {
		t.Helper()
		err := m.CheckPublishedVoterInputs(t.Context(), cluster, pod, "")
		require.Error(t, err)
	}
	check()
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: name}
	require.True(t, apierrors.IsNotFound(c.Get(t.Context(), key, &corev1.ConfigMap{})))

	cluster.Status.Initialized, cluster.Status.SelfInitialized = true, true
	marker := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cluster.Namespace},
		Data: map[string]string{configFileName: completedSelfInitConfig}}
	require.NoError(t, c.Create(t.Context(), marker))
	check()
	marker.Data[configFileName] = "pending"
	require.NoError(t, c.Update(t.Context(), marker))
	check()
	current := &corev1.ConfigMap{}
	require.NoError(t, c.Get(t.Context(), key, current))
	require.Equal(t, marker.ResourceVersion, current.ResourceVersion)
	require.Equal(t, marker.Data, current.Data)
}

func TestPublishedVoterSealReferences(t *testing.T) {
	cluster := newMinimalCluster("voters", "default")
	failure := errors.New("temporary read error")
	for _, tt := range []struct {
		name, volume, key, value, secretName, wantError  string
		optional, deleting, readError, static, wantReady bool
	}{
		{name: "optional input", key: "optional", optional: true, wantReady: true},
		{name: "unavailable file", volume: constants.VolumeSealCredentials, key: "module"},
		{name: "empty file", volume: constants.VolumeSealCredentials, key: "module", value: "  "},
		{name: "mounted Secret", volume: constants.VolumeSealCredentials, wantReady: true},
		{name: "available file", volume: constants.VolumeSealCredentials, key: "module", value: "example", wantReady: true},
		{name: "empty value", key: "token", value: "  \n"},
		{name: "available value", key: "token", value: "example", wantReady: true},
		{name: "deleting value", key: "token", value: "example", deleting: true},
		{name: "temporary error", key: "token", readError: true},
		{name: "foreign managed name", secretName: resourceidentity.UnsealSecretName(cluster), static: true, volume: constants.VolumeUnseal, value: "example"},
		{name: "reserved name", secretName: "voters" + constants.SuffixRootToken, key: "token", value: "example", wantError: "invalid unseal credentials reference"},
		{name: "missing TLS mount", static: true, volume: constants.VolumeTLS},
		{name: "TLS metadata", static: true, volume: constants.VolumeTLS, value: "example", wantReady: true},
		{name: "missing static key", static: true, volume: constants.VolumeUnseal},
		{name: "static volume metadata", static: true, volume: constants.VolumeUnseal, value: "example", wantReady: true},
		{name: "deleting static input", static: true, volume: constants.VolumeUnseal, value: "example", deleting: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			pod := &corev1.PodSpec{}
			name := tt.secretName
			if name == "" {
				name = "published"
			}
			if tt.volume != "" {
				src := &corev1.SecretVolumeSource{SecretName: name}
				if tt.key != "" {
					src.Items = []corev1.KeyToPath{{Key: tt.key, Path: "file"}}
				}
				pod.Volumes = []corev1.Volume{{Name: tt.volume, VolumeSource: corev1.VolumeSource{Secret: src}}}
			} else {
				ref := &corev1.SecretKeySelector{Key: tt.key, Optional: ptr.To(tt.optional)}
				ref.Name = name
				pod.Containers = []corev1.Container{{Name: constants.ContainerBao,
					Env: []corev1.EnvVar{{Name: "VAULT_TOKEN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: ref}}},
				}}
			}
			c := newTestClient(t)
			if tt.value != "" || !tt.static {
				secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cluster.Namespace, Name: name}}
				if tt.value != "" && !tt.static {
					secret.Data = map[string][]byte{tt.key: []byte(tt.value)}
				}
				if tt.deleting {
					secret.Finalizers = []string{"test.example.com/keep"}
				}
				require.NoError(t, c.Create(ctx, secret))
				if tt.deleting {
					require.NoError(t, c.Delete(ctx, secret))
				}
			}
			reader := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, next client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					require.False(t, tt.optional || tt.wantError != "")
					require.Equal(t, client.ObjectKey{Namespace: cluster.Namespace, Name: name}, key)
					if tt.static {
						require.IsType(t, &metav1.PartialObjectMetadata{}, obj)
					}
					if tt.readError {
						return failure
					}
					return next.Get(ctx, key, obj, opts...)
				},
			})
			err := NewManagerWithReader(c, reader, testScheme, "operator").CheckPublishedVoterInputs(ctx, cluster, pod, "")
			switch {
			case tt.wantReady:
				require.NoError(t, err)
			case tt.wantError != "":
				require.ErrorContains(t, err, tt.wantError)
			case tt.readError:
				require.ErrorIs(t, err, failure)
			default:
				require.ErrorContains(t, err, name)
			}
		})
	}
}

func TestPublishedVoterChecksMountedAndEnvironmentKeysTogether(t *testing.T) {
	cluster := newMinimalCluster("voters", "default")
	ref := &corev1.SecretKeySelector{Key: "env"}
	ref.Name = "published"
	pod := &corev1.PodSpec{
		Volumes: []corev1.Volume{{
			Name: constants.VolumeSealCredentials,
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName: ref.Name, Items: []corev1.KeyToPath{{Key: "file", Path: "file"}},
			}},
		}},
		Containers: []corev1.Container{{Name: constants.ContainerBao,
			Env: []corev1.EnvVar{{Name: "EXAMPLE", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: ref}}},
		}},
	}
	for _, missing := range []string{"env", "file", ""} {
		c := newTestClient(t)
		calls := 0
		reader := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
			Get: func(_ context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
				require.Equal(t, client.ObjectKey{Namespace: cluster.Namespace, Name: ref.Name}, key)
				calls++
				s := obj.(*corev1.Secret)
				s.Data = map[string][]byte{"file": []byte("example"), "env": []byte("example")}
				delete(s.Data, missing)
				return nil
			},
		})
		err := NewManagerWithReader(c, reader, testScheme, "operator").CheckPublishedVoterInputs(t.Context(), cluster, pod, "")
		require.Equal(t, 1, calls)
		if missing == "" {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, missing)
		}
	}
}
