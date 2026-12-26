#!/usr/bin/env python3
"""Exercise the actual Make entry points with no container runtime or Kubernetes client."""

import json
import os
from pathlib import Path
import shutil
import signal
import subprocess
import sys
import tempfile
import time
import unittest

ROOT = Path(__file__).resolve().parents[2]
MAKE = shutil.which("make")
TOOLS = ("docker", "kubectl", "kind", "ginkgo", "make", "git", "go", "helm")
TARGETS = ("test-e2e", "test-e2e-existing", "test-e2e-ci", "setup-test-e2e", "cleanup-test-e2e")

# One isolated Docker inventory per cluster, shared by setup, tests and cleanup.
TOOL = r'''
import json, os, signal, sys, time
from pathlib import Path

env = os.environ
tool, args = Path(sys.argv[0]).name, sys.argv[1:]
root = Path(env["FIXTURE"])
cluster = env.get("KIND_CLUSTER", "")
network = root / (cluster + ".json")
config = Path(env.get("KUBECONFIG", "unused"))
faults = env.get("FAULTS", "").split()
node = "a" * 64
net = "b" * 64

def log(event, **details):
    with (root / "trace").open("a") as out:
        print(json.dumps(dict(event=event, tool=tool, args=args, name=cluster, config=str(config), **details)), file=out)

def wait(phase):
    if phase not in faults:
        return
    if not os.fork():
        signal.signal(signal.SIGTERM, lambda *_: sys.exit(0))
        signal.signal(signal.SIGINT, lambda *_: sys.exit(0))
        log("child-ready")
        try:
            time.sleep(20)
        finally:
            log("child-stopped")
        sys.exit(0)
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(3))
    signal.signal(signal.SIGINT, lambda *_: sys.exit(3))
    time.sleep(20)

def value(key):
    return args[args.index(key)+1]

if tool == "git" and args[0] == "ls-files":
    if "swap-config" in faults:
        (root / "private").write_text("different")
    if "swap-copy" in faults:
        config.write_text("different")
    if "swap-receipt" in faults:
        (root / "private.owner").write_text("{}")
    if "swap-node" in faults:
        info = json.loads(network.read_text())
        info["Containers"] = {"f"*64: {}}
        network.write_text(json.dumps(info))
    print("Makefile\0test/e2e/source.go\0", end="")
elif tool == "make":
    log("prerequisites")
    Path("test/e2e/source.go").write_text("formatted")
    sys.exit(11 if "prerequisites" in faults else 0)
elif tool == "kind" and args == ["get", "clusters"]:
    log("discover")
    if "collision" in faults:
        print(cluster)
    sys.exit(9 if "discover" in faults else 0)
elif tool == "kind" and args[:2] == ["get", "kubeconfig"]:
    log("prepared")
    print("kind-" + value("--name"))
elif tool == "kind" and args[:2] == ["create", "cluster"]:
    log("create")
    assert "--retain" in args and value("--kubeconfig") == str(config) and value("--name") == cluster
    assert env["KIND_EXPERIMENTAL_DOCKER_NETWORK"] == cluster + "-network"
    info = json.loads(network.read_text())
    info["Containers"] = {node: {}}
    network.write_text(json.dumps(info))
    config.write_text("kind-" + cluster)
    wait("block-create")
    sys.exit(14 if "create" in faults else 0)
elif tool == "kubectl":
    log("kubectl")
    if "current-context" in args:
        print("wrong" if "context" in faults else Path(value("--kubeconfig")).read_text().strip())
    elif "view" in args:
        print(value("--context"))
    elif "namespace/openbao-operator-system" in args:
        if "installed" in faults:
            print("namespace/openbao-operator-system")
        if env.get("INSTALLED_CRD") in args:
            print(env["INSTALLED_CRD"])
        sys.exit(12 if "query" in faults else 0)
    elif "rollout" in args and "dns" in faults:
        sys.exit(9)
elif tool == "helm":
    log("helm")
elif tool == "docker" and args[:2] == ["network", "ls"]:
    log("networks")
    if "network-exists" in faults or network.exists():
        print(cluster + "-network")
    sys.exit(10 if "networks" in faults else 0)
elif tool == "docker" and args[:2] == ["network", "create"]:
    log("reserve")
    labels = dict(args[i+1].split("=", 1) for i,a in enumerate(args) if a == "--label")
    if "conflict" in faults:
        labels["openbao.test.reservation"] = "previous-run"
    network.write_text(json.dumps(dict(Id=net, Name=args[-1], Labels=labels, Containers={})))
    if "conflict" in faults or "lost" in faults:
        sys.exit(12)
    print(net)
elif tool == "docker" and args[:2] == ["network", "inspect"]:
    log("inspect")
    info = json.loads(network.read_text())
    if "unavailable" in faults and info["Containers"]:
        sys.exit(13)
    print(json.dumps([info]))
elif tool == "docker" and args[0] == "ps":
    log("nodes")
    print("\n".join(json.loads(network.read_text())["Containers"]))
elif tool == "docker" and args[0] == "inspect":
    log("address")
    print("fd00::2" if "GlobalIPv6Address" in args[-1] else "172.18.0.2")
elif tool == "docker" and args[0] == "rm":
    log("remove")
    assert args[1:] == ["-f", "-v", node]
    if "remove" in faults:
        sys.exit(21)
    info = json.loads(network.read_text())
    info["Containers"] = {}
    network.write_text(json.dumps(info))
elif tool == "docker" and args[:2] == ["network", "rm"]:
    log("release")
    assert args[2:] == [net]
    if "release" in faults:
        sys.exit(22)
    assert not json.loads(network.read_text())["Containers"]
    network.unlink()
elif tool == "docker" and args[:2] == ["image", "ls"]:
    log("images")
    print("sha256:" + "c"*64)
elif tool == "docker" and args[:2] == ["image", "rm"]:
    log("untag")
    sys.exit(23 if "untag" in faults else 0)
elif tool == "ginkgo":
    output = Path(next(a.split("=", 1)[1] for a in args if a.startswith("--output-dir=")))
    log("run", temp=env["TMPDIR"], output=str(output), existing=env["E2E_USE_EXISTING_CLUSTER"],
        disposable=env["E2E_DISPOSABLE"],
        context=config.read_text().strip(), images=[env.get("E2E_" + n + "_IMAGE") for n in
        ("OPERATOR", "CONFIG_INIT", "BACKUP_EXECUTOR", "UPGRADE_EXECUTOR")])
    if "replace" in faults:
        info = json.loads(network.read_text())
        info["Containers"] = {"f"*64: {}}
        network.write_text(json.dumps(info))
    if "missing" not in faults:
        for arg in args:
            if "-report=" in arg:
                (output / arg.split("=",1)[1]).write_text("report")
    wait("block-run")
    if "overlap" in faults:
        for _ in range(250):
            if (root/"trace").read_text().count('"event": "run"') >= 2:
                break
            time.sleep(0.02)
        else:
            sys.exit(25)
    sys.exit(17 if "run" in faults else 0)
else:
    log("unexpected-" + tool)
    sys.exit(97)
'''


