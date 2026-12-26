# Network qualification

The `networking` PR lane runs on an IPv6-only Kind cluster with Cilium and kube-proxy replacement. It checks three
voters and a read replica, Pod IP advertisement, DNS and literal-IP connections with certificate verification, Service
IP families, Kubernetes API access, and denied workload and helper egress. A reachable target and an unselected client
provide the negative test's control. The External TLS case supplies only the stable server-name DNS SAN.

Weekly and release qualification add IPv6 scaling, restart, rolling upgrade, and storage-provider journeys. They also run the
networking scenarios on IPv4 and dual-stack clusters with each primary family, plus fresh/scheduled restore targets on both
dual-stack orders. The restore
fixture selects a destination client Service primary family different from the source on dual-stack clusters. It checks
the generated request, target, and Service, then retains the existing application and cleanup checks across two scheduled
runs. These restore journeys also run on IPv6-only clusters. Matrices record `network_profile` so repeated
cases in different network environments remain distinct. Scenario ownership and expected-case validation still apply.

Run the lab in a subshell. Keep the private kubeconfig and its ownership record outside the reports directory.

```sh
(
  set -eu
  private="$(mktemp -d)"
  E2E_RUN_ID="$(python3 -c 'import secrets; print(secrets.token_hex(10))')"
  export E2E_RUN_ID KIND_CLUSTER="bao-network-$E2E_RUN_ID"
  export KIND_NODE_IMAGE=kindest/node:v1.37.0
  export KUBECONFIG="$private/kubeconfig"
  export E2E_NETWORK_PROFILE=ipv6
  export E2E_REPORT_DIR="$PWD/dist/test/network-$E2E_RUN_ID"
  trap 'if [ -f "$KUBECONFIG.owner" ]; then bash hack/ci/delete-network-kind.sh; fi' EXIT
  bash hack/ci/create-network-kind.sh
  make test-e2e-ci E2E_LABEL_FILTER=networking E2E_INSTALL_CSI_HOSTPATH=false \
    E2E_PRELOAD_HARDENED_ASSETS=false E2E_FAIL_ON_EMPTY=true E2E_SKIP_CLEANUP=true \
    E2E_JSON_REPORT="$E2E_REPORT_DIR/ginkgo.json" E2E_JUNIT_REPORT="$E2E_REPORT_DIR/junit.xml"
)
```

The profiles are `ipv4`, `ipv6`, `dual-ipv4`, and `dual-ipv6`. Setup refuses to reuse a cluster, Docker network,
kubeconfig or report. It records the Kind and Cilium configuration and the Node and API Service addresses.
Cleanup checks the run ID, kubeconfig, network reservation and node IDs before removing resources.

The lab uses the Cilium version in `hack/dev/tool-versions.env` and an operator-owned namespaced API-server entity
policy. Test fixtures opt in through `spec.network.apiServerEgress` when you set a network profile. The lab installs
no administrator API-server exception. Tests reject cluster-wide policies that could mask missing egress.
Standard Kubernetes NetworkPolicies remain in force.

Network qualification gives the provisioner a 500m CPU limit and 256 MiB memory limit for cache warmup. Production
resource configuration remains independent of this test fixture. These tests do not qualify cloud load balancers,
other CNI implementations, ACME issuance over IPv6, or every storage driver.

## Cilium lab configuration

`hack/ci/create-network-kind.sh` creates an isolated Docker network and a three-node Kind cluster. The `ipv4`, `ipv6`,
`dual-ipv4`, and `dual-ipv6` profiles use VXLAN from the initial Cilium installation, with BPF masquerading and
remote-node masquerading so Pods can reach the node-hosted Kubernetes API. Setup waits for node readiness and the
CoreDNS rollout before tests start.

These labs do not qualify native routing, which needs the underlying network to forward Pod-CIDR traffic. Docker
bridge and host firewall settings can block that forwarding even when nodes are Ready. Do not change shared host
networking to make a lab pass. Cilium 1.20.3 classifies IPv6 BPF masquerading as beta.
