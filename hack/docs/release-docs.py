#!/usr/bin/env python3
"""Preview the documentation for a release candidate and prepare the pull request for a published release.

Both commands build in a temporary clone and write only to a new output directory. They never push, tag,
publish or change the checkout they run from. See website/README.md for the result format.
"""

import argparse
import functools
import hashlib
from html.parser import HTMLParser
import json
import os
from pathlib import Path
import posixpath
import re
import shutil
import subprocess
import sys
import tempfile
from urllib.parse import unquote, urljoin, urlsplit

ROOT = Path(__file__).resolve().parents[2]
REPOSITORY = "kubebao/openbao-operator"
SITE_URL = "https://docs.kubebao.org"
VERSION = re.compile(r"(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-rc\.([1-9]\d*))?")
LINES = "website/data/version_lines.yaml"
HUGO = "website/hugo.toml"
LEDGER = "website/redirects/legacy_redirects.tsv"
RELEASES = "website/content/releases"
API = "website/content/docs/reference/api"
API_PAGES = ("openbaocluster", "openbaorestore", "openbaotenant")
# The manifest, chart, API and code belong to the release pull request.
PATCH_PATHS = re.compile(
    r"CHANGELOG\.md|release-notes/[^/]+\.md|website/(hugo\.toml|data/.+|content/releases/.+|snapshots/.+"
    r"|redirects/legacy_redirects\.tsv)"
)
NOTES_SECTIONS = {
    "upgrade actions": r"(Before upgrading|Upgrad)",
    "compatibility": r".*\bCompatib",
    "security considerations": r".*\bSecurity\b",
    "acknowledgements": r"Acknowledge?ments\b",
}
# Every check that hack/ci/verify-post-release.sh records.
RELEASE_CHECKS = {
    "remote_tag_present", "github_release_published", "github_release_prerelease_flag_verified",
    "required_assets_present", "release_asset_checksums_verified", "checksums_signature_verified",
    "checksums_attestation_verified", "image_tags_match_provenance", "image_signatures_verified",
    "image_attestations_verified", "helm_chart_published", "published_chart_metadata_matches_tag",
    "helm_chart_signature_verified", "helm_chart_attestation_verified", "no_open_release_please_prs",
    "no_stale_release_please_branches", "release_please_pending_label_cleared",
}

# The inputs come from files, so this command cannot prove these points. A maintainer checks them.
OPERATOR_CHECKS = [
    "The evidence file is the artifact of the linked Post-Release Verification run, and that run succeeded.",
    "GitHub returned the tag record for this repository, and the project release key made the signature.",
    "The GitHub Release is still published and is not a prerelease.",
    "The preview evidence reference points to the qualification of this release.",
]


class Rejected(Exception):
    """The inputs or the rendered site do not support the requested operation."""


def require(condition, message):
    if not condition:
        raise Rejected(message)


def parse_version(value):
    match = VERSION.fullmatch(value)
    require(match, f"{value!r} is not an X.Y.Z or X.Y.Z-rc.N version")
    major, minor, patch, candidate = match.groups()
    # A stable version sorts after all of its release candidates.
    return int(major), int(minor), int(patch), int(candidate) if candidate else float("inf")


def line_of(version):
    return "{}.{}.x".format(*parse_version(version))


def git(repo, *args):
    done = subprocess.run(["git", "-C", str(repo), *args], capture_output=True, text=True)
    require(done.returncode == 0, f"git {args[0]} failed: {done.stderr.strip()}")
    return done.stdout


def commit_of(repo, ref):
    return git(repo, "rev-parse", "--verify", "--end-of-options", f"{ref}^{{commit}}").strip()


def tracked(repo, commit, path):
    """Return a file at a commit, or None when that commit does not contain it."""
    if not git(repo, "ls-tree", commit, "--", path):
        return None
    return git(repo, "show", f"{commit}:{path}")


def check_source(repo, commit, version):
    """Require release metadata for this exact version, and return its reviewed notes and changelog section."""
    manifest = tracked(repo, commit, ".release-please-manifest.json")
    require(manifest and json.loads(manifest).get(".") == version, f"source manifest is not {version}")
    chart = tracked(repo, commit, "charts/openbao-operator/Chart.yaml") or ""
    for field in ("version", "appVersion"):
        found = re.search(rf"^{field}:\s*[\"']?([^\"'\s]+)", chart, re.M)
        require(found and found[1] == version, f"source chart {field} is not {version}")

    notes = tracked(repo, commit, f"release-notes/{version}.md")
    require(notes, f"source has no release-notes/{version}.md")
    require(notes.startswith(f"# OpenBao Operator {version}\n"), "release notes title does not match the version")
    highlights = notes.split("\n", 1)[1].split("\n## ", 1)[0].strip()
    require(highlights, "release notes have no highlights before the first section")
    headings = re.findall(r"^## (.+)$", notes, re.M)
    for name, pattern in NOTES_SECTIONS.items():
        require(any(re.match(pattern, heading, re.I) for heading in headings), f"release notes have no {name} section")

    section = changelog_sections(tracked(repo, commit, "CHANGELOG.md") or "").get(version)
    require(section, f"source changelog has no {version} section")
    return notes, section


