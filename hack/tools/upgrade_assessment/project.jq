# Reduce one Kubernetes list to records with fixed fields. Build every record from named fields and never copy an
# object. Keep a string only if it is a name, a UID, a version, or a known value. Report other values as
# "unrecognized", and overrides only as set or not set.

def isset: . != null and . != "" and . != {} and . != [];
def known($values): . as $v | if isset | not then null elif any($values[]; . == $v) then $v else "unrecognized" end;
def matching($re): if type == "string" and test($re) then . else "unrecognized" end;
def name: matching("\\A[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?\\z");
def uid: matching("\\A[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}\\z");
def count: if type == "number" then . else null end;
def version:
  if isset | not then null
  else (matching("\\Av?[0-9]{1,4}(\\.[0-9]{1,4}){2}([-+].*)?\\z")
    | if . == "unrecognized" then . else ltrimstr("v") | sub("[-+].*"; " with a suffix") end)
  end;
def image_version: split("@")[0] | [capture(":(?<tag>[^:/]+)\\z").tag][0] | version;
def condition($type): [.status.conditions[]? | select(.type == $type) | .status][0] | known(["True", "False", "Unknown"]);
def audit_path: type == "string" and test("\\A/openbao/audit(/[^/]+)*\\z") and (test("/\\.\\.?(/|\\z)") | not);
# Require both numbers. A status that is behind or ahead of the object does not describe it.
def current:
  (.status.observedGeneration | count) as $seen | (.metadata.generation | count) as $wanted
  | $seen != null and $seen == $wanted;

# Compare both ownership records with the cluster that the label names, as HasExactControllerOwnerReference does.
# Keep only the result.
def owner($clusters):
  . as $o
  | .metadata.labels["openbao.org/cluster"] as $label
  | [$clusters[] | select(.namespace == $o.metadata.namespace and .name == $label)][0] as $c
  | [.metadata.ownerReferences[]? | select(.controller == true)][0] as $ref
  | .metadata.annotations["openbao.org/owner-uid"] as $uid
  | ($c == null or $c.uid == "unrecognized") as $unverified
  | {
      cluster: (if $c then $c.name else null end),
      controller: (if $ref == null then "missing" elif $unverified then "unverified"
        elif $ref.kind == "OpenBaoCluster" and $ref.apiVersion == "kubebao.org/v1alpha1"
          and $ref.name == $c.name and $ref.uid == $c.uid then "match" else "mismatch" end),
      ownerUID: (if $uid == null then "missing" elif $unverified then "unverified"
        elif $uid == $c.uid then "match" else "mismatch" end)
    };

def crd:
  select(.spec.group == "kubebao.org" or .spec.group == "openbao.org")
  | {
      name: (.metadata.name | name),
      group: .spec.group,
      established: condition("Established"),
      deleting: (.metadata.deletionTimestamp != null),
      stored: [.status.storedVersions[]? | known(["v1alpha1"])]
    };

def policy_name:
  [capture("(\\A|-)openbao-(?<policy>(enforce|lock|protect|restrict|validate)-[a-z-]+)\\z").policy][0]
  | known([
      "enforce-managed-image-digests", "lock-controller-statefulset-mutations", "lock-managed-resource-mutations",
      "lock-managed-statefulset-scale", "protect-bootstrap-voter", "protect-restore-execution",
      "restrict-bootstrap-voter-adoption", "restrict-controller-rbac", "restrict-controller-secret-writes",
      "restrict-controller-serviceaccounts", "restrict-provisioner-namespace-mutations",
      "restrict-provisioner-rbac", "restrict-provisioner-tenant-governance", "restrict-workload-pod-registration",
      "validate-openbao-tenant", "validate-openbaocluster", "validate-openbaorestore"
    ]);

def policy: (.metadata.name | policy_name) as $p | select($p != null and $p != "unrecognized")
  | {name: (.metadata.name | name), policy: $p, failurePolicy: (.spec.failurePolicy | known(["Fail", "Ignore"]))};

