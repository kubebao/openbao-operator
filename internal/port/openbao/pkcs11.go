package openbao

import (
	"strings"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

const (
	EnvBaoSealType           = "BAO_SEAL_TYPE"
	EnvBaoHSMLib             = "BAO_HSM_LIB"
	EnvBaoHSMSlot            = "BAO_HSM_SLOT"
	EnvBaoHSMTokenLabel      = "BAO_HSM_TOKEN_LABEL"
	EnvBaoHSMPIN             = "BAO_HSM_PIN"
	EnvBaoHSMKeyLabel        = "BAO_HSM_KEY_LABEL"
	EnvBaoHSMDefaultKeyLabel = "BAO_HSM_DEFAULT_KEY_LABEL"
	EnvBaoHSMKeyID           = "BAO_HSM_KEY_ID"
	EnvBaoHSMMechanism       = "BAO_HSM_MECHANISM"
	EnvBaoHSMRSAOAEPHash     = "BAO_HSM_RSA_OAEP_HASH"
	EnvLDLibraryPath         = "LD_LIBRARY_PATH"
)

// PKCS11RuntimeMappingKind identifies the source list for a PKCS#11 runtime
// mapping.
type PKCS11RuntimeMappingKind string

const (
	PKCS11RuntimeMappingEnv     PKCS11RuntimeMappingKind = "runtime.env"
	PKCS11RuntimeMappingFileEnv PKCS11RuntimeMappingKind = "runtime.fileEnv"
)

// PKCS11RuntimeMapping is a normalized runtime env or file-env mapping from
// spec.unseal.pkcs11.runtime.
type PKCS11RuntimeMapping struct {
	Kind      PKCS11RuntimeMappingKind
	Name      string
	SecretKey string
}

// PKCS11RuntimeMappings returns the PKCS#11 runtime env and file-env mappings
// in declaration order.
func PKCS11RuntimeMappings(runtime *openbaov1alpha1.PKCS11RuntimeConfig) []PKCS11RuntimeMapping {
	if runtime == nil {
		return nil
	}

	mappings := make([]PKCS11RuntimeMapping, 0, len(runtime.Env)+len(runtime.FileEnv))
	for _, env := range runtime.Env {
		mappings = append(mappings, PKCS11RuntimeMapping{
			Kind:      PKCS11RuntimeMappingEnv,
			Name:      env.Name,
			SecretKey: env.SecretKey,
		})
	}
	for _, env := range runtime.FileEnv {
		mappings = append(mappings, PKCS11RuntimeMapping{
			Kind:      PKCS11RuntimeMappingFileEnv,
			Name:      env.Name,
			SecretKey: env.SecretKey,
		})
	}
	return mappings
}

// IsPKCS11ReservedEnvVar reports whether name configures OpenBao, the operator's
// container, or the programs and libraries that a process loads. Runtime
// mappings are for the HSM vendor's own variables.
func IsPKCS11ReservedEnvVar(name string) bool {
	for _, prefix := range []string{"BAO_", "VAULT_", "LD_"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	switch name {
	case constants.EnvHostname, constants.EnvPodIP, "UMASK",
		"PATH", "SHELL", "ENV", "BASH_ENV",
		"GLIBC_TUNABLES", "GCONV_PATH", "GODEBUG",
		"OPENSSL_CONF", "OPENSSL_MODULES", "OPENSSL_ENGINES":
		return true
	default:
		return false
	}
}