def changelog_sections(text):
    parts = re.split(r"^(?=## \[?\d)", text, flags=re.M)[1:]
    return {re.match(r"## \[?([^\]\s]+)", part)[1]: part.rstrip() + "\n" for part in parts}


def expected_routes(lines, retired, version, manual):
    """Map every route that a complete result checks to its expected content.

    `lines` starts with the default line and ends with next. `retired` lists the redirected lines.
    `manual` is the commit that the manual is built from.
    """
    default = lines[0]
    labels = [*lines[:-1], "Next"]
    expected = {}
    for name, label in zip(lines, labels):
        prefix = "/" if name == default else f"/{name}/"
        expected[prefix] = f"{label} home"
        expected[f"{prefix}docs/"] = f"{label} manual with version selector {', '.join(labels)}"
    prefix = "/" if line_of(version) == default else f"/{line_of(version)}/"
    for name in API_PAGES:
        expected[f"{prefix}docs/reference/api/{name}/"] = f"API reference from {manual[:12]}"
    expected[f"/releases/{version}/"] = "release notes"
    expected["/releases/"] = f"release history with {version}"
    for item in retired:
        expected[f"/{item['line']}/"] = f"{item['routes']} retired routes redirect to /releases/{item['release']}/"
    return expected


def lines_after(repo, base, version):
    """Return the lines that a release serves on top of a documentation revision, and those that it retires."""
    lines = Lines(tracked(repo, base, LINES) or "")
    default = re.search(r'^defaultContentVersion = "([^"]+)"$', tracked(repo, base, HUGO) or "", re.M)
    require(default and default[1] in lines.blocks, "documentation base has no default line")
    others = [name for name in lines.blocks if name not in (default[1], "next")]
    if line_of(version) in lines.blocks:
        return [default[1], *others, "next"], []
    return [line_of(version), default[1], "next"], [(name, lines) for name in others]


def ledger_retirements(text):
    """Group the redirects of retired lines by line and final release."""
    redirects = {}
    for entry in text.splitlines():
        match = re.fullmatch(r"(/[^\t]+)\t/releases/([^\t]+)/\tretired (\S+) documentation line", entry)
        if match:
            redirects.setdefault((match[3], match[2]), []).append(match[1])
    return dict(sorted(redirects.items()))


def check_lines(repo, base, version, lines, retired, base_routes):
    """Require the served lines and the exact redirects that follow from the recorded documentation base."""
    served, dropped = lines_after(repo, base, version)
    require(lines == served, f"preview is incomplete: its documentation lines must be {', '.join(served)}")
    counts = {key: len(routes) for key, routes in ledger_retirements(tracked(repo, base, LEDGER) or "").items()}
    for name, config in dropped:
        counts[(name, config.get(name, "release"))] = sum(route.startswith(f"/{name}/") for route in base_routes)
    expected = [{"line": name, "release": release, "routes": count} for (name, release), count in sorted(counts.items())]
    require(retired == expected, "preview is incomplete: its retired lines and route counts do not match the documentation base")


@functools.lru_cache(maxsize=None)
def rendered_routes(repo, base):
    """Render a documentation revision in a temporary clone and return its routes."""
    with tempfile.TemporaryDirectory() as directory:
        site = Path(directory) / "site"
        clone(repo, site, base)
        return frozenset(current_routes(site, Path(directory) / "build.log"))


def check_base(repo, recorded, trusted):
    """Require a recorded base from the history that the caller trusts. Rendering a base runs its scripts."""
    done = subprocess.run(["git", "-C", str(repo), "merge-base", "--is-ancestor", recorded, commit_of(repo, trusted)],
                          capture_output=True)
    require(done.returncode == 0, "preview base is not in the history of the selected documentation base")


def check_preview(result, version, tree, base, repo=ROOT, base_routes=None):
    """Require a complete, consistent and passed preview of the tree that is about to be documented.

    The commit can differ from the release commit. The trees must match. The caller selects `base`, a documentation
    revision that it trusts. The recorded base must be that revision or an ancestor, because Hugo and the scripts of the
    recorded base run unless the caller already has its routes.
    """
    require(isinstance(result, dict), "input is not a preview result")
    require(result.get("schema_version") == "1" and result.get("kind") == "preview", "input is not a preview result")
    require(result.get("status") == "passed", f"preview did not pass: {result.get('error') or 'no status'}")
    require(result.get("error", "missing") is None, "preview is inconsistent: a passed result has an error")
    require(result.get("version") == version, f"preview is for {result.get('version')}, not {version}")

    source, recorded, manual, existing, evidence = (
        value if isinstance(value := result.get(name), dict) else {}
        for name in ("source", "base", "manual", "existing_routes", "evidence"))
    require(source.get("tree") == tree, "preview is stale: its source tree does not match")
    for name, value, pattern in (("source commit", source.get("commit"), r"[0-9a-f]{40}"),
                                 ("source tree", tree, r"[0-9a-f]{40}"),
                                 ("manual commit", manual.get("commit"), re.escape(str(source.get("commit")))),
                                 ("base commit", recorded.get("commit"), r"[0-9a-f]{40}"),
                                 ("site digest", result.get("site_digest"), r"sha256:[0-9a-f]{64}"),
                                 ("evidence reference", evidence.get("reference"), r".*\S.*")):
        require(isinstance(value, str) and re.fullmatch(pattern, value), f"preview is incomplete: no valid {name}")
    require(existing.get("missing") == [], "preview is incomplete: existing routes were not checked")
    check_base(repo, recorded["commit"], base)

    lines, retired = result.get("documentation_lines"), result.get("retired_lines")
    if base_routes is None:
        base_routes = rendered_routes(repo, recorded["commit"])
    require(existing.get("checked") == len(base_routes), f"preview is incomplete: its base has {len(base_routes)} routes")
    check_lines(repo, recorded["commit"], version, lines, retired, base_routes)
    routes = result.get("routes")
    require(isinstance(routes, list) and all(isinstance(route, dict) for route in routes), "preview is incomplete: no routes")
    require(all(route.get("status") == "passed" for route in routes), "preview has failed routes")
    expected = list(expected_routes(lines, retired, version, source["commit"]).items())
    actual = [(route.get("route"), route.get("expected")) for route in routes]
    require(actual == expected and result.get("route_count") == len(expected),
            f"preview is incomplete: it does not list the {len(expected)} expected routes exactly once and in order")


