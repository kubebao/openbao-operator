package config

import (
	"fmt"
	"sort"
	"strings"

	"github.com/hashicorp/hcl/v2/gohcl"
	"github.com/hashicorp/hcl/v2/hclwrite"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	portauth "github.com/kubebao/openbao-operator/internal/port/auth"
)

type hclInitialize struct {
	Name string `hcl:"name,label"`
}

type hclInitializeRequest struct {
	Name string `hcl:"name,label"`

	Operation string `hcl:"operation"`
	Path      string `hcl:"path"`

	AllowFailure *bool `hcl:"allow_failure"`
}

type hclJWTAuthEnableData struct {
	Type        string `hcl:"type"`
	Description string `hcl:"description"`
}

type hclJWTConfigData struct {
	BoundIssuer          string    `hcl:"bound_issuer"`
	OIDCDiscoveryURL     *string   `hcl:"oidc_discovery_url,optional"`
	OIDCDiscoveryCAPEM   *string   `hcl:"oidc_discovery_ca_pem,optional"`
	JWKSURL              *string   `hcl:"jwks_url,optional"`
	JWKSCAPEM            *string   `hcl:"jwks_ca_pem,optional"`
	JWTValidationPubkeys *[]string `hcl:"jwt_validation_pubkeys,optional"`
}

type hclPolicyData struct {
	Policy string `hcl:"policy"`
}

type hclInitialRecoveryKeysData struct {
	SecretShares    int32    `hcl:"secret_shares"`
	SecretThreshold int32    `hcl:"secret_threshold"`
	Backup          bool     `hcl:"backup"`
	PGPKeys         []string `hcl:"pgp_keys"`
}

type hclJWTRoleData struct {
	RoleType             string               `hcl:"role_type"`
	UserClaim            string               `hcl:"user_claim"`
	BoundAudiences       []string             `hcl:"bound_audiences"`
	BoundClaims          *map[string][]string `hcl:"bound_claims,optional"`
	BoundSubject         *string              `hcl:"bound_subject,optional"`
	TokenPolicies        []string             `hcl:"token_policies"`
	Policies             *[]string            `hcl:"policies"`
	TTL                  string               `hcl:"ttl"`
	TokenTTL             string               `hcl:"token_ttl"`
	TokenMaxTTL          string               `hcl:"token_max_ttl"`
	TokenNoDefaultPolicy bool                 `hcl:"token_no_default_policy"`
	ClockSkewLeeway      string               `hcl:"clock_skew_leeway"`
	ExpirationLeeway     string               `hcl:"expiration_leeway"`
	NotBeforeLeeway      string               `hcl:"not_before_leeway"`
}

const (
	operatorJWTTokenTTL = "1h"
	operatorJWTLeeway   = "30s"
)

func buildInitializeBlock(label string) *hclwrite.Block {
	return gohcl.EncodeAsBlock(hclInitialize{Name: label}, "initialize")
}

func buildInitializeRequestBlock(label, operation, path string, allowFailure bool) *hclwrite.Block {
	req := hclInitializeRequest{
		Name:      label,
		Operation: operation,
		Path:      path,
	}
	if allowFailure {
		req.AllowFailure = boolPtrValue(true)
	}
	return gohcl.EncodeAsBlock(req, "request")
}

func buildSelfInitInitialRecoveryKeysBlock(config *openbaov1alpha1.InitialRecoveryKeysConfig) *hclwrite.Block {
	initBlock := buildInitializeBlock("initial-recovery-keys")
	req := buildInitializeRequestBlock(reqInitialRecoveryKeys, opUpdate, pathSysRotateRecoveryInit, false)

	pgpKeys := make([]string, 0, len(config.Recipients))
	for _, recipient := range config.Recipients {
		pgpKeys = append(pgpKeys, strings.TrimSpace(recipient.PGPPublicKey))
	}

	req.Body().AppendBlock(gohcl.EncodeAsBlock(hclInitialRecoveryKeysData{
		SecretShares:    config.Shares,
		SecretThreshold: config.Threshold,
		Backup:          true,
		PGPKeys:         pgpKeys,
	}, "data"))
	initBlock.Body().AppendBlock(req)
	return initBlock
}

