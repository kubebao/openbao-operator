package bootstrap

import (
	"path"
	"strings"

	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

const sealCredsVolumeMountPath = constants.PathSealCredentials

func mountedSealCredentialsKey(filePath string) (string, bool) {
	cleanPath := path.Clean(strings.TrimSpace(filePath))
	if cleanPath == "." || cleanPath == "" {
		return "", false
	}

	cleanMount := path.Clean(sealCredsVolumeMountPath)
	if cleanPath == cleanMount || !strings.HasPrefix(cleanPath, cleanMount+"/") {
		return "", false
	}

	rel := strings.TrimPrefix(cleanPath, cleanMount+"/")
	if rel == "" || strings.Contains(rel, "/") {
		return "", false
	}

	return rel, true
}