def check_tag(record, version, commit, local_object):
    """Require the tag object that GitHub reports as signed, rather than any local tag with the same name."""
    require(record.get("tag") == version, f"tag record is for {record.get('tag')}, not {version}")
    verification = record.get("verification") or {}
    require(verification.get("verified") is True and verification.get("reason") == "valid",
            f"tag signature is not verified: {verification.get('reason')}")
    target = record.get("object") or {}
    require(target.get("type") == "commit" and target.get("sha") == commit, "--source is stale: the signed tag names another commit")
    require(record.get("sha") == local_object, f"local tag {version} is not the signed tag object")


def check_publication(evidence, version):
    """Require successful post-release verification of this stable version."""
    release = evidence.get("release") or {}
    checks = evidence.get("checks") or {}
    require(evidence.get("schema_version") == "1", "unsupported release evidence schema")
    require(evidence.get("repository") == REPOSITORY, "release evidence is for another repository")
    require(evidence.get("version") == version and release.get("tag") == version,
            f"release evidence is for {evidence.get('version')}, not {version}")
    require(release.get("draft") is False and release.get("prerelease") is False, "release is not a published stable release")
    failed = sorted(name for name in RELEASE_CHECKS | set(checks) if checks.get(name) is not True)
    require(not failed, f"release verification did not pass: {', '.join(failed)}")
    require((evidence.get("verification_run") or {}).get("url"), "release evidence has no verification run")


class Lines:
    """Text edits of version_lines.yaml that keep comments and unrelated lines."""

    def __init__(self, text):
        parts = re.split(r'^(?="[^"\n]+":$)', text, flags=re.M)
        self.header = parts[0]
        self.blocks = {re.match(r'"([^"]+)"', part)[1]: part for part in parts[1:]}

    def get(self, line, field):
        match = re.search(rf'^  {field}: "?([^"\n]*)"?$', self.blocks[line], re.M)
        return match[1] if match else None

    def set(self, line, field, value):
        text, count = re.subn(rf"^  {field}: .*$", lambda _: f"  {field}: {value}", self.blocks[line], flags=re.M)
        require(count == 1, f"documentation line {line} has no {field}")
        self.blocks[line] = text

    def text(self):
        return self.header + "".join(self.blocks.values())


def replace_once(text, old, new):
    require(text.count(old) == 1, f"expected exactly one {old!r}")
    return text.replace(old, new)


def promote(site, lines, version, source_ref, base, base_routes):
    """Make a new minor line the default, keep the previous one and retire the rest."""
    hugo_path = site / HUGO
    hugo = hugo_path.read_text()
    line = line_of(version)
    previous = re.search(r'^defaultContentVersion = "([^"]+)"$', hugo, re.M)[1]
    require(parse_version(version) > parse_version(lines.get(previous, "release")),
            f"{version} is older than the current stable line {previous}")
    require(lines.get(previous, "sourceRef"), f"{previous} is a snapshot; move it to a git ref first")
    retired = [name for name in lines.blocks if name not in (previous, "next")]

    lines.set(previous, "state", '"Previous stable"')
    lines.set(previous, "showNotice", "true")
    block = (
        f'"{line}":\n  label: "{line}"\n  release: "{version}"\n  state: "Stable"\n  showNotice: false\n'
        f'  sourceRef: "{source_ref}"\n  branch: "release-{line[:-2]}"\n  contentRoot: "website/content"\n'
        f'  notice: "Documentation for the {line[:-2]} minor line through OpenBao Operator {version}."\n'
    )

    hugo = replace_once(hugo, f'defaultContentVersion = "{previous}"', f'defaultContentVersion = "{line}"')
    weights = "".join(
        f'[versions.{name if name == "next" else json.dumps(name)}]\nweight = {weight}\n\n'
        for weight, name in enumerate((line, previous, "next"), start=1)
    )
    hugo, count = re.subn(r'(?:^\[versions\.[^\]]+\]\nweight = \d+\n\n)+', lambda _: weights, hugo, flags=re.M)
    require(count == 1, "hugo.toml has no single versions list")
    mounts = re.split(r"^(?=\[\[module\.mounts\]\]$)", hugo, flags=re.M)
    kept = []
    for mount in mounts:
        if any(f'versions = ["{name}"]' in mount for name in retired):
            continue
        if f'source = "release-lines/{previous}/content"' in mount:
            kept.append(mount.replace(previous, line))
        elif f'versions = ["{previous}"]' in mount:
            mount = mount.replace(previous, line)
        kept.append(mount)
    require(len(kept) == len(mounts) + 1 - len(retired), "hugo.toml mounts do not match the documentation lines")
    hugo_path.write_text("".join(kept))

    for name in retired:
        retire(site, lines, name, base, base_routes)
        del lines.blocks[name]
    lines.blocks = {line: block, **lines.blocks}


