package workload

import (
	"cmp"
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
}

// StorageClass resolves reader inheritance before any data claims exist.
func StorageClass(spec *api.OpenBaoClusterSpec, pool string) string {
	base := ptr.Deref(spec.Storage.StorageClassName, "")
	if readers := spec.ReadReplicas; pool == constants.LabelValueOpenBaoWorkloadPoolReadReplica && readers != nil && readers.Storage != nil {
		return cmp.Or(ptr.Deref(readers.Storage.StorageClassName, ""), base)
	}
	return base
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
	if readers := spec.ReadReplicas; pool == constants.LabelValueOpenBaoWorkloadPoolReadReplica && readers != nil && readers.Storage != nil && readers.Storage.Size != nil {
		override := readers.Storage.Size
		if override.Cmp(size) < 0 {
			return DataStorage{}, fmt.Errorf("spec.readReplicas.storage.size cannot be smaller than spec.storage.size (%s < %s)", override.String(), size.String())
		}
		size = override.DeepCopy()
	}
	return DataStorage{Size: size, ClassName: StorageClass(spec, pool)}, nil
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
