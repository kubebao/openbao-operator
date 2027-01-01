# Resolve a legacy BlueGreen rollback

OpenBao Operator Next · Unreleased · Page revision c53c24c9138a88e708d573ad0495200f94fc8871

Tracks unreleased behavior on main. Do not use it as a stable production contract.

[Canonical page](https://docs.kubebao.org/next/docs/operate/recover-failed-rollback/) · [Manual index](https://docs.kubebao.org/next/docs/llms.txt)

Recover with the compatible operator and verify the switch to RollingUpdate before upgrading.

If a BlueGreen rollback failed or `status.breakGlass.active` is `true`, stop the operator upgrade.
This release cannot resume the rollback, repair the old voter pool, or acknowledge the recovery hold.

1. Keep the compatible operator in place. If the upgrade has already started, follow
   [Recover from a failed operator upgrade](https://docs.kubebao.org/next/docs/operate/upgrade-operator/#recover-from-a-failed-operator-upgrade)
   before making further changes.
2. Select the documentation for the installed operator version. For 0.7.1, select **0.7.x**.
   Follow **Recover a failed rollback** in that version. Preserve cluster status, Jobs, and persistent
   volume claims. Verify Raft membership and client access after recovery.
3. On the compatible release,
   [switch to RollingUpdate and verify the switch](https://docs.kubebao.org/next/docs/operate/upgrade-operator/#switch-to-rollingupdate-before-upgrading).
   Continue the operator upgrade only when the check passes for every managed cluster.

For a failed rolling upgrade, [recover the held rollout](https://docs.kubebao.org/next/docs/operate/upgrades/#recover-a-held-rolling-failure).