def retire(site, lines, line, base, base_routes):
    """Redirect every route of a retired line to its final release note, and record its source there."""
    release = lines.get(line, "release")
    target = f"/releases/{release}/"
    ledger = site / LEDGER
    entries = ledger.read_text().splitlines()
    kept = []
    for entry in entries:
        fields = entry.split("\t")
        if not entry.startswith("#") and len(fields) > 1:
            if fields[0].startswith(f"/{line}/"):
                continue
            if fields[1].startswith(f"/{line}/"):
                fields[1] = target
        kept.append("\t".join(fields))
    routes = sorted(route for route in base_routes if route.startswith(f"/{line}/"))
    require(routes, f"the current site has no {line} routes")
    ledger.write_text("\n".join(
        kept + [f"{route}\t{target}\tretired {line} documentation line" for route in routes]) + "\n")

    root = lines.get(line, "contentRoot")
    source_ref = lines.get(line, "sourceRef") or base
    page = site / RELEASES / f"{release}.md"
    text = page.read_text()
    if "Retired documentation line" not in text:
        front, body = re.match(r"(---\n.*?\n---\n)(.*)", text, re.S).groups()
        page.write_text(
            f'{front}\n{{{{< callout type="note" title="Retired documentation line" >}}}}\n'
            f"The {line} manual is no longer published. Its final source remains in the repository at\n"
            f"[`{root}`](https://github.com/{REPOSITORY}/tree/{source_ref}/{root}/docs).\n"
            f"Use the current manual and the release notes for upgrade guidance.\n{{{{< /callout >}}}}\n{body}"
        )
    if root.startswith("website/snapshots/"):
        shutil.rmtree(site / root)
        (site / f"website/data/navigation_{line.replace('.', '_')}.yaml").unlink(missing_ok=True)


def edit_release_pages(site, change):
    """Rewrite release pages. `change` receives the version and text of each page."""
    for page in sorted((site / RELEASES).glob("*.md")):
        text = page.read_text()
        updated = change(page.stem, text) if VERSION.fullmatch(page.stem) else text
        if updated != text:
            page.write_text(updated)


def split_code(text):
    """Split a Markdown page into parts, each with a flag that marks fenced and indented code blocks.

    A quote or a list item can contain a block. The block ends with a matching fence or with its container.
    """
    # A thematic break or a heading is a complete block. An underline turns the paragraph above it into a heading.
    single = re.compile(r" {0,3}(?:([-*_])(?: *\1){2,}|#{1,6}(?: .*)?)$")
    underline = re.compile(r" {0,3}(?:-+|=+)$")
    parts = [[False, ""]]
    containers = []  # ">" for a quote, or the indentation of the content of a list item.
    fence, paragraph, empty = None, False, False
    for line in text.splitlines(keepends=True):
        rest = line.expandtabs(4).rstrip()
        lazy = False
        for depth, container in enumerate(containers):
            inside = re.match(r" {0,3}> ?" if container == ">" else rf" {{{container}}}|$", rest)
            if not inside:
                # A paragraph can continue without the prefix of its container.
                lazy = paragraph and rest and not (
                    single.match(rest) or re.match(r" {0,3}(>|(?:[-+*]|\d+[.)])(?: |$)|`{3}|~{3})", rest))
                if not lazy:
                    fence, paragraph = None, False
                    del containers[depth:]
                break
            rest = rest[inside.end():]
        else:
            if empty and not rest:
                containers.pop()  # A blank line ends an item that has no content yet.
        empty = False

        code, complete = fence is not None, False
        if code:
            closer = re.fullmatch(r" {0,3}(`{3,}|~{3,})", rest)
            if closer and closer[1].startswith(fence):
                fence = None
        else:
            while not (code := rest.startswith("    ") and not paragraph):
                complete = single.match(rest) or (paragraph and not lazy and underline.match(rest))
                if complete:
                    break
                opened = re.match(r" {0,3}(?:(>) ?|(?:[-+*]|(\d{1,9})[.)])(?: {1,4}(?=\S)| |$))", rest)
                # Only a list that starts at 1 can interrupt a paragraph.
                if not opened or (paragraph and opened[2] and int(opened[2]) != 1):
                    break
                containers.append(opened[1] or max(opened.end(), len(opened[0].rstrip()) + 1))
                rest, paragraph = rest[opened.end():], False
                empty = not opened[1] and not rest
            opener = re.match(r" {0,3}(`{3,}(?=[^`]*$)|~{3,})", rest)
            if opener and not code:
                code, fence = True, opener[1]
            paragraph = bool(rest) and not code and not complete

        if code != parts[-1][0]:
            parts.append([code, ""])
        parts[-1][1] += line
    return parts


