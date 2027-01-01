---
name: scaffold-e2e-test
description: Add a new end-to-end test scenario under test/e2e.
---

# Skill: scaffold-e2e-test

Use this skill to add a new E2E test scenario under `test/e2e/`.

## Before you start

Check that the case needs a real cluster: Raft, Pod replacement, storage, networking, or images. Otherwise, write a unit
or integration test instead. Extend an existing case when it already builds the cluster that you need.

## Checklist

1. Keep the scenario focused and tied to a regression surface (ACME, External TLS, Transit unseal, Hardened profile).
2. Prefer creating a dedicated namespace via the e2e framework helper.
3. Assert:
   - CR creation succeeds
   - Core resources exist (ConfigMap, StatefulSet, Services/Routes when relevant)
   - Cluster reaches Ready state (replicas)
4. Keep timeouts realistic but bounded.
5. Ensure cleanup deletes created namespaces/resources.
6. Give each `It` a `case:<id>` label, add the file to its suite in `test/e2e/suites.yaml`, then run
   `make e2e-catalog verify-e2e-manifest`.
