---
title: Set up a contributor workstation
description: Install the pinned toolchain, run the local baseline, and choose a controller development loop.
weight: 1
verifiedBy:
  - devenv.nix
  - devenv.yaml
  - devenv.lock
  - hack/dev/verify-devenv.sh
  - hack/dev/tool-versions.env
  - hack/dev/doctor.sh
  - mk/ci.mk
  - mk/deploy.mk
  - mk/build.mk
  - cmd/controller/startup_helpers.go
  - internal/adapter/auth/controller_jwt.go
---

Use the pinned development environment for every change. Use a cluster loop only when the behavior depends on
admission, RBAC, networking, storage, or the workload lifecycle.

## Install prerequisites

Install [Nix](https://nixos.org/download/), [devenv](https://devenv.sh/getting-started/), and Docker. `devenv.lock`
selects the package set, and the environment rejects one that does not match the Go version in `go.mod` or the Hugo
version in `.hugo-version`. Shared CLI versions live in `hack/dev/tool-versions.env`, which CI uses too. The shell
provides the Docker CLI, kubectl, Helm, Kind, Tilt, Trivy, Python, Node.js 24, and npm.
`make verify-workflows` uses npm to install the locked Release Please dependencies for local tests.

```sh
devenv test
devenv tasks run operator:bootstrap
devenv tasks run operator:doctor
devenv shell
```

- `devenv test` checks the pinned toolchain.
- `operator:bootstrap` runs `make bootstrap`. It installs the remaining repository-managed tools and the pre-commit and
  pre-push hooks.
- `operator:doctor` checks Docker and Kubernetes access. It only warns when Docker is unreachable, but the baseline
  below needs Docker.

**Devenv Contract (advisory)** runs `devenv test` for the base and editor profiles on Linux. It installs the devenv
CLI from the nixpkgs revision in `devenv.lock`, so CI can use an older CLI than your own. To update the revision, run
`devenv update nixpkgs` and commit `devenv.lock`. The job runs on that pull request. It stops before the installation
if the lock has no valid nixpkgs revision or does not match the URL in `devenv.yaml`.

Run `devenv tasks list` to see the other entry points. For Gopls, Delve, and other editor tooling, use
`devenv --profile editor shell`.

All worktrees share the hooks, and each hook runs `hack/dev/pre-commit.sh` or `hack/dev/pre-push.sh` from the current
worktree. Each script names a variable that skips it. Use that only for a deliberate one-off exception.

## Establish the local baseline

Run the pull-request-equivalent checks before you ask for review:

```sh
devenv tasks run operator:ci-core
```

This runs `make ci-core`: lint, formatting, generated-file and API contract checks, unit and integration tests, fuzz
smoke, security scans of the built images, the OpenBao configuration check, the docs build, and the Helm checks. It
needs Docker. During development, run [focused tests]({{< relref "/contribute/testing.md" >}}) instead.

## Choose a development loop

| Loop | Use it for | Limits |
| --- | --- | --- |
| Host controller | Renderers, workload reconciliation, and decision logic | No admission policies, NetworkPolicy, or Target controller authentication |
| Kind | Admission, RBAC, networking, and lifecycle behavior | Slower rebuilds |
| Tilt | Repeated in-cluster edits | Needs a running cluster; `make tilt-up`, then `make tilt-down` |

### Run the controller on the host

```sh
make install
OPERATOR_VERSION=edge WATCH_NAMESPACE=<namespace> make run-controller
```

`make install` installs the CRDs only. `OPERATOR_VERSION` selects the default helper image tag; without it, clusters
that do not set their images fail to reconcile. `WATCH_NAMESPACE` runs the controller in single-tenant mode for one
namespace. Without it, the controller runs in multi-tenant mode and waits for the tenant handoff, so you must also
run `make run-provisioner` and create an `OpenBaoTenant`.

The host controller has no Pod identity, so it cannot request Target controller tokens. New clusters require Target
authentication, so operations that call the OpenBao API, such as Autopilot and policy reconciliation, fail on the
host. Use Kind for those paths.

### Run the controller in Kind

```sh
kind create cluster --name openbao-dev
make docker-build IMG=openbao-operator:dev
kind load docker-image openbao-operator:dev --name openbao-dev
make deploy IMG=openbao-operator:dev OPERATOR_VERSION=edge
kubectl get pods -n openbao-operator-system
```

`OPERATOR_VERSION=edge` makes the controller use the published edge helper images. Without it, the development
manifest's `0.0.0` version selects helper image tags that do not exist. `make deploy-dev` does the same mapping, but
pushes to a registry instead of loading the image into Kind.

Continue with [project standards]({{< relref "/contribute/standards.md" >}}).