def replace_links(text, prefix, replace):
    """Replace the URLs of Markdown links to a manual below `prefix`. Code and the layout of each link stay unchanged.

    `replace` receives the site part of the URL, the page path and the fragment.
    """
    # The URL can follow spaces, one line break and an angle bracket. A line in a quote starts with ">".
    link = re.compile(r"(?<![`\\])(?P<ticks>`+)(?!`)(?:(?!\n[ \t]*\n).)+?(?<!`)(?P=ticks)(?!`)"
                      r"|(?P<start>(?:(?<!\\)\]\(|^[ \t>]*(?:(?:[-+*]|\d+[.)])[ \t]+)*\[(?:[^\]\\\n]|\\.)+\]:)"
                      r"[ \t]*(?:\n[ \t>]*)?<?)"
                      rf"(?P<site>{re.escape(SITE_URL)}|\.\./\.\.|){re.escape(prefix)}/"
                      r"(?P<path>docs(?:/[^)#\s<>]+?)?/?)(?P<fragment>#[^)\s<>]*)?(?=[)\s>]|\Z)", re.M | re.S)

    def replaced(match):
        if match["path"] is None:
            return match[0]
        return match["start"] + replace(match["site"], match["path"], match["fragment"] or "")

    return "".join(part if code else link.sub(replaced, part) for code, part in split_code(text))


def bind_links(site, lines, default):
    """Point the release pages of an older served line at its own manual. An unversioned link follows the default line."""
    def bind(version, text):
        line = line_of(version)
        if line not in lines.blocks or line == default:
            return text
        return replace_links(text, "", lambda url, path, fragment: f"{url}/{line}/{path}{fragment}")

    edit_release_pages(site, bind)


def archive_of(site, line, release):
    """Return the revision and path that the final release page of a retired line records for its source."""
    page = site / RELEASES / f"{release}.md"
    text = page.read_text() if page.is_file() else ""
    found = re.search(rf"\]\(https://github\.com/{REPOSITORY}/tree/([^/)\s]+)/([^)\s]+)/docs\)", text)
    require("Retired documentation line" in text and found, f"release page {release} records no archive for {line}")
    commit_of(site, found[1])
    return found[1], found[2]


def heading_ids(text):
    """Map the anchors that Hugo gives to the headings of a Markdown page to the anchors on GitHub."""
    ids = {}
    prose = "".join(part for code, part in split_code(text) if not code)
    for heading in re.findall(r"^#+ +(.+?)[ #]*$", prose, re.M):
        name = re.sub(r"[^\w\- ]", "", re.sub(r"\[([^\]]*)\]\([^)]*\)", r"\1", heading).lower()).replace(" ", "-")
        anchor = name
        while anchor in ids.values():
            anchor = f"{name}-{int(anchor[len(name) + 1:] or 0) + 1}"
        # GitHub does not support explicit IDs. It treats them as heading text.
        explicit = re.search(r"\{#([\w-]+)\}$", heading)
        ids[explicit[1] if explicit else anchor] = anchor
    return ids


def archive_links(site):
    """Point release pages at the archived source of retired guides. Their routes only lead to a release note."""
    def archive(line, release, text):
        def archived(_, path, fragment):
            source_ref, root = archive_of(site, line, release)
            name = path.rstrip("/")
            for path in (f"{root}/{name}.md", f"{root}/{name}/_index.md"):
                guide = tracked(site, source_ref, path)
                if guide:
                    anchor = heading_ids(guide).get(fragment[1:]) if fragment else ""
                    require(anchor is not None,
                            f"release notes link to a section that {line} does not contain: {name}{fragment}")
                    return f"https://github.com/{REPOSITORY}/blob/{source_ref}/{path}{anchor and '#' + anchor}"
            raise Rejected(f"release notes link to a page that {line} does not contain: {name}")

        return replace_links(text, f"/{line}", archived)

    for line, release in ledger_retirements((site / LEDGER).read_text()):
        edit_release_pages(site, lambda _, text: archive(line, release, text))


def release_page(repo, commit, version, notes):
    """Use the reviewed page from the source, or derive one from its release notes."""
    page = tracked(repo, commit, f"{RELEASES}/{version}.md")
    if page:
        return page
    title, body = notes.split("\n", 1)
    body = replace_links(body.lstrip("\n"), "", lambda url, path, fragment: f"{url.replace(SITE_URL, '../..')}/{path}{fragment}")
    summary = " ".join(body.split("\n\n", 1)[0].split())
    summary = re.sub(r"\[([^\]]+)\]\([^)]*\)|[*`]", lambda match: match[1] or "", summary)
    summary = re.match(r"(.+?[.!?])(?: |$)|(.+)", summary)[0].strip()
    return (f"---\ntitle: {title[2:]}\ndescription: {json.dumps(summary, ensure_ascii=False)}\nweight: 0\n"
            f"verifiedBy:\n  - release-notes/{version}.md\n---\n\n{body}")


