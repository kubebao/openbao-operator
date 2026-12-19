package restore

import (
	"strings"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
)

// AzureTestSource identifies the source of a scheduled Azure restore test.
// The disposable cluster has its own profile, independent of the source.
type AzureTestSource struct {
	Key     types.NamespacedName
	Profile api.Profile
}

// String encodes the controller-owned annotation. None of the three fields
// can contain a slash.
func (s AzureTestSource) String() string {
	return s.Key.String() + "/" + string(s.Profile)
}

// ParseAzureTestSource validates the annotation before a cross-namespace read.
func ParseAzureTestSource(value string) (AzureTestSource, bool) {
	parts := strings.Split(value, "/")
	if len(parts) != 3 || len(validation.IsDNS1123Label(parts[0])) != 0 ||
		len(validation.IsDNS1123Subdomain(parts[1])) != 0 {
		return AzureTestSource{}, false
	}
	profile := api.Profile(parts[2])
	if profile != api.ProfileHardened && profile != api.ProfileDevelopment {
		return AzureTestSource{}, false
	}
	return AzureTestSource{
		Key: types.NamespacedName{Namespace: parts[0], Name: parts[1]}, Profile: profile,
	}, true
}
