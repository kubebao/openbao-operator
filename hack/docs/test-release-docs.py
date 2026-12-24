#!/usr/bin/env python3
"""Rehearse release documentation with local fixtures. Needs Hugo, full history and tag 0.7.1; never uses the network."""

from concurrent.futures import ThreadPoolExecutor
import contextlib
import copy
import importlib.util
import io
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

ROOT = Path(__file__).resolve().parents[2]
TESTDATA = ROOT / "hack/docs/testdata/release-docs"
sys.dont_write_bytecode = True


def load(name, path):
    spec = importlib.util.spec_from_file_location(name, ROOT / path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


docs = load("release_docs", "hack/docs/release-docs.py")
checker = load("check_rendered_site", "website/scripts/check-rendered-site.py")

# Fixed inputs keep the rehearsal stable while main moves.
SITE = "6186cc8ed081f108b3151e301d9ae23fa4517509"
RELEASED = "7d0bb98920521b75083fb8ae9d7b0bbdcd199e09"  # 0.7.1
TAGS = {"0.7.1": "0d4ceaeea644cadff89c6ae4527ae2380d7edcac"}  # The signed tag object on GitHub.
UNTOUCHED = (".release-please-manifest.json", "charts", "api", "config")
# A caller such as a Git hook can set GIT_DIR or GIT_INDEX_FILE. Remove them for this process and every command that it starts.
# The fixtures must not write to that repository.
for name in subprocess.run(["git", "rev-parse", "--local-env-vars"], check=True, capture_output=True, text=True).stdout.split():
    os.environ.pop(name, None)
ENV = {**os.environ, "GIT_CONFIG_GLOBAL": os.devnull, "GIT_CONFIG_NOSYSTEM": "1",
       "GIT_AUTHOR_NAME": "Fixture", "GIT_AUTHOR_EMAIL": "fixture@example.com",
       "GIT_COMMITTER_NAME": "Fixture", "GIT_COMMITTER_EMAIL": "fixture@example.com"}

NOTES = """# OpenBao Operator {version}

OpenBao Operator {version} is a synthetic release for the documentation rehearsal. It changes nothing.

## Security considerations

Review the [threat model](https://docs.kubebao.org/docs/security/threat-model/).

## Before upgrading from 0.7.1

Follow the [operator upgrade guide](https://docs.kubebao.org/docs/operate/upgrade-operator/).

If you still run 0.6, use its [restore guide](https://docs.kubebao.org/0.6.x/docs/operate/restore/#restore-larger-snapshots).

## Compatibility and release artifacts

See the [compatibility matrix](https://docs.kubebao.org/docs/reference/compatibility/).

## Acknowledgements

Thank you to everyone who contributed.
"""


# A page that a reviewer already corrected in the release pull request.
REVIEWED_PAGE = """---
title: OpenBao Operator 0.8.0-rc.1
description: Reviewed release page.
weight: 0
---

Corrected text about `/0.6.x/docs/` stays. See the [current guide](../../docs/operate/upgrade-operator/),
the [restore guide](../../0.6.x/docs/operate/restore/#restore-larger-snapshots),
the [upgrade guide](/0.6.x/docs/operate/upgrades/) and the [old manual](https://docs.kubebao.org/0.6.x/docs/).
Another site has [its own guide](https://example.com/0.6.x/docs/operate/restore/).
"""


# Code examples with literal links, in every container that Markdown allows. Real links follow each of them.
CODE_LINKS = "[Code](../../docs/) [Code](/0.6.x/docs/)"
CODE_BLOCKS = {
    "bullet": f"- ~~~md\n  {CODE_LINKS}\n  ~~~",
    "other bullets": f"* ```md\n  {CODE_LINKS}\n  ```\n+ ~~~\n  {CODE_LINKS}\n  ~~~",
    "ordered item": f"1. ```md\n   {CODE_LINKS}\n   ```\n2) ~~~\n   {CODE_LINKS}\n   ~~~",
    "wide ordered item": f"10. ~~~\n    {CODE_LINKS}\n    ~~~",
    "nested items": f"- Item\n  1. ~~~\n     {CODE_LINKS}\n     ~~~",
    "later paragraph of an item": f"1. Item\n\n   ```md\n   {CODE_LINKS}\n   ```",
    "quote": f"> ~~~md\n> {CODE_LINKS}\n> ~~~",
    "item in a quote": f"> - ```\n>   {CODE_LINKS}\n>   ```",
    "quote in an item": f"- > ~~~\n  > {CODE_LINKS}\n  > ~~~",
    "indented fence": f"   ```md\n{CODE_LINKS}\n  ```",
    "longer closer": f"```md\n{CODE_LINKS}\n`````",
    "shorter closer": f"~~~~\n~~~\n{CODE_LINKS}\n~~~~",
    "other character": f"```\n~~~\n{CODE_LINKS}\n```",
    "closer with text": f"~~~\n~~~ md\n{CODE_LINKS}\n~~~",
    "indented closer": f"```\n    ```\n{CODE_LINKS}\n```",
    "blank lines": f"- ~~~\n\n  {CODE_LINKS}\n\n  {CODE_LINKS}\n  ~~~",
    "end of an item": f"- ~~~\n  {CODE_LINKS}",
    "end of a quote": f"> ```\n> {CODE_LINKS}",
    "indented code": f"Text.\n\n    {CODE_LINKS}\n\n    {CODE_LINKS}",
    "indented code in an item": f"- Item\n\n      {CODE_LINKS}",
    # These lines end a paragraph, so indented code can follow them without a blank line.
    **{f"code after {line!r}": f"Text.\n\n{line}\n    {CODE_LINKS}" for line in (
        "---", "***", "___", "- - -", "* * *", "_ _ _", "  ----  ", "*     *     *", "# Title", "> ---",
        "Title\n---", "Title\n===", "Title\n-", "Title\n  =  ")},
    "code after a break in an item": f"- * * *\n      {CODE_LINKS}",
    # A blank line directly after an empty marker ends the item.
    "code after an empty bullet": f"-\n\n    {CODE_LINKS}",
    "code after an empty ordered item": f"1. First\n2.\n\n    {CODE_LINKS}",
    "code after an empty bullet in a quote": f"> -\n>\n>     {CODE_LINKS}",
    "code after a number in a paragraph": f"Version\n10. Text\n\n    {CODE_LINKS}",
    "code after a heading in a quote": f"> Title\n> ===\n>     {CODE_LINKS}",
}
PROSE_BLOCKS = {
    "paragraph": "{0}", "continued line": "Text\n    {0}", "item": "- Item\n\n  {0}", "deep item": "1.  Item\n\n    {0}",
    "nested item": "- Item\n  - Item\n\n    {0}", "continued item": "1.  Item\ncontinues\n\n    {0}", "quote": "> {0}",
    "text after a number in a paragraph": "Version\n10. Text\n        {0}",
    "item that starts on the next line": "-\n  {0}\n\n  {0}",
    # These lines look similar, but they are paragraph text.
    **{f"text after {line!r}": f"{line}\n    {{0}}" for line in ("===", "--", "#Title", "- -", "> Title\n===", "--- text")},
}


def publication(version):
    return {
        "schema_version": "1", "repository": docs.REPOSITORY, "version": version,
        "verification_run": {"id": "1", "url": "https://example.com/runs/1"},
        "release": {"tag": version, "draft": False, "prerelease": False},
        "checks": {name: True for name in docs.RELEASE_CHECKS},
    }


def tag_record(version, commit, tag_object):
    return {"tag": version, "sha": tag_object, "object": {"type": "commit", "sha": commit},
            "verification": {"verified": True, "reason": "valid"}}


def fixture_git(directory, *args):
    # Detached maintenance could still write to a repository while a test removes its directory.
    return subprocess.run(["git", "-c", "maintenance.auto=false", *args], cwd=directory, env=ENV, check=True, capture_output=True, text=True).stdout


def fixture_clone(source, target):
    """Clone with the historical 0.7.1 tag only. The fixture creates its own tags for later releases."""
    fixture_git(target.parent, "clone", "--quiet", "--shared", "--no-checkout", "--no-tags", str(source), str(target))
    fixture_git(target, "fetch", "--quiet", "--no-tags", "origin", "refs/tags/0.7.1:refs/tags/0.7.1")
    fixture_git(target, "remote", "remove", "origin")


class FixtureTest(unittest.TestCase):
    def test_source_tags_stay_unchanged(self):
        """The rehearsal must keep working after the real 0.8.0 tag exists."""
        with tempfile.TemporaryDirectory() as directory:
            source, target = Path(directory) / "source", Path(directory) / "target"
            fixture_git(directory, "clone", "--quiet", "--shared", "--no-checkout", str(ROOT), str(source))
            fixture_git(source, "tag", "--no-sign", "--force", "-a", "0.8.0", "-m", "published", SITE)
            before = fixture_git(source, "show-ref", "--tags")

            fixture_clone(source, target)
            self.assertEqual(f"{TAGS['0.7.1']} refs/tags/0.7.1\n", fixture_git(target, "show-ref", "--tags"))
            fixture_git(target, "tag", "--no-sign", "-a", "0.8.0", "-m", "synthetic", RELEASED)
            self.assertEqual(RELEASED, fixture_git(target, "rev-parse", "0.8.0^{commit}").strip())
            self.assertEqual(before, fixture_git(source, "show-ref", "--tags"))

    def test_fixture_starts_no_background_maintenance(self):
        with tempfile.TemporaryDirectory() as directory:
            trace, target = Path(directory) / "trace.json", Path(directory) / "target"
            with mock.patch.dict(ENV, GIT_TRACE2_EVENT=str(trace)), mock.patch.object(RehearsalTest, "repo", target, create=True):
                fixture_clone(ROOT, target)
                (target / "page.md").write_text("synthetic\n")
                RehearsalTest.commit("fixture: trace")
            events = [json.loads(line) for line in trace.read_text().splitlines()]
            commands = [event["argv"] for event in events if event["event"] in ("start", "child_start")]
            for name in ("fetch", "commit"):
                self.assertTrue(any(name in command for command in commands), commands)
            # Git starts `maintenance run --auto`, or `gc --auto` in older versions, before it decides if there is work.
            self.assertEqual([], [command for command in commands if {"maintenance", "gc"} & set(command)])

    def test_fixture_does_not_write_to_the_repository_of_the_caller(self):
        def files(caller):
            return {str(path.relative_to(caller)): path.read_bytes() for path in caller.rglob("*") if path.is_file()}

        locations = {"GIT_INDEX_FILE": ".git/index", "GIT_DIR": ".git", "GIT_COMMON_DIR": ".git",
                     "GIT_OBJECT_DIRECTORY": ".git/objects", "GIT_WORK_TREE": "."}
        for names in (("GIT_INDEX_FILE",), ("GIT_DIR",), tuple(locations)):
            with self.subTest(names), tempfile.TemporaryDirectory() as directory:
                caller = Path(directory)
                fixture_git(caller, "init", "--quiet")
                (caller / "sentinel").write_text("staged\n")
                fixture_git(caller, "add", "sentinel")
                before = files(caller)
                done = subprocess.run([sys.executable, __file__, "FixtureTest.test_fixture_starts_no_background_maintenance"],
                                      env=ENV | {name: str(caller / locations[name]) for name in names}, capture_output=True, text=True)
                self.assertEqual(0, done.returncode, done.stderr)
                after = files(caller)
                self.assertEqual([], sorted(name for name in before.keys() | after.keys() if before.get(name) != after.get(name)))


class InputTest(unittest.TestCase):
    def test_preview_examples(self):
        examples = {path.stem: json.loads(path.read_text()) for path in TESTDATA.glob("*.json")}
        tree = examples["passed"]["source"]["tree"]
        docs.check_preview(examples["passed"], "0.8.0", tree, SITE)
        for name, message in (("failed", "did not pass"), ("stale", "stale")):
            with self.subTest(name), self.assertRaisesRegex(docs.Rejected, message):
                docs.check_preview(examples[name], "0.8.0", tree, SITE)
        with self.assertRaisesRegex(docs.Rejected, "not 0.8.1"):
            docs.check_preview(examples["passed"], "0.8.1", tree, SITE)

    def rejected_previews(self, cases, message):
        passed = json.loads((TESTDATA / "passed.json").read_text())
        for name, change in cases.items():
            result = copy.deepcopy(passed)
            change(result)
            with self.subTest(name), self.assertRaisesRegex(docs.Rejected, message):
                docs.check_preview(result, "0.8.0", passed["source"]["tree"], SITE)

    def test_untrusted_base_is_not_rendered(self):
        passed = json.loads((TESTDATA / "passed.json").read_text())
        for name, recorded, selected in (("later than the selected base", SITE, f"{SITE}^"), ("unknown", "3" * 40, SITE)):
            passed["base"]["commit"] = recorded
            with self.subTest(name), mock.patch.object(docs, "clone") as clone, mock.patch.object(docs, "logged") as logged:
                with self.assertRaisesRegex(docs.Rejected, "not in the history"):
                    docs.check_preview(passed, "0.8.0", passed["source"]["tree"], selected)
                clone.assert_not_called()
                logged.assert_not_called()

    def test_incomplete_preview(self):
        def keep(result, test):
            result["routes"] = [route for route in result["routes"] if test(route["route"])]
            result["route_count"] = len(result["routes"])

        def without_previous_line(result):
            result["documentation_lines"].remove("0.7.x")
            keep(result, lambda route: not route.startswith("/0.7.x/"))

        def without_retired_line(index):
            def change(result):
                line = result["retired_lines"].pop(index)["line"]
                keep(result, lambda route: route != f"/{line}/")
            return change

        def redirect_count(index, count):
            def change(result):
                item = result["retired_lines"][index]
                item["routes"] = count
                route = next(route for route in result["routes"] if route["route"] == f"/{item['line']}/")
                route["expected"] = f"{count} retired routes redirect to /releases/{item['release']}/"
            return change

        self.rejected_previews({
            "no routes": lambda result: result.update(routes=[], route_count=0),
            "one route": lambda result: keep(result, lambda route: route == "/"),
            "one route and no reference": lambda result: (keep(result, lambda route: route == "/"), result["evidence"].clear()),
            "last route removed": lambda result: result["routes"].pop(),
            "previous manual replaced by a duplicate": lambda result: result["routes"].__setitem__(3, dict(result["routes"][1])),
            "previous line routes removed": lambda result: keep(result, lambda route: not route.startswith("/0.7.x/")),
            "previous line removed everywhere": without_previous_line,
            "retired routes removed": lambda result: keep(result, lambda route: route != "/0.6.x/"),
            "newly retired line removed everywhere": without_retired_line(2),
            "older retired line removed everywhere": without_retired_line(0),
            "fewer redirects than the ledger": redirect_count(0, 56),
            "only the retired pages, without their aliases": redirect_count(2, 67),
            "one redirect too few": redirect_count(2, 68),
            "one redirect too many": redirect_count(2, 70),
            "existing routes from another base": lambda result: result["existing_routes"].update(checked=1037),
            "wrong final release": lambda result: result["retired_lines"][2].update(release="0.5.3"),
            "repeated retired line": lambda result: result["retired_lines"].append(result["retired_lines"][0]),
            "lines out of order": lambda result: result["documentation_lines"].__setitem__(slice(0, 2), ["0.7.x", "0.8.x"]),
            "no manual commit": lambda result: result.pop("manual"),
            "manual from another commit": lambda result: result["manual"].update(commit="9" * 40),
            "API route removed": lambda result: keep(result, lambda route: not route.endswith("/openbaotenant/")),
            "extra route": lambda result: result["routes"].append(dict(result["routes"][0], route="/extra/")),
            "different expectation": lambda result: result["routes"][1].update(expected="a manual"),
            "API reference from another commit": lambda result: result["source"].update(commit="9" * 40),
            "wrong count": lambda result: result.update(route_count=1),
            "no count": lambda result: result.pop("route_count"),
            "routes of another type": lambda result: result.update(routes=["/"]),
            "no lines": lambda result: result.pop("documentation_lines"),
            "no retired lines": lambda result: result.pop("retired_lines"),
            "no source commit": lambda result: result["source"].pop("commit"),
            "short source commit": lambda result: result["source"].update(commit="1" * 12),
            "no base": lambda result: result.update(base=None),
            "short base commit": lambda result: result["base"].update(commit="3" * 12),
            "no digest": lambda result: result.update(site_digest=None),
            "empty digest": lambda result: result.update(site_digest="sha256:"),
            "blank reference": lambda result: result["evidence"].update(reference=" "),
            "no evidence": lambda result: result.update(evidence=None),
            "existing routes not checked": lambda result: result.update(existing_routes=None),
            "no existing routes": lambda result: result["existing_routes"].update(checked=0),
            "count of another type": lambda result: result["existing_routes"].update(checked=True),
            "existing route missing": lambda result: result["existing_routes"].update(missing=["/docs/"]),
        }, "incomplete")

    def test_inconsistent_preview(self):
        self.rejected_previews({
            "passed with an error": lambda result: result.update(error="build failed"),
            "no error field": lambda result: result.pop("error"),
        }, "inconsistent")
        self.rejected_previews({"failed route": lambda result: result["routes"][0].update(status="failed")}, "failed routes")

    def test_tag_record(self):
        commit, tag_object = "1" * 40, "2" * 40
        docs.check_tag(tag_record("0.8.0", commit, tag_object), "0.8.0", commit, tag_object)
        for change, message in (
            ({"verification": {"verified": False, "reason": "unsigned"}}, "not verified: unsigned"),
            ({"verification": None}, "not verified"), ({"tag": "0.7.1"}, "for 0.7.1"),
            ({"object": {"type": "commit", "sha": "3" * 40}}, "names another commit"),
            ({"sha": "3" * 40}, "not the signed tag object"),
        ):
            with self.subTest(change), self.assertRaisesRegex(docs.Rejected, message):
                docs.check_tag({**tag_record("0.8.0", commit, tag_object), **change}, "0.8.0", commit, tag_object)

    def test_publication_evidence(self):
        docs.check_publication(publication("0.8.0"), "0.8.0")
        for path, value in (
            (("version",), "0.7.1"), (("release", "tag"), "0.8.0-rc.1"), (("release", "draft"), True),
            (("release", "prerelease"), True), (("repository",), "example/fork"), (("schema_version",), "2"),
            (("checks", "checksums_signature_verified"), False), (("checks", "a_new_check"), False),
            (("checks",), {}), (("verification_run", "url"), None),
        ):
            evidence = copy.deepcopy(publication("0.8.0"))
            target = evidence
            for key in path[:-1]:
                target = target[key]
            target[path[-1]] = value
            with self.subTest(path=path), self.assertRaises(docs.Rejected):
                docs.check_publication(evidence, "0.8.0")

    def test_release_checks_match_the_verifier(self):
        verifier = (ROOT / "hack/ci/verify-post-release.sh").read_text()
        checks = verifier.split("checks: {", 1)[1].split("}", 1)[0]
        self.assertEqual(docs.RELEASE_CHECKS, set(re.findall(r"(\w+): true", checks)))

    def test_versions(self):
        ordered = ["0.7.1", "0.8.0-rc.1", "0.8.0-rc.2", "0.8.0", "0.8.1", "0.10.0"]
        self.assertEqual(ordered, sorted(reversed(ordered), key=docs.parse_version))
        for version in ("0.8", "v0.8.0", "0.8.0-beta.1", "0.8.0+1", "../0.8.0"):
            with self.subTest(version), self.assertRaises(docs.Rejected):
                docs.parse_version(version)


    def test_link_forms(self):
        """Rewrite every Markdown form of a link, and keep its layout, title and delimiters."""
        cases = []
        archive = f"https://github.com/{docs.REPOSITORY}/blob/{SITE}/website/snapshots/0.6.x/docs/operate/restore/_index.md"
        guide, section = "docs/operate/upgrade-operator/", "docs/operate/restore/#restore-larger-snapshots"
        for form in (
            "[Guide]({0})", "[Guide](\n  {0})", "[Guide](   {0} \"Manual\")", "[Guide](<{0}>)", "[Guide]( <{0}>\n  'Manual' )",
            "[Guide]({0}\n)", "> [Guide](\n> {0})", "[`code`](\n{0})", "[a](https://example.com) and [Guide]({0} (Manual))",
            "[Guide][doc]\n\n[doc]:\n  {0}", "[doc]:{0}", "   [doc]: <{0}> \"Manual\"", "> [doc]:\n> {0}", "[a\\]b]: {0}\n  'Manual'",
            "```code``` [Guide](\n{0})",
        ):
            for old, new in (
                (f"../../{guide}", f"../../0.7.x/{guide}"),
                (f"https://docs.kubebao.org/{guide}#a", f"https://docs.kubebao.org/0.7.x/{guide}#a"),
                ("/docs", "/0.7.x/docs"),
                (f"../../0.6.x/{section}", f"{archive}#restore-larger-snapshots"),
                ("/0.6.x/docs/operate/restore", archive),
            ):
                for end in ("", "\n\nProse.\n"):
                    cases.append((form.format(old) + end, form.format(new) + end))
        for text in (
            "`[a](\n  ../../docs/)`", "``[a](<../../docs/>) ` ``", "```md\n[a](\n  ../../docs/)\n```", "~~~\n[a]: ../../docs/\n~~~",
            "- Item\n\n  ```md\n  [a](../../docs/)\n  ```", "````\n```\n[a](/0.6.x/docs/)\n```\n````", "```\n[a](../../docs/)",
            "\\[a\\](../../docs/)", "See ../../docs/ and </docs/>.", "[a](\n\n../../docs/)", "[a](https://example.com/docs/)",
            "[a](\n  ../../next/docs/)", "[a](<../../docs-other/>)", "[a](../../releases/0.7.0/ \"/docs/\")",
        ):
            cases.append((text, text))
        current, retired = "[Real](../../{}docs/operate/upgrade-operator/)", "[Real]({})"
        old = f"{current.format('')} {retired.format('../../0.6.x/docs/operate/restore/')}"
        new = f"{current.format('0.7.x/')} {retired.format(archive)}"
        for code in ("", *CODE_BLOCKS.values()):
            for prose in PROSE_BLOCKS.values() if code in ("", CODE_BLOCKS["bullet"]) else ("{0}",):
                cases.append(tuple(f"{code}\n\nNext.\n\n{prose.format(links)}\n\nNext.\n\n{code}\n" for links in (old, new)))
            cases.append(tuple(f"{code}\n\n{links}\n" for links in (old, new)))
        with tempfile.TemporaryDirectory() as directory:
            site = Path(directory) / "site"
            fixture_clone(ROOT, site)
            (site / docs.RELEASES).mkdir(parents=True)
            (site / docs.LEDGER).parent.mkdir(parents=True)
            (site / docs.LEDGER).write_text("/0.6.x/\t/releases/0.6.3/\tretired 0.6.x documentation line\n")
            (site / docs.RELEASES / "0.6.3.md").write_text(
                f"Retired documentation line [source](https://github.com/{docs.REPOSITORY}/tree/{SITE}/website/snapshots/0.6.x/docs)\n")
            lines = docs.Lines('"0.8.x":\n"0.7.x":\n"next":\n')
            pages = [site / docs.RELEASES / f"0.7.{number}.md" for number in range(len(cases))]
            for page, (text, _) in zip(pages, cases):
                page.write_text(text)
            for run in ("first run", "rerun"):
                docs.bind_links(site, lines, "0.8.x")
                docs.archive_links(site)
                for page, (text, expected) in zip(pages, cases):
                    with self.subTest(run, text=text):
                        self.assertEqual(expected, page.read_text())

    def test_generated_page_keeps_code(self):
        notes = ("# OpenBao Operator 0.8.0\n\nSummary.\n\n[Guide](https://docs.kubebao.org/docs/) and [archive](/docs/a/#b).\n\n"
                 "`[Code](https://docs.kubebao.org/docs/)`\n\n- ~~~md\n  [Code](https://docs.kubebao.org/docs/)\n  ~~~\n")
        with mock.patch.object(docs, "tracked", return_value=None):
            page = docs.release_page(ROOT, SITE, "0.8.0", notes)
        self.assertEqual(notes.split("\n", 2)[2].replace("[Guide](https://docs.kubebao.org/docs/)", "[Guide](../../docs/)"),
                         page.split("---\n\n", 1)[1])

    def test_rendered_release_links(self):
        """The rendered page shows links that the rewrite does not support, such as HTML and unusual relative paths."""
        with tempfile.TemporaryDirectory() as directory:
            site, public = Path(directory) / "site", Path(directory) / "public"
            for path, text in ((docs.HUGO, 'defaultContentVersion = "0.8.x"\n'), (docs.LINES, '"0.8.x":\n"0.7.x":\n"next":\n'),
                               (docs.LEDGER, "/0.6.x/\t/releases/0.6.3/\tretired 0.6.x documentation line\n")):
                (site / path).parent.mkdir(parents=True, exist_ok=True)
                (site / path).write_text(text)
            # Every form of a URL on this site, for the root of a manual and for a page in it.
            forms = ("../..{}", "../.././next/..{}", "{}", "/./next/..{}", "//docs.kubebao.org{}", "https://docs.kubebao.org{}",
                     "HTTPS://Docs.KubeBao.org:443{}", "http://docs.kubebao.org:80{}", "https://docs.kubebao.org/next/..{}")
            ends = ("", "/", "?from=release", "/?from=/next/", "#a", "/operate/restore/", "/operate/restore?a=b#c", "/%6fperate/")
            retired, current = ([form.format(manual + end) for form in forms for end in ends]
                                for manual in ("/0.6.x/docs", "/docs"))
            retired += ["/0.6.x/%64ocs/", "/docs/../0.6.x/docs/"]
            current += ["/%64ocs/", "/0.6.x/docs/../../docs/"]
            other = ("../../0.7.x/docs/", "/next/docs/", "/0.6.x/", "../0.7.1/", "https://example.com/0.6.x/docs/", "/docs-other/",
                     "?next=/docs/", "#/docs/", "/0.7.x/docs?from=/0.6.x/docs/", "/0.6.x/docs-other?a", "/docs/../0.7.x/docs/",
                     "https://docs.kubebao.org.example.com/docs/", "https://docs.kubebao.org@example.com/docs/",
                     "https://example.com/?u=https://docs.kubebao.org/docs/", "https://docs.kubebao.org:8443/docs/",
                     "https://example.com:port/docs/", "//docs/0.6.x/docs/", "mailto:docs@docs.kubebao.org")
            for version, wrong in (("0.8.0", retired), ("0.7.1", (*retired, *current)), ("0.6.3", retired)):
                page = public / f"releases/{version}/index.html"
                page.parent.mkdir(parents=True)
                for link in (*retired, *current, *other):
                    page.write_text(f'<nav><a href="/docs/">Docs</a></nav><article><a href="{link}">Guide</a></article>')
                    with self.subTest(version=version, link=link):
                        if link in wrong:
                            with self.assertRaisesRegex(docs.Rejected, re.escape(f"wrong manual: {version}: {link}")):
                                docs.check_release_links(site, public)
                        else:
                            docs.check_release_links(site, public)
                page.write_text("")

    def test_archive_anchors(self):
        guide = "# Guide\n\n## Use `x` and [y](z)\n\n### Helm {#helm-list}\n\n## Next\n\n## Next\n\n  ```sh\n# Comment\n  ```\n"
        self.assertEqual({"guide": "guide", "use-x-and-y": "use-x-and-y", "helm-list": "helm-helm-list",
                          "next": "next", "next-1": "next-1"}, docs.heading_ids(guide))

    def test_only_published_manuals_can_link_to_retired_sections(self):
        redirect = '<meta http-equiv="refresh" content="0; url={0}"><link rel="canonical" href="https://docs.kubebao.org{0}">'
        targets = {
            "/0.4.x/docs/operate/": "/releases/0.4.2/",  # A retired guide that redirects as the ledger states.
            "/0.4.x/docs/configure/": "/releases/0.5.3/",  # A retired guide that redirects to another note.
            "/unrelated-guide/": "/releases/0.4.2/",  # A redirect that no retired line owns.
        }
        manuals = ("/", "/docs/", "/0.7.x/", "/0.7.x/docs/")
        others = ("/next/", "/next/docs/", "/contribute/", "/project/", "/releases/0.8.1/", "/docs-other/")
        with tempfile.TemporaryDirectory() as directory:
            site, public = Path(directory) / "website", Path(directory) / "public"
            (site / "redirects").mkdir(parents=True)
            shutil.copy(ROOT / docs.LEDGER, site / "redirects")
            (site / "hugo.toml").write_text(
                'defaultContentVersion = "0.8.x"\n[versions."0.8.x"]\n[versions."0.7.x"]\n[versions.next]\n')
            pages = {**{route: redirect.format(note) for route, note in targets.items()},
                     **dict.fromkeys(("/releases/0.4.2/", "/releases/0.5.3/", *manuals, *others), "")}
            for route, text in pages.items():
                (public / route.strip("/")).mkdir(parents=True, exist_ok=True)
                (public / route.strip("/") / "index.html").write_text(text)

            for source in (*manuals, *others):
                for target in targets:
                    page = public / source.strip("/") / "index.html"
                    page.write_text(f'<a href="{target}#a-section">Guide</a>')
                    allowed = source in manuals and target == "/0.4.x/docs/operate/"
                    errors = io.StringIO()
                    with self.subTest(source=source, target=target), mock.patch.object(checker, "SITE_DIR", site), \
                            mock.patch.object(sys, "argv", ["check", str(public)]), \
                            contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(errors):
                        self.assertEqual(0 if allowed else 1, checker.main())
                        self.assertEqual("" if allowed else f"missing fragment: {source}: {target}#a-section\n", errors.getvalue())
                    page.write_text("")


class RehearsalTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        temporary = tempfile.TemporaryDirectory()
        cls.addClassCleanup(temporary.cleanup)
        cls.tmp = Path(temporary.name)
        cls.repo = cls.tmp / "repo"
        fixture_clone(ROOT, cls.repo)
        cls.git("sparse-checkout", "set", "website", "release-notes", "mk", "hack", "charts")
        cls.git("checkout", "--quiet", "-B", "main", SITE)
        # Test the current scripts against the fixed site.
        shutil.copytree(ROOT / "website/scripts", cls.repo / "website/scripts", dirs_exist_ok=True)
        shutil.copy(ROOT / "hack/docs/release-docs.py", cls.repo / "hack/docs/release-docs.py")
        # Pages on main must not link to a section of the line that 0.8.0 retires.
        cls.edit("website/content/docs/reference/compatibility.md",
                 lambda text: text.replace("(/0.6.x/docs/reference/compatibility/#earlier-focused-qualification)",
                                           f"(https://github.com/{docs.REPOSITORY}/blob/{SITE}/website/snapshots/0.6.x/docs/reference/compatibility.md)"))
        cls.main = cls.commit("fixture: current site")

        cls.rc = cls.release("0.8.0-rc.1")
        cls.minor = cls.release("0.8.0")
        cls.git("tag", "--no-sign", "-a", "0.8.0", "-m", "synthetic", cls.minor)
        cls.tag_object = cls.git("rev-parse", "refs/tags/0.8.0").strip()
        # Qualification runs on a merge commit. The release commit differs, but has the same tree.
        cls.qualified = cls.git("commit-tree", "-m", "fixture: qualified merge", f"{cls.minor}^{{tree}}").strip()
        cls.before_patch = cls.rewind_patch()
        cls.results = {}

        # The three releases are independent, so rehearse them at the same time.
        with ThreadPoolExecutor(max_workers=3) as pool:
            for done in [pool.submit(run) for run in (cls.rehearse_patch, cls.rehearse_minor, cls.rehearse_candidate)]:
                done.result()

    @classmethod
    def rehearse_patch(cls):
        cls.results["patch-preview"] = cls.run_tool("preview", "patch-preview", "0.7.1", RELEASED, cls.before_patch)
        cls.results["patch"] = cls.prepare("patch", "0.7.1", RELEASED, cls.before_patch, "patch-preview")

    @classmethod
    def rehearse_minor(cls):
        cls.results["minor-preview"] = cls.run_tool("preview", "minor-preview", "0.8.0", cls.qualified, cls.main)
        cls.results["minor"] = cls.prepare("minor", "0.8.0", cls.minor, cls.main, "minor-preview")

    @classmethod
    def rehearse_candidate(cls):
        cls.results["rc-preview"] = cls.run_tool("preview", "rc-preview", "0.8.0-rc.1", cls.rc, cls.main)

    @classmethod
    def git(cls, *args):
        return fixture_git(cls.repo, *args)

    @classmethod
    def commit(cls, message):
        cls.git("add", "--all")
        cls.git("commit", "--quiet", "--no-verify", "--no-gpg-sign", "-m", message)
        return cls.git("rev-parse", "HEAD").strip()

    @classmethod
    def edit(cls, path, change):
        path = cls.repo / path
        before = path.read_text()
        after = change(before)
        assert before != after, path
        path.write_text(after)

    @classmethod
    def release(cls, version):
        """Commit the metadata that a release pull request adds."""
        cls.git("checkout", "--quiet", "--detach", cls.main)
        cls.edit(".release-please-manifest.json", lambda text: re.sub(r'"\.": "[^"]+"', f'".": "{version}"', text))
        cls.edit("charts/openbao-operator/Chart.yaml",
                 lambda text: re.sub(r"^(version|appVersion): .*$", rf"\1: {version}", text, flags=re.M))
        url = f"https://github.com/{docs.REPOSITORY}/compare/0.7.0...{version}"
        cls.edit("CHANGELOG.md", lambda text: text.replace("## [", f"## [{version}]({url}) (2027-01-15)\n\n* synthetic\n\n## [", 1))
        (cls.repo / f"release-notes/{version}.md").write_text(NOTES.format(version=version))
        if version == "0.8.0-rc.1":
            (cls.repo / docs.RELEASES / f"{version}.md").write_text(REVIEWED_PAGE)
        return cls.commit(f"fixture: release {version}")

    @classmethod
    def rewind_patch(cls):
        """Remove the published 0.7.1 documentation, so the replay can add it again."""
        cls.git("checkout", "--quiet", "--detach", cls.main)
        # The 0.7.0 manual was a snapshot on main. Pin a revision of its branch that renders without it.
        cls.edit(docs.LINES, lambda text: text.replace('sourceRef: "0.7.1"', f'sourceRef: "{RELEASED}"').replace("0.7.1", "0.7.0"))
        cls.edit("website/content/releases/_index.md", lambda text: re.sub(r"^\| \[0\.7\.1\].*\n", "", text, flags=re.M).replace("0.7.1", "0.7.0"))
        cls.edit("CHANGELOG.md", lambda text: text.replace(docs.changelog_sections(text)["0.7.1"] + "\n", ""))
        (cls.repo / "website/content/releases/0.7.1.md").unlink()
        (cls.repo / "release-notes/0.7.1.md").unlink()
        return cls.commit("fixture: site before 0.7.1")

    @classmethod
    def run_tool(cls, command, name, version, source, base, *args):
        output = cls.tmp / name
        if command == "preview":
            args = (*args, "--evidence-ref", "local rehearsal")
        done = subprocess.run([sys.executable, str(cls.repo / "hack/docs/release-docs.py"), command, "--version", version,
                               "--source", source, "--base", base, "--output", str(output), *args],
                              env=ENV, capture_output=True, text=True)
        result = json.loads((output / "result.json").read_text())
        assert (done.returncode == 0) == (result["status"] == "passed"), done.stderr
        return result

    @classmethod
    def prepare(cls, name, version, source, base, preview, evidence=None, record=None):
        path = cls.tmp / f"{name}-evidence.json"
        path.write_text(json.dumps(evidence or publication(version)))
        tag = cls.tmp / f"{name}-tag.json"
        commits = {"0.7.1": RELEASED, "0.8.0": cls.minor, "0.8.0-rc.1": cls.rc}
        tag.write_text(json.dumps(record or tag_record(version, commits[version], TAGS.get(version) or cls.tag_object)))
        return cls.run_tool("prepare", name, version, source, base,
                            "--preview", str(cls.tmp / preview / "result.json"), "--evidence", str(path), "--tag-record", str(tag))

    def assert_passed(self, name):
        result = self.results[name]
        self.assertEqual("passed", result["status"], result["error"])
        self.assertTrue(result["routes"])
        self.assertEqual({"passed"}, {route["status"] for route in result["routes"]})
        self.assertRegex(result["site_digest"], r"^sha256:[0-9a-f]{64}$")
        return result

    def open_pull_request(self, name, base):
        """Apply a prepared patch on a branch, as a maintainer does before opening the pull request."""
        self.git("checkout", "--quiet", "-B", f"docs-{name}", base)
        self.git("apply", "--index", str(self.tmp / name / "docs.patch"))
        self.commit(f"docs: publish {name}")

    def published(self, path, ref="HEAD"):
        return self.git("show", f"{ref}:{path}")

    def test_patch_replay_matches_the_published_change(self):
        self.assert_passed("patch-preview")
        result = self.assert_passed("patch")
        self.assertEqual(RELEASED, result["source"]["commit"])
        self.open_pull_request("patch", self.before_patch)
        # The real 0.7.1 pull request made the same edits by hand.
        for path in (docs.LINES, docs.HUGO, docs.LEDGER, "CHANGELOG.md"):
            self.assertEqual(self.published(path, self.main), self.published(path), path)
        for path in ("release-notes/0.7.1.md", "website/content/releases/0.7.1.md"):
            self.assertEqual(self.published(path, RELEASED), self.published(path), path)
        index = self.published("website/content/releases/_index.md")
        self.assertIn('<a href="0.7.1/"><strong>0.7.1</strong>', index)
        self.assertLess(index.index("| [0.7.1]"), index.index("| [0.7.0]"))
        self.assertEqual("", self.git("diff", "--name-only", self.before_patch, "HEAD", "--", *UNTOUCHED))

    def test_minor_promotion(self):
        preview = self.assert_passed("minor-preview")
        result = self.assert_passed("minor")
        self.assertNotEqual(preview["source"]["commit"], result["source"]["commit"])
        self.assertEqual(preview["source"]["tree"], result["source"]["tree"])
        self.assertEqual(["0.8.x", "0.7.x", "next"], result["documentation_lines"])
        public = self.tmp / "minor/public"
        routes = {route["route"]: route["expected"] for route in result["routes"]}
        self.assertIn("0.8.x manual with version selector 0.8.x, 0.7.x, Next", routes["/docs/"])
        for route in ("/0.7.x/docs/", "/next/docs/", "/releases/0.8.0/", "/docs/reference/api/openbaocluster/", "/0.6.x/"):
            self.assertIn(route, routes)
        # The preview summarizes each retired line. The deployment checklist names each of its routes.
        self.assertNotIn("deployed_checks", preview)
        self.assertEqual({"pending"}, {check["status"] for check in result["deployed_checks"]})
        checks = {check["url"].removeprefix(docs.SITE_URL): check["expected"] for check in result["deployed_checks"]}
        self.assertEqual(len(result["deployed_checks"]), len(checks))
        for item in result["retired_lines"]:
            redirects = {route: checks.pop(route) for route in list(checks) if route.startswith(f"/{item['line']}/")}
            self.assertEqual(item["routes"], len(redirects))
            self.assertEqual({f"redirect to {docs.SITE_URL}/releases/{item['release']}/"}, set(redirects.values()))
            self.assertIn(f"/{item['line']}/docs/", redirects)
            del routes[f"/{item['line']}/"]
        self.assertEqual(routes, checks)
        self.assertEqual({"0.4.x": 57, "0.5.x": 69, "0.6.x": 69},
                         {item["line"]: item["routes"] for item in result["retired_lines"]})
        # Nested pages, and links in the signed 0.7.1 manual, reach the final 0.6 release note.
        for route in ("0.6.x", "0.6.x/docs", "0.6.x/docs/operate/restore/new-cluster", "0.6.x/docs/reference/api/openbaocluster"):
            self.assertEqual("/releases/0.6.3/", docs.Page(public / route / "index.html").redirect, route)
        self.assertRegex((public / "0.7.x/docs/index.html").read_text(), r'href="?/0\.6\.x/docs/')

        self.open_pull_request("minor", self.main)
        # Release notes keep working links to the retired guides.
        for page in (self.repo / docs.RELEASES).glob("*.md"):
            self.assertNotRegex(page.read_text(), r"\]\((https://docs\.kubebao\.org|[./]*)/0\.6\.x/", page.name)
        archive = f"https://github.com/{docs.REPOSITORY}/blob/{self.main}/website/snapshots/0.6.x/docs"
        self.assertIn(f"({archive}/operate/restore/_index.md#restore-larger-snapshots)",
                      self.published("website/content/releases/0.8.0.md"))
        self.assertEqual(NOTES.format(version="0.8.0"), self.published("release-notes/0.8.0.md"))
        links = re.findall(rf"/blob/{self.main}/(website/snapshots/0\.6\.x/[^)#]+)#([^)]+)",
                           self.published("website/content/releases/0.6.3.md"))
        self.assertEqual(3, len(links))
        for path, fragment in links:
            headings = re.findall(r"^#+ (.+)$", self.published(path, self.main), re.M)
            self.assertIn(fragment, [re.sub(r"[^a-z0-9 -]", "", heading.lower()).replace(" ", "-") for heading in headings])
        # The previous line moved. Its release notes follow it, and nothing else in them changes.
        for version, count in (("0.7.0", 5), ("0.7.1", 6)):
            page = f"website/content/releases/{version}.md"
            self.assertEqual(count, self.published(page).count("](../../0.7.x/docs/"), page)
            self.assertEqual(self.published(page, self.main), self.published(page).replace("](../../0.7.x/docs/", "](../../docs/"))
        self.assertEqual("", self.git("ls-files", "website/snapshots/0.6.x", "website/data/navigation_0_6_x.yaml"))
        self.assertIn("Retired documentation line", self.published("website/content/releases/0.6.3.md"))
        self.assertIn("(../../docs/operate/upgrade-operator/)", self.published("website/content/releases/0.8.0.md"))
        self.assertEqual("", self.git("diff", "--name-only", self.main, "HEAD", "--", *UNTOUCHED))

        # An older patch then uses the prefix of its line. Its preview must match this documentation base.
        base = self.git("rev-parse", "HEAD").strip()
        older = {**preview, "version": "0.7.2", "base": {"commit": base}}
        expected = docs.expected_routes(preview["documentation_lines"], preview["retired_lines"], "0.7.2", self.qualified)
        self.assertIn("/0.7.x/docs/reference/api/openbaocluster/", expected)
        older["existing_routes"] = {"checked": len(docs.rendered_routes(self.repo, base)), "missing": []}
        older["routes"] = [{"route": route, "expected": content, "status": "passed"} for route, content in expected.items()]
        docs.check_preview(older, "0.7.2", preview["source"]["tree"], base, self.repo)
        with self.assertRaisesRegex(docs.Rejected, "documentation lines must be 0.7.x"):
            docs.check_preview({**older, "base": {"commit": self.main}, "existing_routes": preview["existing_routes"]},
                               "0.7.2", preview["source"]["tree"], base, self.repo)

    def apply_later_release(self, version, page, notes=None):
        """Apply a release on top of the promoted site and return its page. The strict build has its own rehearsals."""
        notes = notes or NOTES.format(version=version)
        self.git("checkout", "--quiet", "--force", "-B", f"later-{version}", "docs-minor")
        if page:
            (self.repo / docs.RELEASES / f"{version}.md").write_text(page)
        source = self.commit(f"fixture: release {version}") if page else self.git("rev-parse", "HEAD").strip()
        self.git("checkout", "--quiet", "-B", f"later-{version}", "docs-minor")
        section = f"## [{version}](https://example.com)\n\n* synthetic\n"

        def run():
            docs.apply_release(self.repo, version, source, source, self.git("rev-parse", "docs-minor").strip(), frozenset(), notes, section)
            return self.git("status", "--porcelain"), self.git("diff", "HEAD")

        self.assertEqual(run(), run(), "a rerun changes the result")
        self.assertEqual(notes, (self.repo / f"release-notes/{version}.md").read_text())
        return (self.repo / docs.RELEASES / f"{version}.md").read_text()

    def test_later_releases_keep_useful_links(self):
        self.assert_passed("minor")
        self.open_pull_request("minor", self.main)
        self.addCleanup(self.git, "clean", "--quiet", "--force", "-d", "website/content/releases", "release-notes")
        self.addCleanup(self.git, "reset", "--quiet", "--hard")
        self.assertEqual("docs-minor", self.git("branch", "--show-current").strip())
        archive = f"https://github.com/{docs.REPOSITORY}/blob/{self.main}/website/snapshots/0.6.x/docs"
        restore = f"{archive}/operate/restore/_index.md#restore-larger-snapshots"
        reviewed = REVIEWED_PAGE + (
            "\n[Absolute](https://docs.kubebao.org/docs/operate/backups/#trigger-and-verify-a-backup), "
            "[root](/docs/), [next](/next/docs/), [notes](../0.7.1/), [`code`](../../docs#top) and "
            "`[code](../../docs/)`.\n\n```md\n[block](/0.6.x/docs/)\n```\n\n[ref]: /docs/configure/\n")
        for version, prefix in (("0.7.2", "/0.7.x"), ("0.8.1", "")):
            page = self.apply_later_release(version, reviewed)
            self.git("reset", "--quiet", "--hard")
            self.git("clean", "--quiet", "--force", "-d", "website/content/releases", "release-notes")
            expected = reviewed
            for old, new in (
                ("(../../docs/operate/upgrade-operator/)", f"(../..{prefix}/docs/operate/upgrade-operator/)"),
                ("(https://docs.kubebao.org/docs/operate/backups/", f"(https://docs.kubebao.org{prefix}/docs/operate/backups/"),
                ("[root](/docs/)", f"[root]({prefix}/docs/)"), ("(../../docs#top)", f"(../..{prefix}/docs#top)"),
                ("[ref]: /docs/", f"[ref]: {prefix}/docs/"),
                ("(../../0.6.x/docs/operate/restore/#restore-larger-snapshots)", f"({restore})"),
                ("(/0.6.x/docs/operate/upgrades/)", f"({archive}/operate/upgrades.md)"),
                ("(https://docs.kubebao.org/0.6.x/docs/)", f"({archive}/_index.md)"),
            ):
                self.assertEqual(1, expected.count(old), old)
                expected = expected.replace(old, new)
            self.assertEqual(expected, page)

            generated = self.apply_later_release(version, None)
            self.git("reset", "--quiet", "--hard")
            self.git("clean", "--quiet", "--force", "-d", "website/content/releases", "release-notes")
            self.assertIn(f"(../..{prefix}/docs/operate/upgrade-operator/)", generated)
            self.assertIn(f"({restore})", generated)

        # A reviewer adds the links to pages that already exist.
        def edit(name, text):
            self.git("reset", "--quiet", "--hard")
            self.edit(f"{docs.RELEASES}/{name}.md", lambda page: page + f"\n{text}\n")
            docs.bind_links(self.repo, docs.Lines((self.repo / docs.LINES).read_text()), "0.8.x")
            docs.archive_links(self.repo)
            return (self.repo / docs.RELEASES / f"{name}.md").read_text().splitlines()[-1]

        self.assertEqual(f"[a]({restore})", edit("0.8.0", "[a](/0.6.x/docs/operate/restore/#restore-larger-snapshots)"))
        self.assertEqual("[a](../../0.7.x/docs/)", edit("0.7.1", "[a](../../docs/)"))
        # Older lines record their archive in the same place.
        self.assertRegex(edit("0.8.0", "[a](/0.5.x/docs/)"),
                         rf"^\[a\]\(https://github\.com/{docs.REPOSITORY}/blob/[0-9a-f]{{40}}/website/content-versions/0\.5\.x/docs/_index\.md\)$")
        # Notes of a line without a manual keep their links to the current one.
        self.assertEqual("[a](../../docs/)", edit("0.5.3", "[a](../../docs/)"))
        for text, message in (("[a](/0.6.x/docs/operate/unknown/)", "page that 0.6.x does not contain: docs/operate/unknown"),
                              ("[a](/0.6.x/docs/operate/restore/#typo)", "section that 0.6.x does not contain: docs/operate/restore#typo")):
            with self.assertRaisesRegex(docs.Rejected, message):
                edit("0.8.0", text)
        self.git("reset", "--quiet", "--hard")
        self.edit(f"{docs.RELEASES}/0.6.3.md", lambda page: page.replace("/tree/", "/commits/"))
        with self.assertRaisesRegex(docs.Rejected, "0.6.3 records no archive for 0.6.x"):
            docs.archive_of(self.repo, "0.6.x", "0.6.3")

    def test_reviewed_pull_request_and_manual_merge(self):
        self.assert_passed("minor")
        # A later documentation fix changes a field description and keeps every API heading.
        self.git("checkout", "--quiet", "-B", "release-0.8", self.minor)
        self.edit(f"{docs.API}/openbaotenant.md", lambda text: text.replace("This page is generated", "This corrected page is generated"))
        fix = self.commit("fixture: correct the published manual")
        self.open_pull_request("minor", self.main)
        # A reviewer corrects the page, the index, the changelog and the pin of the manual.
        self.edit("website/content/releases/0.8.0.md", lambda text: text.replace("It changes nothing.", "Reviewed wording."))
        self.edit("website/content/releases/_index.md", lambda text: re.sub(r"(\| \[0\.8\.0\].*\| ).* \|", r"\1Reviewed summary |", text))
        self.edit("CHANGELOG.md", lambda text: text.replace("* synthetic", "* reviewed entry"))
        self.edit(docs.LINES, lambda text: text.replace('sourceRef: "0.8.0"', f'sourceRef: "{fix}"'))
        reviewed = self.commit("docs: apply review corrections")
        rerun = self.prepare("minor-rerun", "0.8.0", self.minor, reviewed, "minor-preview")
        self.assertEqual("passed", rerun["status"], rerun["error"])
        self.assertEqual([], rerun["changed_files"])
        # The result separates the signed release from the revision that the site renders.
        self.assertEqual((self.minor, fix), (rerun["source"]["commit"], rerun["manual"]["commit"]))
        self.assertIn("This corrected page is generated",
                      "".join(docs.Page(self.tmp / "minor-rerun/public/docs/reference/api/openbaotenant/index.html").text))
        for checks, key in ((rerun["routes"], "route"), (rerun["deployed_checks"], "url")):
            api = [check["expected"] for check in checks if re.search(r"^(https://docs\.kubebao\.org)?/docs/reference/api/", check[key])]
            self.assertEqual([f"API reference from {fix[:12]}"] * 3, api)
        self.assertEqual("", (self.tmp / "minor-rerun/docs.patch").read_text())
        result = self.results["minor"]
        self.assertEqual(result["source"]["commit"], result["manual"]["commit"])

        # The maintainer squash-merges by hand. Only a local fixture branch moves.
        self.git("checkout", "--quiet", "-B", "merge-target", self.main)
        self.git("merge", "--quiet", "--squash", reviewed)
        self.commit("docs: publish 0.8.0")
        self.assertEqual("", self.git("diff", reviewed, "HEAD"))
        self.assertEqual("", self.git("diff", "--name-only", self.main, "HEAD", "--", *UNTOUCHED))

    def test_release_candidate_is_preview_only(self):
        self.assert_passed("rc-preview")
        # Only links to the retired guides change in a reviewed page.
        page = (self.tmp / "rc-preview/public/releases/0.8.0-rc.1/index.html").read_text()
        archive = f"https://github.com/{docs.REPOSITORY}/blob/{self.main}/website/snapshots/0.6.x/docs"
        for link in (f"{archive}/operate/restore/_index.md#restore-larger-snapshots", f"{archive}/operate/upgrades.md",
                     f"{archive}/_index.md", "https://example.com/0.6.x/docs/operate/restore/", "../../docs/operate/upgrade-operator/"):
            self.assertRegex(page, rf'href="?{re.escape(link)}[" >]')
        self.assertIn("<code>/0.6.x/docs/</code> stays", page)
        self.assertFalse((self.tmp / "rc-preview/docs.patch").exists())
        self.assert_rejected("rc", "release candidate", "0.8.0-rc.1", self.rc, "rc-preview")

    def assert_rejected(self, name, message, version, source, preview, evidence=None, record=None):
        result = self.prepare(f"rejected-{name}", version, source, self.main, preview, evidence, record)
        self.assertEqual("failed", result["status"])
        self.assertRegex(result["error"], message)
        self.assertFalse((self.tmp / f"rejected-{name}/docs.patch").exists())

    def test_rejects_failed_and_stale_inputs(self):
        failed = publication("0.8.0")
        failed["checks"]["image_signatures_verified"] = False
        self.assert_rejected("evidence", "image_signatures_verified", "0.8.0", self.minor, "minor-preview", failed)
        self.assert_rejected("old-evidence", "evidence is for 0.7.1", "0.8.0", self.minor, "minor-preview", publication("0.7.1"))
        self.assert_rejected("rc-result", "not 0.8.0", "0.8.0", self.minor, "rc-preview")
        self.assert_rejected("source", "manifest is not 0.8.0", "0.8.0", self.main, "minor-preview")
        # The release changed after its preview.
        self.git("checkout", "--quiet", "--detach", self.minor)
        self.edit("release-notes/0.8.0.md", lambda text: text + "\nLate change.\n")
        late = self.commit("fixture: late change")
        # The qualified commit has the same tree, but the signed tag does not name it.
        self.assert_rejected("tag", "names another commit", "0.8.0", self.qualified, "minor-preview")

        # The late change carries the same version, a matching preview and its own local tag.
        preview = {**self.results["minor-preview"], "source": {"commit": self.qualified, "tree": self.git("rev-parse", f"{late}^{{tree}}").strip()}}
        (self.tmp / "late-preview").mkdir()
        (self.tmp / "late-preview/result.json").write_text(json.dumps(preview))
        self.addCleanup(self.git, "update-ref", "refs/tags/0.8.0", self.tag_object)
        self.git("tag", "--no-sign", "--force", "-a", "0.8.0", "-m", "local", late)
        moved = self.git("rev-parse", "refs/tags/0.8.0").strip()
        self.assert_rejected("late", "preview is stale", "0.8.0", late, "minor-preview", record=tag_record("0.8.0", late, moved))
        self.assert_rejected("moved-tag", "names another commit", "0.8.0", late, "late-preview")
        unsigned = {**tag_record("0.8.0", late, moved), "verification": {"verified": False, "reason": "unsigned"}}
        self.assert_rejected("unsigned-tag", "not verified: unsigned", "0.8.0", late, "late-preview", record=unsigned)
        self.assert_rejected("other-tag", "not the signed tag object", "0.8.0", self.minor, "minor-preview")

    def test_rejected_inputs_run_no_build(self):
        """A preview file must not select the scripts that run, and an unverified release must not start a build."""
        # The commit holds the site tree, but no trusted branch contains it.
        unrelated = self.git("commit-tree", "-m", "fixture: unrelated", f"{self.main}^{{tree}}").strip()
        preview = {**self.results["minor-preview"], "base": {"commit": unrelated}}
        self.assertEqual("passed", preview["status"], preview["error"])
        failed = publication("0.8.0")
        failed["checks"]["image_signatures_verified"] = False
        record = tag_record("0.8.0", self.minor, self.tag_object)
        for name, result, evidence, tag, message in (
            ("base", preview, publication("0.8.0"), record, "not in the history"),
            ("evidence", self.results["minor-preview"], failed, record, "image_signatures_verified"),
            ("tag", self.results["minor-preview"], publication("0.8.0"), {**record, "verification": None}, "not verified"),
        ):
            inputs = self.tmp / f"inert-{name}"
            inputs.mkdir()
            for path, value in (("preview", result), ("evidence", evidence), ("tag-record", tag)):
                (inputs / path).write_text(json.dumps(value))
            with self.subTest(name), mock.patch.object(docs, "ROOT", self.repo), \
                    mock.patch.object(docs, "clone") as clone, mock.patch.object(docs, "logged") as logged:
                status = docs.main(["prepare", "--version", "0.8.0", "--source", self.minor, "--base", self.main,
                                    "--output", str(inputs / "output"), "--preview", str(inputs / "preview"),
                                    "--evidence", str(inputs / "evidence"), "--tag-record", str(inputs / "tag-record")])
                self.assertEqual(1, status)
                self.assertRegex(json.loads((inputs / "output/result.json").read_text())["error"], message)
                clone.assert_not_called()
                logged.assert_not_called()

    def test_rejects_incomplete_notes(self):
        for heading, name in (("## Security considerations", "security"), ("## Before upgrading from 0.7.1", "upgrade"),
                              ("## Compatibility and release artifacts", "compatibility"), ("## Acknowledgements", "acknowledgements")):
            self.git("checkout", "--quiet", "--detach", self.minor)
            self.edit("release-notes/0.8.0.md", lambda text: text.replace(heading, "## Other"))
            source = self.commit(f"fixture: no {name}")
            result = self.run_tool("preview", f"rejected-{name}", "0.8.0", source, self.main)
            self.assertRegex(result["error"], f"no {name}")

    def test_existing_output_is_not_reused(self):
        done = subprocess.run([sys.executable, str(self.repo / "hack/docs/release-docs.py"), "preview", "--version", "0.8.0",
                               "--source", self.minor, "--evidence-ref", "local rehearsal", "--output", str(self.tmp / "minor")], env=ENV, capture_output=True, text=True)
        self.assertEqual(2, done.returncode)
        self.assertIn("already exists", done.stderr)
        self.assertEqual("passed", json.loads((self.tmp / "minor/result.json").read_text())["status"])


if __name__ == "__main__":
    unittest.main()