def update_index(site, version):
    path = site / RELEASES / "_index.md"
    text = path.read_text()
    page = (site / RELEASES / f"{version}.md").read_text()
    summary = re.search(r"^description: (.+)$", page, re.M)[1]
    summary = json.loads(summary) if summary.startswith('"') else summary
    card = re.search(r'  <a href="([^"]+)/"><strong>\1</strong><p>.*</p></a>\n', text)
    require(card, "release index has no latest release card")
    if parse_version(version) > parse_version(card[1]):
        text = text.replace(card[0], f'  <a href="{version}/"><strong>{version}</strong><p>{summary}</p></a>\n')
    if f"| [{version}](" not in text:
        rows = re.finditer(r"^\| \[([^\]]+)\]\(.*$", text, re.M)
        older = next((row for row in rows if parse_version(row[1]) < parse_version(version)), None)
        require(older, "release index has no older release")
        url = f"https://github.com/{REPOSITORY}/releases/tag/{version}"
        cell = summary.replace("|", "\\|")
        text = text[:older.start()] + f"| [{version}]({version}/) | [GitHub Release]({url}) | {cell} |\n" + text[older.start():]
    path.write_text(text)


def update_changelog(site, version, section):
    path = site / "CHANGELOG.md"
    text = path.read_text()
    sections = changelog_sections(text)
    if version in sections:
        return
    older = next((name for name in sections if parse_version(name) < parse_version(version)), None)
    require(older, "changelog has no older release")
    start = re.search(rf"^## \[?{re.escape(older)}[\]\s]", text, re.M).start()
    path.write_text(text[:start] + section + "\n" + text[start:])


def apply_release(site, version, commit, source_ref, base, base_routes, notes, section):
    """Edit the site for a release. Existing pages, rows and sections keep their editorial corrections."""
    line = line_of(version)
    lines = Lines((site / LINES).read_text())
    if line not in lines.blocks:
        promote(site, lines, version, source_ref, base, base_routes)
    else:
        current = lines.get(line, "release")
        require(parse_version(version) >= parse_version(current), f"{line} already documents {current}")
        require(lines.get(line, "sourceRef"), f"{line} is a snapshot; move it to a git ref first")
        # A published pin can point at a later documentation fix on the release branch. Keep it.
        if version != current or source_ref != version:
            lines.set(line, "release", f'"{version}"')
            lines.set(line, "sourceRef", f'"{source_ref}"')
            lines.set(line, "notice", json.dumps(lines.get(line, "notice").replace(current, version)))
    (site / LINES).write_text(lines.text())

    default = re.search(r'^defaultContentVersion = "([^"]+)"$', (site / HUGO).read_text(), re.M)[1]
    for name, content in (
        (f"release-notes/{version}.md", notes),
        (f"{RELEASES}/{version}.md", release_page(site, commit, version, notes)),
    ):
        if not (site / name).exists():
            (site / name).write_text(content)
    # Check every release page on every run. New and edited pages can contain these links too.
    bind_links(site, lines, default)
    archive_links(site)
    update_index(site, version)
    update_changelog(site, version, section)


