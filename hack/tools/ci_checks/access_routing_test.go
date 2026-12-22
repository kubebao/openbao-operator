package main

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

func TestAccessRouting(t *testing.T) {
	matrix := matrixPlanner(t)
	const (
		repo     = "owner/repo"
		access   = "hardened"
		identity = "backup upgrade hardened"
		storage  = "backup upgrade"
	)
	for _, test := range []struct {
		path, scopes string
	}{
		{"config/rbac/controller_openbaocluster_clusterrole.yaml", access},
		{"config/rbac/controller_openbaorestore_clusterrole.yaml", "backup hardened"},
		{"config/rbac/kustomization.yaml", access},
		{"config/rbac/leader_election_role.yaml", access},
		{"config/rbac/metrics_auth_role.yaml", access},
		{"config/rbac/metrics_reader_role.yaml", access},
		{"config/rbac/provisioner_minimal_role.yaml", access},
		{"config/policy/openbao-restrict-controller-rbac.yaml", access},
		{"config/policy/openbao-protect-restore-execution-binding.yaml", "backup hardened"},
		{"config/policy/openbao-restrict-workload-pod-registration.yaml", "upgrade hardened"},
		{"config/default/openbao_jwt_settings.yaml", identity},
		{"config/manager/controller.yaml", access},
		{"config/prometheus/controller_monitor.yaml", ""},
		{"charts/openbao-operator/templates/rbac/controller-token.yaml", access},
		{"charts/openbao-operator/templates/controller/deployment.yaml", access},
		{"charts/openbao-operator/templates/provisioner/serviceaccount.yaml", access},
		{"charts/openbao-operator/templates/admission/controller-rbac.yaml", access},
		{"charts/openbao-operator/values.yaml", access},
		{"hack/helmchart/policy_serialization.go", access},
		{"hack/tools/admission_contracts/main.go", access},
		{"hack/tools/operator_policy_approval/main.go", access},
		{"test/integration/cloud_identity_test.go", access},
		{"test/integration/kustomize_contract_test.go", access},
		{"test/integration/hardened_contract_agreement_test.go", access},
		{"test/integration/provisioner_namespace_finalization_test.go", access},
		{"internal/app/provisioner/tenant_reconcile.go", access},
		{"internal/platform/hardenedcontract/catalog.go", access},
		{"internal/adapter/auth/controller_jwt.go", identity},
		{"internal/port/auth/operator_jwt.go", identity},
		{"internal/adapter/openbao/jwt_token_cache.go", identity},
		{"internal/adapter/config/operator_policies.go", identity},
		{"internal/service/configuration/policies.go", identity},
		{"internal/service/identity/manager.go", "upgrade hardened"},
		{"internal/service/workload/statefulset_builder_probe_volumes.go", "upgrade hardened"},
		{"internal/service/upgrade/service_account.go", "upgrade hardened"},
		{"internal/service/backup/job_builder.go", identity},
		{"internal/service/backup/jobenv/build.go", identity},
		{"internal/service/backup/ensure.go", identity},
		{"internal/service/backup/naming.go", storage},
		{"internal/service/restore/ensure.go", "backup hardened"},
		{"internal/service/upgrade/rolling_job_identity.go", "upgrade hardened"},
		{"internal/service/backup/retention_job.go", "backup hardened"},
		{"internal/service/restore/job.go", "backup hardened"},
		{"internal/controller/openbaorestore/controller.go", "backup hardened"},
		{"internal/service/workloadidentity/metadata.go", identity},
		{"internal/service/workloadidentity/cloud_unseal.go", "hardened seal"},
		{"internal/port/blobstore/credentials.go", storage},
		{"internal/adapter/storage/storage.go", storage},
		{"internal/adapter/storageenv/env.go", storage},
		{"cmd/bao-backup/storage_config.go", storage},
		{"internal/service/upgrade/snapshot/runtime.go", storage},
		{"api/v1alpha1/backup_target.go", storage},
		{"api/v1alpha1/restore_test_types.go", "backup"},
	} {
		t.Run(test.path, func(t *testing.T) {
			routing, err := runRouting(t, "normal", test.path, "", eventPullRequest)
			if err != nil {
				t.Fatal(err)
			}
			for _, head := range []string{repo, "fork/repo"} {
				plan, err := buildPlan(eventPullRequest, "refs/pull/1/merge", repo, "tested-sha", prEvent(head), routing)
				if err != nil {
					t.Fatal(err)
				}
				checkAccessJobs(t, plan, head != repo, test.path)
				checkAccessCases(t, matrix(plan), test.scopes)
			}
		})
	}
}

func checkAccessJobs(t *testing.T, plan checkPlan, fork bool, path string) {
	t.Helper()
	extended := strings.HasPrefix(path, "config/policy/") || path == "config/manager/controller.yaml" ||
		strings.HasPrefix(path, "internal/app/provisioner/") || strings.HasPrefix(path, "internal/controller/") ||
		strings.HasPrefix(path, "charts/openbao-operator/templates/controller/") ||
		strings.HasPrefix(path, "charts/openbao-operator/templates/provisioner/") ||
		strings.HasPrefix(path, "charts/openbao-operator/templates/admission/")
	if plan.E2E.Full || plan.E2E.IncludePentest != extended {
		t.Fatal("path routing must retain the coverage previously selected with automatic labels")
	}
	if strings.HasPrefix(path, "config/rbac/") || strings.HasPrefix(path, "config/policy/") ||
		strings.HasPrefix(path, "charts/openbao-operator/") {
		if !plan.Checks["helm"] || !plan.Checks["helm-e2e-smoke"] {
			t.Error("installer change lost Helm verification or smoke tests")
		}
	}
	for job, want := range map[string]bool{
		"test-unit": true, "test-integration": true, "build-artifacts": true, "e2e-matrix": true,
		"build-e2e-images": !fork, "operator-upgrade-e2e": !fork, "e2e": !fork,
		"build-e2e-image-artifacts": fork, "fork-operator-upgrade-e2e": fork, "fork-e2e": fork,
	} {
		if plan.Checks[job] != want {
			t.Errorf("fork=%t: %s required = %t, want %t", fork, job, plan.Checks[job], want)
		}
	}
	checkRequiredAccessResults(t, plan)
}

