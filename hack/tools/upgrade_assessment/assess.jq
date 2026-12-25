# Assess an inventory from project.jq. Report what the inventory shows, and "unknown" for everything it cannot show.

# A failed read cannot show that an object is missing. Findings about absence use $i.complete.
def finding($result; $subject; $text): {$result, $subject, $text};
def blocker($subject; $text): finding("blocker"; $subject; $text);
def review($subject; $text): finding("review"; $subject; $text);
def unknown($subject; $text): finding("unknown"; $subject; $text);
def id: "\(.namespace)/\(.name)";
def list: join(", ");

def namespaced: ["clusters", "restores", "tenants", "statefulsets", "claims", "jobs"];
def one_per_policy: [
    "enforce-managed-image-digests", "lock-controller-statefulset-mutations", "lock-managed-resource-mutations",
    "lock-managed-statefulset-scale", "protect-restore-execution", "restrict-controller-rbac",
    "restrict-controller-secret-writes", "restrict-controller-serviceaccounts",
    "restrict-provisioner-namespace-mutations", "restrict-provisioner-rbac",
    "restrict-provisioner-tenant-governance", "restrict-workload-pod-registration", "validate-openbao-tenant",
    "validate-openbaocluster", "validate-openbaorestore"
  ];

# Return the StatefulSets of one cluster pool. Their owner must match, and the operator fixes the read pool name.
def pool($i; $c; $read):
  [$i.statefulsets[] | select(.namespace == $c.namespace and .cluster == $c.name and .controller == "match"
    and (.name == $c.name + "-read") == $read)];

# A check of the workloads needs every pool that the cluster asks for.
def missing_pools($i):
  select($i.complete.clusters and $i.complete.statefulsets)
  | $i.clusters[] | . as $c
  | (if .replicas == null then unknown(id; "The voter count is not known.") else empty end),
    (pool($i; $c; false) | select(length != 1)
      | unknown($c | id; "Expected one voter StatefulSet owned by this cluster and found \(length).")),
    (pool($i; $c; true) | select($c.readReplicas != 0 and length != 1)
      | unknown($c | id; "Expected one read-replica StatefulSet owned by this cluster and found \(length)."));

def crds($i):
  select($i.complete.crds)
  | (["openbaoclusters", "openbaorestores", "openbaotenants"][] | . + ".kubebao.org") as $name
  | [$i.crds[] | select(.name == $name)][0] as $crd
  | if $crd == null then blocker($name; "The CRD is missing. Do not use the Helm upgrade for a 0.6 installation.")
    elif $crd.deleting then blocker($name; "The CRD is being deleted.")
    elif $crd.established != "True" then blocker($name; "The CRD is not established.")
    elif $crd.stored != ["v1alpha1"] then unknown($name; "The stored versions are not only v1alpha1.")
    else empty end;
def old_crds($i):
  $i.crds[] | select(.group == "openbao.org")
  | review(.name; "A CRD of the 0.6 API group remains. Confirm that the API group migration is complete.");

# A check of the operator needs its controller. Without one, the namespace is probably wrong.
def missing_controller($i):
  select($i.complete.deployments)
  | [$i.deployments[] | select(.component == "controller")] | select(length != 1)
  | unknown("controller"; "Expected one controller Deployment and found \(length). Check the operator namespace.");

def operator_version($i):
  missing_controller($i),
    ($i.deployments[] | select(.component == null or .component == "unrecognized")
      | unknown(.name; "The Deployment has no known component label.")),
    ($i.deployments[]
      | if .version == null or .version == "unrecognized" or .version != .imageVersion or (.version | startswith("0.0.0"))
        then unknown(.name; "The image tag and OPERATOR_VERSION do not confirm one release version.")
        elif .version | contains(" ") then review(.name; "This is not a stable release: \(.version).")
        elif .version == "0.7.0" then review(.name; "Version 0.7.0. Also follow the 0.7.1 upgrade notes.")
        elif .version | startswith("0.7.") then empty
        elif .version | test("\\A0\\.[0-6]\\.") then blocker(.name; "Version \(.version). Upgrade to 0.7 first.")
        else review(.name; "Version \(.version) is not a 0.7 release. This assessment covers 0.7 to 0.8.") end),
    ([$i.deployments[].version] | unique | select(length > 1)
      | review("controller and provisioner"; "The Deployments report different versions.")),
    ($i.deployments[] | select(.deleting) | blocker(.name; "The Deployment is being deleted.")),
    ($i.deployments[]
      | if .current | not then unknown(.name; "The Deployment status is not current.")
        elif .ready != .replicas or .updated != .replicas or .replicas == 0
        then blocker(.name; "The Deployment is not fully rolled out: \(.ready) of \(.replicas) replicas are ready.")
        else empty end);

