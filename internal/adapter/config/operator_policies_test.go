package config

import (
	"slices"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/gohcl"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
)

// These literals are independent of the runtime registry and the approval renderer.
// Policy approval matches the exact bytes, including whitespace.
var (
	wantControllerPolicy = OperatorPolicy{
		Name: "openbao-operator",
		Policy: `path "sys/health" { capabilities = ["read"] }
path "sys/step-down" { capabilities = ["sudo", "update"] }
path "sys/storage/raft/configuration" { capabilities = ["read"] }
path "sys/storage/raft/remove-peer" { capabilities = ["update"] }
path "sys/storage/raft/autopilot/configuration" { capabilities = ["read", "update"] }
path "sys/storage/raft/autopilot/state" { capabilities = ["read"] }`,
	}
	wantUpgradePolicy = OperatorPolicy{
		Name: "openbao-operator-upgrade",
		Policy: `path "sys/health" { capabilities = ["read"] }
path "sys/step-down" { capabilities = ["sudo", "update"] }
path "sys/storage/raft/snapshot" { capabilities = ["read"] }
path "sys/storage/raft/autopilot/state" { capabilities = ["read"] }`,
	}
	wantRestorePolicy = OperatorPolicy{
		Name: "openbao-operator-restore",
		Policy: `path "sys/storage/raft/snapshot" { capabilities = ["update"] }
path "sys/storage/raft/snapshot-force" { capabilities = ["update"] }`,
	}
	wantBackupPolicy = OperatorPolicy{
		Name:   "openbao-operator-backup",
		Policy: `path "sys/storage/raft/snapshot" { capabilities = ["read"] }`,
	}
)

func TestJWTPolicyCapabilityContracts(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{}
	cluster.Spec.Backup = &openbaov1alpha1.BackupSchedule{JWTAuthRole: "custom-backup-role"}
	cluster.Spec.Upgrade = &openbaov1alpha1.UpgradeConfig{JWTAuthRole: "custom-upgrade-role"}
	cluster.Spec.Restore = &openbaov1alpha1.RestoreConfig{JWTAuthRole: "custom-restore-role"}
	want := []struct {
		name   string
		policy OperatorPolicy
	}{
		{"controller maintenance policy", wantControllerPolicy},
		{"rolling upgrade policy", wantUpgradePolicy},
		{"restore policy", wantRestorePolicy},
		{"backup policy", wantBackupPolicy},
	}
	policies := OperatorPolicies(cluster)
	require.Len(t, policies, len(want))
	for i, tt := range want {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.policy, policies[i])
		})
	}

	cluster.Spec.Backup = nil
	require.Equal(t, []OperatorPolicy{wantControllerPolicy, wantUpgradePolicy, wantRestorePolicy}, OperatorPolicies(cluster))
}

func TestOperatorPolicyApproval(t *testing.T) {
	for _, strategy := range []openbaov1alpha1.UpdateStrategyType{"RollingUpdate", "BlueGreen"} {
		t.Run(string(strategy), func(t *testing.T) {
			cluster := &openbaov1alpha1.OpenBaoCluster{}
			cluster.Spec.Upgrade = &openbaov1alpha1.UpgradeConfig{Strategy: strategy, JWTAuthRole: "custom-upgrade-role"}
			cluster.Spec.Backup = &openbaov1alpha1.BackupSchedule{JWTAuthRole: "custom-backup-role"}
			cluster.Spec.Restore = &openbaov1alpha1.RestoreConfig{JWTAuthRole: "custom-restore-role"}
			requirePolicyApproval(t, OperatorPolicyApproval(cluster), []OperatorPolicy{
				wantControllerPolicy, wantUpgradePolicy, wantRestorePolicy, wantBackupPolicy,
			})
		})
	}
}