def binding: (.spec.policyName // "" | policy_name) as $p | select($p != null and $p != "unrecognized")
  | {name: (.spec.policyName | name), policy: $p, deny: any(.spec.validationActions[]?; . == "Deny")};

# Helm name overrides change the name and labels, so identify the operator by its container.
def deployment:
  ([.spec.template.spec.containers[]? | select(.name == "manager" and any(.env[]?; .name == "OPERATOR_VERSION"))][0])
    as $manager
  | select($manager)
  | ([$manager.env[] | {key: .name, value: (.value // "")}] | from_entries) as $env
  | {
      name: (.metadata.name | name),
      component: (.metadata.labels["app.kubernetes.io/component"] | known(["controller", "provisioner"])),
      managedBy: (.metadata.labels["app.kubernetes.io/managed-by"] | known(["Helm", "kustomize"])),
      imageVersion: ($manager.image // "" | image_version),
      version: ($env.OPERATOR_VERSION | version),
      current: current,
      deleting: (.metadata.deletionTimestamp != null),
      replicas: (.spec.replicas | count),
      ready: (.status.readyReplicas // 0 | count),
      updated: (.status.updatedReplicas // 0 | count),
      admissionDisabled: ($env.OPENBAO_UNSAFE_ADMISSION_DISABLED // "" | ascii_downcase | test("\\A\\s*true\\s*\\z")),
      overrides: [
        "OPERATOR_INIT_IMAGE", "OPERATOR_BACKUP_IMAGE", "OPERATOR_UPGRADE_IMAGE", "OPERATOR_INIT_IMAGE_REPOSITORY",
        "OPERATOR_BACKUP_IMAGE_REPOSITORY", "OPERATOR_UPGRADE_IMAGE_REPOSITORY" | select($env[.] | isset)
      ]
    };

def cluster:
  {
    namespace: (.metadata.namespace | name),
    name: (.metadata.name | name),
    uid: (.metadata.uid | uid),
    current: current,
    deleting: (.metadata.deletionTimestamp != null),
    paused: (.spec.paused == true),
    initialized: (.status.initialized == true),
    selfInitialized: (.status.selfInitialized == true),
    selfInit: (.spec.selfInit.enabled == true),
    phase: (.status.phase | known(["Initializing", "Running", "Upgrading", "BackingUp", "Failed"])),
    lock: (.status.operationLock.operation | known(["Upgrade", "Backup", "Restore"])),
    upgrade: (.status.upgrade | isset),
    blueGreen: (.status.blueGreen.phase | known(["Idle", "DeployingGreen", "JoiningMesh", "Syncing", "Promoting",
      "DemotingBlue", "Cleanup", "RestoringReadReplicas", "RollingBack", "RollbackCleanup"])),
    breakGlass: (.status.breakGlass.active == true),
    restoreTest: (.status.backup.restoreTest.active | isset),
    retention: (.status.backup.retention.active | isset),
    versionPending: (.status.currentVersion != .spec.version),
    replicas: (.spec.replicas | count),
    readReplicas: (.spec.readReplicas.replicas // 0 | count),
    tls: (if .spec.tls.enabled == false then "disabled"
      else (.spec.tls.mode // "OperatorManaged" | known(["OperatorManaged", "External", "ACME"])) end),
    overrides: [
      ({"spec.image": .spec.image, "spec.initContainer.image": .spec.initContainer.image,
        "spec.backup.image": .spec.backup.image, "spec.upgrade.image": .spec.upgrade.image}
        | to_entries[] | select(.value | isset) | .key)
    ],
    auditPathOutside: ((.spec.auditFileStorage.mountPath | isset and (audit_path | not))
      or any(.spec.audit[]? | .fileOptions.filePath | select(isset);
        . != "stdout" and . != "discard" and (audit_path | not)))
  };

def restore:
  {
    namespace: (.metadata.namespace | name),
    name: (.metadata.name | name),
    phase: (.status.phase | known(["Pending", "Validating", "Running", "Completed", "Failed", "Unknown"])),
    cleanup: (.status.target.cleanup | known(["Pending", "Complete", "Failed"])),
    imageOverride: (.spec.image | isset)
  };

def tenant:
  {namespace: (.metadata.namespace | name), name: (.metadata.name | name), provisioned: (.status.provisioned == true)};

def statefulset($clusters):
  owner($clusters) + {
    namespace: (.metadata.namespace | name),
    name: (.metadata.name | name),
    current: current,
    deleting: (.metadata.deletionTimestamp != null),
    replicas: (.spec.replicas | count),
    ready: (.status.readyReplicas // 0 | count),
    updated: (.status.updatedReplicas // 0 | count),
    sameRevision: ((.status.currentRevision | isset) and .status.currentRevision == .status.updateRevision),
    strategy: (.spec.updateStrategy.type | known(["RollingUpdate", "OnDelete"])),
    partition: (.spec.updateStrategy.rollingUpdate.partition // 0 | count),
    auditMountOutside: any(.spec.template.spec | (.initContainers, .containers)[]?.volumeMounts[]?
      | select(.name == "audit-file-storage"); .mountPath | audit_path | not)
  };

def claim($clusters):
  owner($clusters) + {
    namespace: (.metadata.namespace | name),
    name: (.metadata.name | name),
    phase: (.status.phase | known(["Pending", "Bound", "Lost"])),
    deleting: (.metadata.deletionTimestamp != null),
    resizing: any(.status.conditions[]?;
      (.type == "Resizing" or .type == "FileSystemResizePending") and .status == "True")
  };

def job:
  {
    namespace: (.metadata.namespace | name),
    name: (.metadata.name | name),
    finished: any(.status.conditions[]?; (.type == "Complete" or .type == "Failed") and .status == "True")
  };

[inputs] as $documents
| if ($documents | length) != 1 or ($documents[0].items | type) != "array" then error("not one list") else . end
| [$seen[] | select(.read == "clusters" and .item) | .item] as $clusters
| [$documents[0].items[]
    | if $read == "crds" then crd
      elif $read == "policies" then policy
      elif $read == "bindings" then binding
      elif $read == "deployments" then deployment
      elif $read == "clusters" then cluster
      elif $read == "restores" then restore
      elif $read == "tenants" then tenant
      elif $read == "statefulsets" then statefulset($clusters)
      elif $read == "claims" then claim($clusters)
      elif $read == "jobs" then job
      else error("unknown read") end
  ] as $items
| ($items[] | {$read, $scope, item: .}), {$read, $scope, count: ($items | length)}
