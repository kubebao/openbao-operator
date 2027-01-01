---
title: Expose OpenBao
description: Choose a client endpoint, verify TLS and rotate certificates without losing trust between replicas.
weight: 9
verifiedBy:
  - internal/app/openbaocluster/statusops/tls_readiness.go
  - test/integration/external_tls_chain_test.go
  - api/v1alpha1/openbaocluster_networking_types.go
  - api/v1alpha1/openbaocluster_workload_types.go
  - config/policy/openbao-validate-openbaocluster.yaml
  - internal/platform/openbaotls/validation.go
  - internal/service/networking/ingress.go
  - internal/platform/resourceidentity/names.go
  - internal/service/networking/services.go
  - internal/port/workload/service.go
  - test/e2e/tlskeyexchange/external_test.go
---

Choose one client entry path, decide where TLS terminates, and assign ownership for the public hostname and
certificate. The operator creates Kubernetes networking resources; it does not create public DNS records or configure
the external data plane.

## Choose the entry path

| Path | Use it when | Operator-managed resource |
| --- | --- | --- |
| Gateway API | Gateway API is the platform edge and you need explicit listener and route ownership | `HTTPRoute` or `TLSRoute`, a client Service, and optionally `BackendTLSPolicy` |
| Ingress | An existing ingress controller is the established HTTP edge | `Ingress` and a client Service |
| Direct Service | A cloud load balancer or private L4 boundary is sufficient | A `LoadBalancer`, `NodePort`, or `ClusterIP` Service |

Gateway API is the most explicit model for new shared platforms. Use [the Gateway guide](../gateway/) after choosing
that path. Ingress remains useful where it is already the platform standard. A direct Service has the fewest moving
parts, but leaves perimeter policy to the load balancer and network. Configure one managed edge path unless you have a
deliberate reason to publish both Gateway and Ingress; admission does not make them mutually exclusive.

For an internal client, set `spec.service.type: ClusterIP`. The operator creates `<cluster>-public` when you
set `spec.service`. Enabling Gateway or Ingress also creates it, except on restore targets. The suffix
`-public` does not mean that the Service has an external address. The headless Service `<cluster>` publishes
addresses for peer discovery even when Pods are not ready.

