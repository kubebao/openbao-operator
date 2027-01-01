---
title: Prepare for production operations
description: Plan a three-voter Hardened deployment with independent unseal, human access and a scoped application identity.
weight: 5
verifiedBy:
  - api/v1alpha1/openbaocluster_types.go
  - api/v1alpha1/openbaocluster_selfinit_types.go
  - api/v1alpha1/openbaocluster_unseal_types.go
  - api/v1alpha1/openbaocluster_workload_types.go
  - internal/service/bootstrap/unseal_validation_transit.go
  - config/policy/openbao-validate-openbaocluster.yaml
  - internal/service/upgrade/version.go
---

Plan a new cluster before you accept application data. The example uses `payments-bao` in `payments` and
a client called `payments-api` in `payments-app`. These names illustrate the ownership boundaries.
Use a pinned release and its matching manual for a production deployment.

## Establish the dependencies first

1. Have the platform team prepare three failure domains, persistent volumes, DNS and an issuer for
   [External TLS](../../configure/expose/#supply-external-certificates). Check the server names and trust
   bundles from the client network and the cluster network.
2. Have the key custodian [bootstrap a separate Transit service](../../configure/unseal/#configure-transit).
   It must be possible to start that service while `payments-bao` is sealed. Rehearse recovery of the original
   wrapping key before storing application data.
3. [Authorize the namespace](../onboard-namespace/) for a shared operator. For a dedicated operator, verify that
   `payments` is its watched namespace. Allow the [required network paths](../../configure/network/), including
   DNS, Kubernetes discovery, Transit and backup storage.
4. Assign an OpenBao administrator, a storage owner and an incident responder. Agree on the maximum acceptable
   data loss and outage. Set the backup schedule and retention to meet those objectives.

## Define the cluster and its users

1. Select [Hardened](../../configure/security-profile/) with three voting replicas, `controllerJWTMode: Target`,
   External TLS and Transit unseal. Set voter resources, [persistent storage](../../configure/storage/),
   placement and the deletion policy. Size any read replicas separately.
2. [Configure self-init](../../configure/initialize/) with OpenID Connect (OIDC) and a non-empty request list.
   Establish human access before OpenBao revokes the bootstrap root token. Include the required
   [operator roles and policies](../../configure/operator-authorization/) for the operations you intend to run.
3. [Give the application access to one record](../../configure/initialize/#give-an-application-access-to-one-record).
   Bind its role to the `payments-api` ServiceAccount in `payments-app` and its intended token audience.
4. Test a new administrator login and a new application login through their intended endpoints. Read the
   synthetic record as the application. Confirm the unrelated read returns a permission error. Check that the
   audit destination records the correct identity for both requests. Investigate any unexpected access before
   you add real data.

## Plan upgrades

Review [compatibility](../../reference/compatibility/) and [assess the existing installation](../../operate/upgrade-assessment/).
The operator blocks a direct OpenBao upgrade from a version before 2.6 to 2.6 or later. For a legacy `BlueGreen`
installation, keep the compatible operator until you
[verify the switch to RollingUpdate](../../operate/upgrade-operator/#switch-to-rollingupdate-before-upgrading).

Use the [production readiness checklist](../../operate/production-readiness/) to decide whether to open the
service to clients. Record the observed results and unresolved risks with the service owner.
