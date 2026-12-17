package openbao

import (
	"fmt"
	"strings"

	"github.com/kubebao/openbao-operator/internal/platform/semver"
)

const (
	// LabelActive is set by OpenBao's Kubernetes service registration.
	LabelActive = "openbao-active"
	// LabelInitialized is set by OpenBao's Kubernetes service registration.
	LabelInitialized = "openbao-initialized"
	// LabelSealed is set by OpenBao's Kubernetes service registration.
	LabelSealed = "openbao-sealed"
	// LabelVersion is set by OpenBao's Kubernetes service registration.
	LabelVersion = "openbao-version"
)

// MatchesVersionLabel compares a known server version with its registration
// label. Registration replaces + with -, so the reverse mapping is ambiguous.
func MatchesVersionLabel(label, version string) bool {
	return semver.SameVersion(label, version) || semver.SameVersion(label, strings.Replace(version, "+", "-", 1))
}

// ParseBoolLabel parses a boolean-like Kubernetes label value.
func ParseBoolLabel(labels map[string]string, key string) (bool, bool, error) {
	if labels == nil {
		return false, false, nil
	}

	raw, ok := labels[key]
	if !ok {
		return false, false, nil
	}

	value := strings.TrimSpace(raw)
	if value == "" {
		return false, false, nil
	}

	switch strings.ToLower(value) {
	case "true":
		return true, true, nil
	case "false":
		return false, true, nil
	default:
		return false, true, fmt.Errorf("invalid boolean label value %q for %q (expected true/false)", value, key)
	}
}
