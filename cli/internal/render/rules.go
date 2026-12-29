package render

import (
	"github.com/kubebao/openbao-operator/client/diagnose"
	shared "github.com/kubebao/openbao-operator/client/evidence"
)

var titles = map[diagnose.RuleID]string{
	diagnose.RuleAvailability:   "Cluster availability",
	diagnose.RuleSealed:         "Sealed state",
	diagnose.RuleReadiness:      "Cluster readiness",
	diagnose.RuleGeneration:     "Operator generation acknowledgement",
	diagnose.RuleCondition:      "Operator conditions",
	diagnose.RuleController:     "Controller errors",
	diagnose.RuleBackupFailed:   "Backup failures",
	diagnose.RuleBackupAbsent:   "Successful backup",
	diagnose.RuleBackupAge:      "Backup age",
	diagnose.RuleUpgrade:        "Upgrade attempts",
	diagnose.RuleWorkload:       "StatefulSet readiness",
	diagnose.RulePod:            "Pod readiness",
	diagnose.RuleRestriction:    "Active restrictions",
	diagnose.RuleRestore:        "Restore progress",
	diagnose.RuleRestoreTest:    "Restore testing",
	diagnose.RuleRecovery:       "Recovery",
	diagnose.RuleReplication:    "Replication",
	diagnose.RuleBackupMismatch: "Snapshot identity",
}

// RuleTitle names what a rule checks. Preserve any unknown ID.
func RuleTitle(rule string) string {
	if title := titles[diagnose.RuleID(rule)]; title != "" {
		return title
	}
	return rule
}

// ConditionGaps names the recognized conditions that kept KBAO-CONDITION-001 from a complete evaluation:
// an Unknown status, or a condition the operator has not acknowledged for the current generation.
func ConditionGaps(cluster *shared.Cluster) []string {
	if cluster == nil || cluster.Conditions.State != shared.ValueReported {
		return nil
	}
	gaps := []string{}
	for _, condition := range cluster.Conditions.Values {
		switch {
		case !diagnose.ApplicableCondition(*cluster, condition):
		case condition.Acknowledgement(cluster.Generation) != shared.GenerationCurrent:
			gaps = append(gaps, condition.Type+" is not acknowledged for the current generation")
		case condition.Status == shared.ConditionUnknown:
			gaps = append(gaps, condition.Type+" is Unknown")
		}
	}
	return gaps
}
