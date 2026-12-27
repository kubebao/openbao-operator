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

def connection(name):
    return f"kind-{name}\nserver: https://127.0.0.1:4141\nca: test-ca\ncert: test-cert\nkey: private-canary\n"

if tool == "git" and args[0] == "ls-files":
    if "late" in faults:
        (root / "staging-started").touch()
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
    live = connection(value("--name"))
    if config.name == "creating.kubeconfig":
        log("confirm")
        assert env["KIND_EXPERIMENTAL_PROVIDER"] == "docker"
        assert env["KIND_EXPERIMENTAL_DOCKER_NETWORK"] == cluster + "-network"
        assert args == ["get", "kubeconfig", "--name", cluster]
        wait("block-confirm")
        print("using docker due to KIND_EXPERIMENTAL_PROVIDER", file=sys.stderr)
        if "live-error" in faults:
            print(live, file=sys.stderr)
            sys.exit(15)
        for fault, field in (("endpoint", "4141"), ("ca", "test-ca"), ("cert", "test-cert"), ("key", "private-canary")):
            if fault in faults:
                live = live.replace(field, "different")
        if "empty-live" in faults:
            live = ""
    else:
        log("prepared")
    print(live)  # The CLI adds a newline to the encoded config.
elif tool == "kind" and args[:2] == ["create", "cluster"]:
    log("create")
    assert "--retain" in args and value("--kubeconfig") == str(config) and value("--name") == cluster
    assert env["KIND_EXPERIMENTAL_DOCKER_NETWORK"] == cluster + "-network"
    if "create-empty" in faults:
        sys.exit(14)
    info = json.loads(network.read_text())
    info["Containers"] = {node: {"Name": cluster + "-control-plane"}}
    if env.get("E2E_NETWORK_PROFILE"):
        info["Containers"]["c"*64] = {"Name": cluster + "-worker"}
        if "missing-worker" not in faults:
            info["Containers"]["d"*64] = {"Name": cluster + "-worker2"}
    if "extra" in faults:
        info["Containers"]["e"*64] = {"Name": cluster + "-worker3"}
    if "wrong-name" in faults:
        info["Containers"][node]["Name"] = cluster + "-other"
    if "replacement" in faults:
        info["Containers"]["f"*64] = info["Containers"].pop(node)
    if "many-nodes" in faults:
        info["Containers"] = {str(i) * 64: {} for i in range(1, 9)}
    network.write_text(json.dumps(info))
    if "competing" in faults:
        sys.exit(14)  # Another Kind invocation created this node on the reserved network.
    config.write_text(connection(cluster))
    wait("block-create")
    sys.exit(14 if "create" in faults else 0)
elif tool == "kubectl":
    log("kubectl")
    if "current-context" in args:
        if "context-error" in faults:
            print(config.read_text(), file=sys.stderr)
            sys.exit(16)
        print("wrong" if "context" in faults else Path(value("--kubeconfig")).read_text().splitlines()[0])
    elif "--raw=/readyz" in args:
        assert value("--kubeconfig") == str(config) and config.name == "creating.kubeconfig"
        assert value("--context") == "kind-" + cluster and "--request-timeout=10s" in args
        if "api-error" in faults:
            print(config.read_text(), file=sys.stderr)
            sys.exit(18)
        if "change-staged" in faults:
            config.write_text("changed")
        if "change-ids" in faults:
            info = json.loads(network.read_text())
            info["Containers"]["f"*64] = info["Containers"].pop(node)
            network.write_text(json.dumps(info))
        if "switch-roles" in faults:
            info = json.loads(network.read_text())
            members = info["Containers"]
            members[node], members["c"*64] = members["c"*64], members[node]
            network.write_text(json.dumps(info))
        if "interrupt-final" in faults or "lost-final" in faults:
            (root / "final-read").touch()
        print("failed" if "unready" in faults else "ok")
    elif "view" in args:
        print(value("--context"))
    elif "namespace/openbao-operator-system" in args:
        if "late" in faults and not (root / "staging-started").exists():
            sys.exit(0)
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
    if "lost-inventory" in faults and info["Containers"] and not (root / "lost-inventory").exists():
        (root / "lost-inventory").touch()
        sys.exit(13)
    if "unavailable" in faults and info["Containers"]:
        sys.exit(13)
    print(json.dumps([info]))
