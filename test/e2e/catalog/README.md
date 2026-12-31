# E2E Case Catalog

Generated from `ginkgo outline` for the files under `test/e2e/`.

Notes:
- Suite and spec inventory comes from `ginkgo outline`; `case:` and `covers:` labels are the stable tracking fields.
- `steps` are optional recorded checkpoints derived from literal `By(...)` text that `ginkgo outline` can see.
- Missing checkpoints do not imply missing coverage.
- `case:` labels become the primary catalog IDs when present; otherwise a generated fallback ID is used.
- Use `cases.json` for automation; use the suite pages for human review.

## Summary

- Files: `27`
- Specs: `96`
- Explicit case IDs: `96`
- Coverage tags: `56`

## Suites

| Suite | Cases | Tracked | Pending | Labels | Source |
| --- | ---: | ---: | ---: | --- | --- |
| [Security: Anti-Tamper Policy](suites/anti_tamper_policy_test.md) | 2 | 2 | 0 | `security`, `tamper`, `cluster`, `slow` | `test/e2e/anti_tamper_policy_test.go` |
| [DR: Storage Providers Backup & Restore](suites/backup_restore_test.md) | 9 | 9 | 0 | `dr`, `backup`, `restore`, `storage-providers`, `nightly`, `slow`, `e2e-anchor`, `provider-smoke`, `read-replicas`, `read-replicas-restore`, `failure-injection` | `test/e2e/backup_restore_test.go` |
| [Cluster Lifecycle: Deletion Policy](suites/cluster_deletionpolicy_test.md) | 3 | 3 | 0 | `lifecycle`, `cluster`, `deletion` | `test/e2e/cluster_deletionpolicy_test.go` |
| [Cluster Lifecycle](suites/cluster_lifecycle_test.md) | 9 | 9 | 0 | `lifecycle`, `cluster`, `profile-development`, `scaling`, `autopilot`, `smoke`, `critical`, `tenant`, `audit` | `test/e2e/cluster_lifecycle_test.go` |
| [Cluster Networking](suites/cluster_networking_test.md) | 2 | 2 | 0 | `networking`, `critical`, `e2e-anchor` | `test/e2e/cluster_networking_test.go` |
| [Hardened profile (External TLS + Transit auto-unseal + SelfInit)](suites/cluster_profile_hardened_test.md) | 5 | 5 | 0 | `profile-hardened`, `security`, `cluster`, `upgrade`, `rolling`, `hardened` | `test/e2e/cluster_profile_hardened_test.go` |
| [Cluster Runtime Controls](suites/cluster_runtime_controls_test.md) | 4 | 4 | 0 | `lifecycle`, `cluster`, `runtime`, `slow` | `test/e2e/cluster_runtime_controls_test.go` |
| [Self-init Secret inputs](suites/cluster_selfinit_secret_inputs_test.md) | 1 | 1 | 0 | `lifecycle`, `cluster`, `self-init-inputs` | `test/e2e/cluster_selfinit_secret_inputs_test.go` |
| [ACME TLS (OpenBao native ACME client)](suites/cluster_tls_acme_test.md) | 2 | 2 | 0 | `tls`, `security`, `slow` | `test/e2e/cluster_tls_acme_test.go` |
| [Cluster TLS Lifecycle](suites/cluster_tls_lifecycle_test.md) | 1 | 1 | 0 | `tls`, `cluster`, `lifecycle` | `test/e2e/cluster_tls_lifecycle_test.go` |
| [Cluster KMIP Unseal](suites/cluster_unseal_kmip_test.md) | 1 | 1 | 0 | `cluster`, `lifecycle`, `unseal`, `kmip`, `hsm` | `test/e2e/cluster_unseal_kmip_test.go` |
| [Cluster PKCS#11 Unseal](suites/cluster_unseal_pkcs11_test.md) | 1 | 1 | 0 | `cluster`, `lifecycle`, `unseal`, `pkcs11`, `hsm` | `test/e2e/cluster_unseal_pkcs11_test.go` |
| [Controller JWT lifecycle](suites/controller_jwt_test.md) | 1 | 1 | 0 | `lifecycle`, `controller-jwt`, `slow` | `test/e2e/controller_jwt_test.go` |
| [Manager Resilience](suites/manager_resilience_test.md) | 3 | 3 | 0 | `manager`, `cluster`, `e2e-anchor` | `test/e2e/manager_resilience_test.go` |
| [Manager](suites/operator_manager_test.md) | 1 | 1 | 0 | `manager`, `critical`, `smoke` | `test/e2e/operator_manager_test.go` |
| [OpenShift Platform](suites/platform_openshift_test.md) | 2 | 2 | 0 | `openshift`, `platform` | `test/e2e/platform_openshift_test.go` |
| [Restore across independent Kubernetes clusters](suites/restore_cross_cluster_test.md) | 2 | 2 | 0 | `restore-cross-cluster`, `dr`, `restore`, `slow` | `test/e2e/restore_cross_cluster_test.go` |
| [Minimal fresh restore and scheduled restore tests](suites/restore_minimal_test.md) | 7 | 7 | 0 | `restore-minimal`, `dr`, `backup`, `restore`, `e2e-anchor` | `test/e2e/restore_minimal_test.go` |
| [Scale-down recovery](suites/scale_down_recovery_test.md) | 2 | 2 | 0 | `lifecycle`, `cluster`, `scaling`, `recovery` | `test/e2e/scale_down_recovery_test.go` |
| [Security Guardrails](suites/security_guardrails_test.md) | 22 | 22 | 0 | `security`, `critical`, `admission`, `pentest`, `config`, `tokens`, `rbac`, `tamper` | `test/e2e/security_guardrails_test.go` |
| [Tenant Data Isolation](suites/tenant_data_isolation_test.md) | 1 | 1 | 0 | `security`, `tenant`, `tenancy` | `test/e2e/tenant_data_isolation_test.go` |
| [Tenant Isolation](suites/tenant_isolation_test.md) | 6 | 6 | 0 | `security`, `tenant`, `tenancy`, `critical`, `single-tenant` | `test/e2e/tenant_isolation_test.go` |
| [Upgrade Strategies: Gateway API](suites/upgrade_gateway_test.md) | 2 | 2 | 0 | `upgrade`, `upgrades`, `cluster`, `slow`, `gateway`, `requires-gateway-api`, `tls-passthrough`, `rolling`, `e2e-anchor` | `test/e2e/upgrade_gateway_test.go` |
| [Upgrade Strategies: Operation Lock Contention](suites/upgrade_operation_lock_test.md) | 2 | 2 | 0 | `upgrade`, `backup`, `operation-lock`, `slow`, `e2e-anchor` | `test/e2e/upgrade_operation_lock_test.go` |
| [Rolling execution identity](suites/upgrade_rolling_execution_test.md) | 1 | 1 | 0 | `upgrade`, `upgrades`, `rolling`, `cluster`, `slow`, `e2e-anchor` | `test/e2e/upgrade_rolling_execution_test.go` |
| [Upgrade Strategies](suites/upgrade_strategies_test.md) | 3 | 3 | 0 | `upgrade`, `upgrades`, `cluster`, `slow`, `rolling`, `recovery`, `e2e-anchor`, `snapshot`, `read-replicas`, `read-replicas-rolling` | `test/e2e/upgrade_strategies_test.go` |
| [Upgrade protocol boundary](suites/upgrade_version_boundary_test.md) | 1 | 1 | 0 | `upgrade`, `rolling`, `e2e-anchor` | `test/e2e/upgrade_version_boundary_test.go` |

## Coverage Tags

| Coverage | Cases |
| --- | ---: |
| `deletion-policy` | 3 |
| `lifecycle-job-owner-proof` | 3 |
| `anti-tamper` | 2 |
| `interrupted-scale-down` | 2 |
| `network-policy-enforcement` | 2 |
| `operation-lock` | 2 |
| `pod-ip-advertisement` | 2 |
| `pod-rollout` | 2 |
| `pvc-cleanup` | 2 |
| `recoverability-secret-cleanup` | 2 |
| `rolling-upgrade` | 2 |
| `admission-runtime-recheck` | 1 |
| `backup-owner-first` | 1 |
| `backup-queueing` | 1 |
| `bootstrap-secret-removal` | 1 |
| `cert-replacement` | 1 |
| `configmap-protection` | 1 |
| `controller-failover` | 1 |
| `controller-jwt-recovery` | 1 |
| `controller-jwt-renewal` | 1 |
| `controller-outage` | 1 |
| `controller-restart` | 1 |
| `data-plane-isolation` | 1 |
| `existing-cluster-adoption` | 1 |
| `external-service` | 1 |
| `idempotent-reconcile` | 1 |
| `ingress` | 1 |
| `leader-election` | 1 |
| `managed-resource-pause-on-policy-loss` | 1 |
| `manager-metrics-endpoint` | 1 |
| `ml-dsa-ca-rollover` | 1 |
| `network-isolation` | 1 |
| `plugin-auto-download` | 1 |
| `plugin-directory` | 1 |
| `pod-stability` | 1 |
| `post-failover-reconcile` | 1 |
| `post-outage-reconcile` | 1 |
| `pvc-retention` | 1 |
| `raft-rejoin` | 1 |
| `recoverability-secret-retention` | 1 |
| `restart-at` | 1 |
| `restore-target-jwt-precedence` | 1 |
| `rolling-execution-identity` | 1 |
| `rolling-retry-rendered-target` | 1 |
| `scale-reconcile` | 1 |
| `secret-regeneration` | 1 |
| `self-init-secret-inputs` | 1 |
| `startup-probe` | 1 |
| `statefulset-protection` | 1 |
| `tenant-isolation` | 1 |
| `tls-hot-reload` | 1 |
| `tls-lifecycle` | 1 |
| `tls-san` | 1 |
| `tls-secret-cleanup` | 1 |
| `tls-verification` | 1 |
| `upgrade-version-compatibility` | 1 |