func checkRequiredAccessResults(t *testing.T, plan checkPlan) {
	t.Helper()
	results := successfulResults(plan)
	if err := validateResults(plan, plan.SHA, results); err != nil {
		t.Fatal(err)
	}
	for job, required := range plan.Checks {
		if !required {
			continue
		}
		delete(results, job)
		if err := validateResults(plan, plan.SHA, results); err == nil {
			t.Errorf("missing %s result accepted", job)
		}
		results[job] = jobResult{"skipped"}
		if err := validateResults(plan, plan.SHA, results); err == nil {
			t.Errorf("skipped %s accepted", job)
		}
		results[job] = jobResult{"success"}
	}
}

func checkAccessCases(t *testing.T, rows []plannedLane, scopes string) {
	t.Helper()
	want := map[string][]string{
		"core": {
			"operator-manager-metrics-endpoint",
			"cluster-lifecycle-provisions-tenant-rbac-via-openbaotenant-1798196a",
		},
		"controller-jwt": {"controller-jwt-renewal-recovery"},
		"security": {
			"tenant-data-plane-isolation",
			"security-guardrails-has-required-validatingadmissionpolicy-dependencies-installed-and-87ec7cda",
		},
		"networking": {"network-addresses-and-policy"},
	}
	for _, scope := range strings.Fields(scopes) {
		switch scope {
		case "backup":
			want["backup-restore"] = []string{"dr-azure-provider-backup-smoke", "dr-gcs-provider-backup-smoke",
				"dr-s3-restorable-backup"}
			want["restore-tests"] = []string{"restore-minimal-identity", "restore-minimal-scheduled"}
		case "upgrade":
			want["upgrade-rolling"] = []string{"rolling-consecutive-execution-identity"}
			want["upgrade-operation-lock"] = []string{"upgrade-backup-lock-contention"}
			want["upgrade-bluegreen-core"] = []string{"upgrade-bluegreen-snapshot-promotion"}
			want["upgrade-bluegreen-verification"] = []string{"upgrade-bluegreen-retry-identity"}
			want["upgrade-bluegreen-recovery"] = []string{"upgrade-bluegreen-executor-failure-auto-abort"}
			want["upgrade-gateway"] = []string{"upgrade-gateway-httproute-cutover"}
		case "hardened":
			want["hardened"] = []string{"cluster-profile-hardened-provisions-tenant-rbac-via-openbaotenant-90cecec2"}
		case "seal":
			want["hsm"] = []string{"cluster-unseal-kmip-initializes-restarts-and-scales-using-a-d2fcee95"}
		default:
			t.Fatalf("unknown scope %s", scope)
		}
	}
	for _, row := range rows {
		if _, ok := want[row.ID]; !ok {
			t.Errorf("unexpected lane %s", row.ID)
		}
		for _, id := range want[row.ID] {
			if !slices.Contains(row.Cases, id) {
				t.Errorf("missing case %q in %s", id, row.ID)
			}
		}
		delete(want, row.ID)
	}
	if len(want) != 0 {
		t.Errorf("missing planned cases: %v", want)
	}
}

func TestAccessDiffRouting(t *testing.T) {
	const (
		grant   = "config/rbac/provisioner_minimal_role.yaml"
		storage = "internal/port/blobstore/destination.go"
		docs    = "website/content/docs/configure/storage.md"
	)
	route := func(base, path string, extra ...string) map[string]string {
		t.Helper()
		outputs, err := runRouting(t, base, path, "", eventPullRequest, extra...)
		if err != nil {
			t.Fatal(err)
		}
		return outputs
	}
	grantOnly := route("", grant)
	if !maps.Equal(route("remove:"+grant, ""), grantOnly) {
		t.Error("deleting an RBAC grant must retain its checks")
	}
	want := maps.Clone(grantOnly)
	for key, value := range route("", storage) {
		if value == routingTrue {
			want[key] = routingTrue
		}
	}
	for name, got := range map[string]map[string]string{
		"rename from grant": route("remove:"+grant, storage),
		"rename to grant":   route("remove:"+storage, grant),
		"mixed":             route("", grant, storage),
	} {
		if !maps.Equal(got, want) {
			t.Errorf("%s selected %v, want union %v", name, got, want)
		}
	}
	want["docs"] = routingTrue
	if got := route("", grant, storage, docs); !maps.Equal(got, want) {
		t.Errorf("mixed docs selected %v, want %v", got, want)
	}
	docsOnly := emptyRouting()
	docsOnly["docs"] = routingTrue
	if got := route("", docs); !maps.Equal(got, docsOnly) {
		t.Errorf("unrelated docs selected %v", got)
	}
	if got := route("", "config/rbac/README.md"); got["e2e"] != routingFalse || got["e2e_hardened"] != routingFalse {
		t.Errorf("RBAC documentation selected runtime lanes: %v", got)
	}
	if _, err := runRouting(t, "", grant, "diff", eventPullRequest); err == nil {
		t.Fatal("broken diff accepted")
	}
}