func buildSelfInitBootstrapInitializeBlock(cluster *openbaov1alpha1.OpenBaoCluster, config OperatorBootstrapConfig) *hclwrite.Block {
	initBlock := buildInitializeBlock("operator-bootstrap")
	initBody := initBlock.Body()
	jwtAudiences := jwtAuthAudiences(config)
	controllerAudiences := jwtAudiences
	if config.ControllerJWTAudience != "" {
		controllerAudiences = []string{config.ControllerJWTAudience}
	}
	bootstrapEnabled := portauth.OperatorJWTBootstrapEnabled(cluster)
	additionalSubjects := selfInitOIDCAdditionalSubjects(cluster)

	// Enable JWT auth.
	{
		req := buildInitializeRequestBlock(reqEnableJWTAuth, opUpdate, pathSysAuthJWT, false)
		req.Body().AppendBlock(gohcl.EncodeAsBlock(hclJWTAuthEnableData{
			Type:        authMethodJWT,
			Description: authDesc,
		}, "data"))
		initBody.AppendBlock(req)
	}

	// Configure OIDC.
	{
		req := buildInitializeRequestBlock(reqConfigJWTAuth, opUpdate, pathAuthJWTConfig, false)
		req.Body().AppendBlock(gohcl.EncodeAsBlock(jwtConfigData(config), "data"))
		initBody.AppendBlock(req)
	}

	// Only the controller can receive the bootstrap approval.
	controller := controllerPolicy()
	initBody.AppendBlock(buildPolicyRequestBlock(reqCreateOperatorPolicy, controller))
	controllerPolicies := []string{controller.Name}
	if portauth.PolicyReconciliationEnabled(cluster) {
		approval := OperatorPolicy{Name: portauth.PolicyNameApproval, Policy: OperatorPolicyApproval(cluster)}
		initBody.AppendBlock(buildPolicyRequestBlock("create-policy-approval", approval))
		controllerPolicies = append(controllerPolicies, approval.Name)
	}
	controllerSubject := fmt.Sprintf("system:serviceaccount:%s:%s", config.OperatorNS, config.OperatorSA)
	controllerRole := operatorJWTRoleData(controllerSubject, additionalSubjects.Operator,
		controllerAudiences, controllerPolicies...)
	initBody.AppendBlock(buildJWTRoleRequestBlock(reqCreateOperatorRole, portauth.RoleNameOperator, controllerRole))

	// Job role overrides affect only the role path. Each job keeps its fixed policy.
	appendJob := func(job, roleName string, policy OperatorPolicy, policyLabel, roleLabel string,
		additional []openbaov1alpha1.KubernetesServiceAccountSubject,
	) {
		if roleName == "" {
			return
		}
		initBody.AppendBlock(buildPolicyRequestBlock(policyLabel, policy))
		subject := fmt.Sprintf("system:serviceaccount:%s:%s-%s-serviceaccount", cluster.Namespace, cluster.Name, job)
		role := operatorJWTRoleData(subject, additional, jwtAudiences, policy.Name)
		initBody.AppendBlock(buildJWTRoleRequestBlock(roleLabel, roleName, role))
	}

	if cluster.Spec.Backup != nil {
		roleName := portauth.EffectiveJWTRole(cluster.Spec.Backup.JWTAuthRole, bootstrapEnabled, portauth.RoleNameBackup)
		appendJob("backup", roleName, backupPolicy(),
			reqCreateBackupPolicy, reqCreateBackupRole, additionalSubjects.Backup)
	}

	upgradeRole := ""
	if cluster.Spec.Upgrade != nil {
		upgradeRole = cluster.Spec.Upgrade.JWTAuthRole
	}
	upgradeRole = portauth.EffectiveJWTRole(upgradeRole, bootstrapEnabled, portauth.RoleNameUpgrade)
	appendJob("upgrade", upgradeRole, upgradePolicy(),
		reqCreateUpgradePolicy, reqCreateUpgradeRole, additionalSubjects.Upgrade)

	restoreRole := ""
	if cluster.Spec.Restore != nil {
		restoreRole = cluster.Spec.Restore.JWTAuthRole
	}
	restoreRole = portauth.EffectiveJWTRole(restoreRole, bootstrapEnabled, portauth.RoleNameRestore)
	appendJob("restore", restoreRole, restorePolicy(),
		reqCreateRestorePolicy, reqCreateRestoreRole, additionalSubjects.Restore)

	return initBlock
}