def logged(site, log, *command):
    done = subprocess.run(command, cwd=site, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    with log.open("a") as output:
        output.write(done.stdout)
    require(done.returncode == 0, f"{command[0]} failed:\n" + "\n".join(done.stdout.splitlines()[-20:]))


def current_routes(site, log):
    """List the routes of the unchanged site. The strict checks run on the proposed site."""
    logged(site, log, "bash", "website/scripts/fetch-release-lines.sh")
    logged(site, log, os.environ.get("HUGO", "hugo"), "--source", "website", "--panicOnWarning")
    ledger = (site / LEDGER).read_text().splitlines()
    return routes_in(site / "website/public") | {entry.split("\t")[0] for entry in ledger if entry.startswith("/")}


def routes_in(public):
    return {"/" + path.relative_to(public).as_posix().removesuffix("index.html") for path in public.rglob("index.html")}


class Page(HTMLParser):
    def __init__(self, path):
        super().__init__(convert_charrefs=True)
        self.redirect = self.current = self.menu = None
        self.menus, self.fallbacks = [], []
        self.text, self.links = [], []
        self.noscript = self.label = self.article = False
        self.feed(path.read_text())

    def handle_starttag(self, tag, attrs):
        values = dict(attrs)
        self.article = self.article or tag == "article"
        if self.article and tag == "a" and values.get("href"):
            self.links.append(values["href"])
        if tag == "meta" and values.get("http-equiv") == "refresh":
            self.redirect = values["content"].split("url=", 1)[1]
        if tag == "noscript":
            self.noscript = True
        if tag == "summary" and (values.get("aria-label") or "").startswith("Documentation version, currently "):
            self.current = values["aria-label"].rsplit(" ", 1)[1]
        if tag == "div" and values.get("class") == "version-menu":
            self.menu = []
            menus = self.fallbacks if self.noscript else self.menus
            menus.append((self.current, self.menu))
            self.current = None
        self.label = self.menu is not None and tag == "span"

    def handle_endtag(self, tag):
        self.article = self.article and tag != "article"
        if tag == "div":
            self.menu = None
        if tag == "noscript":
            self.noscript = False
        self.label = False

    def handle_data(self, data):
        self.text.append(data)
        if self.label:
            self.menu.append(data.strip())


def check_routes(site, public, version, manual):
    """Check the routes that a release changes. Return the served lines, the retired lines and the results."""
    default = re.search(r'^defaultContentVersion = "([^"]+)"$', (site / HUGO).read_text(), re.M)[1]
    names = Lines((site / LINES).read_text()).blocks
    lines = [default, *(name for name in names if name not in (default, "next")), "next"]
    labels = [*lines[:-1], "Next"]
    passed = {}

    def page(route):
        path = public / route.strip("/") / "index.html"
        return Page(path) if path.is_file() else None

    for name, label in zip(lines, labels):
        prefix = "/" if name == default else f"/{name}/"
        home, docs = page(prefix), page(f"{prefix}docs/")
        passed[prefix] = home and not home.redirect
        # Older bases have no noscript fallback. When present it must match
        # the primary selector, including the active line and ordering.
        selector = [(label, labels)]
        passed[f"{prefix}docs/"] = docs and docs.menus == selector and docs.fallbacks in ([], selector)

    prefix = "/" if line_of(version) == default else f"/{line_of(version)}/"
    for name in API_PAGES:
        source = tracked(site, manual, f"{API}/{name}.md")
        require(source, f"source has no {name} API reference")
        rendered = page(f"{prefix}docs/reference/api/{name}/")
        text = "".join(rendered.text) if rendered else ""
        headings = [heading.replace("`", "") for heading in re.findall(r"^#+ (.+)$", source, re.M)]
        # Hugo reads the extracted file. Require the recorded revision, not just the same headings.
        built = site / "website/release-lines" / line_of(version) / f"content/docs/reference/api/{name}.md"
        passed[f"{prefix}docs/reference/api/{name}/"] = (
            built.is_file() and built.read_text() == source and headings and all(heading in text for heading in headings))

    release = page(f"/releases/{version}/")
    passed[f"/releases/{version}/"] = release and not release.redirect
    index = page("/releases/")
    passed["/releases/"] = index and version in "".join(index.text)

    retired = []
    for (name, final), sources in ledger_retirements((site / LEDGER).read_text()).items():
        retired.append({"line": name, "release": final, "routes": len(sources)})
        pages = [page(route) for route in sources]
        passed[f"/{name}/"] = all(item and item.redirect == f"/releases/{final}/" for item in pages)

    expected = expected_routes(lines, retired, version, manual)
    return lines, retired, [{"route": route, "expected": content, "status": "passed" if passed.get(route) else "failed"}
                            for route, content in expected.items()]


def site_path(page, link):
    """Return the normalized path that a link on a page of this site opens, or None for another site."""
    url = urlsplit(urljoin(f"{SITE_URL}{page}", link))
    default_port = {"http": 80, "https": 443}.get(url.scheme)
    if not default_port or url.hostname != urlsplit(SITE_URL).hostname or url.port not in (None, default_port):
        return None
    return posixpath.normpath("/" + unquote(url.path).lstrip("/")).rstrip("/") + "/"


def check_release_links(site, public):
    """Reject rendered release pages that link to a retired guide, or from an older line to the default manual."""
    default = re.search(r'^defaultContentVersion = "([^"]+)"$', (site / HUGO).read_text(), re.M)[1]
    older = set(Lines((site / LINES).read_text()).blocks) - {default}
    retired = [f"/{line}/docs/" for line, _ in ledger_retirements((site / LEDGER).read_text())]
    wrong = []
    for path in sorted((public / "releases").glob("*/index.html")):
        version = path.parent.name
        if VERSION.fullmatch(version):
            prefixes = (*retired, "/docs/") if line_of(version) in older else tuple(retired)
            for link in Page(path).links:
                target = site_path(f"/releases/{version}/", link)
                if target and target.startswith(prefixes):
                    wrong.append(f"{version}: {link}")
    require(not wrong, f"release pages link to the wrong manual: {', '.join(wrong[:20])}")


def deployed_checks(routes, retirements):
    """List what to check on the public site after an authorized deployment, with every retired route."""
    summaries = {f"/{line}/" for line, _ in retirements}
    expected = [(route["route"], route["expected"]) for route in routes if route["route"] not in summaries]
    expected += [(route, f"redirect to {SITE_URL}/releases/{release}/")
                 for (_, release), sources in retirements.items() for route in sources]
    return [{"url": SITE_URL + route, "expected": content, "status": "pending"} for route, content in expected]


def site_digest(public):
    digest = hashlib.sha256()
    for path in sorted(path for path in public.rglob("*") if path.is_file()):
        digest.update(f"{path.relative_to(public).as_posix()}\0{hashlib.sha256(path.read_bytes()).hexdigest()}\n".encode())
    return "sha256:" + digest.hexdigest()


def clone(repo, directory, commit):
    git(repo, "clone", "--quiet", "--shared", "--no-checkout", str(repo), str(directory))
    # The build needs the site, its Make target and the release notes. Root files are always included.
    git(directory, "sparse-checkout", "set", "website", "release-notes", "mk", "hack")
    git(directory, "checkout", "--quiet", "--detach", commit)


def run(args, output, result):
    version = args.version
    stable = args.command == "prepare"
    parsed = parse_version(version)
    if stable:
        require(parsed[3] == float("inf"), "a release candidate cannot change the stable documentation")
    require(re.fullmatch(r"[0-9a-f]{40}", args.source), "--source must be a full commit SHA")
    commit = commit_of(ROOT, args.source)
    tree = git(ROOT, "rev-parse", f"{commit}^{{tree}}").strip()
    base = commit_of(ROOT, args.base)
    result["source"] = {"commit": commit, "tree": tree}
    result["base"] = {"commit": base}
    notes, section = check_source(ROOT, commit, version)

    if stable:
        raw = args.evidence.read_bytes()
        evidence = json.loads(raw)
        check_publication(evidence, version)
        local_object = git(ROOT, "rev-parse", "--verify", f"refs/tags/{version}").strip()
        check_tag(json.loads(args.tag_record.read_text()), version, commit, local_object)
        # This check renders the recorded base. Run it only for a verified release.
        check_preview(json.loads(args.preview.read_text()), version, tree, base, ROOT)
        result["evidence"] = {"reference": evidence["verification_run"]["url"],
                              "digest": "sha256:" + hashlib.sha256(raw).hexdigest(),
                              "tag_object": local_object}

    with tempfile.TemporaryDirectory() as directory:
        site = Path(directory) / "site"
        clone(ROOT, site, base)
        log = output / "build.log"
        base_routes = current_routes(site, log)
        apply_release(site, version, commit, version if stable else commit, base, base_routes, notes, section)
        git(site, "add", "--all")
        changed = git(site, "diff", "--cached", "--name-only", "--no-renames", base).splitlines()
        unexpected = [name for name in changed if not PATCH_PATHS.fullmatch(name)]
        require(not unexpected, f"documentation changes outside its paths: {', '.join(unexpected)}")
        logged(site, log, "make", "docs-build")
        public = site / "website/public"
        # A corrected pin can point at a documentation fix after the release.
        manual = commit_of(site, Lines((site / LINES).read_text()).get(line_of(version), "sourceRef"))
        require(git(site, "merge-base", commit, manual).strip() == commit, "the documentation pin does not descend from --source")
        result["manual"] = {"commit": manual}
        lines, retired, routes = check_routes(site, public, version, manual)
        check_release_links(site, public)
        result.update(documentation_lines=lines, retired_lines=retired, routes=routes)
        result["route_count"] = len(result["routes"])
        missing = sorted(base_routes - routes_in(public))
        result["existing_routes"] = {"checked": len(base_routes), "missing": missing}
        result["site_digest"] = site_digest(public)
        shutil.copytree(public, output / "public")
        failed = [route["route"] for route in result["routes"] if route["status"] != "passed"]
        require(not failed, f"route checks failed: {', '.join(failed[:20])}")
        require(not missing, f"existing routes disappeared; add redirects to the ledger: {', '.join(missing[:20])}")
        if stable:
            result["operator_checks"] = OPERATOR_CHECKS
            result["deployed_checks"] = deployed_checks(routes, ledger_retirements((site / LEDGER).read_text()))
            result["changed_files"] = changed
            patch = subprocess.run(["git", "-C", str(site), "diff", "--cached", "--binary", "--no-ext-diff", "--no-color", base],
                                   check=True, capture_output=True).stdout
            (output / "docs.patch").write_bytes(patch)
        else:
            # A reader must accept every preview that reports success.
            check_preview({**result, "status": "passed"}, version, tree, base, ROOT, base_routes)


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    commands = parser.add_subparsers(dest="command", required=True)
    for name, text in (("preview", "build the site as it would look after this release"),
                       ("prepare", "write the documentation patch for a published stable release")):
        command = commands.add_parser(name, help=text)
        command.add_argument("--version", required=True)
        command.add_argument("--source", required=True,
                             help="full 40-character commit SHA: the candidate, or the commit that the release tag names")
        command.add_argument("--base", default="HEAD", help="documentation revision to change (default: HEAD)")
        command.add_argument("--output", required=True, type=Path, help="new directory for the site and result.json")
        if name == "preview":
            command.add_argument("--evidence-ref", required=True, help="reference to record, such as the qualification run URL")
        else:
            command.add_argument("--preview", required=True, type=Path, help="result.json of the matching preview")
            command.add_argument("--evidence", required=True, type=Path, help="post-release-verification.json")
            command.add_argument("--tag-record", required=True, type=Path, help="GitHub API record of the signed tag object")
    args = parser.parse_args(argv)
    try:
        args.output.mkdir(parents=True)
    except FileExistsError:
        parser.error(f"output directory already exists: {args.output}")
    result = {"schema_version": "1", "kind": args.command, "version": args.version, "status": "failed", "error": None,
              "source": None, "base": None, "manual": None, "documentation_lines": None, "retired_lines": None, "routes": [],
              "route_count": 0, "existing_routes": None, "site_digest": None,
              "evidence": {"reference": getattr(args, "evidence_ref", None)}}
    try:
        run(args, args.output, result)
        result["status"] = "passed"
    except (Rejected, OSError, ValueError, TypeError, AttributeError, subprocess.CalledProcessError) as error:
        result.update(status="failed", error=str(error) or type(error).__name__)
        print(f"error: {error}", file=sys.stderr)
    (args.output / "result.json").write_text(json.dumps(result, indent=2) + "\n")
    print(f"{args.command} {args.version}: {result['status']} ({args.output / 'result.json'})")
    return 0 if result["status"] == "passed" else 1


if __name__ == "__main__":
    sys.exit(main())