def install_method($i):
  missing_controller($i),
  ($i.deployments[]
    | if .managedBy == "Helm" then empty
      elif .managedBy == "kustomize"
      then review(.name; "Installed from manifests or Kustomize. 0.8 has no overlays, so plan the move to a rendered chart.")
      else unknown(.name; "The labels do not show the installation method.") end);

def admission($i):
  missing_controller($i),
  ($i.deployments[] | select(.admissionDisabled) | review(.name; "Admission policy checks are disabled.")),
  ($i.deployments[] | select(.policyPrefixes == null)
    | unknown(.name; "The policy name prefix is not known, so its policies cannot be matched.")),
  # Compare only the names that this installation uses. Like the manager, prefer the first prefix that has a binding.
  (select($i.complete.policies and $i.complete.bindings)
    | ([$i.deployments[].policyPrefixes | arrays] | unique[]) as $prefixes
    | one_per_policy[] as $p
    | [$prefixes[] + "openbao-" + $p] as $names
    | ([$names[] | select(. as $name | any($i.bindings[]; .name == $name + "-binding"))][0]
        // [$names[] | select(. as $name | any($i.policies[]; .name == $name))][0] // $names[0]) as $name
    | [$i.policies[] | select(.name == $name)][0] as $policy
    | [$i.bindings[] | select(.name == $name + "-binding")][0] as $binding
    | if $policy == null then review($name; "The 0.7.1 admission policy is missing.")
      elif $binding == null then review($name; "The binding \($name)-binding is missing.")
      elif $binding.policyName != $name then review($name; "The binding names another policy.")
      elif $binding.deny | not then review($name; "The binding does not deny requests.")
      elif $policy.failurePolicy != "Fail" then review($name; "The failure policy is not Fail.")
      else empty end),
  unknown("policy contents"; "Rules, parameters, and binding scopes are not compared. Check that the operator is ready."),
  review("CSI provisioners"; "List each CSI ServiceAccount that updates managed claims. 0.8 trusts none by default.");

def rbac($i):
  ($i.tenants[] | select(.provisioned | not) | review(id; "The tenant is not provisioned.")),
  unknown("permissions"; "Effective permissions are not checked. Compare custom Roles and bindings with the release.");

def operations($i):
  missing_pools($i),
  ($i.clusters[] | . as $c
    | (pool($i; $c; false)[] | select(.replicas != $c.replicas)), (pool($i; $c; true)[] | select(.replicas != $c.readReplicas))
    | blocker(id; "The replica count differs from the cluster. A scaling operation is not finished.")),
  ($i.clusters[] | id as $id
    | (if .current | not then unknown($id; "The status does not match the current generation.") else empty end),
      (if .deleting then review($id; "The cluster is being deleted.") else empty end),
      (if .paused then review($id; "Reconciliation is paused. Keep the pause until its owner approves.") else empty end),
      (if .phase == null or .phase == "unrecognized" then unknown($id; "The phase is not known.")
        elif .phase != "Running" then blocker($id; "The cluster phase is \(.phase).") else empty end),
      (if .lock == "unrecognized" then unknown($id; "The operation lock is not known.")
        elif .lock then blocker($id; "A \(.lock) operation holds the lock.") else empty end),
      (if .upgrade then blocker($id; "status.upgrade is set. Wait for it to clear.") else empty end),
      (if .versionPending then blocker($id; "The current version differs from spec.version.") else empty end),
      (if .blueGreen == "unrecognized" then unknown($id; "The blue-green phase is not known.")
        elif .blueGreen and .blueGreen != "Idle" then blocker($id; "A blue-green upgrade is in phase \(.blueGreen).")
        else empty end),
      (if .breakGlass then blocker($id; "Break glass is active.") else empty end),
      (if .restoreTest then blocker($id; "A restore test is active.") else empty end),
      (if .retention then blocker($id; "Backup retention is active.") else empty end)),
  ($i.restores[]
    | if .phase == "Unknown" and (.released | not)
      then blocker(id; "The restore outcome is unknown and its release is not confirmed. Recover it first.")
      elif .phase == "Unknown" and .disposition == "Resume"
      then review(id; "Management resumed, but the snapshot outcome is still unknown. Check the restored data.")
      elif .phase == "Unknown"
      then review(id; "An administrator took over this restore. Confirm that the manual recovery is complete.")
      elif .phase == "Completed" or .phase == "Failed"
      then select(.cleanup == "Pending" or .cleanup == "Failed" or .cleanup == "unrecognized")
        | review(id; "The restore finished, but its target cleanup did not.")
      elif .phase == null or .phase == "unrecognized" then unknown(id; "The restore phase is not known.")
      else blocker(id; "The restore is in phase \(.phase).") end),
  ($i.statefulsets[] | select(.deleting) | blocker(id; "The StatefulSet is being deleted.")),
  ($i.statefulsets[]
    | if .current | not then unknown(id; "The StatefulSet status is not current.")
      elif .replicas == null or .ready != .replicas
      then blocker(id; "\(.ready) of \(.replicas) replicas are ready.")
      elif .partition != 0 then blocker(id; "The rollout is held at partition \(.partition).")
      elif .updated != .replicas or (.sameRevision | not)
      then if .strategy == "RollingUpdate" then blocker(id; "The rollout is not finished.")
        else review(id; "The revisions differ. Confirm that no rollout is pending.") end
      else empty end),
  ($i.jobs[] | select(.finished | not) | blocker(id; "The Job is not finished."));

def bootstrap($i):
  $i.clusters[]
  | if .initialized | not then blocker(id; "status.initialized is not true. Finish bootstrap on the current operator.")
    elif .selfInit and (.selfInitialized | not)
    then review(id; "Self-init is enabled, but status.selfInitialized is not true.")
    elif .selfInit then review(id; "Self-init is enabled. Check its requests against the 0.8 validation.")
    else empty end;

def ownership($i):
  missing_pools($i),
  (select($i.complete.clusters)
  | ("statefulsets", "claims") as $kind
  | $i[$kind][] | ("\(id) (\($kind | rtrimstr("s")))") as $subject
  | (if .cluster == null then review($subject; "The cluster label matches no cluster in this inventory.")
      elif .controller == "unverified" or .ownerUID == "unverified"
      then unknown($subject; "The cluster UID is not known, so the owner cannot be checked.")
      elif .controller == "mismatch" then blocker($subject; "The controller is not this kubebao.org/v1alpha1 OpenBaoCluster.")
      else empty end),
    (if .ownerUID == "mismatch" then blocker($subject; "The openbao.org/owner-uid annotation names a different cluster.")
      elif .ownerUID == "missing" then review($subject; "The openbao.org/owner-uid annotation is missing.")
      else empty end),
    # Claims outlive their StatefulSet and have no controller.
    (if $kind == "statefulsets" and .controller == "missing"
      then blocker($subject; "The controller reference is missing.") else empty end));

def images($i):
  missing_controller($i),
  ($i.deployments[] | select(.overrides != []) | review(.name; "Helper image settings: \(.overrides | list).")),
  ($i.clusters[], $i.restores[] | select((.overrides // []) != [])
    | review(id; "Image overrides: \(.overrides | list)."));

def tls($i):
  $i.clusters[]
  | if .tls == "External"
    then review(id; "Check ca.crt, the serving chain, and expiry in \(.name)-tls-ca and \(.name)-tls-server.")
    elif .tls == "unrecognized" then unknown(id; "The TLS mode is not known.")
    elif .tls == "disabled" then review(id; "TLS is disabled.")
    else empty end;

def storage($i):
  ($i.claims[]
    | if .phase != "Bound" then blocker(id; "The claim is not bound.")
      elif .deleting then blocker(id; "The claim is being deleted.")
      elif .resizing then blocker(id; "A resize is pending.")
      else empty end),
  missing_pools($i),
  (select($i.complete.claims)
    | $i.clusters[] | . as $c
    | pool($i; $c; false, true)[] | . as $set
    | range(.replicas // 0) | "data-\($set.name)-\(.)" as $name
    | select(any($i.claims[]; .namespace == $c.namespace and .cluster == $c.name and .name == $name) | not)
    | unknown("\($c.namespace)/\($name)"; "The inventory has no claim with this name for \($c.name).")),
  ($i.clusters[] | id as $id | .auditFiles[]?
    | if . == "outside"
      then blocker($id; "An audit file path is outside the audit mount. Change it before the upgrade.")
      elif . == "padded"
      then review($id; "A self-init audit file path has outer spaces. 0.8 rejects it if self-init still has to run.")
      elif . == "unknown" then unknown($id; "The path of an audit file is not known.")
      else empty end),
  ([$i.clusters[] | select(.auditMount == "outside")] + [$i.statefulsets[] | select(.auditMountOutside)] | map(id)
    | unique[] | blocker(.; "The audit mount is outside /openbao/audit. Migrate it before the upgrade.")),
  # The cluster can be ahead of its StatefulSets, which keep an audit mount that the cluster no longer requests.
  ($i.clusters[] | . as $c
    | [pool($i; $c; false, true)[].auditMounted] as $mounted
    | if .mapsPath == false or (.mapsPath and .auditMount == "none" and all($mounted[]; . == false)) then empty
      elif .mapsPath and (.auditMount != "none" or any($mounted[]; . == true))
      then blocker(id; "The PKCS#11 runtime settings map PATH, and OpenBao mounts audit storage. "
        + "Remove the mapping before the upgrade.")
      else unknown(id; "The inventory does not show whether PATH from the PKCS#11 runtime settings reaches an audit mount.")
      end),
  ($i.statefulsets[] | select(.auditPathOverride)
    | blocker(id; "A container with the audit mount sets PATH. Remove it before the upgrade."));

def restarts($i):
  unknown("all clusters"; "The inventory cannot show whether 0.8 replaces Pods. Plan for a restart of every cluster."),
  ($i.clusters[]
    | if .replicas == 1 then review(id; "The only voter is unavailable during a restart.")
      elif .replicas == 2 then review(id; "The cluster loses quorum while either voter restarts.")
      else empty end);

# "limits" states what a check without findings does not show.
def checks: [
  {name: "crds", reads: ["crds"], limits: "Local schema changes are not compared."},
  {name: "version", reads: ["deployments"], limits: "Image contents are not verified."},
  {name: "install method", reads: ["deployments"], limits: "A rendered chart has the same labels as a Helm release."},
  {name: "admission", reads: ["policies", "bindings", "deployments"], limits: ""},
  {name: "rbac", reads: ["tenants"], limits: ""},
  {name: "operations", reads: ["clusters", "restores", "statefulsets", "jobs"], limits: "Work can start after collection."},
  {name: "bootstrap", reads: ["clusters"], limits: "Status does not show which requests ran."},
  {name: "ownership", reads: ["clusters", "statefulsets", "claims"], limits: "Generated Secrets are not checked."},
  {name: "images", reads: ["clusters", "restores", "deployments"], limits: "Mirrors and registries are not checked."},
  {name: "tls", reads: ["clusters"], limits: "Certificates are not read."},
  {name: "storage", reads: ["clusters", "claims", "statefulsets"], limits: "Volumes and CSI behavior are not checked."},
  {name: "restarts", reads: ["clusters"], limits: ""}
];
def run($name; $i):
  if $name == "crds" then crds($i), old_crds($i)
  elif $name == "version" then operator_version($i)
  elif $name == "install method" then install_method($i)
  elif $name == "admission" then admission($i)
  elif $name == "rbac" then rbac($i)
  elif $name == "operations" then operations($i)
  elif $name == "bootstrap" then bootstrap($i)
  elif $name == "ownership" then ownership($i)
  elif $name == "images" then images($i)
  elif $name == "tls" then tls($i)
  elif $name == "storage" then storage($i)
  else restarts($i) end;

# Every record holds one item, one count, or one result. The number of items must equal the count.
def valid_record:
  (keys - ["read", "scope"]) as $key
  | ($key == ["item"] and (.item | type) == "object") or $key == ["count"]
    or ($key == ["result"] and (.result | type) == "string");

[inputs | (fromjson? // "malformed") | if type == "object" then . else "malformed" end] as $lines
| [$lines[] | objects] as $records
| ($records[0] | if (.assessment == 1 or .assessment == 2 or .assessment == 3) and (.started | type) == "number"
      and (.namespaces | type) == "array" then . else null end) as $header
| (if $header then now - $header.started else null end) as $age
| ($header != null and $header.namespaces != []) as $limited
| (if $limited then $header.namespaces else ["*"] end) as $scopes
# Every expected list must have one successful result and the number of items that the projection counted.
| [ ({read: ("crds", "policies", "bindings"), scope: "cluster"}, {read: "deployments", scope: "operator"},
      {read: namespaced[], scope: $scopes[]}) as $want
    | [$records[] | select(.read == $want.read and .scope == $want.scope)] as $found
    | [$found[] | select(has("result")) | .result] as $results
    | [$found[] | select(has("count")) | .count] as $counts
    | [$found[] | select(has("item")) | .item] as $items
    | $want + {
        items: $items,
        problem: (if ($results | length) != 1 or any($found[]; valid_record | not) then "incomplete"
          elif $results != ["ok"] then $results[0]
          elif $counts != [$items | length] then "incomplete" else null end)
      }
  ] as $reads
| (reduce $reads[] as $r ({}; .[$r.read] += (if $r.problem then [] else $r.items end)
    | .complete[$r.read] = (.complete[$r.read] != false and $r.problem == null))) as $i
| ([ (if any($lines[]; . == "malformed") or any($records[1:][]; . != {complete: true}
         and ({read, scope} as $source | any($reads[]; {read, scope} == $source) | not))
       then "The inventory has a malformed line." else empty end),
     (if $header == null then "The inventory has no valid header."
       elif $header.assessment != 3
       then "An earlier version of this script created the inventory. Collect it again." else empty end),
     (if $lines[-1] != {complete: true} then "The inventory is cut short." else empty end),
     (if $age == null then empty elif $age < -60 then "The collection time is in the future."
       elif $age > 3600 then "The inventory is more than one hour old." else empty end)
   ]) as $problems
| [ checks[] as $check
    | [ (run($check.name; $i) // empty),
        ($reads[] | select(.problem) | select(.read as $r | any($check.reads[]; . == $r))
          | unknown("\(.read) (\(if .scope == "*" then "all namespaces" else .scope end))"; "The read did not succeed: \(.problem).")),
        (if any($check.reads[]; . == "clusters") and $i.complete.clusters and ($i.clusters | length) == 0
          then unknown("clusters"; "The inventory has no cluster. Check the context and the namespaces.") else empty end),
        (if $limited and any($check.reads[]; . as $r | any(namespaced[]; . == $r))
          then unknown("other namespaces"; "Only these namespaces were read: \($scopes | map(tostring) | list).") else empty end),
        ($problems[] | unknown("inventory"; .)) ] as $findings
    | if $findings == [] then finding("no issue found"; "limits"; $check.limits) else $findings[] end
    | {check: $check.name} + .
  ] as $report
| "Operator upgrade assessment, 0.7 to 0.8",
  "Collected: \(if $header then ($header.started | todate) else "unknown" end). Clusters: \($i.clusters | length).",
  "",
  ($report[] | "[\(.result)] \(.check): \(.subject): \(.text)"),
  "",
  "Not checked: Secret ownership and contents, static keys, certificates, backup recovery, and custom schema changes.",
  "Blockers: \([$report[] | select(.result == "blocker")] | length). "
    + "Review: \([$report[] | select(.result == "review")] | length). "
    + "Unknown: \([$report[] | select(.result == "unknown")] | length).",
  "This report does not qualify the upgrade. Complete the manual checks and rehearse the upgrade in staging."
