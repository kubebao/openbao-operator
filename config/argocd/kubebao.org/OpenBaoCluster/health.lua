local function waiting(message)
  return {status = "Progressing", message = message}
end

local function message(report, fallback)
  if report and type(report.message) == "string" and report.message ~= "" then
    return report.message
  end
  return fallback
end

local function positiveInteger(value)
  return type(value) == "number" and value > 0 and value % 1 == 0
end

-- A requested pause takes precedence over the last observation.
local spec = type(obj.spec) == "table" and obj.spec or {}
if spec.paused == true then
  return {status = "Suspended", message = "Reconciliation is paused; availability is not being evaluated"}
end
local status = obj.status
if type(status) ~= "table" then
  return waiting("Waiting for the operator to report status")
end
local generation = type(obj.metadata) == "table" and obj.metadata.generation
if not positiveInteger(generation) or status.observedGeneration ~= generation then
  return waiting("Waiting for the operator to observe the latest spec")
end

local conditions = {}
local invalid = false
for _, c in ipairs(type(status.conditions) == "table" and status.conditions or {}) do
  if type(c) ~= "table" or type(c.type) ~= "string" or conditions[c.type] then
    invalid = true
  else
    conditions[c.type] = c
  end
end

-- Even a partial public report rules out the legacy fallback. Older releases
-- already published reader readiness, serving and Autopilot conditions.
local legacy = status.voters == nil and status.openbao == nil and status.operations == nil and
  not conditions.VoterTemplateCurrent and not conditions.VoterStorageReady and
  not conditions.ReadReplicaTemplateCurrent and not conditions.ReadReplicasRegistered and
  not conditions.ReadReplicaStorageReady

local function current(name)
  local c = conditions[name]
  if c and c.observedGeneration == generation then
    return c
  end
end

local function ready(name)
  local c = current(name)
  return c and c.status == "True"
end

local available = current("Available")
if legacy and conditions.Available and conditions.Available.observedGeneration == nil then
  available = conditions.Available
end
if available and available.status == "Unknown" and available.reason == "Paused" then
  return {status = "Suspended", message = message(available, "Reconciliation is paused")}
end

-- Report a confirmed failure even when other observations are missing.
local degraded = current("Degraded")
local warning = degraded and degraded.status == "True" and degraded.reason == "RootTokenStored"
if degraded and degraded.status == "True" and not warning then
  return {status = "Degraded", message = message(degraded, "The operator reported a failure")}
end
local intervention = status.breakGlass
if type(intervention) == "table" and intervention.active == true then
  return {status = "Degraded", message = message(intervention, "Manual intervention is required")}
end
if legacy and status.phase == "Failed" then
  return {status = "Degraded", message = "Cluster phase is Failed"}
end
if intervention ~= nil and (type(intervention) ~= "table" or
    intervention.active ~= nil and type(intervention.active) ~= "boolean") then
  return waiting("Waiting for the operator to report whether intervention is required")
end
local clear = degraded and (degraded.status == "False" or warning)
local legacyWithoutDegraded = legacy and not conditions.Degraded
if invalid or not (clear or legacyWithoutDegraded) then
  return waiting("Waiting for the operator to report current cluster health")
end
if not available then
  return waiting("Waiting for the operator to observe the latest spec")
end
if available.status ~= "True" then
  return waiting(message(available, "Waiting for all serving voters to become ready"))
end
if legacy and status.phase ~= "Running" and status.phase ~= "BackingUp" then
  return waiting("Cluster phase is " .. (type(status.phase) == "string" and status.phase or "not reported"))
end

-- Preparation can precede a change to the running Pods. Ignore past outcomes.
local operations = status.operations
if operations ~= nil and type(operations) ~= "table" then
  return waiting("Waiting for the operator to report current operations")
end
local upgrade = operations and operations.upgrade
local upgrading = current("Upgrading")
if (upgrade ~= nil and (type(upgrade) ~= "table" or upgrade.active ~= nil)) or
    ((not legacy or conditions.Upgrading) and (not upgrading or upgrading.status ~= "False")) then
  return waiting("Waiting for the upgrade to finish")
end

local requested = spec.replicas
local voters = legacy and status or status.voters
if not positiveInteger(requested) or type(voters) ~= "table" or voters.readyReplicas ~= requested or
    (not legacy and voters.publishedReplicas ~= nil and voters.publishedReplicas ~= requested) then
  return waiting("Waiting for the requested voter count")
end

-- Only legacy status uses the last installed version in place of a Pod observation.
local desired = spec.version
local observed = type(status.openbao) == "table" and status.openbao.version
if legacy then
  observed = status.currentVersion
end
if type(desired) ~= "string" or desired == "" then
  return waiting("Waiting for the requested version")
end
if type(observed) ~= "string" or observed == "" or
    not (observed == desired or "v" .. observed == desired or observed == "v" .. desired) then
  local detail = "Waiting for the cluster to report version " .. desired
  if type(observed) == "string" and observed ~= "" then
    detail = detail .. (legacy and "; current version is " or ". Observed version is ") .. observed
  end
  return waiting(detail)
end

local function checkReaders(count)
  if count == nil or count == 0 then
    return
  end
  local readers = status.readReplicas
  if not positiveInteger(count) or type(readers) ~= "table" or
      (readers.desiredReplicas ~= nil and readers.desiredReplicas ~= count) or
      readers.readyReplicas ~= count or not ready("ReadReplicasReady") then
    return waiting("Waiting for the requested read replicas to become ready")
  end
  if not ready("ReadReplicaStorageReady") then
    return waiting("Waiting for read replica storage to be ready")
  end
  if not ready("ReadServingAvailable") then
    return waiting("Waiting for read replicas to serve traffic")
  end
  if readers.registeredReplicas ~= count or not ready("ReadReplicasRegistered") then
    return waiting("Waiting for the requested read replicas to register with Raft")
  end
  -- Autopilot may be unavailable. A current negative observation still blocks the wave.
  local autopilot = current("ReadReplicasAutopilotHealthy")
  if (autopilot and autopilot.status == "False") or
      (readers.healthyReplicas ~= nil and readers.healthyReplicas ~= count) then
    return waiting("Waiting for Autopilot to report healthy read replicas")
  end
end

if not legacy then
  local template = current("VoterTemplateCurrent")
  if template and template.status == "False" and template.reason == "VoterTemplateRetained" then
    local retained = message(template, "The operator has retained voters on an earlier Pod template")
    return {status = "Suspended", message = retained}
  end
  if not template or template.status ~= "True" or voters.updatedReplicas ~= requested then
    return waiting("Waiting for all voters to use the published template")
  end
  if not ready("VoterStorageReady") then
    return waiting("Waiting for voter storage to be ready")
  end
  if spec.readReplicas ~= nil then
    local pending = checkReaders(type(spec.readReplicas) == "table" and spec.readReplicas.replicas)
    if pending then
      return pending
    end
  end
  -- A zero or omitted reader count still needs confirmation that the pool has drained.
  local readerTemplate = current("ReadReplicaTemplateCurrent")
  if not readerTemplate or readerTemplate.status ~= "True" then
    return waiting(message(readerTemplate, "Waiting for read replica changes to finish"))
  end
end

local detail = message(available, "Available")
if warning then
  detail = detail .. ". Warning: " .. message(degraded, "The operator stores the root token in a Secret")
end
return {status = "Healthy", message = detail}
