package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
)

func TestOperatorJWTRoleDataHardening(t *testing.T) {
	subject := "system:serviceaccount:operator-ns:controller"
	got := operatorJWTRoleData(subject, nil, []string{"openbao-internal"}, "openbao-operator")

	require.Equal(t, "jwt", got.RoleType)
	require.Equal(t, "sub", got.UserClaim)
	require.Equal(t, &subject, got.BoundSubject)
	require.Equal(t, []string{"openbao-internal"}, got.BoundAudiences)
	require.Equal(t, []string{"openbao-operator"}, got.TokenPolicies)
	require.Equal(t, &[]string{"openbao-operator"}, got.Policies)
	require.True(t, got.TokenNoDefaultPolicy)
	require.Equal(t, "1h", got.TTL)
	require.Equal(t, "1h", got.TokenTTL)
	require.Equal(t, "1h", got.TokenMaxTTL)
	require.Equal(t, "30s", got.ClockSkewLeeway)
	require.Equal(t, "30s", got.ExpirationLeeway)
	require.Equal(t, "30s", got.NotBeforeLeeway)
}

func TestOperatorJWTRoleDataAdditionalSubjects(t *testing.T) {
	defaultSubject := "system:serviceaccount:source:source-backup-serviceaccount"
	additional := []openbaov1alpha1.KubernetesServiceAccountSubject{
		"system:serviceaccount:recovery-b:target-backup-serviceaccount",
		"system:serviceaccount:recovery-a:target-backup-serviceaccount",
		openbaov1alpha1.KubernetesServiceAccountSubject(defaultSubject),
	}

	got := operatorJWTRoleData(defaultSubject, additional, []string{"openbao-internal"}, "openbao-operator-backup")

	require.Nil(t, got.BoundSubject)
	require.NotNil(t, got.BoundClaims)
	want := []string{
		"system:serviceaccount:recovery-a:target-backup-serviceaccount",
		"system:serviceaccount:recovery-b:target-backup-serviceaccount",
		defaultSubject,
	}
	require.Equal(t, want, (*got.BoundClaims)["sub"])
}

func TestRenderSelfInitHCL_ControllerTargetAudience(t *testing.T) {
	cluster := newMinimalCluster("bao", "tenant")
	cluster.UID = "cluster-uid"
	cluster.Spec.ControllerJWTMode = openbaov1alpha1.ControllerJWTModeTarget
	cluster.Spec.ReconcilePolicies = true
	cluster.Spec.SelfInit = &openbaov1alpha1.SelfInitConfig{Enabled: true, OIDC: &openbaov1alpha1.SelfInitOIDCConfig{Enabled: true}}
	cluster.Spec.Backup = &openbaov1alpha1.BackupSchedule{}
	bootstrap := &OperatorBootstrapConfig{
		OIDCIssuerURL: "https://issuer", JWTKeysPEM: []string{"test-public-key"},
		OperatorNS: "operator", OperatorSA: "controller", JWTAuthAudience: "legacy-audience",
	}
	output, err := RenderSelfInitHCL(cluster, bootstrap)
	require.NoError(t, err)
	controller := selfInitRequestBlockForPath(t, string(output), "auth/jwt-operator/role/openbao-operator")
	require.Contains(t, controller, `bound_audiences`)
	require.Contains(t, controller, `"urn:openbao:controller:cluster-uid"`)
	require.NotContains(t, controller, `"legacy-audience"`)
	require.Contains(t, controller, `"system:serviceaccount:operator:controller"`)
	require.Contains(t, controller, `"openbao-operator-policy-approval"`)
	for _, role := range []string{"openbao-operator-backup", "openbao-operator-restore", "openbao-operator-upgrade"} {
		job := selfInitRequestBlockForPath(t, string(output), "auth/jwt-operator/role/"+role)
		require.Contains(t, job, `"legacy-audience"`)
		require.NotContains(t, job, `urn:openbao:controller:`)
	}
	compareGolden(t, "render_self_init_target_controller", output)
	cluster.UID = ""
	_, err = RenderSelfInitHCL(cluster, bootstrap)
	require.ErrorContains(t, err, "UID is required")
}

