#!/usr/bin/env python3
"""Run the E2E suite or transfer a disposable Kind cluster between CI steps."""

import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import shlex
import shutil
import signal
import subprocess
import sys
import tempfile
import time

ENV = os.environ
KIND = ENV.get("KIND") or "kind"
KUBECTL = ENV.get("KUBECTL") or "kubectl"
IMAGES = {
    "E2E_OPERATOR_IMAGE": ("example.com/openbao-operator", "manager"),
    "E2E_CONFIG_INIT_IMAGE": ("openbao-init", "init"),
    "E2E_BACKUP_EXECUTOR_IMAGE": ("openbao-backup", "backup"),
    "E2E_UPGRADE_EXECUTOR_IMAGE": ("openbao-upgrade", "upgrade"),
}
REPORTS = {"JUNIT": "junit.xml", "JSON": "ginkgo.json", "GOJSON": "go.json"}
interrupted = 0
cleaning = False


def interrupt(signum, _frame):
    global interrupted
    interrupted = interrupted or signum


def command(*args, capture=False, cwd=None, private=False):
    """Stop the entire foreground job before teardown, including Ginkgo workers."""
    if interrupted and not cleaning:
        raise InterruptedError("run interrupted")
    deadline = time.monotonic() + 60 if cleaning or private else None
    # Kubeconfig readers can include credentials in either output stream.
    with subprocess.Popen(args, cwd=cwd, start_new_session=True, text=True,
                          stdout=subprocess.PIPE if capture or private else None,
                          stderr=subprocess.DEVNULL if private else None) as proc:
        while True:
            try:
                output, _ = proc.communicate(timeout=0.25)
                break
            except subprocess.TimeoutExpired:
                if deadline and time.monotonic() >= deadline:
                    os.killpg(proc.pid, signal.SIGKILL)
                    raise TimeoutError(f"{args[0]} timed out") from None
                if cleaning or not interrupted:
                    continue
                try:
                    os.killpg(proc.pid, interrupted)
                    proc.communicate(timeout=5)
                except (ProcessLookupError, subprocess.TimeoutExpired):
                    pass
                try:
                    os.killpg(proc.pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
                proc.wait()
                raise InterruptedError("run interrupted") from None
        if proc.returncode:
            raise subprocess.CalledProcessError(proc.returncode, args)
        return output


def required(key):
    value = ENV.get(key, "").strip()
    if not value:
        raise ValueError(f"{key} is required")
    return value


def check_id(value):
    if not re.fullmatch("[a-f0-9]{64}", value):
        raise ValueError("invalid Docker resource ID")
    return value


def cluster_name():
    name = required("KIND_CLUSTER")
    if not re.fullmatch("[a-z0-9][a-z0-9-]*", name):
        raise ValueError("invalid KIND_CLUSTER")
    return name


def kubeconfig():
    value = required("KUBECONFIG")
    if os.pathsep in value:
        raise ValueError("supply one kubeconfig file")
    return Path(value).absolute()


def config_bytes(path):
    if path.is_symlink() or not path.is_file():
        raise ValueError("missing or replaced kubeconfig")
    return path.read_bytes()


def config_digest(path):
    return hashlib.sha256(config_bytes(path)).hexdigest()


def file_id(path):
    info = path.lstat()
    return [info.st_dev, info.st_ino]


def context(path):
    name = command(KUBECTL, "--kubeconfig", path, "config", "current-context", private=True).strip()
    if not name:
        raise ValueError("no selected kubeconfig context")
    return name


class Cluster:
    """Track network ownership separately from the nodes confirmed after Kind succeeds."""

    def __init__(self):
        self.name = cluster_name()
        self.owner = required("E2E_RUN_ID")
        self.config = kubeconfig()
        self.receipt = Path(str(self.config) + ".owner")
        self.network = self.name + "-network"
        self.network_id = ""
        self.nodes = []
        self.digest = ""
        self.config_id = None
        self.marker = ""
        self.record = None

    def report_nodes(self, reason):
        print(f"{reason} Docker network {self.network_id} (confirmed node IDs: {', '.join(self.nodes[:3])})",
              file=sys.stderr, flush=True)

    def node_mismatch(self, nodes):
        sample = ", ".join(nodes[:3]) or "none"
        if len(nodes) > 3:
            sample += f" (+{len(nodes) - 3} more)"
        return ValueError(f"node ownership changed for {self.name}. Inspect Docker network "
                          f"{self.network_id} (observed node IDs: {sample})")

    def inventory(self):
        # A same-name replacement must never become a cleanup target. Compare
        # the Kind label inventory with the members of our private network.
        info, = json.loads(command("docker", "network", "inspect", self.network, capture=True))
        labels = info["Labels"]
        if (not isinstance(labels, dict) or info["Name"] != self.network or labels.get("openbao.test.owner") != self.owner
                or not self.marker or labels.get("openbao.test.reservation") != self.marker
                or labels.get("openbao.test.cluster") != self.name
                or (self.network_id and self.network_id != info["Id"])):
            raise ValueError(f"network ownership changed for {self.name}")
        self.network_id = check_id(info["Id"])
        if not isinstance(info["Containers"], dict):
            raise ValueError(f"cannot verify members of Docker network {self.network_id}")
        members = sorted(check_id(node) for node in info["Containers"])
        ids = command("docker", "ps", "-aq", "--no-trunc", "--filter",
                      f"label=io.x-k8s.kind.cluster={self.name}", capture=True).split()
        nodes = sorted(check_id(node) for node in ids)
        if nodes != members:
            raise self.node_mismatch(sorted(set(nodes + members)))
        return info["Containers"]

    def creation_nodes(self):
        members = self.inventory()
        names = {node: member["Name"] for node, member in members.items()}
        expected = [self.name + "-control-plane"]
        if ENV.get("E2E_NETWORK_PROFILE"):
            expected.extend([self.name + "-worker", self.name + "-worker2"])
        if sorted(names.values()) != expected:
            raise self.node_mismatch(sorted(names))
        return names

    def inspect(self, *, allow_empty=False):
        nodes = sorted(self.inventory())
        if nodes != self.nodes and not (allow_empty and not nodes):
            raise self.node_mismatch(nodes)
        return nodes

    def confirm(self, staging):
        # A same-name cluster can replace ours before the first inventory.
        # Kind exports the external config at creation. Its get command
        # encodes that same config from the current control plane and adds a newline.
        staged = config_bytes(staging)
        candidates = self.creation_nodes()
        live = command(KIND, "get", "kubeconfig", "--name", self.name, private=True)
        if not staged.strip() or live.encode().rstrip(b"\n") != staged.rstrip(b"\n"):
            raise ValueError("live Kind connection does not match the created cluster")
        expected = "kind-" + self.name
        if context(staging) != expected:
            raise ValueError("Kind did not confirm the requested context")
        # The network profiles install CNI only after handoff.
        ready = command(KUBECTL, "--kubeconfig", staging, "--context", expected,
                        "--request-timeout=10s", "get", "--raw=/readyz", private=True)
        if ready.strip() != "ok":
            raise ValueError("Kind API server is not ready")
        if self.creation_nodes() != candidates or config_bytes(staging) != staged:
            raise ValueError("Kind nodes or kubeconfig changed during confirmation")
        if interrupted:
            raise InterruptedError("interrupted during Kind confirmation")
        self.nodes = sorted(candidates)
        return staged

    def create(self):
        if self.name in command(KIND, "get", "clusters", capture=True).splitlines():
            raise ValueError(f"Kind cluster already exists: {self.name}")
        if self.network in command("docker", "network", "ls", "--format", "{{.Name}}", capture=True).splitlines():
            raise ValueError(f"Docker network already exists: {self.network}")
        # Test the destination filesystem before reserving any Docker resources.
        self.config.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
        for path in (self.config, self.receipt):
            try:
                path.lstat()
            except FileNotFoundError:
                continue
            raise ValueError("refusing to overwrite an existing kubeconfig or ownership record")
        with tempfile.TemporaryDirectory(prefix=".openbao-e2e-", dir=self.config.parent) as temp:
            directory = Path(temp)
            probe = directory / "probe"
            probe.touch()
            try:
                os.link(probe, directory / "probe.link")
            except OSError as error:
                raise OSError("the kubeconfig directory must support hard links") from error
            staged = self.provision()
            self.report_nodes("Confirmed")
            self.publish(directory, staged)

    def provision(self):
        # Fresh even when a caller repeats a run ID. If the create response is
        # lost, only this reservation can prove the network belongs to us.
        self.marker = secrets.token_hex(16)
        network_args = ["--ipv6"] if ENV.get("E2E_NETWORK_PROFILE") else []
        self.network_id = check_id(command(
            "docker", "network", "create", *network_args, "--label", f"openbao.test.owner={self.owner}",
            "--label", f"openbao.test.cluster={self.name}", "--label", f"openbao.test.reservation={self.marker}",
            self.network, capture=True).strip())
        self.inspect()
        ENV["KIND_EXPERIMENTAL_DOCKER_NETWORK"] = self.network
        # Disable rollback by name. If creation fails, even nodes on our
        # reserved network might belong to a competing Kind invocation.
        # Never pass a caller's output path to Kind. Publish only a verified
        # configuration, and only if the destination is still unused.
        staging = Path(ENV["TMPDIR"]) / "creating.kubeconfig"
        ENV["KUBECONFIG"] = str(staging)
        args = [KIND, "create", "cluster", "--retain", "--name", self.name, "--kubeconfig", staging]
        if ENV.get("KIND_NODE_IMAGE"):
            args.extend(["--image", ENV["KIND_NODE_IMAGE"]])
        if ENV.get("E2E_NETWORK_PROFILE"):
            args.extend(["--config", required("E2E_KIND_CONFIG")])
        command(*args)
        return self.confirm(staging)

    def publish(self, directory, staged):
        # Close and verify both private files before exposing either path.
        # A hard link preserves file identity and fails if a caller won the race.
        config = directory / "kubeconfig"
        receipt = directory / "receipt"
        with config.open("xb") as dest:
            config_id = file_id(config)
            dest.write(staged)
        digest = hashlib.sha256(staged).hexdigest()
        with receipt.open("xb") as stream:
            record = dict(cluster=self.name, owner=self.owner, network=self.network_id,
                          marker=self.marker, nodes=self.nodes, kubeconfig=digest,
                          config_id=config_id, receipt_id=file_id(receipt))
            encoded = json.dumps(record, sort_keys=True).encode()
            stream.write(encoded)
        if (file_id(config) != config_id or config_bytes(config) != staged
                or file_id(receipt) != record["receipt_id"] or receipt.read_bytes() != encoded):
            raise ValueError("incomplete or replaced Kind handoff files")
        if interrupted:
            raise InterruptedError("setup interrupted before publishing kubeconfig")
        os.link(config, self.config)
        self.config_id = config_id
        self.digest = digest
        self.check_files()
        if interrupted:
            raise InterruptedError("setup interrupted before publishing ownership record")
        os.link(receipt, self.receipt)
        self.record = record
        self.check_files()
        ENV["KUBECONFIG"] = str(self.config)

    def read_record(self):
        if self.receipt.is_symlink() or not self.receipt.is_file():
            raise ValueError("missing or linked ownership record")
        encoded = self.receipt.read_bytes()
        record = json.loads(encoded)
        if file_id(self.receipt) != record["receipt_id"] or json.dumps(record, sort_keys=True).encode() != encoded:
            raise ValueError("changed or replaced ownership record")
        return record

    def resume(self):
        try:
            self.load_record()
        except ERRORS:
            print(f"Cannot verify the Kind handoff. Inspect Docker network {self.network} "
                  "against the confirmed IDs from setup before removing any resources.", file=sys.stderr)
            raise

    def load_record(self):
        record = self.read_record()
        if record["cluster"] != self.name or record["owner"] != self.owner or not record["nodes"]:
            raise ValueError("wrong cluster or run in ownership record")
        self.network_id = check_id(record["network"])
        self.marker = record["marker"]
        self.record = record
        if not isinstance(record["nodes"], list):
            raise ValueError("invalid nodes in ownership record")
        self.nodes = [check_id(node) for node in record["nodes"]]
        self.digest = record["kubeconfig"]
        self.config_id = record["config_id"]
        self.check_files()

    def check_files(self):
        if self.record and self.read_record() != self.record:
            raise ValueError("ownership record changed since setup")
        if config_digest(self.config) != self.digest or file_id(self.config) != self.config_id:
            raise ValueError("missing or replaced kubeconfig")

    def verify(self, pinned):
        self.check_files()
        if config_digest(pinned) != self.digest:
            raise ValueError("kubeconfig changed during preparation")
        self.inspect()

    def remove(self):
        # A previous cleanup may have removed all nodes before network
        # removal failed. Both inventories must agree that none remain.
        try:
            remaining = self.inspect(allow_empty=self.record is not None)
        except subprocess.CalledProcessError:
            print(f"Inspect Docker network {self.network_id or self.network} for {self.name}", file=sys.stderr)
            raise
        if self.record:
            self.check_files()
        before = len(failures)
        if remaining:
            attempt("Kind node cleanup", command, "docker", "rm", "-f", "-v", *self.nodes)
        attempt("Kind network cleanup", command, "docker", "network", "rm", self.network_id)
        if len(failures) != before:
            return
        if not self.digest:
            return
        self.check_files()
        self.config.unlink()
        if self.record:
            if self.read_record() != self.record:
                raise ValueError("preserving replaced ownership record")
            self.receipt.unlink()


failures = []


ERRORS = (OSError, ValueError, KeyError, TypeError, subprocess.CalledProcessError)


def failed(phase, error):
    status = 1
    if isinstance(error, subprocess.CalledProcessError):
        status = error.returncode if error.returncode > 0 else 128 - error.returncode
        error = f"{error.cmd[0]} exited with status {status}"
    print(f"E2E {phase} failed: {error}", file=sys.stderr, flush=True)
    failures.append(status)


def attempt(phase, fn, *args):
    try:
        fn(*args)
    except ERRORS as error:
        failed(phase, error)


def supplied_config(work):
    """Pin the selected context and resolve relative credential paths before changing directory."""
    original = kubeconfig()
    required("E2E_OPERATOR_IMAGE")
    if not original.is_file():
        raise ValueError("KUBECONFIG must name a readable file")
    selected = ENV.get("KUBECONFIG_CONTEXT") or context(original)
    data = command(KUBECTL, "--kubeconfig", original, "--context", selected, "config", "view",
                   "--minify", "--flatten", "--raw", private=True)
    path = work / "existing.kubeconfig"
    path.write_text(data)
    if context(path) != selected:
        raise ValueError("supplied context could not be pinned")
    return path


def prepared_config(work, handoff):
    name = cluster_name()
    path = work / "prepared.kubeconfig"
    if handoff:
        handoff.resume()
        shutil.copyfile(handoff.config, path)
        handoff.verify(path)
    else:
        # Select a caller-managed Kind cluster by name. Do not acquire cleanup rights.
        path.write_text(command(KIND, "get", "kubeconfig", "--name", name, private=True))
    if context(path) != "kind-" + name:
        raise ValueError("prepared Kind context does not match KIND_CLUSTER")
    return path


def check_installation():
    # An operator in another namespace may still serve the legacy API group.
    installed = command(KUBECTL, "--kubeconfig", kubeconfig(), "get", "--ignore-not-found", "-o", "name",
                        "namespace/openbao-operator-system", "crd/openbaoclusters.kubebao.org",
                        "crd/openbaotenants.kubebao.org", "crd/openbaorestores.kubebao.org",
                        "crd/openbaoclusters.openbao.org", "crd/openbaotenants.openbao.org",
                        "crd/openbaorestores.openbao.org", capture=True)
    if installed.strip():
        raise ValueError("use an isolated test cluster without an existing OpenBao installation")


def prepare_source(work, local):
    # The generators, go fmt, Ginkgo's e2e.test and nested make install all
    # write into the checkout. Use the working files, including untracked
    # source edits, in a private directory for each source run.
    source = work / "src"
    names = command("git", "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--",
                    "Makefile", "mk", "api", "cmd", "config", "hack", "internal", "test", "vendor",
                    "go.mod", "go.sum", "Dockerfile*", ".dockerignore", capture=True)
    for name in names.split("\0"):
        if not name or Path(name).is_symlink() or not Path(name).is_file() or work in Path(name).absolute().parents:
            continue
        target = source / name
        target.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(name, target)
        shutil.copymode(name, target)
    targets = ["manifests", "generate", "fmt", "vet"] if local else []
    ginkgo = ENV.pop("GINKGO", "")
    if ginkgo:
        ginkgo = shutil.which(ginkgo)
        if not ginkgo:
            raise ValueError("GINKGO must point to an executable")
        ginkgo = Path(ginkgo).absolute()
    else:
        targets.append("ginkgo")
        ginkgo = source / "bin/ginkgo"
    if targets:
        command("make", *targets, cwd=source)
    return source, ginkgo


def prepare_bundle(work, bundle):
    sha = ENV.get("E2E_SOURCE_SHA") or command("git", "rev-parse", "HEAD", capture=True).strip()
    command(sys.executable, "-B", "hack/ci/e2e-binaries.py", "verify", bundle, sha)
    # Ginkgo sets the worker's cwd to the binary directory. Keep test/e2e
    # without replacing a caller's binary or changing bundle permissions.
    runner = work / "ginkgo"
    shutil.copyfile(bundle / "ginkgo", runner)
    runner.chmod(0o700)
    return runner


def ginkgo_args(work, reports):
    args = ["-v", f"--output-dir={work}", "--timeout=" + (ENV.get("E2E_TIMEOUT") or "1h"),
            "--procs=" + (ENV.get("E2E_PARALLEL_NODES") or "1")]
    for flag in ("focus", "label-filter", "poll-progress-after"):
        value = ENV.get("E2E_" + flag.upper().replace("-", "_"))
        if value:
            args.append(f"--{flag}={value}")
    for flag in ("trace", "no-color", "fail-on-empty", "keep-going"):
        if ENV.get("E2E_" + flag.upper().replace("-", "_")) == "true":
            args.append("--" + flag)
    for kind, filename in REPORTS.items():
        dest = ENV.get(f"E2E_{kind}_REPORT")
        if not dest:
            continue
        path = Path(dest).absolute()
        if os.path.lexists(path) or path in reports.values():
            raise ValueError(f"refusing to overwrite report {path}")
        reports[work / filename] = path
        args.append(f"--{kind.lower()}-report={filename}")
    return args


def publish_report(src, dest):
    dest.parent.mkdir(parents=True, exist_ok=True)
    if src.is_symlink() or not src.is_file() or not src.stat().st_size:
        raise ValueError("requested report missing or empty")
    with src.open("rb") as report, dest.open("xb") as output:
        shutil.copyfileobj(report, output)


def tag_images(run_id):
    ENV["E2E_IMAGE_OWNER"] = run_id
    for key, (default, role) in IMAGES.items():
        image = ENV.get(key) or default
        if ":" in image.rsplit("/", 1)[-1]:
            image = image.rsplit(":", 1)[0]
        ENV[key] = f"{image}:e2e-{run_id}-{role}"


def remove_images():
    images = command("docker", "image", "ls", "--no-trunc", "-q", "--filter",
                     "label=openbao.test.owner=" + ENV["E2E_IMAGE_OWNER"], capture=True)
    for image in sorted(set(images.split())):
        if not re.fullmatch("sha256:[a-f0-9]{64}", image):
            raise ValueError("invalid Docker image ID")
        attempt("image cleanup", command, "docker", "image", "rm", "--no-prune", image)


def run(target, work):
    global cleaning
    cluster = None
    handoff = None
    binary = None
    reports = {}
    started = False
    keep = ENV.get("E2E_SKIP_CLEANUP") == "true"
    existing = target == "test-e2e-existing"
    local = target == "test-e2e"
    run_id = secrets.token_hex(10)
    if local or target == "setup-test-e2e" or (not existing and ENV.get("E2E_RUN_ID")):
        if ENV.get("KIND_EXPERIMENTAL_PROVIDER", "docker") != "docker":
            raise ValueError("disposable Kind tests require the Docker provider")
        ENV["KIND_EXPERIMENTAL_PROVIDER"] = "docker"
    ENV["TMPDIR"] = str(work)
    ENV["E2E_USE_EXISTING_CLUSTER"] = "true" if existing else "false"
    ENV["E2E_DISPOSABLE"] = "true" if local else "false"
    try:
        if target in ("cleanup-test-e2e", "verify-test-e2e"):
            owned = Cluster()
            owned.resume()
            if target == "verify-test-e2e":
                owned.inspect()
                return
            cleaning = True
            owned.remove()
            return
        if target == "setup-test-e2e":
            cluster = Cluster()
            cluster.create()
            if interrupted:
                raise InterruptedError("setup interrupted before handoff")
            cluster = None  # The caller now holds the receipt.
            return
        if target not in ("test-e2e", "test-e2e-ci", "test-e2e-existing"):
            raise ValueError("unknown E2E target")

        args = ginkgo_args(work, reports)
        if local:
            if ENV.get("KIND_CLUSTER") or ENV.get("E2E_NETWORK_PROFILE"):
                raise ValueError("test-e2e allocates its own cluster. Use test-e2e-ci for a prepared cluster.")
            ENV.update(KIND_CLUSTER="openbao-e2e-" + run_id, E2E_RUN_ID=run_id,
                       KUBECONFIG=str(work / "kind.kubeconfig"))
        elif existing:
            ENV["KUBECONFIG"] = str(supplied_config(work))
        else:
            if ENV.get("E2E_RUN_ID"):
                handoff = Cluster()
            ENV["KUBECONFIG"] = str(prepared_config(work, handoff))
        if not local:
            pinned_digest = config_digest(kubeconfig())
            check_installation()
        if not existing:
            ENV["E2E_KIND_KUBECONFIG"] = ENV["KUBECONFIG"]

        if ENV.get("E2E_BINARY_DIR") and target == "test-e2e-ci":
            bundle = Path(ENV["E2E_BINARY_DIR"]).absolute()
            ginkgo = prepare_bundle(work, bundle)
            source = Path.cwd()
            with tempfile.NamedTemporaryFile(dir="test/e2e", suffix=".test", delete=False) as staged:
                binary = Path(staged.name)
                with (bundle / "e2e.test").open("rb") as suite:
                    shutil.copyfileobj(suite, staged)
            binary.chmod(0o700)
            args.append(binary)
        else:
            source, ginkgo = prepare_source(work, local or existing)
            args.extend(["--tags=e2e", "./test/e2e/"])

        if local:
            cluster = Cluster()
            cluster.create()
        else:
            # Installation state can change while the source or bundle is prepared.
            if handoff:
                handoff.verify(kubeconfig())
            elif config_digest(kubeconfig()) != pinned_digest:
                raise ValueError("pinned kubeconfig changed during preparation")
            check_installation()
        if not existing and ENV.get("E2E_SKIP_IMAGE_BUILD") != "true":
            tag_images(run_id)
        started = True
        command(ginkgo, *args, cwd=source)
    except ERRORS as error:
        failed(target, error)
    finally:
        cleaning = True
        if binary:
            attempt("suite cleanup", binary.unlink)
        for src, dest in reports.items():
            if started:
                attempt(f"report {dest}", publish_report, src, dest)
        if cluster and cluster.marker:
            if local and keep and cluster.record:
                print(f"Keeping {cluster.name}. To clean up, run make cleanup-test-e2e "
                      f"KIND_CLUSTER={cluster.name} E2E_RUN_ID={cluster.owner} KUBECONFIG={shlex.quote(str(cluster.config))}")
            else:
                before = len(failures)
                attempt("cluster cleanup", cluster.remove)
                if len(failures) != before and cluster.nodes:
                    cluster.report_nodes("Cleanup failed. Inspect")
            if cluster.config.exists():
                print(f"Check resources for {cluster.name} at {cluster.config}", file=sys.stderr)
        if ENV.get("E2E_IMAGE_OWNER"):
            attempt("image cleanup", remove_images)


def main():
    if len(sys.argv) != 2 or ENV.get("E2E_DRY_RUN", "false") != "false":
        sys.exit("Use make test-e2e E2E_DRY_RUN=true to preview")
    os.umask(0o077)
    for sig in (signal.SIGHUP, signal.SIGINT, signal.SIGTERM):
        signal.signal(sig, interrupt)
    # Do not let command-line Make overrides reset the cluster, kubeconfig
    # or image names in nested Make calls from the Go suite.
    for key in ("MAKEFLAGS", "MAKEOVERRIDES", "MFLAGS", "E2E_IMAGE_OWNER", "LOCALBIN", "CONTROLLER_GEN", "KUSTOMIZE"):
        ENV.pop(key, None)
    work = Path(tempfile.mkdtemp(prefix="openbao-e2e-")).resolve()
    attempt(sys.argv[1], run, sys.argv[1], work)
    handoff = ("kind.kubeconfig", "kind.kubeconfig.owner")
    if any(os.path.lexists(work / name) for name in handoff):
        # Preserve both paths, including a replacement or a broken symlink.
        for path in work.iterdir():
            if path.name not in handoff:
                attempt("temporary file cleanup", shutil.rmtree if path.is_dir() else Path.unlink, path)
    else:
        attempt("temporary directory cleanup", shutil.rmtree, work)
    return 128 + interrupted if interrupted else (failures[0] if failures else 0)


if __name__ == "__main__":
    sys.exit(main())
