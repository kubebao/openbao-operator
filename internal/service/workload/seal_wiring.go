package workload

import (
	"path"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

const (
	sealCredsVolumeName      = constants.VolumeSealCredentials
	sealCredsVolumeMountPath = constants.PathSealCredentials

	// The ServiceAccount token Entra ID exchanges for the Azure Key Vault seal's
	// workload identity, projected with the audience Azure expects. Same path and
	// lifetime as the Azure Workload Identity webhook uses.
	azureIdentityTokenVolumeName      = constants.VolumeAzureIdentityToken
	azureIdentityTokenVolumeMountPath = "/var/run/secrets/azure/tokens" // #nosec G101 -- False positive: path, not a secret
	azureIdentityTokenPath            = "azure-identity-token"
	azureIdentityTokenAudience        = "api://AzureADTokenExchange"
	azureIdentityTokenExpirationSecs  = int64(3600)
)

// sealWiring holds the environment and read-only projections for the OpenBao
// container. Secret values stay outside the workload inputs.
type sealWiring struct {
	env         []corev1.EnvVar
	projections []mountedVolume
}

func selectedStaticKey(cluster *openbaov1alpha1.OpenBaoCluster, generated string) string {
	if !usesStaticSeal(cluster) {
		return ""
	}
	if generated != "" {
		return generated
	}
	if u := cluster.Spec.Unseal; u != nil && u.CredentialsSecretRef != nil {
		return u.CredentialsSecretRef.Name
	}
	return resourceidentity.UnsealSecretName(cluster)
}

func resolveSealWiring(cluster *openbaov1alpha1.OpenBaoCluster, staticSecret string) sealWiring {
	u := cluster.Spec.Unseal
	if name := selectedStaticKey(cluster, staticSecret); name != "" {
		return sealWiring{projections: []mountedVolume{
			secretProjection(unsealVolumeName, openBaoUnsealMountPath, name, nil),
		}}
	}
	if u.Type == portopenbao.SealTypePKCS11 {
		// PKCS#11 only mounts keys requested as files.
		return resolvePKCS11(u.PKCS11, u.CredentialsSecretRef)
	}

	var wiring sealWiring
	ref := u.CredentialsSecretRef
	if ref != nil {
		// Unknown external seals also receive the referenced credentials volume.
		wiring.projections = append(wiring.projections,
			secretProjection(sealCredsVolumeName, sealCredsVolumeMountPath, ref.Name, nil))
	}
	if identity := azureWorkloadIdentity(u); identity != nil {
		wiring.projections = append(wiring.projections, azureTokenProjection())
		wiring.env = []corev1.EnvVar{
			{Name: envAzureClientID, Value: identity.ClientID},
			{Name: envAzureFederatedTokenFile, Value: path.Join(azureIdentityTokenVolumeMountPath, azureIdentityTokenPath)},
		}
		// Keep resource settings without offering the SDK competing credentials.
		if ref != nil {
			wiring.addOptionalKeys(*ref, envAzureEnvironment, envAzureADResource)
		}
	} else if ref != nil {
		wiring.addExternalEnv(u, *ref)
	}
	return wiring
}

func (w *sealWiring) addExternalEnv(u *openbaov1alpha1.UnsealConfig, ref corev1.LocalObjectReference) {
	switch u.Type {
	case portopenbao.SealTypeTransit:
		if u.Transit == nil || strings.TrimSpace(u.Transit.Token) == "" {
			w.env = append(w.env, secretEnv(ref, envVaultToken, secretKeyTransitToken))
		}
	case portopenbao.SealTypeGCPCKMS:
		w.env = append(w.env, corev1.EnvVar{
			Name: envGoogleApplicationCreds, Value: sealCredsVolumeMountPath + "/" + secretKeyGoogleCredentials,
		})
	case portopenbao.SealTypeAWSKMS:
		w.addOptionalKeys(ref, envAWSAccessKeyID, envAWSSecretAccessKey, envAWSSessionToken)
	case portopenbao.SealTypeAzureKeyVault:
		w.addOptionalKeys(ref, envAzureTenantID, envAzureClientID, envAzureClientSecret, envAzureEnvironment, envAzureADResource)
	case portopenbao.SealTypeOCIKMS:
		if u.OCIKMS != nil && ptr.Deref(u.OCIKMS.AuthTypeAPIKey, false) {
			w.env = append(w.env, corev1.EnvVar{Name: envOCIConfigFile, Value: sealCredsVolumeMountPath + "/" + secretKeyOCIConfig})
		}
	}
}

func secretEnv(ref corev1.LocalObjectReference, name, key string) corev1.EnvVar {
	return corev1.EnvVar{
		Name: name,
		ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: ref, Key: key},
		},
	}
}