elif tool == "docker" and args[0] == "ps":
    log("nodes")
    if (root / "final-read").exists():
        (root / "final-read").unlink()
        if "interrupt-final" in faults:
            os.kill(os.getppid(), signal.SIGTERM)
        if "lost-final" in faults:
            sys.exit(19)
    if "nodes-unavailable" in faults:
        sys.exit(13)
    print(node if "detached" in faults else "\n".join(json.loads(network.read_text())["Containers"]))
elif tool == "docker" and args[0] == "inspect":
    log("address")
    print("fd00::2" if "GlobalIPv6Address" in args[-1] else "172.18.0.2")
elif tool == "docker" and args[0] == "rm":
    log("remove")
    assert args[1:] in (["-f", "-v", node], ["-f", "-v", node, "c"*64, "d"*64])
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
        context=config.read_text().splitlines()[0], images=[env.get("E2E_" + n + "_IMAGE") for n in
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


class PublicationTests(RunFixture):
    def setUp(self):
        super().setUp()
        self.public = Path(self.split["KUBECONFIG"])
        self.receipt = Path(str(self.public) + ".owner")
        # Inject filesystem errors in the runner process. Kind and Docker still
        # use the normal stand-ins, including when a fresh process retries cleanup.
        python = self.root / "stubs/python3"
        python.write_text(f"#!{sys.executable}\n" + r'''
import contextlib, os, runpy, signal, sys
from pathlib import Path

sys.argv = sys.argv[2:]  # python3 -B script target
fault = os.environ.get("PUBLICATION_FAULT")
suffix = os.environ.get("PUBLICATION_SUFFIX", "")
target = Path(os.environ["KUBECONFIG"] + suffix)
staged_name = "receipt" if suffix else "kubeconfig"
original_open, original_link = Path.open, os.link

@contextlib.contextmanager
def failing_writer(stream):
    with stream:
        if fault == "short":
            stream.write(b"bad" if "b" in stream.mode else "{")
            raise OSError("short write")
        yield stream
    if fault == "close":
        raise OSError("close failed")
    os.truncate(stream.name, 1)

def open_file(path, mode="r", *args, **kwargs):
    stream = original_open(path, mode, *args, **kwargs)
    if (fault in ("short", "close", "truncate") and "x" in mode
            and path.name in (target.name, staged_name)):
        return failing_writer(stream)
    return stream

def link(src, dest, **kwargs):
    if fault == "unsupported":
        raise OSError("links unavailable")
    if dest == target and fault == "collision":
        target.write_text("someone else's file")
    original_link(src, dest, **kwargs)
    if dest == target:
        if fault == "replace":
            saved = target.rename(target.with_name("original"))
            target.write_bytes(saved.read_bytes())
        if fault == "term":
            os.kill(os.getpid(), signal.SIGTERM)
        if fault == "loss":
            os._exit(79)

if fault:
    Path.open, os.link = open_file, link
runpy.run_path(sys.argv[0], run_name="__main__")
''')
        python.chmod(0o700)

    def fail_setup(self, fault, suffix="", **env):
        output = self.execute("setup-test-e2e", success=False, **self.split, **env,
                              PUBLICATION_FAULT=fault, PUBLICATION_SUFFIX=suffix)
        self.assertNotIn("private-canary", output)
        if "reserve" in self.events():
            args = next(c["args"] for c in self.calls() if c["event"] == "reserve")
            marker = next(a.split("=", 1)[1] for a in args if a.startswith("openbao.test.reservation="))
            self.assertNotIn(marker, output)
            self.assertIn("b" * 64, output)
            self.assertIn("a" * 64, output)
        return output

    def test_require_links_before_resource_acquisition(self):
        self.assertIn("hard link", self.fail_setup("unsupported"))
        self.assertNotIn("reserve", self.events())
        self.execute("setup-test-e2e", success=False, **{**self.split, "KUBECONFIG": str(self.config / "invalid")})
        self.assertNotIn("reserve", self.events())

    def test_failed_writes_never_publish_partial_files(self):
        for suffix in ("", ".owner"):
            for fault in ("short", "close", "truncate"):
                with self.subTest(suffix=suffix, fault=fault):
                    self.fail_setup(fault, suffix)
                    self.assertEqual(self.events()[-2:], ["remove", "release"])
                    self.assertFalse(self.public.exists() or self.receipt.exists())
                    self.assertFalse(list(self.root.glob(".openbao-e2e-*")))

    def test_exclusive_publication_preserves_a_racing_file(self):
        for suffix, target in (("", self.public), (".owner", self.receipt)):
            with self.subTest(suffix=suffix):
                self.fail_setup("collision", suffix)
                self.assertEqual(self.events()[-2:], ["remove", "release"])
                self.assertEqual(target.read_text(), "someone else's file")
                target.unlink()
                self.assertFalse(self.public.exists() or self.receipt.exists())

    def test_interrupt_after_either_link_rolls_back(self):
        for suffix in ("", ".owner"):
            with self.subTest(suffix=suffix):
                self.fail_setup("term", suffix)
                self.assertEqual(self.events()[-2:], ["remove", "release"])
                self.assertFalse(self.public.exists() or self.receipt.exists())

    def test_replacement_during_publication_survives_rollback(self):
        self.fail_setup("replace")
        self.assertEqual(self.public.read_bytes(), (self.root / "original").read_bytes())
        self.assertFalse(self.receipt.exists())
        self.assertEqual(self.events()[-2:], ["remove", "release"])

    def test_failed_publication_and_rollback_preserve_all_failures(self):
        output = self.fail_setup("close", ".owner", FAULTS="remove release")
        self.assertLess(output.index("close failed"), output.index("status 21"))
        self.assertIn("status 22", output)
        self.assertGreater(output.rindex("a" * 64), output.index("status 22"))
        self.assertFalse(self.public.exists() or self.receipt.exists())
        self.execute("cleanup-test-e2e", success=False, **self.split)
        self.assertEqual(self.events(), [])

    def test_loss_before_receipt_requires_manual_inspection(self):
        self.fail_setup("loss")
        self.assertTrue(self.public.exists())
        self.assertFalse(self.receipt.exists())
        output = self.execute("cleanup-test-e2e", success=False, **self.split)
        self.assertIn("lab-network", output)
        self.assertEqual(self.events(), [])
        self.assertTrue(self.public.exists())

    def test_loss_after_receipt_allows_verified_cleanup(self):
        self.fail_setup("loss", ".owner")
        for path in (self.public, self.receipt):
            self.assertEqual(path.stat().st_mode & 0o777, 0o600)
        self.execute("cleanup-test-e2e", **self.split)
        self.assertEqual(self.events(), ["inspect", "nodes", "remove", "release"])
        self.assertFalse(self.public.exists() or self.receipt.exists())

    def test_byte_identical_replacements_are_preserved(self):
        self.execute("setup-test-e2e", **self.split)
        for path in (self.public, self.receipt):
            with self.subTest(path=path):
                saved = path.rename(self.root / "original")
                path.write_bytes(saved.read_bytes())
                self.execute("cleanup-test-e2e", success=False, **self.split)
                self.assertEqual(self.events(), [])
                self.assertEqual(path.read_bytes(), saved.read_bytes())
                saved.replace(path)
        self.execute("cleanup-test-e2e", **self.split)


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
                out = self.execute(success=False, FAULTS=fault)
                self.assertFalse({"run", "remove", "release"} & set(self.events()))
                if fault != "unavailable":
                    self.assertNotIn("create", self.events())
                else:
                    self.assertIn("Inspect Docker network " + "b" * 64, out)
        self.execute(success=False, KIND_CLUSTER="developer")
        self.assertEqual(self.events(), [])

    def test_lost_create_confirmation_and_partial_setup(self):
        for fault in ("lost", "create-empty"):
            with self.subTest(fault=fault):
                self.execute(success=False, FAULTS=fault, E2E_SKIP_CLEANUP="true")
                self.assertNotIn("run", self.events())
                self.assertNotIn("remove", self.events())
                self.assertEqual(self.events().count("release"), 1)
                self.assertFalse(list(self.root.glob("openbao-e2e-*")))

    def test_failed_creation_cannot_acquire_nodes_during_cleanup(self):
        for fault in ("competing", "create", "lost-inventory"):
            with self.subTest(fault=fault):
                out = self.execute(success=False, FAULTS=fault, E2E_SKIP_CLEANUP="true")
                self.assertFalse({"run", "remove", "release"} & set(self.events()))
                self.assertIn("cluster cleanup failed", out)
                self.assertIn("inspect", out.lower())
                self.assertIn("b" * 64, out)
                self.assertIn("a" * 64, out)
                self.assertNotIn("Keeping ", out)
                self.assertFalse(any(p.is_dir() for p in self.root.glob("openbao-e2e-*")))
                created, = [c["name"] for c in self.calls() if c["event"] == "create"]
                network = json.loads((self.root / (created + ".json")).read_text())
                self.assertEqual(list(network["Containers"]), ["a" * 64])

    def test_creation_must_confirm_live_identity_before_cleanup_or_handoff(self):
        for target in ("test-e2e", "setup-test-e2e"):
            for fault in ("replacement cert", "endpoint", "ca", "key", "empty-live", "live-error",
                          "context", "context-error", "api-error", "unready", "change-staged",
                          "change-ids", "lost-final", "interrupt-final", "extra", "wrong-name"):
                with self.subTest(target=target, fault=fault):
                    config = self.root / ("private-" + fault.split()[0])
                    options = {} if target == "test-e2e" else {
                        **self.split, "KIND_CLUSTER": "lab-" + fault.split()[0], "KUBECONFIG": str(config)}
                    out = self.execute(target, FAULTS=fault, success=False, **options)
                    self.assertIn("create", self.events())
                    self.assertFalse({"remove", "release", "run"} & set(self.events()))
                    self.assertNotIn("private-canary", out)
                    self.assertIn("Inspect Docker network", out)
                    self.assertFalse(config.exists())
                    self.assertFalse(config.with_suffix(".owner").exists())
                    created, = [c for c in self.calls() if c["event"] == "create"]
                    self.assertFalse(Path(created["config"]).exists())
                    nodes = json.loads((self.root / (created["name"] + ".json")).read_text())["Containers"]
                    self.assertIn(("f" if fault in ("replacement cert", "change-ids") else "a") * 64, nodes)

    def test_network_setup_refuses_unsupported_topology(self):
        for fault in ("extra", "wrong-name", "change-ids", "missing-worker", "switch-roles"):
            with self.subTest(fault=fault):
                config = self.root / ("private-" + fault)
                options = {**self.split, "KIND_CLUSTER": "lab-" + fault, "KUBECONFIG": str(config)}
                self.execute("setup-test-e2e", FAULTS=fault, E2E_NETWORK_PROFILE="dual-ipv4",
                             E2E_KIND_CONFIG="kind.yaml", success=False, **options)
                self.assertIn("create", self.events())
                self.assertFalse({"remove", "release", "run"} & set(self.events()))
                self.assertFalse(config.exists())
                self.assertFalse(config.with_suffix(".owner").exists())

    def test_partial_split_setup_reports_bounded_inspection_details(self):
        out = self.execute("setup-test-e2e", FAULTS="create many-nodes", success=False, **self.split)
        self.assertIn("status 14", out)
        self.assertIn("b" * 64, out)
        self.assertIn("1" * 64, out)
        self.assertIn("+5 more", out)
        self.assertNotIn("4" * 64, out)
        self.assertFalse({"remove", "release"} & set(self.events()))
        self.assertFalse((self.root / "private").exists())
        self.assertFalse((self.root / "private.owner").exists())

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

    def test_images_from_one_repository_remain_distinct(self):
        repo = "registry.example.org:5000/testing/tools"
        roles = ("OPERATOR", "CONFIG_INIT", "BACKUP_EXECUTOR", "UPGRADE_EXECUTOR")
        images = {f"E2E_{role}_IMAGE": f"{repo}:{role.lower()}" for role in roles}
        for target, cluster in (("test-e2e", ""), ("test-e2e-ci", "prepared")):
            for skip in ("false", "true"):
                with self.subTest(target=target, skip=skip):
                    self.execute(target, KIND_CLUSTER=cluster, E2E_SKIP_IMAGE_BUILD=skip, **images)
                    run, = [c for c in self.calls() if c["event"] == "run"]
                    if skip == "true":
                        self.assertEqual(run["images"], list(images.values()))
                        self.assertNotIn("images", self.events())
                    else:
                        owner, = [c["args"][-1].rsplit("=", 1)[1] for c in self.calls() if c["event"] == "images"]
                        self.assertEqual(run["images"], [f"{repo}:e2e-{owner}-{role}" for role in
                                                         ("manager", "init", "backup", "upgrade")])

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
        self.assertEqual(self.events()[-7:], ["inspect", "nodes", "confirm", "kubectl", "kubectl", "inspect", "nodes"])
        self.assertEqual(Path(self.split["KUBECONFIG"]).stat().st_mode & 0o777, 0o600)
        for fault in ("installed", "query"):
            self.execute("test-e2e-ci", FAULTS=fault, success=False, **self.split)
            self.assertFalse({"run", "remove", "release"} & set(self.events()))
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

    def test_retry_after_network_removal_fails(self):
        self.execute("setup-test-e2e", **self.split)
        config, receipt, network = (self.root / name for name in ("private", "private.owner", "lab.json"))
        out = self.execute("cleanup-test-e2e", FAULTS="release", success=False, **self.split)
        self.assertIn("status 22", out)
        self.assertEqual(self.events()[-2:], ["remove", "release"])
        self.assertEqual(json.loads(network.read_text())["Containers"], {})
        original = {p: p.read_bytes() for p in (config, receipt, network)}
        for target, fault in (("test-e2e-ci", ""), ("cleanup-test-e2e", "detached"),
                              ("cleanup-test-e2e", "nodes-unavailable")):
            with self.subTest(target=target, fault=fault):
                self.execute(target, FAULTS=fault, success=False, **self.split)
                self.assertFalse({"remove", "release", "run"} & set(self.events()))
        for path, changed in ((config, b"different"), (receipt, b"{}"),
                              (network, original[network].replace(b"b" * 64, b"c" * 64)),
                              (network, original[network].replace(b"openbao.test.reservation", b"replaced"))):
            with self.subTest(path=path):
                path.write_bytes(changed)
                self.execute("cleanup-test-e2e", success=False, **self.split)
                self.assertFalse({"remove", "release"} & set(self.events()))
                self.assertEqual(path.read_bytes(), changed)
                path.write_bytes(original[path])
        self.execute("cleanup-test-e2e", **self.split)
        self.assertEqual(self.events(), ["inspect", "nodes", "release"])
        self.assertFalse(any(path.exists() for path in original))

    def test_cleanup_refuses_partial_or_replaced_inventory(self):
        self.execute("setup-test-e2e", E2E_NETWORK_PROFILE="ipv4", E2E_KIND_CONFIG="kind.yaml", **self.split)
        network = self.root / "lab.json"
        info = json.loads(network.read_text())
        for node in ("a" * 64, "f" * 64):
            with self.subTest(node=node):
                info["Containers"] = {node: {}}
                network.write_text(json.dumps(info))
                self.execute("cleanup-test-e2e", success=False, **self.split)
                self.assertFalse({"remove", "release"} & set(self.events()))
                self.assertEqual(json.loads(network.read_text()), info)

    def test_installation_check_follows_preparation_on_all_caller_clusters(self):
        self.execute("setup-test-e2e", **self.split)
        for target, env in (("test-e2e-existing", {}), ("test-e2e-ci", {"KIND_CLUSTER": "named"}),
                            ("test-e2e-ci", self.split)):
            for fault, crd in (("installed", ""), ("", "crd/openbaoclusters.kubebao.org"),
                               ("", "crd/openbaotenants.openbao.org"), ("query", "")):
                with self.subTest(target=target, cluster=env.get("KIND_CLUSTER"), fault=fault, crd=crd):
                    marker = self.root / "staging-started"
                    marker.unlink(missing_ok=True)
                    out = self.execute(target, FAULTS="late " + fault, INSTALLED_CRD=crd, success=False, **env)
                    self.assertTrue(marker.exists())
                    self.assertIn("status 12" if fault == "query" else "existing OpenBao installation", out)
                    self.assertFalse({"run", "remove", "release", "images"} & set(self.events()))
                    self.assertEqual(self.events()[-1], "kubectl")
        self.execute("cleanup-test-e2e", **self.split)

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
                                   ("test-e2e", "block-confirm", signal.SIGINT),
                                   ("setup-test-e2e", "block-confirm", signal.SIGTERM),
                                   ("test-e2e-existing", "block-run", signal.SIGINT),
                                   ("test-e2e-ci", "block-run", signal.SIGTERM)):
            with self.subTest(target=target, phase=phase, sig=sig):
                (self.root / "trace").unlink(missing_ok=True)
                env = {**self.split, "KIND_CLUSTER": phase} if target == "setup-test-e2e" else {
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
                if phase in ("block-create", "block-confirm"):
                    self.assertFalse({"remove", "release"} & set(events))
                    self.assertIn("a" * 64, output)
                    self.assertIn("b" * 64, output)
                elif target == "test-e2e":
                    self.assertLess(events.index("child-stopped"), events.index("remove"))
                    self.assertIn("release", events)
                else:
                    self.assertNotIn("remove", events)
                self.assertFalse(any(p.is_dir() for p in self.root.glob("openbao-e2e-*")))


if __name__ == "__main__":
    unittest.main()
