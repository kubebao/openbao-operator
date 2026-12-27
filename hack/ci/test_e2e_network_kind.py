#!/usr/bin/env python3
"""Check network-lab setup and ownership-scoped cleanup."""

import json
from pathlib import Path
import subprocess
import unittest

from test_e2e_runner import ROOT, RunFixture


class NetworkKindSetup(RunFixture):
    def invoke(self, script, **overrides):
        env = {**self.env, **self.split, "KIND_NODE_IMAGE": "kindest/node:v1.36.1",
               "E2E_NETWORK_PROFILE": "ipv6", "E2E_REPORT_DIR": str(self.root / "report"), **overrides}
        return subprocess.run(["bash", f"hack/ci/{script}-network-kind.sh"], cwd=ROOT, env=env,
                              text=True, capture_output=True, check=False)

    def create(self, profile, *, dns_ready=True):
        (self.root / "trace").unlink(missing_ok=True)
        report = self.root / profile
        result = self.invoke("create", E2E_NETWORK_PROFILE=profile, E2E_REPORT_DIR=str(report),
                             FAULTS="" if dns_ready else "dns")
        commands = [[c["tool"], *c["args"]] for c in self.calls()]
        cleanup = self.invoke("delete")
        self.assertEqual(cleanup.returncode, 0, cleanup.stderr)
        self.assertEqual(self.events()[-2:], ["remove", "release"])
        return result, (report / "cilium.yaml").read_text(), commands

    def test_preview_and_invalid_mode_never_write_or_discover(self):
        for mode in ("true", "mistyped", ""):
            for script in ("create", "delete"):
                result = self.invoke(script, E2E_DRY_RUN=mode)
                self.assertEqual(result.returncode == 0, mode == "true", result.stderr)
        self.assertFalse((self.root / "report").exists())
        self.assertEqual(self.events(), [])

    def test_report_collisions_stop_before_setup(self):
        report = self.root / "report"
        report.mkdir()
        path = report / "api-service.json"
        path.write_text("existing")
        for mode in ("true", "false"):
            result = self.invoke("create", E2E_DRY_RUN=mode)
            self.assertEqual(result.returncode == 0, mode == "true")
            self.assertEqual(path.read_text(), "existing")
            self.assertFalse((report / "kind.yaml").exists())
            self.assertEqual(self.events(), [])

    def test_profiles_use_initial_tunnels_and_wait_for_pod_network(self):
        for profile in ["ipv4", "ipv6", "dual-ipv4", "dual-ipv6"]:
            with self.subTest(profile=profile):
                result, values, commands = self.create(profile)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertIn("routingMode: tunnel\n", values)
                self.assertIn("tunnelProtocol: vxlan\n", values)
                self.assertIn("autoDirectNodeRoutes: false\n", values)
                self.assertIn("bpf:\n  masquerade: true\n", values)
                self.assertIn('enable-remote-node-masquerade: "true"\n', values)
                self.assertIn(f"ipv4:\n  enabled: {str(profile != 'ipv6').lower()}\n", values)
                self.assertIn(f"ipv6:\n  enabled: {str(profile != 'ipv4').lower()}\n", values)
                self.assertIn('k8sServiceHost: "' + (
                    "fd00::2" if profile in ["ipv6", "dual-ipv6"] else "172.18.0.2") + '"', values)
                install = next(c for c in commands if c[:4] == ["helm", "upgrade", "--install", "cilium"])
                self.assertIn("--kubeconfig", install)
                ready = next(i for i, c in enumerate(commands) if "rollout" in c)
                self.assertIn("deployment/coredns", commands[ready])
                self.assertTrue(any("wait" in c for c in commands[:ready]))
                self.assertTrue(any("nodes" in c and "get" in c for c in commands[ready + 1:]))

    def test_unready_dns_fails_setup(self):
        result, _, commands = self.create("ipv6", dns_ready=False)
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse(any("get" in c and "nodes" in c for c in commands))


    def test_unowned_or_different_run_is_preserved(self):
        result = self.invoke("create")
        self.assertEqual(result.returncode, 0, result.stderr)
        state = self.root / "lab.json"
        network = json.loads(state.read_text())
        for key in ("owner", "cluster", "reservation"):
            with self.subTest(key=key):
                labels = {**network["Labels"], "openbao.test." + key: "other"}
                state.write_text(json.dumps({**network, "Labels": labels}))
                self.assertNotEqual(self.invoke("delete").returncode, 0)
        state.write_text(json.dumps(network))
        self.assertNotEqual(self.invoke("delete", E2E_RUN_ID="").returncode, 0)
        self.assertFalse({"release", "remove"} & set(self.events()))
        self.assertEqual(self.invoke("delete").returncode, 0)
        self.assertFalse(Path(self.split["KUBECONFIG"]).exists())


if __name__ == "__main__":
    unittest.main()