class RunFixture(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
        for file in ("Makefile", "hack/ci/run-e2e.sh", "hack/ci/run-e2e.py"):
            (self.root / file).parent.mkdir(exist_ok=True, parents=True)
            shutil.copyfile(ROOT / file, self.root / file)
        shutil.copytree(ROOT / "mk", self.root / "mk")
        (self.root / "test/e2e").mkdir(parents=True)
        (self.root / "test/e2e/source.go").write_text("original")
        for name in ("e2e.test", "e2e-precompiled.test"):
            (self.root / "test/e2e" / name).write_text("unrelated")
        tools = self.root / "stubs"
        tools.mkdir()
        (tools / "stub").write_text(f"#!{sys.executable}\n" + TOOL)
        (tools / "stub").chmod(0o755)
        for name in TOOLS:
            (tools / name).symlink_to("stub")
        self.config = self.root / "supplied"
        self.config.write_text("caller")
        self.env = dict(PATH=str(tools) + os.pathsep + os.environ["PATH"], HOME=str(self.root),
                        TMPDIR=str(self.root), FIXTURE=str(self.root), KUBECONFIG=str(self.config),
                        GINKGO=str(tools / "ginkgo"), E2E_OPERATOR_IMAGE="operator:dev")
        self.split = dict(KUBECONFIG=str(self.root / "private"), E2E_RUN_ID="attempt", KIND_CLUSTER="lab")

    def calls(self):
        trace = self.root / "trace"
        return [json.loads(line) for line in trace.read_text().splitlines()] if trace.exists() else []

    def events(self):
        return [c["event"] for c in self.calls()]

    def start(self, target="test-e2e", *flags, **env):
        return subprocess.Popen([MAKE, *flags, target], cwd=self.root, env={**self.env, **env}, text=True,
                                stdout=subprocess.PIPE, stderr=subprocess.STDOUT, start_new_session=True)

    def finish(self, process, success=True):
        try:
            output, _ = process.communicate(timeout=20)
        except subprocess.TimeoutExpired:
            os.killpg(process.pid, signal.SIGKILL)
            process.communicate()
            raise
        self.assertEqual(process.returncode == 0, success, output)
        self.assertFalse(any(e.startswith("unexpected-") for e in self.events()), self.calls())
        self.assertEqual(self.config.read_text(), "caller")
        self.assertEqual((self.root / "test/e2e/source.go").read_text(), "original")
        for name in ("e2e.test", "e2e-precompiled.test"):
            self.assertEqual((self.root / "test/e2e" / name).read_text(), "unrelated")
        return output

    def execute(self, target="test-e2e", *, success=True, **env):
        (self.root / "trace").unlink(missing_ok=True)
        return self.finish(self.start(target, **env), success)


class RunnerTests(RunFixture):
    def test_preview_and_help_without_prerequisites(self):
        before = list(self.root.rglob("*"))
        self.finish(self.start("help"))
        for target in TARGETS:
            with self.subTest(target=target):
                env = dict(GINKGO="/missing", E2E_BINARY_DIR="/missing", E2E_JSON_REPORT="missing/file")
                self.assertIn("Preview", self.finish(self.start(target, E2E_DRY_RUN="true", **env)))
                self.finish(self.start(target, "-n", **env))
        self.assertEqual(self.events(), [])
        self.assertCountEqual(before, self.root.rglob("*"))

    def test_no_adoption_after_conflict_or_failed_discovery(self):
        for fault in ("collision", "discover", "network-exists", "networks", "conflict", "unavailable"):
            with self.subTest(fault=fault):
                self.execute(success=False, FAULTS=fault)
                self.assertFalse({"run", "remove", "release"} & set(self.events()))
                if fault != "unavailable":
                    self.assertNotIn("create", self.events())
        self.execute(success=False, KIND_CLUSTER="developer")
        self.assertEqual(self.events(), [])

    def test_lost_create_confirmation_and_partial_setup(self):
        for fault in ("lost", "create", "context"):
            with self.subTest(fault=fault):
                self.execute(success=False, FAULTS=fault, E2E_SKIP_CLEANUP="true")
                self.assertNotIn("run", self.events())
                self.assertEqual(self.events().count("remove"), int(fault != "lost"))
                self.assertEqual(self.events().count("release"), 1)
                self.assertFalse(list(self.root.glob("openbao-e2e-*")))

    def test_preparation_fails_before_resource_acquisition(self):
        self.execute(success=False, FAULTS="prerequisites")
        self.assertEqual(self.events(), ["prerequisites"])

    def test_success_and_test_failure(self):
        for status in ("", "run"):
            with self.subTest(status=status):
                self.execute(FAULTS=status, success=not status, KIND_NODE_IMAGE="node:version",
                             E2E_USE_EXISTING_CLUSTER="true", E2E_LABEL_FILTER="smoke && !other")
                calls = {c["event"]: c for c in self.calls()}
                self.assertEqual(calls["prerequisites"]["args"], ["manifests", "generate", "fmt", "vet"])
                self.assertEqual(calls["run"]["existing"], "false")
                self.assertEqual(calls["run"]["disposable"], "true")
                self.assertEqual(calls["run"]["context"], "kind-" + calls["create"]["name"])
                self.assertIn("--label-filter=smoke && !other", calls["run"]["args"])
                self.assertIn("node:version", calls["create"]["args"])
                self.assertEqual(self.events()[-4:], ["remove", "release", "images", "untag"])
                self.assertFalse(Path(calls["run"]["temp"]).exists())

    def test_multiple_failures_preserve_test_result(self):
        for failed in ("remove release untag", "run remove release untag"):
            with self.subTest(failed=failed):
                out = self.execute(success=False, FAULTS=failed)
                for code in (21, 22, 23):
                    self.assertIn(f"status {code}", out)
                if "run" in failed:
                    self.assertLess(out.index("status 17"), out.index("status 21"))
                    self.assertIn("Error 17", out)

    def test_replacement_is_preserved(self):
        out = self.execute(success=False, FAULTS="replace")
        self.assertIn("ownership changed", out)
        self.assertFalse({"remove", "release"} & set(self.events()))

    def test_concurrent_disposable_runs(self):
        first = self.start(FAULTS="overlap")
        second = self.start(FAULTS="overlap")
        self.finish(first)
        self.finish(second)
        a, b = [c for c in self.calls() if c["event"] == "run"]
        for key in ("name", "context", "config", "temp", "output"):
            self.assertNotEqual(a[key], b[key])
        self.assertEqual(len(set(a["images"] + b["images"])), 8)
        self.assertEqual(self.events().count("remove"), 2)
        self.assertEqual(self.events().count("release"), 2)

    def test_supplied_and_prepared_modes_never_own_a_cluster(self):
        for target in ("test-e2e-existing", "test-e2e-ci"):
            for fault in ("", "run"):
                with self.subTest(target=target, fault=fault):
                    self.execute(target, success=not fault, FAULTS=fault, KIND_CLUSTER="prepared",
                                 E2E_SKIP_IMAGE_BUILD="true", KUBECONFIG_CONTEXT="selected", E2E_DISPOSABLE="true")
                    run, = [c for c in self.calls() if c["event"] == "run"]
                    self.assertNotEqual(run["config"], str(self.config))
                    self.assertFalse(Path(run["config"]).exists())
                    self.assertEqual(run["context"], "selected" if target.endswith("existing") else "kind-prepared")
                    self.assertEqual(run["existing"], str(target.endswith("existing")).lower())
                    self.assertEqual(run["disposable"], "false")
                    self.assertFalse({"remove", "release", "discover", "create", "reserve"} & set(self.events()))
            for fault in ("installed", "query", "swap-copy"):
                self.execute(target, KIND_CLUSTER="prepared", success=False, FAULTS=fault)
                self.assertFalse({"run", "remove", "release"} & set(self.events()))
                self.assertFalse(list(self.root.glob("openbao-e2e-*")))
        self.execute("test-e2e-ci", success=False)
        self.execute("test-e2e-existing", success=False, KUBECONFIG="")
        self.execute("test-e2e-existing", success=False, E2E_OPERATOR_IMAGE="")
        self.assertNotIn("run", self.events())

    def test_caller_clusters_refuse_each_current_and_legacy_crd_without_operator_namespace(self):
        for target in ("test-e2e-existing", "test-e2e-ci"):
            for group in ("kubebao.org", "openbao.org"):
                for resource in ("openbaoclusters", "openbaotenants", "openbaorestores"):
                    crd = f"crd/{resource}.{group}"
                    with self.subTest(target=target, crd=crd):
                        output = self.execute(target, KIND_CLUSTER="prepared", INSTALLED_CRD=crd, success=False)
                        self.assertIn("existing OpenBao installation", output)
                        self.assertFalse({"prerequisites", "run", "remove", "release"} & set(self.events()))
                        self.assertFalse(list(self.root.glob("openbao-e2e-*")))

    def test_receipt_handoff_and_replay(self):
        self.execute("setup-test-e2e", **self.split)
        self.execute("test-e2e-ci", **self.split)
        self.assertNotIn("remove", self.events())
        run, = [c for c in self.calls() if c["event"] == "run"]
        self.assertNotEqual(run["config"], self.split["KUBECONFIG"])
        self.assertFalse(Path(run["config"]).exists())
        self.execute("cleanup-test-e2e", success=False, **{**self.split, "E2E_RUN_ID": "other"})
        self.assertNotIn("remove", self.events())
        self.execute("cleanup-test-e2e", **self.split)
        self.assertEqual(self.events().count("remove"), 1)
        self.assertFalse(Path(self.split["KUBECONFIG"]).exists())
        self.execute("cleanup-test-e2e", success=False, **self.split)
        self.assertNotIn("remove", self.events())

    def test_handoff_is_rechecked_after_preparation(self):
        self.execute("setup-test-e2e", **self.split)
        originals = {p: p.read_bytes() for p in (self.root / "private", self.root / "private.owner",
                                                 self.root / "lab.json")}
        for fault in ("swap-config", "swap-copy", "swap-receipt", "swap-node"):
            with self.subTest(fault=fault):
                self.execute("test-e2e-ci", FAULTS=fault, success=False, **self.split)
                self.assertFalse({"run", "remove", "release"} & set(self.events()))
                self.assertFalse(list(self.root.glob("openbao-e2e-*")))
                for path, data in originals.items():
                    path.write_bytes(data)
        self.execute("cleanup-test-e2e", **self.split)

    def test_no_overwrites_of_existing_files_or_links(self):
        for name in ("private", "private.owner"):
            path = self.root / name
            path.symlink_to(self.config)
            self.execute("setup-test-e2e", success=False, **self.split)
            self.assertNotIn("reserve", self.events())
            self.assertTrue(path.is_symlink())
            path.unlink()
        self.execute(success=False, E2E_JSON_REPORT=str(self.config))
        self.assertNotIn("run", self.events())

    def test_debug_retention_only_on_completed_setup(self):
        self.execute(E2E_SKIP_CLEANUP="true")
        run, = [c for c in self.calls() if c["event"] == "run"]
        self.assertNotIn("remove", self.events())
        receipt = json.loads(Path(run["config"] + ".owner").read_text())
        self.execute("cleanup-test-e2e", KIND_CLUSTER=run["name"], E2E_RUN_ID=receipt["owner"],
                     KUBECONFIG=run["config"])
        self.assertIn("remove", self.events())

    def test_all_requested_reports_are_required_even_after_failure(self):
        env = dict(E2E_JSON_REPORT="reports/a file", E2E_JUNIT_REPORT="reports/b", E2E_GOJSON_REPORT="reports/c")
        for fault in ("missing", "run missing"):
            out = self.execute(FAULTS=fault, success=False, **env)
            self.assertEqual(out.count("requested report missing"), 3)
            if "run" in fault:
                self.assertLess(out.index("status 17"), out.index("requested report missing"))
        self.execute(FAULTS="run", success=False, **env)
        for dest in env.values():
            self.assertEqual((self.root / dest).read_text(), "report")

    def test_interrupt_stops_workers_before_cleanup(self):
        for target, phase, sig in (("test-e2e", "block-run", signal.SIGINT),
                                   ("test-e2e", "block-create", signal.SIGTERM),
                                   ("setup-test-e2e", "block-create", signal.SIGTERM),
                                   ("test-e2e-existing", "block-run", signal.SIGINT),
                                   ("test-e2e-ci", "block-run", signal.SIGTERM)):
            with self.subTest(target=target, phase=phase, sig=sig):
                (self.root / "trace").unlink(missing_ok=True)
                env = self.split if target == "setup-test-e2e" else {
                    "KIND_CLUSTER": "" if target == "test-e2e" else "prepared"}
                process = self.start(target, FAULTS=phase, E2E_SKIP_IMAGE_BUILD="true", **env)
                for _ in range(400):
                    if "child-ready" in self.events() or process.poll() is not None:
                        break
                    time.sleep(0.025)
                if process.poll() is None:
                    if target == "setup-test-e2e":
                        os.kill(process.pid, sig)  # perfcheck cancels Make directly.
                    else:
                        os.killpg(process.pid, sig)
                output = self.finish(process, success=False)
                events = self.events()
                self.assertIn("child-stopped", events, output)
                if target in ("test-e2e", "setup-test-e2e"):
                    self.assertLess(events.index("child-stopped"), events.index("remove"))
                    self.assertIn("release", events)
                else:
                    self.assertNotIn("remove", events)
                self.assertFalse(list(self.root.glob("openbao-e2e-*")))


if __name__ == "__main__":
    unittest.main()