func requirePolicyApproval(t *testing.T, rendered string, want []OperatorPolicy) {
	t.Helper()
	file, diagnostics := hclsyntax.ParseConfig([]byte(rendered), "approval.hcl", hcl.InitialPos)
	require.False(t, diagnostics.HasErrors(), diagnostics.Error())
	var approval struct {
		Paths []struct {
			Name         string              `hcl:"name,label"`
			Capabilities []string            `hcl:"capabilities"`
			Required     []string            `hcl:"required_parameters,optional"`
			Allowed      map[string][]string `hcl:"allowed_parameters"`
		} `hcl:"path,block"`
	}
	diagnostics = gohcl.DecodeBody(file.Body, nil, &approval)
	require.False(t, diagnostics.HasErrors(), diagnostics.Error())
	require.Len(t, approval.Paths, len(want))
	for i, policy := range want {
		rule := approval.Paths[i]
		require.Equal(t, "sys/policies/acl/"+policy.Name, rule.Name)
		require.NotEqual(t, "sys/policies/acl/openbao-operator-policy-approval", rule.Name)
		require.NotContains(t, rule.Name, "custom-")
		require.Equal(t, []string{"read", "update"}, rule.Capabilities)
		require.Empty(t, rule.Required, "parameterless policy reads must be allowed")
		require.Equal(t, map[string][]string{"policy": {policy.Policy}}, rule.Allowed, rule.Name)
		if policy.Name == "openbao-operator-upgrade" {
			require.NotContains(t, rule.Allowed["policy"][0], "sys/storage/raft/remove-peer")
		}
	}
}

func TestRetiredStrategyCannotExpandApproval(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{}
	rolling := OperatorPolicyApproval(cluster)
	requirePolicyApproval(t, rolling, []OperatorPolicy{wantControllerPolicy, wantUpgradePolicy, wantRestorePolicy})
	cluster.Spec.Upgrade = &openbaov1alpha1.UpgradeConfig{Strategy: openbaov1alpha1.UpdateStrategyBlueGreen}
	require.Equal(t, rolling, OperatorPolicyApproval(cluster))
	require.NotContains(t, rolling, "sys/policies/acl/openbao-operator-backup")
}

func TestPolicyApprovalBootstrapIsOptIn(t *testing.T) {
	start := []bootstrapRequest{
		{"enable-jwt-auth", "sys/auth/jwt-operator", nil},
		{"config-jwt-auth", "auth/jwt-operator/config", nil},
		{"create-operator-policy", "sys/policies/acl/openbao-operator", nil},
	}
	off := []bootstrapRequest{
		{"create-operator-role", "auth/jwt-operator/role/openbao-operator", []string{"openbao-operator"}},
	}
	on := []bootstrapRequest{
		{"create-policy-approval", "sys/policies/acl/openbao-operator-policy-approval", nil},
		{"create-operator-role", "auth/jwt-operator/role/openbao-operator",
			[]string{"openbao-operator", "openbao-operator-policy-approval"}},
	}
	backup := []bootstrapRequest{
		{"create-backup-policy", "sys/policies/acl/openbao-operator-backup", nil},
		{"create-backup-jwt-role", "auth/jwt-operator/role/openbao-operator-backup", []string{"openbao-operator-backup"}},
	}
	jobs := []bootstrapRequest{
		{"create-upgrade-policy", "sys/policies/acl/openbao-operator-upgrade", nil},
		{"create-upgrade-jwt-role", "auth/jwt-operator/role/openbao-operator-upgrade", []string{"openbao-operator-upgrade"}},
		{"create-restore-policy", "sys/policies/acl/openbao-operator-restore", nil},
		{"create-restore-jwt-role", "auth/jwt-operator/role/openbao-operator-restore", []string{"openbao-operator-restore"}},
	}
	config := OperatorBootstrapConfig{OperatorNS: "operator", OperatorSA: "controller"}
	for _, tc := range []struct {
		name    string
		enabled bool
		backup  *openbaov1alpha1.BackupSchedule
		want    []bootstrapRequest
	}{
		{"off/without backup", false, nil, slices.Concat(start, off, jobs)},
		{"on/without backup", true, nil, slices.Concat(start, on, jobs)},
		{"off/with backup", false, &openbaov1alpha1.BackupSchedule{}, slices.Concat(start, off, backup, jobs)},
		{"on/with backup", true, &openbaov1alpha1.BackupSchedule{}, slices.Concat(start, on, backup, jobs)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := &openbaov1alpha1.OpenBaoCluster{}
			cluster.Spec.SelfInit = &openbaov1alpha1.SelfInitConfig{
				Enabled: true, OIDC: &openbaov1alpha1.SelfInitOIDCConfig{Enabled: true},
			}
			cluster.Spec.ReconcilePolicies = tc.enabled
			cluster.Spec.Backup = tc.backup
			cluster.Spec.Restore = &openbaov1alpha1.RestoreConfig{JWTAuthRole: "  "}
			block := buildSelfInitBootstrapInitializeBlock(cluster, config)
			requireBootstrapRequests(t, block, tc.want, tc.backup != nil)
		})
	}

	t.Run("explicit job roles only", func(t *testing.T) {
		cluster := &openbaov1alpha1.OpenBaoCluster{}
		cluster.Spec.ReconcilePolicies = true
		cluster.Spec.Backup = &openbaov1alpha1.BackupSchedule{TokenSecretRef: &corev1.LocalObjectReference{Name: "backup-token"}}
		cluster.Spec.Upgrade = &openbaov1alpha1.UpgradeConfig{JWTAuthRole: "  alternate-upgrader  "}
		cluster.Spec.Restore = &openbaov1alpha1.RestoreConfig{JWTAuthRole: "  "}
		// With defaults disabled only the named role is provisioned. The
		// approval still covers all four built-in policies.
		upgrade := []bootstrapRequest{
			{"create-upgrade-policy", "sys/policies/acl/openbao-operator-upgrade", nil},
			{"create-upgrade-jwt-role", "auth/jwt-operator/role/alternate-upgrader", []string{"openbao-operator-upgrade"}},
		}
		block := buildSelfInitBootstrapInitializeBlock(cluster, config)
		requireBootstrapRequests(t, block, slices.Concat(start, on, upgrade), true)
		require.Equal(t, []OperatorPolicy{wantControllerPolicy, wantUpgradePolicy, wantRestorePolicy, wantBackupPolicy}, OperatorPolicies(cluster))
	})
}

