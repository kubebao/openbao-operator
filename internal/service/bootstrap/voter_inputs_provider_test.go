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

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

func publishedCredentialVolume(volume, name string) corev1.Volume {
	return corev1.Volume{Name: volume, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: name}}}
}

func TestPublishedVoterProviderInputs(t *testing.T) {
	const name = "published"
	for _, tc := range []struct {
		name                     string
		option, literal, missing string
	}{
		{name: "AWS ID", option: "AWS_ACCESS_KEY_ID", missing: "AWS_ACCESS_KEY_ID"},
		{name: "AWS key", option: "AWS_SECRET_ACCESS_KEY", missing: "AWS_SECRET_ACCESS_KEY"},
		{name: "AWS optional session", option: "AWS_SESSION_TOKEN"},
		{name: "HSM login", option: portopenbao.EnvBaoHSMPIN, missing: portopenbao.EnvBaoHSMPIN},
		{name: "Azure tenant", option: "AZURE_TENANT_ID", missing: "AZURE_TENANT_ID"},
		{name: "Azure ID", option: "AZURE_CLIENT_ID", missing: "AZURE_CLIENT_ID"},
		{name: "Azure secret", option: "AZURE_CLIENT_SECRET", missing: "AZURE_CLIENT_SECRET"},
		{name: "Azure optional environment", option: "AZURE_ENVIRONMENT"},
		{name: "GCP credential file", literal: sealCredsVolumeMountPath + "/credentials.json", missing: "credentials.json"},
		{name: "GCP external path", literal: "/etc/alternate/credentials.json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newMinimalCluster("voters", "default")
			c := newTestClient(t)
			s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cluster.Namespace}}
			require.NoError(t, c.Create(t.Context(), s))
			env := corev1.EnvVar{Name: "GOOGLE_APPLICATION_CREDENTIALS", Value: tc.literal}
			pod := &corev1.PodSpec{}
			if tc.option != "" {
				ref := &corev1.SecretKeySelector{Key: tc.option, Optional: ptr.To(true)}
				ref.Name = name
				env = corev1.EnvVar{Name: tc.option, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: ref}}
			} else {
				pod.Volumes = []corev1.Volume{publishedCredentialVolume(constants.VolumeSealCredentials, name)}
			}
			pod.Containers = []corev1.Container{{Name: constants.ContainerBao, Env: []corev1.EnvVar{env}}}
			m := NewManager(c, testScheme, "operator")
			if tc.missing != "" {
				ready, err := m.EnsurePublishedVoterInputs(t.Context(), cluster, pod, "")
				require.ErrorContains(t, err, tc.missing)
				require.False(t, ready)
				s.Data = map[string][]byte{tc.missing: []byte("example")}
				require.NoError(t, c.Update(t.Context(), s))
			}
			ready, err := m.EnsurePublishedVoterInputs(t.Context(), cluster, pod, "")
			require.NoError(t, err)
			require.True(t, ready)
		})
	}
}

func TestPublishedVoterLegacyStaticOwnership(t *testing.T) {
	cluster := newMinimalCluster("voters", "default")
	cluster.Spec.Unseal = &api.UnsealConfig{Type: "static", CredentialsSecretRef: &corev1.LocalObjectReference{Name: "unused"}}
	name := resourceidentity.UnsealSecretName(cluster)
	pod := &corev1.PodSpec{Volumes: []corev1.Volume{publishedCredentialVolume(constants.VolumeUnseal, name)}}
	for _, tc := range []struct {
		name   string
		change func(*corev1.Secret)
		valid  bool
	}{
		{"legacy", func(_ *corev1.Secret) {}, true},
		{"mismatched UID", func(s *corev1.Secret) {
			s.Annotations = map[string]string{constants.AnnotationOpenBaoOwnerUID: "other"}
		}, false},
		{"wrong controller", func(s *corev1.Secret) { s.OwnerReferences[0].UID = "other" }, false},
		{"missing managed labels", func(s *corev1.Secret) { s.Labels = nil }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient(t)
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: cluster.Namespace, Labels: resourceidentity.Labels(cluster),
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cluster, api.GroupVersion.WithKind("OpenBaoCluster"))},
			}}
			tc.change(secret)
			require.NoError(t, c.Create(t.Context(), secret))
			m := NewManager(c, testScheme, "operator")
			ready, err := m.EnsurePublishedVoterInputs(t.Context(), cluster, pod, "")
			require.Equal(t, tc.valid, ready)
			require.Equal(t, !tc.valid, err != nil)
			current := &corev1.Secret{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(secret), current))
			require.Equal(t, secret.ResourceVersion, current.ResourceVersion)
		})
	}
}

