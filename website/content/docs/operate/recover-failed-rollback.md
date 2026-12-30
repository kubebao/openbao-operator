---
title: Resolve a legacy BlueGreen rollback
description: Recover with the compatible operator and verify the switch to RollingUpdate before upgrading.
weight: 33
verifiedBy:
  - internal/port/workload/upgrade_compatibility.go
  - internal/service/workload/handoff.go
  - internal/app/openbaocluster/check_upgrade.go
  - config/policy/openbao-validate-openbaocluster.yaml
---

If a BlueGreen rollback failed or `status.breakGlass.active` is `true`, stop the operator upgrade.
This release cannot resume the rollback, repair the old voter pool, or acknowledge the recovery hold.

1. Keep the compatible operator in place. If the upgrade has already started, follow
   [Recover from a failed operator upgrade](../upgrade-operator/#recover-from-a-failed-operator-upgrade)
   before making further changes.
2. Select the documentation for the installed operator version. For 0.7.1, select **0.7.x**.
   Follow **Recover a failed rollback** in that version. Preserve cluster status, Jobs, and persistent
   volume claims. Verify Raft membership and client access after recovery.
3. On the compatible release,
   [switch to RollingUpdate and verify the switch](../upgrade-operator/#switch-to-rollingupdate-before-upgrading).
   Continue the operator upgrade only when the check passes for every managed cluster.

For a failed rolling upgrade, [recover the held rollout](../upgrades/#recover-a-held-rolling-failure).
