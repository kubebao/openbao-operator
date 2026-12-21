## Summary

<!-- What changed, and why? Keep this focused on reviewer context. -->

## Related Issues

<!-- Closes #123 -->

## Type of Change

- [ ] Bug fix (non-breaking change which fixes an issue)
- [ ] New feature (non-breaking change which adds functionality)
- [ ] Breaking change (fix or feature that would cause existing functionality to not work as expected)
- [ ] Documentation update
- [ ] Refactor (code improvement/cleanup)
- [ ] CI, release, or build tooling
- [ ] Other maintenance

## Risk and Compatibility

<!-- Describe API, CRD, Helm, RBAC, security, upgrade, or operational impact. Write "None" if not applicable. -->

<!-- Target main for routine changes. For a backport, name the release line and explain why the fix cannot wait.
See https://docs.kubebao.org/contribute/release/#choose-the-source-branch -->

## Verification

<!-- Commands, tests, screenshots, manifests, or cluster checks used to verify this change. -->
<!-- PR-equivalent local checks are `devenv test`, then the `operator:bootstrap`,
`operator:doctor`, and `operator:ci-core` Devenv tasks. -->

## Reviewer Notes

<!-- Anything reviewers should focus on, known limitations, follow-up work, or rollout notes. -->

## Checklist

- [ ] My code follows the [project style guide](https://docs.kubebao.org/contribute/standards/).
- [ ] I have performed a self-review of my own code.
- [ ] I have added or updated tests, or explained why tests are not needed.
- [ ] I have updated documentation, or explained why docs are not needed.
- [ ] I have updated generated artifacts, or confirmed none are affected.
- [ ] I have checked that this change does not log or expose secrets, tokens, credentials, keys, or raw Secret data.
- [ ] I have run the relevant local checks, or documented why they were not run.
- [ ] Any dependent changes have been merged, published, or clearly called out.