func TestPublishedVoterSecretAccessAfterRotation(t *testing.T) {
	const name = "published"
	for _, tc := range []struct {
		name, volume, current string
		generated, superseded bool
	}{
		{"same external reference", constants.VolumeSealCredentials, name, false, false},
		{"same static reference", constants.VolumeUnseal, name, false, false},
		{"superseded external reference", constants.VolumeSealCredentials, "next", false, true},
		{"superseded static reference", constants.VolumeUnseal, "next", false, true},
		{"superseded GCP file", constants.VolumeSealCredentials, "", false, true},
		{"generated input", constants.VolumeUnseal, "next", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newMinimalCluster("voters", "default")
			cluster.Spec.Unseal = nil
			if tc.current != "" {
				cluster.Spec.Unseal = &api.UnsealConfig{CredentialsSecretRef: &corev1.LocalObjectReference{Name: tc.current}}
			}
			old := name
			if tc.generated {
				old = resourceidentity.UnsealSecretName(cluster)
			}
			pod := &corev1.PodSpec{Volumes: []corev1.Volume{publishedCredentialVolume(tc.volume, old)}}
			if tc.current == "" {
				pod.Containers = []corev1.Container{{Name: constants.ContainerBao, Env: []corev1.EnvVar{{
					Name: "GOOGLE_APPLICATION_CREDENTIALS", Value: sealCredsVolumeMountPath + "/credentials.json",
				}}}}
			} else if tc.volume == constants.VolumeSealCredentials {
				ref := &corev1.SecretKeySelector{Key: "token"}
				ref.Name = old
				pod.Containers = []corev1.Container{{Name: constants.ContainerBao, Env: []corev1.EnvVar{{Name: "VAULT_TOKEN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: ref}}}}}
			}
			c := newTestClient(t)
			reader := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
				Get: func(_ context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
					require.Equal(t, old, key.Name)
					if tc.volume == constants.VolumeSealCredentials {
						require.IsType(t, &corev1.Secret{}, obj)
					} else {
						require.IsType(t, &metav1.PartialObjectMetadata{}, obj)
					}
					return apierrors.NewForbidden(corev1.Resource("secrets"), old, errors.New("reference access revoked"))
				},
			})
			ready, err := NewManagerWithReader(c, reader, testScheme, "operator").EnsurePublishedVoterInputs(t.Context(), cluster, pod, "")
			require.False(t, ready)
			require.ErrorIs(t, err, operatorerrors.ErrPermanentPrerequisitesMissing)
			require.ErrorContains(t, err, old)
			if tc.superseded {
				require.ErrorContains(t, err, "previous unseal reference")
			} else {
				require.True(t, apierrors.IsForbidden(err))
				require.NotContains(t, err.Error(), "previous unseal reference")
			}
		})
	}
}

func TestPublishedVoterMountedFiles(t *testing.T) {
	const name = "published"
	for _, tc := range []struct {
		name, content, missing string
		env                    []corev1.EnvVar
		data                   map[string][]byte
	}{
		{name: "GCP credential override", content: `seal "gcpckms" { credentials = "/etc/bao/seal-creds/alternate.json" }`, missing: "alternate.json",
			env:  []corev1.EnvVar{{Name: "GOOGLE_APPLICATION_CREDENTIALS", Value: "/etc/bao/seal-creds/credentials.json"}},
			data: map[string][]byte{"credentials.json": []byte("example")}},
		{name: "GCP credentials replace the default path", content: `seal "gcpckms" { credentials = "/etc/bao/seal-creds/alternate.json" }`,
			env:  []corev1.EnvVar{{Name: "GOOGLE_APPLICATION_CREDENTIALS", Value: "/etc/bao/seal-creds/credentials.json"}},
			data: map[string][]byte{"alternate.json": []byte("example")}},
		{name: "GCP credentials outside the mount", content: `seal "gcpckms" { credentials = "/etc/other/credentials.json" }`,
			env: []corev1.EnvVar{{Name: "GOOGLE_APPLICATION_CREDENTIALS", Value: "/etc/bao/seal-creds/credentials.json"}}},
		{name: "plugin credential file", missing: "plugin-ca.pem", content: `seal "corp-kms" {
 ca_file = "/etc/bao/seal-creds/plugin-ca.pem"
 endpoint = "https://kms-broker.example.com:8443"
}
plugin "kms" "corp-kms" {}`},
		{name: "plugin with a provider name", missing: "plugin-key", content: `plugin "kms" "awskms" {}
seal "awskms" { extra_input = "/etc/bao/seal-creds/plugin-key" }`},
		{name: "KMIP certificate", content: `seal "kmip" { client_cert = "/etc/bao/seal-creds/client.pem" }`, missing: "client.pem"},
		{name: "OCI key file", env: []corev1.EnvVar{{Name: "OCI_CONFIG_FILE", Value: "/etc/bao/seal-creds/config"}}, missing: "oci.key",
			data: map[string][]byte{"config": []byte("[DEFAULT]\nkey_file=/etc/bao/seal-creds/oci.key")}},
		{name: "workload identity", env: []corev1.EnvVar{
			{Name: "AZURE_CLIENT_ID", Value: "example"},
			{Name: "AZURE_TENANT_ID", Value: "example"},
			{Name: "AZURE_FEDERATED_TOKEN_FILE", Value: "/var/run/secrets/azure/tokens/azure-identity-token"},
			{Name: "AZURE_ENVIRONMENT", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: name}, Key: "AZURE_ENVIRONMENT", Optional: ptr.To(true)}}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newMinimalCluster("voters", "default")
			c := newTestClient(t)
			s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cluster.Namespace}, Data: tc.data}
			require.NoError(t, c.Create(t.Context(), s))
			pod := &corev1.PodSpec{Volumes: []corev1.Volume{publishedCredentialVolume(constants.VolumeSealCredentials, name)},
				Containers: []corev1.Container{{Name: constants.ContainerBao, Env: tc.env}}}
			m := NewManager(c, testScheme, "operator")
			if tc.missing != "" {
				ready, err := m.EnsurePublishedVoterInputs(t.Context(), cluster, pod, tc.content)
				require.ErrorContains(t, err, tc.missing)
				require.False(t, ready)
				if s.Data == nil {
					s.Data = map[string][]byte{}
				}
				s.Data[tc.missing] = []byte("example")
				require.NoError(t, c.Update(t.Context(), s))
			}
			ready, err := m.EnsurePublishedVoterInputs(t.Context(), cluster, pod, tc.content)
			require.NoError(t, err)
			require.True(t, ready)
		})
	}
}