func (w *sealWiring) addOptionalKeys(ref corev1.LocalObjectReference, names ...string) {
	for _, name := range names {
		env := secretEnv(ref, name, name)
		env.ValueFrom.SecretKeyRef.Optional = ptr.To(true)
		w.env = append(w.env, env)
	}
}

func azureWorkloadIdentity(u *openbaov1alpha1.UnsealConfig) *openbaov1alpha1.AzureKeyVaultWorkloadIdentity {
	if u == nil || u.Type != portopenbao.SealTypeAzureKeyVault || u.AzureKeyVault == nil {
		return nil
	}
	return u.AzureKeyVault.WorkloadIdentity
}

func azureTokenProjection() mountedVolume {
	return readOnlyVolume(azureIdentityTokenVolumeName, azureIdentityTokenVolumeMountPath, corev1.VolumeSource{
		Projected: &corev1.ProjectedVolumeSource{
			Sources: []corev1.VolumeProjection{{
				ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
					Audience:          azureIdentityTokenAudience,
					ExpirationSeconds: ptr.To(azureIdentityTokenExpirationSecs),
					Path:              azureIdentityTokenPath,
				},
			}},
		},
	})
}

func resolvePKCS11(cfg *openbaov1alpha1.PKCS11SealConfig, ref *corev1.LocalObjectReference) sealWiring {
	if cfg == nil {
		return sealWiring{}
	}
	w := sealWiring{env: []corev1.EnvVar{
		{Name: portopenbao.EnvBaoSealType, Value: portopenbao.SealTypePKCS11},
		{Name: portopenbao.EnvBaoHSMLib, Value: cfg.Lib},
	}}
	for _, option := range []corev1.EnvVar{
		{Name: portopenbao.EnvBaoHSMSlot, Value: cfg.Slot},
		{Name: portopenbao.EnvBaoHSMTokenLabel, Value: cfg.TokenLabel},
		{Name: portopenbao.EnvBaoHSMKeyLabel, Value: cfg.KeyLabel},
		{Name: portopenbao.EnvBaoHSMKeyID, Value: cfg.KeyID},
		{Name: portopenbao.EnvBaoHSMMechanism, Value: cfg.Mechanism},
		{Name: portopenbao.EnvBaoHSMRSAOAEPHash, Value: cfg.RSAOAEPHash},
	} {
		if strings.TrimSpace(option.Value) != "" {
			w.env = append(w.env, option)
		}
	}
	if cfg.Runtime != nil && strings.TrimSpace(cfg.Runtime.LibraryPath) != "" {
		w.env = append(w.env, corev1.EnvVar{Name: portopenbao.EnvLDLibraryPath, Value: cfg.Runtime.LibraryPath})
	}
	if ref == nil {
		return w
	}
	if strings.TrimSpace(cfg.PIN) == "" {
		w.addOptionalKeys(*ref, portopenbao.EnvBaoHSMPIN)
	}
	w.addPKCS11Mappings(*ref, portopenbao.PKCS11RuntimeMappings(cfg.Runtime))
	return w
}

func (w *sealWiring) addPKCS11Mappings(ref corev1.LocalObjectReference, mappings []portopenbao.PKCS11RuntimeMapping) {
	// Keep declaration order for environment variables. Project each file once.
	seen := make(map[string]bool)
	var files []corev1.KeyToPath
	for _, item := range mappings {
		key := item.SecretKey
		switch item.Kind {
		case portopenbao.PKCS11RuntimeMappingEnv:
			w.env = append(w.env, secretEnv(ref, item.Name, key))
		case portopenbao.PKCS11RuntimeMappingFileEnv:
			w.env = append(w.env, corev1.EnvVar{Name: item.Name, Value: path.Join(sealCredsVolumeMountPath, key)})
			if !seen[key] {
				seen[key] = true
				files = append(files, corev1.KeyToPath{Key: key, Path: key})
			}
		}
	}
	if len(files) > 0 {
		w.projections = append(w.projections,
			secretProjection(sealCredsVolumeName, sealCredsVolumeMountPath, ref.Name, files))
	}
}
