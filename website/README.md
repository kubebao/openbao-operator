# Documentation website

This repository owns the OpenBao Operator handbook, its release lines and the Pages deployment.
Hugo uses the layouts, shortcodes, CSS and JavaScript from [kubebao/docs](https://github.com/kubebao/docs).
The pinned renderer ships in [`_vendor/`](_vendor/), so local builds and release previews work offline.

- `content/` is the `next` line and the shared project, release, and contributor pages. It tracks `main`.
- The build reads each stable manual from the tag or commit pinned in `data/version_lines.yaml`. A line without a
  pin is a snapshot under `snapshots/`.
- `hugo.toml` selects the content, navigation and output formats for each line. The operator also owns the
  generated API reference, static files and redirect ledger.

## Run locally

```sh
# The devenv shell provides the repository-pinned Hugo version.
devenv shell make docs-serve
```

Open <http://127.0.0.1:1313/>. Edit a page under `content/docs/` and check its live preview under `/next/docs/`.
If a stable line reports a missing ref, check its `sourceRef` and `branch` in
[`data/version_lines.yaml`](data/version_lines.yaml). Fetch release tags with `git fetch origin --tags`.
For a documentation fix pinned to a commit, fetch the branch that contains it, for example
`git fetch origin release-0.7`.

## Build strictly

```sh
devenv shell make docs-build
```

The build checks `content/docs/reference/api/` against `generated/api-reference.md`. Run `make api-reference`
to regenerate both from `api/v1alpha1`. The build extracts each pinned manual and its navigation into
`release-lines/`, then renders the site into `public/`. It applies the [redirect ledger](redirects/README.md)
and checks links, fragments, navigation and duplicate IDs. Git ignores both output directories.

With full Git history, the build looks up the last change to each page. Markdown pages from a release ref name
that ref. Next and snapshot pages show their last commit only when the file matches the committed version.
Live previews omit these page revisions because the content can change while Hugo runs. Shallow clones also
omit them and the dates for extracted pages.

## Update the renderer

Make presentation changes in [kubebao/docs](https://github.com/kubebao/docs/blob/main/CONTRIBUTING.md).
Run these commands from the operator repository root with the pinned Hugo and Go versions. Replace the example
commit ID with the full SHA of the reviewed renderer change. The update needs access to the module and its checksums.

```sh
renderer_commit=c9020fc8d84bb947d32dfc573c4af06d0ff6d212
cd website
hugo mod get "github.com/kubebao/docs@$renderer_commit"
hugo mod tidy
hugo mod verify
hugo mod vendor
cd ..
make docs-build
```

Review and commit [`go.mod`](go.mod), [`go.sum`](go.sum) and the regenerated `_vendor/` together. The
version in [`_vendor/modules.txt`](_vendor/modules.txt) must match `website/go.mod`. Check the changed files
against the reviewed revision. Only `renderer/layouts` and `renderer/assets` belong in the module mount.
Keep the operator's release selection and Pages workflow here.

## Check the manual formats

Hugo renders each manual page as HTML and as `index.md` from the same versioned source. The root
`/llms.txt` lists the available operator versions. Each manual has a task index under its own prefix,
such as `/docs/llms.txt` or `/next/docs/llms.txt`. Indexes link to canonical pages and exclude redirects.
The HTML link and the copy button use the same file. Viewing Markdown requires no JavaScript.

After `make docs-build`, check the output in `website/public/`.

1. Choose a version in `llms.txt`. Follow its index to a task and confirm the release label and canonical
   URL. For Next, check the unreleased warning. Follow a link in the procedure and verify the version.
2. Compare the HTML article and Markdown side by side. Check step order, warnings, code indentation and
   the boundaries between observations and writes. Preserve the exact text of every command.
3. Compare inline code in the generated API reference with the HTML. Check the `serviceAccountName`
   pattern in `OpenBaoRestore` on each line. Link resolution must preserve literal text such as `](`
   in validation patterns and code blocks.
4. Test the task from the HTML page with the keyboard. Check both the Markdown link and copy action.
   Without clipboard access or JavaScript, the link must still work.

When adding a shortcode in `kubebao/docs`, provide a plain-text rendering in `renderer/layouts/shortcodes/`
for the `Markdown` output.
Check the matching entry in the release line's `index.json`. Search results must use the HTML text.
With Hugo 0.164.0, naming this format `Handbook` made search include Markdown fences and callout markup.
Keep generated files out of the source tree.

## Version policy

| Route | Source |
| --- | --- |
| `/` and `/docs/` | Current stable line, from its pinned revision |
| `/X.Y.x/` | Previous stable line, from its pinned revision or snapshot |
| `/next/` | `content/` on `main`; unreleased behavior, never a stable contract |
| `/releases/`, `/project/`, `/contribute/` | `content/` on `main`, rendered once |

`data/version_lines.yaml` pins each git-built line to a `sourceRef`: its latest release tag, or a later commit on its
`release-X.Y` branch that carries a documentation-only fix. A snapshot line has no `sourceRef`; its tree and its
`data/navigation_<line>.yaml` are frozen on `main`. Every line uses the same pinned renderer and the shared
pages from `main`. Docs link to shared pages with root paths, such as `/releases/0.7.0/`, so a
tree renders the same under any prefix. Patch releases update their minor line; they do not create
a route. Each route of a retired line redirects to its final release note. `/latest/` routes redirect to the
equivalent unprefixed stable pages.

Pages deploys from `main` only, and only while the default line's `release` is a published, non-prerelease GitHub
release. Release workflows do not publish the site. Pages preserves the independently published `edge/` and
`nightly/` channel directories.

### Fix stable documentation

For a git-built line:

1. Merge the fix to `main` when it also applies to `next`.
2. Merge the fix to `release-X.Y` in a normal PR.
3. On `main`, set the line's `sourceRef` to the merge commit and run `make docs-build`.

For a snapshot line, edit `snapshots/X.Y.x/` on `main`.

### Preview a release

`hack/docs/release-docs.py preview` shows how the site will look after a release. It works for a stable version or a
release candidate (RC). The source must be a commit whose manifest and chart already carry the version. It must also
contain the changelog section and the reviewed `release-notes/X.Y.Z.md`.

The notes need highlights before the first heading and sections for upgrade actions, compatibility, security
considerations and acknowledgements. Start the upgrade heading with "Before upgrading" or "Upgrade". Include
"Compatibility" and "Security" in those headings. If the source has no `website/content/releases/X.Y.Z.md`, the
command derives that page from the notes.

`--source` selects the candidate, and `--base` selects the documentation that the release changes. For a stable
version, use a base from the history of `main`. Otherwise, `prepare` rejects the preview.

The Release Candidate workflow qualifies the merge commit that GitHub creates for the PR. A checkout of `main` does not
contain this commit. Fetch it before you merge the PR, because GitHub removes the merge ref when the PR closes:

1. Update `main` and the release tags:

   ```sh
   git switch main
   git pull --ff-only --tags origin main
   ```

2. Read the merge ref and commit that the successful Release Candidate run used:

   ```sh
   run=<Release Candidate run ID>
   gh api "repos/kubebao/openbao-operator/actions/runs/${run}" --jq '
     select(.name == "Release Candidate" and .conclusion == "success")
     | .head_sha, (.referenced_workflows | map(.ref, .sha) | unique[])'
   ```

   The command prints three lines: the PR head, the qualified merge commit and `refs/pull/<PR>/merge`. Stop if it prints
   anything else, or if the first line is not the current head of the PR.
3. Fetch the merge ref, and preview only if it still names the qualified commit:

   ```sh
   pr=<PR number>
   qualified=<qualified merge commit>
   git fetch origin "refs/pull/${pr}/merge" &&
     test "$(git rev-parse FETCH_HEAD)" = "${qualified}" &&
     python3 hack/docs/release-docs.py preview \
       --version X.Y.Z \
       --source "${qualified}" \
       --evidence-ref "https://github.com/kubebao/openbao-operator/actions/runs/${run}" \
       --output <new directory>
   ```

If the fetch or the comparison fails, no preview starts. The PR or its base changed after qualification, or the PR is
closed. Do not use the new merge commit. Qualify the current PR again and use the new run.

The command needs Hugo, the full Git history and the release tags. It builds the committed site at `--base`, which
defaults to `HEAD`, in a temporary clone. It writes these files to the output directory:

- `public/` is the rendered site.
- `build.log` is the build output.
- `result.json` is the result. A failed run exits with status 1 and records `error`.

| Field in `result.json` | Content |
| --- | --- |
| `schema_version`, `kind`, `version` | `"1"`, `preview` or `prepare`, and the requested version |
| `status`, `error` | `passed` or `failed`, and the reason for a failure |
| `source`, `base` | Commit and tree of the release, and commit of the documentation it changes |
| `manual` | Commit that the manual is built from. A corrected pin can be later than the release commit in `source`. |
| `documentation_lines` | Lines in the version selector. The default line is first and `next` is last. |
| `retired_lines` | Each retired line with its final release and number of redirected routes |
| `routes`, `route_count` | Each checked route with its expected content and status, and the number of routes |
| `existing_routes` | Number of current routes checked, and any that would disappear |
| `site_digest` | SHA-256 digest of the rendered files |
| `evidence.reference` | The supplied reference |

A reader must reject a result unless it passed for the same version and source tree, and is complete. The served and
retired lines and their route counts must match the recorded base commit. The source commit can differ from the release
commit when their trees match.

Use `check_preview` in the script as the reference. It renders the recorded base again to count its routes, so it needs
Hugo and a checkout that contains the base commit and the pinned revisions. Rendering runs scripts from that commit.
The caller must therefore pass a documentation revision that it trusts, such as the reviewed head of `main`. Never take
this revision from the result. The reader rejects a recorded base that is not this revision or one of its ancestors
before it runs anything. The counts still come from the recorded base, so a preview stays valid when `main` moves.
The files in `hack/docs/testdata/release-docs/` are synthetic examples of a passed, a failed and a stale result.

### After a stable release

After publication and successful post-release verification, prepare the documentation change for `main`:

1. Save GitHub's record of the signed tag:

   ```sh
   git fetch origin "refs/tags/X.Y.Z:refs/tags/X.Y.Z"
   gh api "repos/kubebao/openbao-operator/git/tags/$(git rev-parse refs/tags/X.Y.Z)" > tag.json
   ```

2. Download `post-release-verification.json` from the Post-Release Verification run.
3. From a current checkout of `main`, prepare the change with the passed preview of the same source tree:

   ```sh
   python3 hack/docs/release-docs.py prepare \
     --version X.Y.Z \
     --source <full commit SHA of the release tag> \
     --preview <preview directory>/result.json \
     --evidence post-release-verification.json \
     --tag-record tag.json \
     --output <new directory>
   ```

4. Complete the checks in `operator_checks`. The command compares files offline. It cannot prove where they came from.
5. Create a branch from the base commit in `result.json` and apply `docs.patch` with `git apply --index`. Review the
   rendered site, correct the wording and open a pull request.
6. After the maintainer merges the pull request and Pages deploys, check each URL in `deployed_checks`. The list
   contains every route of every retired line with the release page that it must redirect to. For an API reference,
   compare the commit in `expected` with the `Documentation line` entry in the build log of the Pages run.

The command validates its inputs in this order:

1. It rejects RCs, failed or incomplete evidence, and a local tag that differs from the signed tag.
2. It rejects a preview that failed, has another version or source tree, or has a base outside the history of `--base`.
3. It renders the recorded base, and rejects a preview whose lines, redirects, routes or counts do not match it.
4. It renders the documentation change with the strict checks and writes the patch.

It runs no script from the repository before the third step. It never pushes, opens a pull request, merges or deploys.

| Checked offline | Checked by the maintainer |
| --- | --- |
| The evidence records a published stable release with every verification check passed. | The evidence is the artifact of the linked run, and that run succeeded. |
| GitHub's tag record reports a valid signature. It names the source commit and the same tag object as the local tag. | GitHub returned the record, and the project release key made the signature. |
| The preview passed, is complete and has the same source tree as the tag. | The preview reference points to the qualification of this release. |
| The patch changes only documentation, the changelog and release notes. | The release is still published, and the content is ready to merge. |

A patch release updates the pin and notice of its minor line. A new minor release becomes the default line at `/docs/`
and moves the previous line to its prefix. It also retires the oldest line: every route redirects to the final release
note, and a snapshot is deleted. The final release page records the archived source.

Every run also corrects Markdown links in the release pages:

- On a page of an older line that is still published, a link to `/docs/` moves to the manual of that line.
- A link to a guide on a retired line moves to its archived source. The command fails if the page or section is missing.

After it renders the site, the command rejects a release page that still links to a retired guide, or from an older line
to the default manual. Correct that link on the page.

Other text, code, links and the signed `release-notes/X.Y.Z.md` stay as they are. Published manuals can still link to
sections of a retired line. Those links follow the redirects. On other pages, such as `next` and the contributor
guide, the strict build rejects them. Before a line retires, change these links on `main` to the current manual or to
an archived source.

To update the change after `main` moves or a reviewer edits it, commit the edits and run `prepare` again with
`--base <branch>`. Review the branch first, because the command runs its build scripts. Existing release pages, index
entries, changelog sections and pins stay as they are. The new patch contains only what is missing. If the result lists
a route that would disappear, add a redirect to the ledger first.

A line that is still a snapshot must move to git before its next patch release. Before tagging, copy `snapshots/X.Y.x/`
to `website/content/` and `data/navigation_X_Y_x.yaml` to `website/data/navigation.yaml` on `release-X.Y`. Then replace
the snapshot on `main` with a `sourceRef` and a `release-lines/X.Y.x/content` mount.

Pages does not deploy while the default release is unpublished.

## Source boundary

`content/` and `snapshots/` are the hand-written documentation sources on `main`. Do not edit the generated API pages
directly.

See [EDITORIAL.md](EDITORIAL.md) for the authoring, verification, versioning, and quality standard.
