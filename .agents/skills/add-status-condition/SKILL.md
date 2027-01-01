---
name: add-status-condition
description: Add or update an OpenBaoCluster status condition, its reason constants, and tests.
---

# Skill: add-status-condition

Use this skill when you need to add or update an `OpenBaoCluster` Status Condition.

## Checklist

1. Identify the failing behavior and the reconciler phase that observes it.
2. Add a typed or sentinel error, or an explicit branch, in the package that detects it if the controller must react
   differently.
3. Add the type to `api/v1alpha1/openbaocluster_types.go` and build the condition in
   `internal/app/openbaocluster/statusops`. Map the error or branch to:
   - Condition `Type`
   - `Status` (`True/False/Unknown`)
   - `Reason` (a named, stable, PascalCase constant next to the existing ones)
   - Human-readable `Message` with remediation
4. Add unit coverage:
   - Condition helper tests (preferred)
   - Or reconciler unit tests asserting Condition transitions
5. Update `website/content/docs/reference/status-and-events.md`, and the troubleshooting page when users must act.
