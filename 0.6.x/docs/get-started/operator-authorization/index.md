# Configure operator authorization

OpenBao Operator 0.6.x · Previous stable · 0.6.3 · Page revision 483de2b6a3038bd282009dfec3728b60fd977713

Documentation for the 0.6 minor line through OpenBao Operator 0.6.3.

[Canonical page](https://docs.kubebao.org/0.6.x/docs/get-started/operator-authorization/) · [Manual index](https://docs.kubebao.org/0.6.x/docs/llms.txt)

Keep controller, backup, restore, and upgrade capabilities on separate OpenBao policies and identities.

Give each controller or lifecycle Job only the OpenBao capabilities needed for its operation. Authentication proves
the actor's identity; these policies decide what that actor can do.

## Separate the policy surfaces

| Policy | Actor | Required capabilities | Reason for separation |
| --- | --- | --- | --- |
| Controller | Controller Deployment | Health, step-down, Raft configuration, peer removal, and Autopilot | Routine reconciliation must not receive restore authority |
| Backup | Backup Job | Read `sys/storage/raft/snapshot` | Snapshot streaming is independent of storage credentials |
| Restore | Restore Job | Update `sys/storage/raft/snapshot`; add `sys/storage/raft/snapshot-force` only for forced restores | Restore can replace the complete cluster state |
| Rolling upgrade | Upgrade Job | Health, step-down, snapshot read, and Autopilot state | Upgrade authority exists only on the executor |
| BlueGreen upgrade | Upgrade Job | Rolling capabilities plus join and peer management | Parallel cutover needs wider, temporary orchestration authority |

> **WARNING · Restore is destructive**
>
> Both restore endpoints can replace data, policies, and keys across the cluster. The
> `sys/storage/raft/snapshot-force` endpoint also bypasses seal-consistency verification. Bind restore capabilities only
> to the restore identity. The restore Job is short-lived, but the OpenBao role and policy can remain configured when no
> Job exists.


## Define the backup and restore policies

**configure** · Backup policy

```hcl
path "sys/storage/raft/snapshot" {
  capabilities = ["read"]
}
```


**configure** · Restore policy

```hcl
path "sys/storage/raft/snapshot" {
  capabilities = ["update"]
}
```


Add the force endpoint only when this identity must support `OpenBaoRestore.spec.force: true`:

**configure** · Optional forced-restore capability

```hcl
path "sys/storage/raft/snapshot-force" {
  capabilities = ["update"]
}
```


Backup and restore can use explicit token Secrets as a fallback. That does not make the controller or main OpenBao
ServiceAccount the correct identity for either operation. Self-init in 0.5.0 gives its generated restore policy both
restore capabilities. A custom policy can omit the force capability when forced restore is not part of its recovery
procedure.

## Define the upgrade policy

Rolling upgrades require snapshot read as well as health, step-down, and Autopilot state:

**configure** · RollingUpdate policy

```hcl
path "sys/health" {
  capabilities = ["read"]
}

path "sys/step-down" {
  capabilities = ["sudo", "update"]
}

path "sys/storage/raft/snapshot" {
  capabilities = ["read"]
}

path "sys/storage/raft/autopilot/state" {
  capabilities = ["read"]
}
```


BlueGreen uses the same baseline and adds these peer-management paths:

**configure** · Additional BlueGreen capabilities

```hcl
path "sys/storage/raft/join" {
  capabilities = ["update"]
}

path "sys/storage/raft/configuration" {
  capabilities = ["read", "update"]
}

path "sys/storage/raft/remove-peer" {
  capabilities = ["update"]
}

path "sys/storage/raft/promote" {
  capabilities = ["update"]
}

path "sys/storage/raft/demote" {
  capabilities = ["update"]
}
```


Built-in upgrade orchestration uses JWT. With [approved policy reconciliation](https://docs.kubebao.org/0.6.x/docs/operate/operator-policies/),
approval covers both strategies and the operator updates the built-in upgrade policy when the strategy changes.
Otherwise, add the BlueGreen peer-management capabilities before switching from RollingUpdate; self-init does not
update an initialized cluster's policies or roles.

## Maintain policies after bootstrap

Self-init creates the initial policies only during initialization.

You can opt into [approved policy reconciliation](https://docs.kubebao.org/0.6.x/docs/operate/operator-policies/) to restore built-in policies within
an administrator-approved grant. Otherwise, maintain policies through the following procedure:

1. Review operator release notes for new OpenBao capabilities.
2. Compare the implemented policy with the cluster's current policy.
3. Apply the narrow policy change through an authenticated human administration path.
4. Verify the affected condition or operation before proceeding with other changes.

Missing controller capabilities can produce `Unknown` conditions or permission errors. The operator does not widen the
policy automatically.

> **WARNING · Update restore policies before upgrading from 0.4.2**
>
> OpenBao Operator 0.4.2 generated restore policies with only `update` on
> `sys/storage/raft/snapshot-force`. In 0.5.0, a restore with `force` omitted or set to `false` uses
> `sys/storage/raft/snapshot`. Add the normal endpoint through an authenticated administration path before you upgrade
> the controller. Self-init does not update an existing policy.


## Troubleshoot authorization

| Symptom | Likely boundary | Check first |
| --- | --- | --- |
| JWT login succeeds but the request is denied | Policy lacks the required path or capability | Identify the actor and compare its exact policy |
| Backup works but a normal restore returns 403 | Restore policy lacks update on `sys/storage/raft/snapshot` | Restore ServiceAccount, role, and policy binding |
| Normal restore works but `force: true` returns 403 | Restore policy lacks update on `sys/storage/raft/snapshot-force` | Forced-restore policy and recovery procedure |
| Rolling works but BlueGreen stalls | Peer-management paths were not added | Accepted strategy and upgrade policy |
| Controller has restore or broad upgrade powers | Job policies were merged into the controller | Remove the shortcut and restore separate roles |
| Upgrade fails before changing a Pod | Snapshot-read capability is missing | `sys/storage/raft/snapshot` on the upgrade policy |

Return to [operator authentication](https://docs.kubebao.org/0.6.x/docs/get-started/operator-authentication/) when the failure occurs before a policy decision.