The main client Service, `<cluster>-public`, selects voters and configured read replicas. OpenBao can serve
eligible reads locally and forwards writes to the active leader. The operator does not create a second
Gateway or Ingress route for the optional [read-replica Service](../read-replicas/#choose-the-endpoint).

Use `spec.service.ipFamilyPolicy` and `spec.service.ipFamilies` to select the main Service's IP families. The dedicated
read Service has the same fields under `spec.readReplicas.service`. See [IPv6 and dual-stack networking](../network/#use-ipv6-and-dual-stack-networks)
for allocation rules and examples.

## Choose where TLS terminates

| Pattern | Use it when | Required trust decision |
| --- | --- | --- |
| Passthrough | OpenBao should present the server certificate to clients | The edge forwards TLS without decrypting it |
| Edge termination with backend TLS | HTTP-aware edge policy or centralized certificate presentation is required | The edge certificate and the edge-to-OpenBao certificate are separate trust relationships |

Prefer passthrough unless the edge must inspect HTTP. ACME requires OpenBao to remain the TLS endpoint; a managed
Gateway therefore needs `tlsPassthrough: true`, and the Gateway hostname must also appear in `tls.acme.domains`.
Hardened clusters require `tls.mode: External` or `ACME` and reject TLS disablement.

`OperatorManaged` is useful for development and internal evaluation. It makes the operator the certificate authority,
so it is not an accepted Hardened production mode.

## Configure the selected path

{{< command label="configure" title="Use Gateway API passthrough" >}}
spec:
  gateway:
    enabled: true
    listenerName: openbao
    tlsPassthrough: true
    hostname: bao.example.com
    gatewayRef:
      name: main-gateway
      namespace: gateway-system
  network:
    trustedIngressPeers:
      - namespaceSelector:
          matchLabels:
            kubernetes.io/metadata.name: gateway-system
        podSelector:
          matchLabels:
            app.kubernetes.io/name: traefik
{{< /command >}}

This creates a `TLSRoute`; the referenced Gateway and a compatible TLS passthrough listener must already exist. A
cross-namespace Gateway must allow Routes from the `OpenBaoCluster` namespace.

{{< command label="configure" title="Use a managed Ingress" >}}
spec:
  ingress:
    enabled: true
    className: nginx
    host: bao.example.com
    annotations:
      nginx.ingress.kubernetes.io/backend-protocol: HTTPS
  network:
    trustedIngressPeers:
      - namespaceSelector:
          matchLabels:
            kubernetes.io/metadata.name: ingress-nginx
{{< /command >}}

The Ingress presents `spec.ingress.tlsSecretName`, or `<cluster>-tls-server` when the field is empty. That Secret choice
does not rename the certificate Secrets mounted by OpenBao. A custom Secret reference requires `use` or `get` on that
Secret. Controller-specific backend TLS annotations remain your responsibility. Readiness defaults to a published
load-balancer address; use `readinessMode: Created` only for controllers that intentionally do not publish one.

{{< command label="configure" title="Use a direct load-balancer Service" >}}
spec:
  service:
    type: LoadBalancer
    annotations:
      service.beta.kubernetes.io/aws-load-balancer-type: nlb
{{< /command >}}

Provider annotations are passed through to the generated Service, which exposes port 8200. Confirm whether the
resulting load balancer is public or private; the operator cannot infer that boundary from the annotation. There is no
dedicated integration-readiness condition for a direct Service.

## Supply external certificates

With `spec.tls.mode: External`, create both Secrets in the cluster namespace.

| Secret | Required keys |
| --- | --- |
| `<cluster>-tls-ca` | `ca.crt` |
| `<cluster>-tls-server` | `tls.crt`, `tls.key`, `ca.crt` |

Put the leaf certificate first in `tls.crt`, followed by its intermediate certificates. `tls.key` must match the leaf
certificate. The operator uses `<cluster>-tls-ca` for trust. Pods mount `<cluster>-tls-server` and use its `ca.crt`
for health probes and Raft join. The serving chain must verify against each bundle independently. During CA overlap,
you can update the Secrets separately while both bundles still trust the current serving chain.

The server certificate must cover `openbao-cluster-<cluster>.local`. It must also cover each
enabled Ingress or Gateway hostname and every entry in `spec.tls.extraSANs`. Values that parse as IP addresses must be
IP SANs; all other values must be DNS SANs. The operator validates this contract but does not issue or rotate External
certificates.

An ML-DSA leaf certificate requires OpenBao 2.7.0 or later and TLS 1.3. If
`spec.configuration.listener.tlsMaxVersion` is unset, OpenBao allows TLS 1.3 by default.

During an upgrade, keep the current serving certificate and key until both checks pass.

1. Confirm that `spec.version` and `status.currentVersion` both report OpenBao 2.7.0 or later.
   When the operator evaluates an ML-DSA leaf, an older reported version results in `TLSReady=False`.
   While reconciliation is paused, the operator skips this check and sets `TLSReady=Unknown`.
2. Connect directly to each affected Pod. Confirm that it reports OpenBao 2.7.0 or later and completes a fresh
   TLS 1.3 handshake with the current certificate chain. Verify the server name and certificate chain on each connection.

A load balancer can route repeated checks to the same Pod. Cluster status alone cannot confirm that every
listener has applied the new settings.

Check that clients, metrics scrapers, and any proxy that connects
to OpenBao can verify the full chain. For post-quantum server authentication, use ML-DSA
throughout the chain and retire any previous authentication anchors after migration. Configure hybrid key exchange
separately to protect session confidentiality. [Require hybrid TLS key exchange](../server/#require-post-quantum-tls-key-exchange)

Use a PEM-encoded, seed-only PKCS#8 private key for an ML-DSA leaf certificate. If the private key contains both
the seed and the expanded key, convert it with OpenSSL 3.6 before creating the server Secret.

```sh
openssl pkey -in server-export.key -provparam ml-dsa.output_formats=seed-only -out tls.key
```

If Kubernetes accepts the Secret with a key parsing warning, check the `TLSReady` condition and verify the
certificate on a fresh handshake.

### Rotate certificates

For `External` TLS, have the issuer or Secret owner stage the replacement. Check the names, expiry date
and matching private key before you change the server Secret. For a leaf renewal under an unchanged CA,
use step 2. For a CA replacement, complete all three steps.

1. Put a trust bundle that includes both the current and replacement CAs in the `ca.crt` key of both Secrets.
   Update any separately configured client or proxy trust stores.
2. Replace the serving certificate and its private key together. Verify the replacement chain on a fresh handshake
   against each replica and check that probes, the operator and application clients can connect.
   Stop if any listener still presents the old certificate or a connection fails.
3. After verifying the replacement chain, remove the old CA from both Secrets and the client trust stores.
   Check new connections with the replacement CA.

If you need to roll back after removing the old CA, restore both CAs in the Secrets and client trust stores before
restoring the old serving certificate. Use a fresh connection to verify the restored chain before removing the replacement CA.

{{< callout type="warning" title="DNS remains outside the operator" >}}
Create the public DNS record with your DNS controller, GitOps platform, or provider tooling. Point it at the address
published by the Gateway, Ingress, or load balancer and test the name from the client network. Setting `hostname` or
`host` on an `OpenBaoCluster` does not publish DNS.
{{< /callout >}}

## Preserve delegated authority

An identity that can edit an `OpenBaoCluster` still needs `publishnetworking` on that cluster to enable managed
Gateway or Ingress exposure, create a non-`ClusterIP` Service, or add networking annotations. Gateway attachment also
requires `use` on the referenced Gateway. Selecting an Ingress class requires `use` on that `IngressClass`.

After applying the change, require `TLSReady=True`, inspect the generated Service and route, and check
`GatewayIntegrationReady` or `IngressIntegrationReady`. For Gateway API, `GatewayIntegrationReady=True` includes the
current Route's `Accepted=True` and `ResolvedRefs=True` parent status. Finish with `bao status` or an HTTPS request that
uses the intended CA and hostname from the real client path.
