# Documentation standard

The OpenBao Operator documentation describes supported behavior for people who install, configure, secure, and operate
OpenBao on Kubernetes. Write for the reader's task and verify product claims against the code or release they describe.

This standard follows Google's guidance for [clear technical writing](https://developers.google.com/tech-writing/one),
[procedures](https://developers.google.com/style/procedures), [headings](https://developers.google.com/style/headings),
[voice](https://developers.google.com/style/voice), [person](https://developers.google.com/style/person), and
[prescriptive language](https://developers.google.com/style/prescriptive-documentation). The
[website README](README.md) covers building the site and maintaining version lines.

## Put each page in its section

- `Get started` takes an evaluating team from a deployment model to a first cluster and the production checklist.
- `Configure` owns installation settings, cluster configuration, operator identity, and integrations.
- `Operate` owns routine operations, migrations between releases, and incident recovery. One-time migrations live in
  the minor line that needs them.
- `Security` explains trust, authority, admission, workload, supply-chain, and tenant boundaries.
- `Reference` records exact API, compatibility, lifecycle, status, and limitation contracts. Procedures do not belong
  in Reference.
- `Project`, `Releases`, and `Contribute` sit outside the operator task flow, track `main`, and are not versioned.
  `Contribute` includes the architecture.

Add a page only when a task or contract has no clear home. Extend an existing page rather than repeat its
prerequisites, warnings, or explanations.

## Write directly

- State the outcome before background or rationale.
- Use active voice, second person, present tense, and direct verbs.
- Use sentence case for headings. Start task headings with a base-form verb; use noun phrases for concepts and
  reference.
- Keep one idea in each sentence and one topic in each paragraph.
- Present one recommended path first. Put genuine alternatives in a separate section.
- Use `must` for requirements, `can` for capability, and `might` for possibility.
- Remove slogans, repeated navigation, commentary about the page, and history that does not affect the current
  contract. Release history belongs in release notes.

## Write complete procedures

- Put prerequisites before the steps. Use numbered steps for ordered work, one primary action per step, each starting
  with an imperative.
- Introduce each command with its action and effect, explain placeholders such as `<namespace>` before the command,
  and state the observable result after it.
- End a copyable block before the reader must inspect output or decide whether to proceed. Keep checks labeled
  `inspect` or `verify` free of cluster mutations. Put optional watches in a separate block and explain how to stop them.
- For asynchronous operations, identify the request and its current observation. Check the live workload and the
  affected client operation separately. Explain how to handle a lost response before suggesting another submission.
- Make examples complete for the task they claim. Label partial manifests and policies as fragments.
- Keep commands safe to paste after substitution. Avoid commands that overwrite operator-owned resources, expose
  credentials, or imply that a destructive operation is reversible.
- Do not present schema validation, a successful reconcile, or one status field as proof that authentication,
  authorization, recovery, or an external integration works.

## Keep boundaries visible

A shorter page must not hide:

- authority and ownership boundaries;
- trust roots, credentials, or secret custody;
- destructive or irreversible effects;
- compatibility and version constraints;
- required network paths and external dependencies;
- backup, restore, and rollback prerequisites; or
- the difference between API acceptance, controller observation, and end-to-end readiness.

Use a warning callout only when ignoring it can cause material harm. Use a note for scope, ownership, and limitations.

## Verify product claims

List the narrowest authoritative sources for a page's claims in its `verifiedBy` frontmatter. Hugo does not render the
field; it tells reviewers and maintainers what to check. Prefer, in order: API types, generated CRDs, and admission
policy; Helm values and templates; controllers, services, and their tests; samples, release artifacts, and workflows;
the validation matrix and release automation.

```yaml
---
title: Configure an integration
description: State the result and the important boundary in one sentence.
weight: 10
verifiedBy:
  - api/v1alpha1/example_types.go
  - internal/service/example
---
```

Do not copy a claim because an older page made it. When the code and the docs disagree, document the runtime behavior
or settle the product contract before publishing. Do not describe an environment-specific recipe as validated without
reproducible evidence.

## Format and link

- Prefer Markdown, short tables, and ordinary links. Use the `command` shortcode for a named command sequence,
  `callout` for a warning or bounded note, and `checklist` for a verification list.
- Give every code block a language. Wrap prose at 120 characters.
- Link within a documentation line with relative links or `relref`. Link to release, project, and contributor pages
  with a root path, such as `/releases/0.7.0/`; those pages exist once, and a root path works under every version
  prefix.
- Use descriptive link text, and link to the most authoritative external source.
- Use `aliases` when you move a page, so the old URL keeps working.
- Add every page to the line's navigation file: `data/navigation.yaml` for `next`, or `data/navigation_<line>.yaml`
  for a stable line. `make docs-build` rejects pages missing from navigation and sidebar links that cross versions.
- Keep prerequisites, warnings, command boundaries and release information in both HTML and Markdown.
  Change shortcodes and layouts in [kubebao/docs](https://github.com/kubebao/docs).
  [Update the renderer](README.md#update-the-renderer), then
  [check the rendered formats](README.md#check-the-manual-formats).
- Layouts must work without JavaScript for content and navigation, with keyboard access, visible focus, and unique
  element IDs.

## Definition of done

A documentation change is complete when:

- each page has one clear task or contract;
- behavioral claims cite current `verifiedBy` evidence for the line they describe;
- examples are complete, safe, and match the API and runtime;
- security, data, availability, access, and compatibility boundaries stay explicit; and
- `make docs-build` and the relevant code, chart, or workflow checks pass.