func buildPolicyRequestBlock(label string, policy OperatorPolicy) *hclwrite.Block {
	req := buildInitializeRequestBlock(label, opUpdate, pathSysPoliciesACLPrefix+policy.Name, false)
	req.Body().AppendBlock(gohcl.EncodeAsBlock(hclPolicyData{Policy: policy.Policy}, "data"))
	return req
}

func buildJWTRoleRequestBlock(label, name string, role hclJWTRoleData) *hclwrite.Block {
	req := buildInitializeRequestBlock(label, opUpdate, pathAuthJWTRolePrefix+name, false)
	req.Body().AppendBlock(gohcl.EncodeAsBlock(role, "data"))
	return req
}

func operatorJWTRoleData(subject string, additionalSubjects []openbaov1alpha1.KubernetesServiceAccountSubject,
	audiences []string, policies ...string,
) hclJWTRoleData {
	data := hclJWTRoleData{
		RoleType:             authMethodJWT,
		UserClaim:            "sub",
		BoundAudiences:       audiences,
		TokenPolicies:        policies,
		Policies:             &policies,
		TTL:                  operatorJWTTokenTTL,
		TokenTTL:             operatorJWTTokenTTL,
		TokenMaxTTL:          operatorJWTTokenTTL,
		TokenNoDefaultPolicy: true,
		ClockSkewLeeway:      operatorJWTLeeway,
		ExpirationLeeway:     operatorJWTLeeway,
		NotBeforeLeeway:      operatorJWTLeeway,
	}

	subjects := exactJWTSubjects(subject, additionalSubjects)
	if len(subjects) == 1 {
		data.BoundSubject = &subjects[0]
		return data
	}

	boundClaims := map[string][]string{"sub": subjects}
	data.BoundClaims = &boundClaims
	return data
}

func exactJWTSubjects(defaultSubject string, additional []openbaov1alpha1.KubernetesServiceAccountSubject) []string {
	unique := map[string]struct{}{defaultSubject: {}}
	for _, subject := range additional {
		unique[string(subject)] = struct{}{}
	}

	subjects := make([]string, 0, len(unique))
	for subject := range unique {
		subjects = append(subjects, subject)
	}
	sort.Strings(subjects)
	return subjects
}

func selfInitOIDCAdditionalSubjects(cluster *openbaov1alpha1.OpenBaoCluster) openbaov1alpha1.SelfInitOIDCAdditionalSubjects {
	if cluster.Spec.SelfInit == nil || cluster.Spec.SelfInit.OIDC == nil || cluster.Spec.SelfInit.OIDC.AdditionalSubjects == nil {
		return openbaov1alpha1.SelfInitOIDCAdditionalSubjects{}
	}
	return *cluster.Spec.SelfInit.OIDC.AdditionalSubjects
}

func jwtAuthAudiences(config OperatorBootstrapConfig) []string {
	audience := strings.TrimSpace(config.JWTAuthAudience)
	if audience == "" {
		audience = portauth.TokenAudienceOpenBaoInternal
	}
	return []string{audience}
}

func jwtConfigData(config OperatorBootstrapConfig) hclJWTConfigData {
	data := hclJWTConfigData{
		BoundIssuer: config.OIDCIssuerURL,
	}

	if discoveryURL := strings.TrimSpace(config.OIDCDiscoveryURL); discoveryURL != "" && (shouldUseDynamicOIDCDiscovery(config) || len(config.JWTKeysPEM) == 0) {
		data.OIDCDiscoveryURL = &discoveryURL
		if discoveryCAPEM := strings.TrimSpace(config.OIDCDiscoveryCAPEM); discoveryCAPEM != "" {
			data.OIDCDiscoveryCAPEM = &discoveryCAPEM
		}
		return data
	}

	if jwksURL := strings.TrimSpace(config.OIDCJWKSURL); jwksURL != "" && (shouldUseDynamicJWKS(config) || len(config.JWTKeysPEM) == 0) {
		data.JWKSURL = &jwksURL
		if jwksCAPEM := strings.TrimSpace(config.OIDCJWKSCAPEM); jwksCAPEM != "" {
			data.JWKSCAPEM = &jwksCAPEM
		}
		return data
	}

	if len(config.JWTKeysPEM) > 0 {
		keys := append([]string(nil), config.JWTKeysPEM...)
		data.JWTValidationPubkeys = &keys
	}

	return data
}
