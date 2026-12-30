package resourceidentity

import (
	"fmt"
	"strconv"
	"strings"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

const (
	configInitMapSuffix   = "-config-init"
	readReplicaNameSuffix = "-read"
)

func Labels(cluster *openbaov1alpha1.OpenBaoCluster) map[string]string {
	return map[string]string{
		constants.LabelAppName:        constants.LabelValueAppNameOpenBao,
		constants.LabelAppInstance:    cluster.Name,
		constants.LabelAppManagedBy:   constants.LabelValueAppManagedByOpenBaoOperator,
		constants.LabelOpenBaoCluster: cluster.Name,
	}
}

func PodSelectorLabels(cluster *openbaov1alpha1.OpenBaoCluster) map[string]string {
	return PodSelectorLabelsWithRevision(cluster, "")
}

func PodSelectorLabelsWithRevision(cluster *openbaov1alpha1.OpenBaoCluster, revision string) map[string]string {
	return PodSelectorLabelsForPoolWithRevision(cluster, "", revision)
}

func PodSelectorLabelsForPool(cluster *openbaov1alpha1.OpenBaoCluster, pool string) map[string]string {
	return PodSelectorLabelsForPoolWithRevision(cluster, pool, "")
}

func PodSelectorLabelsForPoolWithRevision(cluster *openbaov1alpha1.OpenBaoCluster, pool string, revision string) map[string]string {
	labels := Labels(cluster)
	if pool != "" {
		labels[constants.LabelOpenBaoWorkloadPool] = pool
	}
	if revision != "" {
		labels[constants.LabelOpenBaoRevision] = revision
	}
	return labels
}

func VoterPodSelectorLabels(cluster *openbaov1alpha1.OpenBaoCluster) map[string]string {
	return PodSelectorLabelsForPool(cluster, constants.LabelValueOpenBaoWorkloadPoolVoter)
}

func VoterPodSelectorLabelsWithRevision(cluster *openbaov1alpha1.OpenBaoCluster, revision string) map[string]string {
	return PodSelectorLabelsForPoolWithRevision(cluster, constants.LabelValueOpenBaoWorkloadPoolVoter, revision)
}

func ReadReplicaPodSelectorLabels(cluster *openbaov1alpha1.OpenBaoCluster) map[string]string {
	return PodSelectorLabelsForPool(cluster, constants.LabelValueOpenBaoWorkloadPoolReadReplica)
}

func UnsealSecretName(cluster *openbaov1alpha1.OpenBaoCluster) string {
	return cluster.Name + constants.SuffixUnsealKey
}

func ConfigMapName(cluster *openbaov1alpha1.OpenBaoCluster) string {
	return cluster.Name + constants.SuffixConfigMap
}

func ConfigMapNameWithRevision(cluster *openbaov1alpha1.OpenBaoCluster, revision string) string {
	if revision == "" {
		return ConfigMapName(cluster)
	}
	return fmt.Sprintf("%s%s-%s", cluster.Name, constants.SuffixConfigMap, revision)
}

func ReadReplicaConfigMapName(cluster *openbaov1alpha1.OpenBaoCluster) string {
	return fmt.Sprintf("%s%s%s", cluster.Name, constants.SuffixConfigMap, readReplicaNameSuffix)
}

func ConfigMapNameForPoolWithRevision(cluster *openbaov1alpha1.OpenBaoCluster, pool string, revision string) string {
	if pool == constants.LabelValueOpenBaoWorkloadPoolReadReplica {
		if revision == "" {
			return ReadReplicaConfigMapName(cluster)
		}
		return fmt.Sprintf("%s-%s", ReadReplicaConfigMapName(cluster), revision)
	}

	return ConfigMapNameWithRevision(cluster, revision)
}

func ConfigInitMapName(cluster *openbaov1alpha1.OpenBaoCluster) string {
	return cluster.Name + configInitMapSuffix
}

func TLSServerSecretName(cluster *openbaov1alpha1.OpenBaoCluster) string {
	return cluster.Name + constants.SuffixTLSServer
}

// PublicServiceName identifies the stable client endpoint across upgrades.
func PublicServiceName(cluster *openbaov1alpha1.OpenBaoCluster) string {
	return cluster.Name + "-public"
}

// ACMEServiceName names the challenge endpoint used before a Pod is ready.
func ACMEServiceName(cluster *openbaov1alpha1.OpenBaoCluster) string {
	return cluster.Name + "-acme"
}

// ServicePodSelector excludes helper Jobs. They carry the same cluster labels
// as server Pods but do not expose OpenBao listeners.
func ServicePodSelector(cluster *openbaov1alpha1.OpenBaoCluster) map[string]string {
	selector := PodSelectorLabels(cluster)
	selector[constants.LabelOpenBaoComponent] = constants.ComponentOpenBaoCluster
	return selector
}

func HeadlessServiceName(cluster *openbaov1alpha1.OpenBaoCluster) string {
	return cluster.Name
}

// VoterStatefulSetName appends the selected revision to the cluster name.
// An empty revision identifies the original StatefulSet.
func VoterStatefulSetName(cluster *openbaov1alpha1.OpenBaoCluster, revision string) string {
	if revision == "" {
		return cluster.Name
	}
	return cluster.Name + "-" + revision
}

// OpenBaoSpecImage returns the image used for initial voter identity and rendering.
func OpenBaoSpecImage(cluster *openbaov1alpha1.OpenBaoCluster) string {
	return ServerImage(cluster.Spec.Version, cluster.Spec.Image)
}

// ServerImage resolves a release's default reference when no custom image is set.
func ServerImage(version, image string) string {
	if ref := strings.TrimSpace(image); ref != "" {
		return ref
	}
	return constants.GetOpenBaoImage(version)
}

func ReadReplicaStatefulSetName(cluster *openbaov1alpha1.OpenBaoCluster) string {
	return cluster.Name + readReplicaNameSuffix
}

func ReadReplicaServiceName(cluster *openbaov1alpha1.OpenBaoCluster) string {
	return cluster.Name + readReplicaNameSuffix
}

func ServiceAccountName(cluster *openbaov1alpha1.OpenBaoCluster) string {
	if cluster.Spec.ServiceAccount != nil && cluster.Spec.ServiceAccount.Name != "" {
		return cluster.Spec.ServiceAccount.Name
	}
	return cluster.Name + constants.SuffixServiceAccount
}

// RestoreServiceAccountName resolves the executor account without changing the
// target workload's ServiceAccount.
func RestoreServiceAccountName(cluster *openbaov1alpha1.OpenBaoCluster, request *openbaov1alpha1.OpenBaoRestore) string {
	if request.Spec.ServiceAccountName != "" {
		return request.Spec.ServiceAccountName
	}
	return cluster.Name + constants.SuffixRestoreServiceAccount
}

// DataClaimOrdinal matches the canonical names of a pool's data claims.
func DataClaimOrdinal(pool, name string) (int64, bool) {
	return StatefulSetPodOrdinal(constants.VolumeData+"-"+pool, name)
}

// StatefulSetPodOrdinal accepts only the canonical decimal suffix. The caller
// checks the ordinal against the range it manages.
func StatefulSetPodOrdinal(setName, podName string) (int64, bool) {
	suffix, ok := strings.CutPrefix(podName, setName+"-")
	if !ok {
		return 0, false
	}
	ordinal, err := strconv.ParseUint(suffix, 10, 32)
	if err != nil || strconv.FormatUint(ordinal, 10) != suffix {
		return 0, false
	}
	return int64(ordinal), true
}
