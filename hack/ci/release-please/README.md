# Pinned release-please CLI

The exact-version release wrapper uses release-please 17.12.1 on Node.js 24 in CI. Its package requires Node.js 22
or newer. Install the locked dependencies with `npm ci --ignore-scripts --prefix hack/ci/release-please`.
Run `node hack/ci/release-please/test-dependencies.cjs` to test file discovery and release note parsing with local
fixtures. The exact-version workflow runs these checks after installation, before it requests a GitHub App token.

The scoped override selects minimatch 11.0.8 for `@google-automations/git-file-utils`. This version includes fixes for
[GHSA-g3hv-75wg-m249](https://github.com/advisories/GHSA-g3hv-75wg-m249),
[GHSA-cf2h-pxjq-68xw](https://github.com/advisories/GHSA-cf2h-pxjq-68xw),
[GHSA-c859-jr93-m5j4](https://github.com/advisories/GHSA-c859-jr93-m5j4), and
[GHSA-hqmv-qgp3-jx75](https://github.com/advisories/GHSA-hqmv-qgp3-jx75).
The upstream parent still requests minimatch 10.x. Keep the release-please version and wrapper compatibility pin
aligned. Remove the override when the parent accepts a fixed version and the locked dependency tree excludes
the affected versions.