func TestRenderSelfInitHCL_AdditionalSubjectsRemainRoleScoped(t *testing.T) {
	cluster := newMinimalCluster("source", "source-ns")
	cluster.Spec.SelfInit = &openbaov1alpha1.SelfInitConfig{
		Enabled: true,
		OIDC: &openbaov1alpha1.SelfInitOIDCConfig{
			Enabled: true,
			AdditionalSubjects: &openbaov1alpha1.SelfInitOIDCAdditionalSubjects{
				Operator: []openbaov1alpha1.KubernetesServiceAccountSubject{"system:serviceaccount:recovery-system:recovery-controller"},
				Backup:   []openbaov1alpha1.KubernetesServiceAccountSubject{"system:serviceaccount:recovery:target-backup-serviceaccount"},
				Restore:  []openbaov1alpha1.KubernetesServiceAccountSubject{"system:serviceaccount:recovery:target-restore-serviceaccount"},
				Upgrade:  []openbaov1alpha1.KubernetesServiceAccountSubject{"system:serviceaccount:recovery:target-upgrade-serviceaccount"},
			},
		},
	}
	cluster.Spec.Backup = &openbaov1alpha1.BackupSchedule{
		Schedule: "0 3 * * *",
		Target: openbaov1alpha1.BackupTarget{
			Endpoint: "https://s3.amazonaws.com",
			Bucket:   "backups",
		},
	}
	cluster.Spec.Restore = &openbaov1alpha1.RestoreConfig{}
	cluster.Spec.Upgrade = &openbaov1alpha1.UpgradeConfig{}

	got, err := RenderSelfInitHCL(cluster, &OperatorBootstrapConfig{
		OIDCIssuerURL: "https://kubernetes.default.svc",
		JWTKeysPEM:    []string{"test-public-key"},
		OperatorNS:    "source-system",
		OperatorSA:    "source-controller",
	})
	if err != nil {
		t.Fatalf("RenderSelfInitHCL() error = %v", err)
	}

	rendered := string(got)
	tests := []struct {
		role       string
		subject    string
		notAllowed []string
	}{
		{
			role:    "openbao-operator",
			subject: "system:serviceaccount:recovery-system:recovery-controller",
			notAllowed: []string{
				"system:serviceaccount:recovery:target-backup-serviceaccount",
				"system:serviceaccount:recovery:target-restore-serviceaccount",
				"system:serviceaccount:recovery:target-upgrade-serviceaccount",
			},
		},
		{
			role:    "openbao-operator-backup",
			subject: "system:serviceaccount:recovery:target-backup-serviceaccount",
			notAllowed: []string{
				"system:serviceaccount:recovery-system:recovery-controller",
				"system:serviceaccount:recovery:target-restore-serviceaccount",
				"system:serviceaccount:recovery:target-upgrade-serviceaccount",
			},
		},
		{
			role:    "openbao-operator-restore",
			subject: "system:serviceaccount:recovery:target-restore-serviceaccount",
			notAllowed: []string{
				"system:serviceaccount:recovery-system:recovery-controller",
				"system:serviceaccount:recovery:target-backup-serviceaccount",
				"system:serviceaccount:recovery:target-upgrade-serviceaccount",
			},
		},
		{
			role:    "openbao-operator-upgrade",
			subject: "system:serviceaccount:recovery:target-upgrade-serviceaccount",
			notAllowed: []string{
				"system:serviceaccount:recovery-system:recovery-controller",
				"system:serviceaccount:recovery:target-backup-serviceaccount",
				"system:serviceaccount:recovery:target-restore-serviceaccount",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.role, func(t *testing.T) {
			block := selfInitRequestBlockForPath(t, rendered, "auth/jwt-operator/role/"+tt.role)
			if !strings.Contains(block, "bound_claims") || !strings.Contains(block, tt.subject) {
				t.Fatalf("role %q does not contain its additional exact subject:\n%s", tt.role, block)
			}
			if strings.Contains(block, "bound_subject") {
				t.Fatalf("role %q contains bound_subject with multiple subjects:\n%s", tt.role, block)
			}
			for _, subject := range tt.notAllowed {
				if strings.Contains(block, subject) {
					t.Fatalf("role %q contains subject for another role %q:\n%s", tt.role, subject, block)
				}
			}
		})
	}
}

func selfInitRequestBlockForPath(t *testing.T, rendered, path string) string {
	t.Helper()
	pathIndex := strings.Index(rendered, `"`+path+`"`)
	if pathIndex < 0 {
		t.Fatalf("rendered HCL does not contain path %q:\n%s", path, rendered)
	}
	start := strings.LastIndex(rendered[:pathIndex], `  request "`)
	if start < 0 {
		t.Fatalf("rendered HCL does not contain request start for path %q:\n%s", path, rendered)
	}
	next := strings.Index(rendered[pathIndex:], "\n  request \"")
	if next < 0 {
		return rendered[start:]
	}
	return rendered[start : pathIndex+next]
}
