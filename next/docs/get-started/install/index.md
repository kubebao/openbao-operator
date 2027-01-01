# Install the operator

OpenBao Operator Next · Unreleased · Page revision c53c24c9138a88e708d573ad0495200f94fc8871

Tracks unreleased behavior on main. Do not use it as a stable production contract.

[Canonical page](https://docs.kubebao.org/next/docs/get-started/install/) · [Manual index](https://docs.kubebao.org/next/docs/llms.txt)

Evaluate unreleased main by installing the edge channel with Helm or its generated manifest.

Next tracks unreleased behavior on `main`. Install it from the edge channel, which publishes a chart and a manifest for
each verified `main` commit. To evaluate a commit that has not reached the channel, build it as described in
[Set up a contributor workstation](https://docs.kubebao.org/contribute/setup/). Neither path is a stable production contract.

> **WARNING · Use stable documentation for production**
>
> The edge channel advances after successful `main` validation. Each chart version identifies one verified candidate.
> Use the current stable manual and a pinned release for production.


## Before you begin

- Confirm that the cluster meets the [Next compatibility requirements](https://docs.kubebao.org/next/docs/reference/compatibility/).
- Use an identity that can create cluster-scoped CRDs, RBAC, and ValidatingAdmissionPolicies.
- Install `kubectl`, `curl`, `jq` and Cosign 3. Use Helm for the chart or `sha256sum` for the manifest.
- If the cluster cannot pull from public registries, [mirror runtime images and configure registry credentials](https://docs.kubebao.org/next/docs/configure/air-gapped/)
  before installing the operator.

## Install the edge chart

For a dedicated installation, [create the target namespace and set the single-tenant values](https://docs.kubebao.org/next/docs/configure/installation/#run-in-single-tenant-mode)
in `operator-values.yaml` before installation. The chart creates a RoleBinding in the target namespace.
Helm's `--create-namespace` flag creates only the release namespace.

Edge charts use `oci://ghcr.io/kubebao/charts-edge/openbao-operator`. This repository is not registered in Artifact Hub.
Each package contains the CRDs, RBAC, and admission policies from the candidate commit and pins the controller,
Provisioner, and default helper images to the verified image digests. OpenBao server images remain cluster configuration.

For an existing installation, [check the upgrade prerequisites](https://docs.kubebao.org/next/docs/operate/upgrade-operator/) before applying CRDs.
Stop if a legacy upgrade, rollback or restore is unresolved.

Use this procedure for a new Helm installation or an existing edge Helm release. It does not adopt an installation
created with the generated manifest. Store your Helm overrides in `operator-values.yaml`; use an empty mapping (`{}`)
if you do not need overrides. [Customize the installation](https://docs.kubebao.org/next/docs/configure/installation/) describes the values.

1. Download the current channel metadata and inspect the candidate.

   **inspect** · Select an edge candidate

   ```bash
   curl --fail --silent --show-error \
     https://docs.kubebao.org/edge/latest/metadata.json \
     --output edge-metadata.json
   jq '{sha, chart, images}' edge-metadata.json
   export EDGE_CHART=oci://ghcr.io/kubebao/charts-edge/openbao-operator
   EDGE_CHART_DIGEST=$(jq -er '.chart.digest' edge-metadata.json)
   ```


   Stop if the download or digest lookup fails. Check the commit against the candidate you intend to run.
   The chart version has the form `0.0.0-edge.<CI-run-id>.<attempt>.g<commit>`. The `0.0.0` base is independent of stable
   and planned release versions. Retain the metadata with your evaluation configuration. Pin the chart digest in GitOps
   so a new merge does not change the selected candidate.

2. Verify the chart publisher identity.

   **verify** · Verify the edge chart signature

   ```bash
   cosign verify --new-bundle-format=true \
     --certificate-identity \
       https://github.com/kubebao/openbao-operator/.github/workflows/publish-edge.yml@refs/heads/main \
     --certificate-oidc-issuer https://token.actions.githubusercontent.com \
     "${EDGE_CHART#oci://}@${EDGE_CHART_DIGEST}"
   ```


   Cosign must report successful verification. The channel's `provenance-index.json` also records the chart digest
   and GitHub attestation identity.

3. Apply the CRDs from the selected chart before installing or upgrading the controller.

   **inspect** · Extract the verified chart CRDs

   ```bash
   helm show crds "${EDGE_CHART}@${EDGE_CHART_DIGEST}" > edge-crds.yaml
   ```


   Stop if extraction fails. Check the CRD names and schema changes in `edge-crds.yaml`.

   **apply** · Apply the matching edge CRDs

   ```bash
   kubectl apply --server-side --field-manager=openbao-operator-crds -f edge-crds.yaml
   ```


   Helm does not upgrade existing CRDs. Review any field ownership conflict before changing the existing CRD manager.
   Use the [field-ownership procedure](#resolve-field-ownership-conflicts) if this apply fails.
   An older controller or Helm rollback does not restore a previous CRD schema.

4. Install the selected chart and reapply your current overrides.

   **apply** · Install the pinned edge chart

   ```bash
   helm upgrade --install openbao-operator "${EDGE_CHART}@${EDGE_CHART_DIGEST}" \
     --namespace openbao-operator-system \
     --create-namespace \
     --reset-values \
     --values operator-values.yaml \
     --wait --timeout 5m
   ```


   Use `--reset-values` on edge upgrades so the new package supplies its image pins. Reapply intentional custom values
   from the values file. Avoid `--reuse-values`, which can retain image defaults from the previous candidate.
   Overriding `image` or `helperImages`, or setting helper image environment variables through `controller.extraEnv`,
   can replace the package's candidate image selection.

5. Verify the installation for your tenancy mode.

   **Single-tenant** — [Check the watched namespace and RoleBinding](https://docs.kubebao.org/next/docs/configure/installation/#run-in-single-tenant-mode).
   Compare the controller image with the manager digest in `edge-metadata.json`. Skip the Provisioner checks.

   **Multi-tenant** — Verify both Deployments.

   **verify** · Verify the edge Helm installation

   ```bash
   kubectl -n openbao-operator-system rollout status deployment/openbao-operator-controller --timeout=2m
   kubectl -n openbao-operator-system rollout status deployment/openbao-operator-provisioner --timeout=2m
   kubectl -n openbao-operator-system get deployments \
     -o 'custom-columns=NAME:.metadata.name,IMAGE:.spec.template.spec.containers[0].image'
   ```


   Both Deployments must use the manager digest in `edge-metadata.json`.

6. [Check the CRDs and admission policies](#check-the-installed-apis).

## Install without Helm

The published manifest uses the default multi-tenant settings. For other names, namespaces or tenancy settings,
[render the chart](https://docs.kubebao.org/next/docs/configure/installation/#render-the-chart-without-helm).

For an existing installation, start with the [refresh prerequisites](#refresh-an-edge-installation).
For a new installation, verify the files below and then apply the manifest.

### Verify the manifest files

Start in an empty directory for each candidate. Run the steps in the same shell. Stop if any command fails.

1. Select the build. Use `latest` only for this lookup.

   **inspect** · Review the current edge build

   ```bash
   curl -fsS https://docs.kubebao.org/edge/latest/metadata.json -o selected.json
   jq '{sha, generated_at, chart, images}' selected.json
   ```


   Compare the full `sha` with the commit you intend to run. Keep this selection with your installation record.

2. Download the files from the directory named after the first 12 characters of that commit.

   **download** · Download one edge build

   ```bash
   (
     set -e
     id=$(jq -er '.sha | select(test("^[0-9a-f]{40}$")) | .[:12]' selected.json)
     base="https://docs.kubebao.org/edge/$id"
     curl -fsS "$base/metadata.json" -o edge-metadata.json
     for file in install.yaml crds.yaml checksums.txt checksums.txt.bundle; do
       curl -fsS "$base/$file" -o "$file"
     done
   )
   ```


3. Check the full commit, chart and image selection. The result must be `true`.

   **verify** · Match the downloaded build to the selection

   ```bash
   jq -e --slurpfile selected selected.json '
     .channel == "edge" and .sha == $selected[0].sha and .short_sha == .sha[:12] and
     .chart == $selected[0].chart and .images == $selected[0].images
   ' edge-metadata.json
   ```


4. Verify the publisher of the checksums. Continue only if Cosign reports successful verification.

   **verify** · Verify the signed checksum list

   ```bash
   cosign verify-blob \
     --bundle checksums.txt.bundle \
     --certificate-identity https://github.com/kubebao/openbao-operator/.github/workflows/publish-edge.yml@refs/heads/main \
     --certificate-oidc-issuer https://token.actions.githubusercontent.com \
     checksums.txt
   ```


5. Match the chart version in the signed list and verify both local files.

   **verify** · Check the candidate and both manifest checksums

   ```bash
   version=$(jq -er '.chart.version' edge-metadata.json)
   awk -v chart="openbao-operator-$version.tgz" '
     $2 == chart { found = 1 }
     $2 == "install.yaml" || $2 == "crds.yaml" { print; seen[$2]++ }
     END { exit !(found && seen["install.yaml"] == 1 && seen["crds.yaml"] == 1) }
   ' checksums.txt > manifests.sha256 && sha256sum --check manifests.sha256
   ```


   Require `install.yaml: OK` and `crds.yaml: OK`. Review the CRDs, permissions and image digests.
   Use these files unchanged for the [new installation](#apply-the-verified-manifest) or
   [refresh](#refresh-an-edge-installation). Do not download either file again during the operation.

### Apply the verified manifest

For a new installation, apply the verified local file. Use server-side apply because the CRDs exceed the size
limit of the `last-applied-configuration` annotation.

**apply** · Install the verified edge manifest

```bash
kubectl apply --server-side -f install.yaml
```


Check [both Deployments](#install-the-edge-chart) as in step 5 of the chart procedure. Compare their images
with the manager digest in `edge-metadata.json`. [Check the installed APIs](#check-the-installed-apis).

## Check the installed APIs

Confirm that all three CRDs are established and that the policies and bindings match the selected package.

**verify** · Check cluster-scoped resources

```bash
kubectl wait --for=condition=Established --timeout=2m \
  crd/openbaoclusters.kubebao.org crd/openbaotenants.kubebao.org crd/openbaorestores.kubebao.org
kubectl get validatingadmissionpolicies,validatingadmissionpolicybindings
```


Stop if an API is missing or a required policy has no binding. For a shared operator,
[onboard the namespace](https://docs.kubebao.org/next/docs/get-started/onboard-namespace/). For a dedicated operator,
[create the cluster in the watched namespace](https://docs.kubebao.org/next/docs/get-started/create-cluster/).

## Refresh an edge installation

The edge channel is mutable. To move a Helm installation to a newer candidate, repeat the chart procedure from step 1
with the new metadata. For an installation created from a manifest, apply the new CRDs before the complete manifest.

Review OpenBao policy changes first. Self-init does not update existing policies.
Check the [upgrade prerequisites](https://docs.kubebao.org/next/docs/operate/upgrade-operator/) before changing the schema.
[Verify the manifest files](#verify-the-manifest-files) in a new directory. Use that directory for both commands.

**upgrade** · Apply the candidate CRDs

```bash
kubectl apply --server-side -f crds.yaml
```


Confirm that all three CRDs applied. Stop on a [field ownership conflict](#resolve-field-ownership-conflicts).

**upgrade** · Apply the matching edge installation

```bash
kubectl apply --server-side -f install.yaml
```


Repeat the Deployment and [API checks](#check-the-installed-apis). Check that clients can still authenticate.

Published edge charts and their referenced images have no automatic expiry under the current retention policy.
They remain evaluation artifacts with no production support commitment. Nightly Helm charts are not published yet.

### Resolve field ownership conflicts

An existing installation can report a server-side apply conflict when a different manager owns the CRD schema.
Inspect the managers that own `spec.versions` on each installed CRD:

```sh
kubectl get crd openbaoclusters.kubebao.org openbaotenants.kubebao.org openbaorestores.kubebao.org \
  --show-managed-fields -o json \
  | jq '.items[] | {name: .metadata.name, schemaManagers: [
      .metadata.managedFields[]? | select(.fieldsV1["f:spec"]["f:versions"] != null) |
      {manager, operation}
    ]}'
```

Review the selected chart's CRD changes before applying them. If the existing schema manager is `helm` and that
workflow remains authoritative, retain it for the reviewed update:

```sh
kubectl apply --server-side --field-manager=helm -f edge-crds.yaml
```

Do not assume `helm` is the manager for every installation. Keep a GitOps controller's CRD ownership and upgrade
policy consistent with that controller. Review any intentional ownership transfer separately; do not add
`--force-conflicts` as a blanket retry.

With Helm 4.2.3 and vCluster 0.36.1, an upgrade can also conflict on `app.kubernetes.io/version` and `helm.sh/chart`
labels on the operator metrics Services when vCluster owns those fields. For those Service-label conflicts, add
`--server-side=false` to the Helm upgrade command above. Keep `--reset-values` and the reviewed values file.
This selects Helm's client-side update method; Kubernetes RBAC and admission remain enforced. It does not change
the separate CRD apply step or configure a GitOps controller's HelmRelease.

## Troubleshoot installation

| Symptom | Check |
| --- | --- |
| `no matches for kind "OpenBaoCluster"` | The CRDs are installed and `Established` |
| Controller runs but the Provisioner is absent | In single-tenant mode this is expected. In multi-tenant mode check the Helm values and Provisioner Deployment. |
| Tenant provisioning fails on a namespace label update | The platform restricts Pod Security labels; [set external label ownership](https://docs.kubebao.org/next/docs/configure/installation/#set-pod-security-label-ownership) |
| Pods run but admission rejects ordinary resources | Policy bindings, rendered identity variables, and API server ValidatingAdmissionPolicy support |
| Custom names break reconciliation | Every ServiceAccount, RoleBinding subject, admission variable, and JWT bound subject |
| OpenShift rejects Pod security fields | [Platform selection](https://docs.kubebao.org/next/docs/configure/installation/#select-the-platform) and SCC ownership |
