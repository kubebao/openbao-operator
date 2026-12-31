---
name: coding-guidelines
description: Behavioral guidelines that reduce common LLM coding mistakes in this repository.
---

# Coding Guidelines

Behavioral guidelines to reduce common LLM coding mistakes.

**Tradeoff:** These guidelines bias toward caution over speed. For trivial tasks, use judgment.

## 1. Think Before Coding

**Don't assume. Don't hide confusion. Surface tradeoffs.**

Before implementing:
- State your assumptions explicitly. If uncertain, ask.
- If multiple interpretations exist, present them - don't pick silently.
- If a simpler approach exists, say so. Push back when warranted.
- If something is unclear, stop. Name what's confusing. Ask.

## 2. Simplicity First

**Minimum code that solves the problem. Nothing speculative.**

- No features beyond what was asked.
- No abstractions for single-use code.
- No "flexibility" or "configurability" that wasn't requested.
- No error handling for impossible scenarios.
- If you write 200 lines and it could be 50, rewrite it.

Ask yourself: "Would a senior engineer say this is overcomplicated?" If yes, simplify.

## 3. Surgical Changes

**Touch only what you must. Clean up only your own mess.**

When editing existing code:
- Don't "improve" adjacent code, comments, or formatting.
- Don't refactor things that aren't broken.
- Match existing style, even if you'd do it differently.
- If you notice unrelated dead code, mention it - don't delete it.

When your changes create orphans:
- Remove imports/variables/functions that YOUR changes made unused.
- Don't remove pre-existing dead code unless asked.

The test: Every changed line should trace directly to the user's request.

## 3.1 Vendored Go Dependencies

When editing Go dependencies:
- Treat `vendor/` as a required generated artifact.
- If `go.mod`/`go.sum` changes, run `make verify-vendor` and commit resulting `vendor/` updates.
- Do not leave dependency-only changes without synchronized vendored content.

## 4. Goal-Driven Execution

**Define success criteria. Loop until verified.**

Transform tasks into verifiable goals:
- "Add validation" → "Write tests for invalid inputs, then make them pass"
- "Fix the bug" → "Write a test that reproduces it, then make it pass"
- "Refactor X" → "Ensure tests pass before and after"

For multi-step tasks, state a brief plan:
```
1. [Step] → verify: [check]
2. [Step] → verify: [check]
3. [Step] → verify: [check]
```

Strong success criteria let you loop independently. Weak criteria ("make it work") require constant clarification.

## 5. Architecture Boundaries First

For runtime code changes, apply the layer model in `.agents/rules/architecture.md` and the ast policy source of truth `.ast-grep/policy/architecture-boundaries.yml`:

- `L2` controllers: `internal/controller/*`
- `L3` app orchestration: `internal/app/*`
- `L4` services/managers: `internal/service/{backup,restore,upgrade,infra,certs,init,provisioner,opslifecycle,workloadidentity}`
- `L5` ports: `internal/port/*`
- `L6` adapters: `internal/adapter/{kube,openbao,storage,auth,raft,security,storageenv,...}`
- `L7` platform/cross-cutting: `internal/platform/{errors,logging,reconcile,constants,predicates,observability}`

Guardrails:

- Keep controllers as plumbing/delegation, not orchestration hubs.
- Prefer port interfaces over concrete cross-package dependencies.
- Do not introduce `service -> controller` or `adapter -> service/controller` imports.
- Do not reintroduce a generic `internal/interfaces` bucket.

For structural changes, verify:

```sh
make generate-ast-rules
make verify-arch-policy
make test-ast
make lint-ast
make report-internal-deps
```
