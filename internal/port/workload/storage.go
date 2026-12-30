package workload

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

// DataStorage is the storage request for one pool. Kubernetes chooses the
// StorageClass when the request omits it. An existing PVC keeps its class.
type DataStorage struct {
	Size      resource.Quantity
	ClassName string
	// Size and class can come from different fields when a reader overrides just one.
	SizeField, ClassField string
}

// StorageClass resolves the class and the field that supplied it.
func StorageClass(spec *api.OpenBaoClusterSpec, pool string) (name, field string) {
	if readers := spec.ReadReplicas; pool == constants.LabelValueOpenBaoWorkloadPoolReadReplica && readers != nil && readers.Storage != nil {
		if class := ptr.Deref(readers.Storage.StorageClassName, ""); class != "" {
			return class, "spec.readReplicas.storage.storageClassName"
		}
	}
	return ptr.Deref(spec.Storage.StorageClassName, ""), "spec.storage.storageClassName"
}

// ResolveDataStorage supplies both the claim template and the expansion check.
// Reader overrides apply only to the reader pool.
func ResolveDataStorage(spec *api.OpenBaoClusterSpec, pool string) (DataStorage, error) {
	size, err := resource.ParseQuantity(spec.Storage.Size)
	if err != nil {
		return DataStorage{}, fmt.Errorf("invalid storage size in spec.storage.size %q: %w", spec.Storage.Size, err)
	}
	if size.Sign() <= 0 {
		return DataStorage{}, fmt.Errorf("spec.storage.size must be positive")
	}
	field := "spec.storage.size"
	if readers := spec.ReadReplicas; pool == constants.LabelValueOpenBaoWorkloadPoolReadReplica && readers != nil && readers.Storage != nil && readers.Storage.Size != nil {
		override := readers.Storage.Size
		if override.Cmp(size) < 0 {
			return DataStorage{}, fmt.Errorf("spec.readReplicas.storage.size cannot be smaller than spec.storage.size (%s < %s)", override.String(), size.String())
		}
		size = override.DeepCopy()
		field = "spec.readReplicas.storage.size"
	}
	name, classField := StorageClass(spec, pool)
	return DataStorage{Size: size, ClassName: name, SizeField: field, ClassField: classField}, nil
}

// DataClaimPool identifies the reader pool and the recorded Blue and Green
// voter pools. A matching prefix alone does not make a PVC a cluster volume.
func DataClaimPool(c *api.OpenBaoCluster, name string) (pool string, ordinal int64) {
	if n, ok := resourceidentity.DataClaimOrdinal(resourceidentity.ReadReplicaStatefulSetName(c), name); ok {
		return constants.LabelValueOpenBaoWorkloadPoolReadReplica, n
	}
	blue := ResolveVoterTopology(c).BlueRevision
	if n, ok := resourceidentity.DataClaimOrdinal(resourceidentity.VoterStatefulSetName(c, blue), name); ok {
		return constants.LabelValueOpenBaoWorkloadPoolVoter, n
	}
	if bg := c.Status.BlueGreen; bg != nil && strings.TrimSpace(bg.GreenRevision) != "" {
		if n, ok := resourceidentity.DataClaimOrdinal(resourceidentity.VoterStatefulSetName(c, strings.TrimSpace(bg.GreenRevision)), name); ok {
			return constants.LabelValueOpenBaoWorkloadPoolVoter, n
		}
	}
	return "", 0
}
