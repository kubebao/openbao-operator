package upgrade

import openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"

const rollingStrategy = string(openbaov1alpha1.UpdateStrategyRollingUpdate)

// UpgradeStartedAuditFields builds the common audit-event fields for the start
// of an upgrade attempt.
func UpgradeStartedAuditFields(
	cluster *openbaov1alpha1.OpenBaoCluster,
	fromVersion string,
	toVersion string,
) map[string]string {
	fields := upgradeAuditFields(cluster)
	fields["from_version"] = fromVersion
	fields["to_version"] = toVersion
	return fields
}

// UpgradeCompletedAuditFields builds the common audit-event fields for the
// successful completion of an upgrade attempt.
func UpgradeCompletedAuditFields(cluster *openbaov1alpha1.OpenBaoCluster, version string) map[string]string {
	fields := upgradeAuditFields(cluster)
	fields["version"] = version
	return fields
}

func upgradeAuditFields(cluster *openbaov1alpha1.OpenBaoCluster) map[string]string {
	fields := map[string]string{
		"strategy": rollingStrategy,
	}
	if cluster == nil {
		return fields
	}

	fields["cluster_namespace"] = cluster.Namespace
	fields["cluster_name"] = cluster.Name
	return fields
}
