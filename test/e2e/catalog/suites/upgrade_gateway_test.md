# Upgrade Strategies: Gateway API

Source: `test/e2e/upgrade_gateway_test.go`

Note: recorded checkpoints are best-effort extracts from literal `By(...)` calls visible to `ginkgo outline`.

## Cases

| Case ID | Spec | State | Covers | Labels |
| --- | --- | --- | --- | --- |
| `upgrade-strategies-creates-a-tlsroute-and-reports-healthy-79be45e7` | creates a TLSRoute and reports healthy passthrough integration | active | _none_ | `upgrade`, `upgrades`, `cluster`, `slow`, `gateway`, `requires-gateway-api`, `tls-passthrough` |
| `upgrade-gateway-httproute-rolling` | keeps the HTTPRoute and public Service stable during a rolling upgrade | active | _none_ | `upgrade`, `upgrades`, `cluster`, `slow`, `gateway`, `requires-gateway-api`, `rolling`, `e2e-anchor` |

## `upgrade-strategies-creates-a-tlsroute-and-reports-healthy-79be45e7`

Path: `Upgrade Strategies: Gateway API > Gateway API > Gateway TLS Passthrough > creates a TLSRoute and reports healthy passthrough integration`

State: `active`

Generated fallback ID: `upgrade-gateway-creates-a-tlsroute-and-reports-healthy-6bb58660`

Covers: _none_

Labels: `upgrade`, `upgrades`, `cluster`, `slow`, `gateway`, `requires-gateway-api`, `tls-passthrough`

Recorded checkpoints:
- waiting for passthrough Gateway integration status
- verifying a TLSRoute is created for passthrough access
- verifying BackendTLSPolicy is not created for passthrough mode


## `upgrade-gateway-httproute-rolling`

Path: `Upgrade Strategies: Gateway API > Gateway API > HTTPRoute rolling upgrade > keeps the HTTPRoute and public Service stable during a rolling upgrade`

State: `active`

Generated fallback ID: `upgrade-gateway-keeps-the-httproute-and-public-service-56882833`

Covers: _none_

Labels: `upgrade`, `upgrades`, `cluster`, `slow`, `gateway`, `requires-gateway-api`, `rolling`, `e2e-anchor`

Recorded checkpoints:
- recording the HTTPRoute and its public Service before the upgrade
- requesting the rolling upgrade
- checking routing while the accepted rolling upgrade is active
- checking the same route and all voters behind the public Service after the upgrade
