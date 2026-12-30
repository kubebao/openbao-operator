package config

import (
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/zclconf/go-cty/cty"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	portauth "github.com/kubebao/openbao-operator/internal/port/auth"
)

// OperatorPolicy is a built-in ACL policy with a fixed name and contents.
type OperatorPolicy struct {
	Name   string `json:"name"`
	Policy string `json:"policy"`
}

func controllerPolicy() OperatorPolicy {
	return OperatorPolicy{
		Name: portauth.PolicyNameOperator,
		Policy: `path "sys/health" { capabilities = ["read"] }
path "sys/step-down" { capabilities = ["sudo", "update"] }
path "sys/storage/raft/configuration" { capabilities = ["read"] }
path "sys/storage/raft/remove-peer" { capabilities = ["update"] }
path "sys/storage/raft/autopilot/configuration" { capabilities = ["read", "update"] }
path "sys/storage/raft/autopilot/state" { capabilities = ["read"] }`,
	}
}

func upgradePolicy() OperatorPolicy {
	return OperatorPolicy{
		Name: portauth.PolicyNameUpgrade,
		Policy: `path "sys/health" { capabilities = ["read"] }
path "sys/step-down" { capabilities = ["sudo", "update"] }
path "sys/storage/raft/snapshot" { capabilities = ["read"] }
path "sys/storage/raft/autopilot/state" { capabilities = ["read"] }`,
	}
}

func restorePolicy() OperatorPolicy {
	return OperatorPolicy{
		Name: portauth.PolicyNameRestore,
		Policy: `path "sys/storage/raft/snapshot" { capabilities = ["update"] }
path "sys/storage/raft/snapshot-force" { capabilities = ["update"] }`,
	}
}

func backupPolicy() OperatorPolicy {
	return OperatorPolicy{
		Name:   portauth.PolicyNameBackup,
		Policy: `path "sys/storage/raft/snapshot" { capabilities = ["read"] }`,
	}
}

// OperatorPolicies returns the fixed policies in revision and approval order.
// Self-init writes backup before upgrade and skips jobs without a JWT role.
func OperatorPolicies(cluster *openbaov1alpha1.OpenBaoCluster) []OperatorPolicy {
	policies := []OperatorPolicy{controllerPolicy(), upgradePolicy(), restorePolicy()}
	if cluster.Spec.Backup != nil {
		policies = append(policies, backupPolicy())
	}
	return policies
}

// OperatorPolicyApproval renders an ACL that permits only the exact policy
// contents for this cluster.
// Runtime reconciliation must never write this ACL.
func OperatorPolicyApproval(cluster *openbaov1alpha1.OpenBaoCluster) string {
	file := hclwrite.NewEmptyFile()
	for _, policy := range OperatorPolicies(cluster) {
		contents := []cty.Value{cty.StringVal(policy.Policy)}
		body := file.Body().AppendNewBlock("path", []string{pathSysPoliciesACLPrefix + policy.Name}).Body()
		body.SetAttributeValue("capabilities", cty.ListVal([]cty.Value{cty.StringVal("read"), cty.StringVal("update")}))
		// required_parameters would also block parameterless reads. The policy
		// endpoint rejects missing contents; allowed_parameters restricts writes.
		body.SetAttributeValue("allowed_parameters", cty.ObjectVal(map[string]cty.Value{
			"policy": cty.ListVal(contents),
		}))
	}
	return string(file.Bytes())
}
