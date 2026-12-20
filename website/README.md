# Documentation website

This directory contains the OpenBao Operator documentation site. Hugo builds the stable minor lines and `next`
without a JavaScript package or browser-bundle dependency graph.

- `content/` is the `next` line and the shared project, release, and contributor pages. It tracks `main`.
- The build reads the 0.7.x manual from the tag or commit pinned in `data/version_lines.yaml`.
  The 0.6.x manual remains a snapshot under `snapshots/0.6.x/`.
- Repository-owned Hugo layouts, CSS, and a small search script; no theme, Node.js, or npm.

## Run locally

```sh
# The devenv shell provides the repository-pinned Hugo version.
devenv shell make docs-serve
```

Open <http://127.0.0.1:1313/>. Stable lines need their source refs locally; run `git fetch origin --tags` if the
build reports a missing ref.

## Build strictly

```sh
devenv shell make docs-build
```

The build:

1. checks that `content/docs/reference/api/` matches `generated/api-reference.md` (`make api-reference` regenerates
   both from `api/v1alpha1`);
2. runs `scripts/fetch-release-lines.sh`, which extracts `website/content/_index.md`, `website/content/docs/`, and
   `website/data/navigation.yaml` from each line with a `sourceRef` into the ignored `release-lines/` directory;
3. builds the site into the ignored `public/` directory;
4. writes the compatibility redirects described in `redirects/`;
5. checks links, fragments, navigation, and duplicate IDs in the rendered HTML.

With a full Git history, the build uses each page's last commit date at the pinned revision.
In a shallow clone, extracted pages show the reading time and omit the Git date.

## Version policy

| Route | Source |
| --- | --- |
| `/` and `/docs/` | Current stable manual from the pinned revision of `release-0.7` |
| `/0.6.x/` | Previous stable line: snapshot in `snapshots/0.6.x/` |
| `/next/` | `content/` on `main`; unreleased behavior, never a stable contract |
| `/releases/`, `/project/`, `/contribute/` | `content/` on `main`, rendered once |

`data/version_lines.yaml` pins each git-built line to a `sourceRef`: its latest release tag, or a later commit on its
`release-X.Y` branch that carries a documentation-only fix. A snapshot line has no `sourceRef`; its tree and its
`data/navigation_<line>.yaml` are frozen on `main`. Layouts and shared pages always come from `main`, so every line
must render with the current templates. Docs link to shared pages with root paths, such as `/releases/0.7.0/`, so a
tree renders the same under any prefix. Patch releases update their minor line; they do not create
a route. Retired lines redirect to their final release note: `/0.5.x/` to 0.5.3 and `/0.4.x/` to 0.4.2. `/latest/`
routes redirect to the equivalent unprefixed stable pages.

Pages deploys from `main` only, and only while the default line's `release` is a published, non-prerelease GitHub
release. Release workflows do not publish the site. Pages preserves the independently published `edge/` and
`nightly/` channel directories.

### Fix stable documentation

For a git-built line:

1. Merge the fix to `main` when it also applies to `next`.
2. Merge the fix to `release-X.Y` in a normal PR.
3. On `main`, set the line's `sourceRef` to the merge commit and run `make docs-build`.

For a snapshot line, edit `snapshots/X.Y.x/` on `main`.

### After a patch release

On `main`, set the line's `sourceRef` and `release` to the new tag, update its `notice`, and add the release page under
`content/releases/`.

A snapshot line moves to git at its next patch release. Before tagging, copy `snapshots/X.Y.x/` to
`website/content/` and `data/navigation_X_Y_x.yaml` to `website/data/navigation.yaml` on `release-X.Y`. After
publication, set the line's `sourceRef` to the tag and its `branch` to `release-X.Y`, point its mount at
`release-lines/X.Y.x/content`, and delete the snapshot and its navigation file.

### After a new minor release

On `main`:

1. Add the `X.Y.x` line to `data/version_lines.yaml` with `sourceRef: "X.Y.0"`, `branch: "release-X.Y"`, and
   `contentRoot: "website/content"`.
2. Add its `release-lines/X.Y.x/content` mount to `hugo.toml` with the project, release, and contributor mounts, and
   make it `defaultContentVersion`.
3. Move the previous line to its prefixed route. Retire the oldest line: remove it from both files and delete its
   snapshot, redirect its routes in `redirects/legacy_redirects.tsv`, and add a retirement callout to its final
   release page.
4. Add the release page under `content/releases/`.

Merge this PR after the GitHub release is published; Pages does not deploy while the default release is unpublished.

## Source boundary

`content/` and `snapshots/` are the hand-written documentation sources on `main`. Do not edit the generated API pages
directly.

See [EDITORIAL.md](EDITORIAL.md) for the authoring, verification, versioning, and quality standard.
