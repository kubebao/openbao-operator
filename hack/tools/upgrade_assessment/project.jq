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
def trimmed: sub("\\A\\s+"; "") | sub("\\s+\\z"; "");
# Resolve an absolute path like path.Clean in Go. A relative path cannot be inside a mount.
def clean:
  if startswith("/") then "/" + (reduce (split("/")[] | select(. != "" and . != ".")) as $part
    ([]; if $part == ".." then .[:-1] else . + [$part] end) | join("/")) else "" end;
def audit_mount: . == "/openbao/audit" or startswith("/openbao/audit/");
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

# Return whether envFrom can supply this variable. A source adds its prefix to each key, and a key is never empty. A
# variable in env replaces one from a source, even if it is empty.
def supplied($env; $sources):
  . as $name
  | ($env | has($name) | not)
    and any($sources[]? | .prefix // ""; . as $prefix | $name != $prefix and ($name | startswith($prefix)));
# Kubernetes expands "$(NAME)", but "$$(NAME)" is only text.
def has_reference: gsub("\\$\\$"; "") | test("\\$\\([^)]*\\)");

# Return the name prefixes that the manager tries for its policies, as DefaultNamePrefixes does. Return none if the
# Deployment does not show them.
def policy_prefixes($env; $sources):
  ($env.OPERATOR_NAME_PREFIX // "" | trimmed) as $prefix
  | ($env.OPERATOR_SERVICE_ACCOUNT_NAME // "" | trimmed) as $account
  | (if $prefix != "" then [($prefix | rtrimstr("-")) + "-"]
      elif ($account | has_reference)
        or any("OPERATOR_NAME_PREFIX", "OPERATOR_SERVICE_ACCOUNT_NAME"; supplied($env; $sources)) then [null]
      elif $account | endswith("controller") then [$account | rtrimstr("controller")]
      else ["openbao-operator-", ""] end)
  | if all(.[]; . != null and (. + "x" | name) != "unrecognized") then . else [] end;

# A prefix can end without a hyphen, so compare only the end of the name. The assessment compares the full name.
def is_policy:
  . as $name
  | any([
      "enforce-managed-image-digests", "lock-controller-statefulset-mutations", "lock-managed-resource-mutations",
      "lock-managed-statefulset-scale", "protect-bootstrap-voter", "protect-restore-execution",
      "restrict-bootstrap-voter-adoption", "restrict-controller-rbac", "restrict-controller-secret-writes",
      "restrict-controller-serviceaccounts", "restrict-provisioner-namespace-mutations",
      "restrict-provisioner-rbac", "restrict-provisioner-tenant-governance", "restrict-workload-pod-registration",
      "validate-openbao-tenant", "validate-openbaocluster", "validate-openbaorestore"
    ][]; . as $policy | $name | endswith("openbao-" + $policy));

def policy: select(.metadata.name | is_policy)
  | {name: (.metadata.name | name), failurePolicy: (.spec.failurePolicy | known(["Fail", "Ignore"]))};

# The manager finds a binding by its own name, not by the policy that it names.
def binding: select(.metadata.name | rtrimstr("-binding") | is_policy)
  | {name: (.metadata.name | name), policyName: (.spec.policyName | name),
      deny: any(.spec.validationActions[]?; . == "Deny")};

# The manager trims this setting and ignores its case. Return null if the Deployment does not show the value.
def admission_disabled($env; $sources):
  "OPENBAO_UNSAFE_ADMISSION_DISABLED" as $name
  | $env[$name] // ""
  | if has_reference or ($name | supplied($env; $sources)) then null else ascii_downcase | trimmed == "true" end;

def helper_images: [
    "OPERATOR_INIT_IMAGE", "OPERATOR_BACKUP_IMAGE", "OPERATOR_UPGRADE_IMAGE", "OPERATOR_INIT_IMAGE_REPOSITORY",
    "OPERATOR_BACKUP_IMAGE_REPOSITORY", "OPERATOR_UPGRADE_IMAGE_REPOSITORY"
  ];

# Helm name overrides change the name and labels, so identify the operator by its container.
def deployment:
  ([.spec.template.spec.containers[]? | select(.name == "manager" and any(.env[]?; .name == "OPERATOR_VERSION"))][0])
    as $manager
  | select($manager)
  # A reference marks a value that the Deployment does not show.
  | ([$manager.env[] | {key: .name, value: (if .valueFrom then "$(valueFrom)" else .value // "" end)}] | from_entries)
    as $env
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
      # This count includes old Pods that are not terminating. A missing count is not known, not 0.
      total: (.status.replicas | count),
      admissionDisabled: admission_disabled($env; $manager.envFrom),
      policyPrefixes: policy_prefixes($env; $manager.envFrom),
      overrides: [helper_images[] | select($env[.] | isset)],
      hiddenOverrides: [helper_images[] | select(supplied($env; $manager.envFrom))]
    };

# Return the names of the fields that set an image, and never the image.
def overrides($fields): . as $o | [$fields[] | select(. as $field | $o | getpath($field | split(".")) | isset)];

def audit_path($mount):
  trimmed | if . == "stdout" or . == "discard" or (clean | startswith($mount + "/")) then "valid" else "outside" end;

# Check the paths of file audit devices as validateAuditFileStorageConfiguration does. The operator renders self-init
# requests only until either status reports completion. Only then does it accept "/sys/audit/" and reject padded paths.
def audit_files($mount):
  (.spec.audit[]? | select(.type | trimmed == "file")
    | if .fileOptions then .fileOptions.filePath
      elif (.options | type) == "object" and all(.options[]; type != "object" and type != "array" and . != null)
      then .options.file_path | if . == null then . else tostring end
      else null end
    | if type == "string" and trimmed != "" then audit_path($mount) else "unknown" end),
  (select(.spec.selfInit.enabled == true)
    | (.status.initialized != true and .status.selfInitialized != true) as $rendering
    | .spec.selfInit.requests[]?
    | select(.path // "" | (trimmed | startswith("sys/audit/")) or ($rendering and startswith("/sys/audit/")))
    | .auditDevice | select(.type // "" | trimmed == "file") | .fileOptions.filePath | strings
    | (select(trimmed != "") | audit_path($mount)), (select($rendering and . != trimmed) | "padded"));

# The operator checks audit paths only if the cluster has audit storage. Keep the results and not the paths.
def audit:
  if .spec.auditFileStorage == null then {auditMount: "none", auditFiles: []}
  else (.spec.auditFileStorage.mountPath // "" | trimmed | if . == "" then "/openbao/audit" else clean end) as $mount
    | {
        auditMount: (if $mount | audit_mount then "valid" else "outside" end),
        auditFiles: ([audit_files($mount)] | unique)
      }
  end;

# The operator adds these variables to the OpenBao container only for this seal, and only with a credentials reference.
# Keep only whether one of them is PATH.
def maps_path:
  .spec.unseal | .type == "pkcs11" and .credentialsSecretRef != null
    and any(.pkcs11.runtime | (.env, .fileEnv)[]?; .name == "PATH");

# Record the decision, never request tokens or the candidate configuration.
# Only the live check can confirm the voters, revision and Service selectors.
def rolling:
  .spec.upgrade as $u | .status.blueGreen as $b
  | if any($u.strategy, .status.acceptedUpgradeStrategy; isset and . != "RollingUpdate")
      or ($b != null and .status.acceptedUpgradeStrategy != "RollingUpdate") then "switch"
    elif $u.blueGreen != null or any($u.requests.promote, $u.requests.rollback; isset) then "remove"
    elif $b == null then "original"
    elif $b.phase != "Idle" or any($b.operationID, $b.greenImage, $b.greenRevision, $b.greenVersion,
      $b.lastJobFailure, $b.startTime, $b.rollbackStartTime; isset) or $b.validationHook != null
      or any($b.greenReplicas, $b.jobFailureCount; . != null and . != 0) or $b.manualPromotionRequired == true
      then "finish"
    else "retained" end;

def cluster:
  audit + {
    mapsPath: maps_path,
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
    rolling: rolling,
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
    overrides: overrides(["spec.image", "spec.initContainer.image", "spec.backup.image", "spec.upgrade.image",
      "spec.backup.restoreTest.clusterTemplate.image", "spec.backup.restoreTest.clusterTemplate.initContainer.image"])
  };

# An Unknown restore keeps that phase after the operator releases it. Require the evidence of restoreRecoveryReleased.
def released:
  (.metadata.generation | count) as $generation
  | (.status.completionTime | isset)
    and any(.status.administratorDisposition; . == "Resume" or . == "Abandon")
    and any(.status.conditions[]? | select(.type == "RecoveryReleased");
      .status == "True" and $generation != null and .observedGeneration == $generation);

def restore:
  {
    namespace: (.metadata.namespace | name),
    name: (.metadata.name | name),
    phase: (.status.phase | known(["Pending", "Validating", "Running", "Completed", "Failed", "Unknown"])),
    cleanup: (.status.target.cleanup | known(["Pending", "Complete", "Failed"])),
    disposition: (.status.administratorDisposition | known(["Resume", "Abandon"])),
    released: released,
    overrides: overrides(["spec.image", "spec.clusterTemplate.image", "spec.clusterTemplate.initContainer.image"])
  };

def tenant:
  {namespace: (.metadata.namespace | name), name: (.metadata.name | name), provisioned: (.status.provisioned == true)};

def audit_containers:
  .spec.template.spec | (.initContainers, .containers)[]?
  | select(any(.volumeMounts[]?; .name == "audit-file-storage"));

def statefulset($clusters):
  owner($clusters) + {
    namespace: (.metadata.namespace | name),
    name: (.metadata.name | name),
    current: current,
    deleting: (.metadata.deletionTimestamp != null),
    replicas: (.spec.replicas | count),
    ready: (.status.readyReplicas // 0 | count),
    updated: (.status.updatedReplicas // 0 | count),
    # A missing count is not known, not 0.
    total: (.status.replicas | count),
    sameRevision: ((.status.currentRevision | isset) and .status.currentRevision == .status.updateRevision),
    strategy: (.spec.updateStrategy.type | known(["RollingUpdate", "OnDelete"])),
    partition: (.spec.updateStrategy.rollingUpdate.partition // 0 | count),
    deferred: (.metadata.annotations["openbao.org/voter-rollout-template"] | type == "string" and test("\\Adeferred:[0-9a-f]{64}\\z")),
    auditMountOutside: any(audit_containers | .volumeMounts[] | select(.name == "audit-file-storage") | .mountPath;
      (audit_mount and . == clean) | not),
    auditMounted: any(audit_containers; .name == "openbao"),
    auditPathOverride: any(audit_containers | .env[]?; .name == "PATH")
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
| if ($documents | length) != 1 or ($documents[0].items | type) != "array" then error("not one list")
  elif any($documents[0].items[]; type != "object") then error("not a list of objects") else . end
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