type bootstrapRequest struct {
	label, path string
	policies    []string
}

func requireBootstrapRequests(t *testing.T, block *hclwrite.Block, want []bootstrapRequest, withBackup bool) {
	t.Helper()
	src := hclwrite.Format(block.Body().BuildTokens(nil).Bytes())
	file, diagnostics := hclsyntax.ParseConfig(src, "bootstrap.hcl", hcl.InitialPos)
	require.False(t, diagnostics.HasErrors(), diagnostics.Error())
	var bootstrap struct {
		Requests []struct {
			Label     string `hcl:"label,label"`
			Path      string `hcl:"path"`
			Operation string `hcl:"operation"`
			Data      struct {
				Policy        *string  `hcl:"policy,optional"`
				TokenPolicies []string `hcl:"token_policies,optional"`
				Policies      []string `hcl:"policies,optional"`
				Rest          hcl.Body `hcl:",remain"`
			} `hcl:"data,block"`
		} `hcl:"request,block"`
	}
	diagnostics = gohcl.DecodeBody(file.Body, nil, &bootstrap)
	require.False(t, diagnostics.HasErrors(), diagnostics.Error())
	operatorRoles := 0
	for _, req := range bootstrap.Requests {
		if req.Label == "create-operator-role" {
			operatorRoles++
		}
	}
	require.Equal(t, 1, operatorRoles, "create-operator-role request count")
	require.Len(t, bootstrap.Requests, len(want))
	approved := []OperatorPolicy{wantControllerPolicy, wantUpgradePolicy, wantRestorePolicy}
	if withBackup {
		approved = append(approved, wantBackupPolicy)
	}
	fixed := map[string]string{
		"create-operator-policy": wantControllerPolicy.Policy,
		"create-backup-policy":   wantBackupPolicy.Policy,
		"create-upgrade-policy":  wantUpgradePolicy.Policy,
		"create-restore-policy":  wantRestorePolicy.Policy,
	}
	for i, req := range bootstrap.Requests {
		require.Equal(t, want[i].label, req.Label, "request %d", i)
		require.Equal(t, want[i].path, req.Path, req.Label)
		require.Equal(t, "update", req.Operation, req.Label)
		require.Equal(t, want[i].policies, req.Data.TokenPolicies, "%s token_policies", req.Label)
		require.Equal(t, want[i].policies, req.Data.Policies, "%s policies", req.Label)
		if req.Label == "create-policy-approval" {
			require.NotNil(t, req.Data.Policy, req.Label)
			requirePolicyApproval(t, *req.Data.Policy, approved)
		} else if body, ok := fixed[req.Label]; ok {
			require.Equal(t, &body, req.Data.Policy, req.Label)
		} else {
			require.Nil(t, req.Data.Policy, req.Label)
		}
	}
}
