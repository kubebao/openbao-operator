---
name: openbao-code-review
description: Review OpenBao Operator changes to lifecycle ordering, recovery, status ownership, Hardened deployments, ACME, or networking.
---

# Review an operator change

Start with the behavior the diff changes. [Trace the decision to its effect](../../../website/content/contribute/architecture/_index.md#trace-a-lifecycle-change)
and check the [owner](../../rules/repository.md#ownership). Apply the checks that fit the change.

## Review a lifecycle operation

- **Identity.** What binds the action to this request, target and attempt? Check what happens if a Pod,
  StatefulSet or Job is recreated under the same name. Compare the recorded UID with the live object.
  A resource version guards a particular revision.
- **Authority.** Find the last check before the write. Could staging configuration or waiting for readiness
  leave time for a pause, restore hold or different lock holder? Voter rollout still needs authorization
  when no leader must step down. Forced takeover cannot stop a running Job or revoke an accepted Raft operation.
- **Recovery.** Assume the API accepted the write, the reply was lost and a new controller starts.
  Which persisted evidence lets it continue, wait or stop? Check the operation's own retry rules.
  A committed restore cannot create a second Job. A failed Job without a claim still needs a matching
  recorded target UID to establish that submission did not occur.
- **Reporting.** Check what a condition, Event or metric actually proves. A successful Pod delete request
  establishes neither a replacement UID nor readiness. Check the status writer and its conflict handling.

## Review Hardened, ACME and networking changes

Check that certificate names cover probes, Raft join and Gateway backend TLS. In ACME mode, OpenBao
owns issuance. Check listener, cache, join trust and challenge reachability without requiring an
operator-managed server certificate Secret. Check Service and Route selectors and the NetworkPolicy
traffic required for the affected path. Verify that the operator guide describes the same prerequisites.

## Verify the finding

Give the triggering sequence, the affected code, the consequence and the smallest test that exposes it.
Separate confirmed regressions from unverified risks. For an ordering change, inspect the attempted write
and its preconditions in a [simulation](../../../website/content/contribute/testing.md#simulate-a-reconciliation).
A safe final state can hide an unsafe attempt. Use envtest for API conflicts and an installed cluster
for claims about Raft or Pod replacement. State which evidence you have.

For import or package boundary changes, inspect `depguard` in `.golangci.yml` and check
`make lint` and `go test ./test/unit/conventions/`.
