local hs = {}

if obj.status == nil then
  hs.status = "Progressing"
  hs.message = "Waiting for the operator to report status"
  return hs
end

local generation = obj.metadata.generation or 0
if generation == 0 or obj.status.observedGeneration ~= generation then
  hs.status = "Progressing"
  hs.message = "Waiting for the operator to observe the latest spec"
  return hs
end

local conditions = {}
for _, condition in ipairs(obj.status.conditions or {}) do
  conditions[condition.type] = condition
end

local available = conditions.Available
local template = conditions.VoterTemplateCurrent
local voters = obj.status.voters
local legacy = voters == nil and obj.status.openbao == nil and template == nil
local availableCurrent = available ~= nil and
  (available.observedGeneration == generation or (legacy and available.observedGeneration == nil))

-- A paused cluster keeps its last phase, which can be Failed, so report the pause first.
if availableCurrent and available.status == "Unknown" and available.reason == "Paused" then
  hs.status = "Suspended"
  hs.message = available.message or "Reconciliation is paused"
  return hs
end

-- Degraded reasons that only warn: a cluster that is otherwise ready stays Healthy.
local warningReasons = { RootTokenStored = true }
local degraded = conditions.Degraded
local warning = nil
if degraded ~= nil and degraded.status == "True" then
  if not warningReasons[degraded.reason] then
    hs.status = "Degraded"
    hs.message = degraded.message
    return hs
  end
  warning = degraded.message
end

if obj.status.phase == "Failed" then
  hs.status = "Degraded"
  hs.message = "Cluster phase is Failed"
  return hs
end

-- spec.version can start with "v"; the version read from the pods does not.
local desiredVersion = obj.spec.version
local currentVersion = obj.status.currentVersion
local versionReached = currentVersion ~= nil and (currentVersion == desiredVersion or
  "v" .. currentVersion == desiredVersion or currentVersion == "v" .. desiredVersion)

local readyPhases = { Running = true, BackingUp = true }
local availableNow = availableCurrent and available.status == "True"
local ready = availableNow and readyPhases[obj.status.phase]
if ready and versionReached then
  -- Availability covers the serving pool. A sync wave must also wait for the requested voters.
  local requested = obj.spec.replicas
  local count = obj.status.readyReplicas
  if not legacy then
    count = voters and voters.readyReplicas
  end
  if not requested or requested < 1 or count ~= requested then
    hs.status = "Progressing"
    hs.message = "Waiting for the requested voter count"
    return hs
  end
  if template and template.observedGeneration == generation and
      template.status == "False" and template.reason == "VoterTemplateRetained" then
    hs.status = "Suspended"
    hs.message = template.message or "The operator has retained voters on an earlier Pod template"
    return hs
  end
  if not legacy and (not template or template.observedGeneration ~= generation or
      template.status ~= "True" or voters.updatedReplicas ~= requested) then
    hs.status = "Progressing"
    hs.message = "Waiting for all voters to use the published template"
    return hs
  end
  hs.status = "Healthy"
  hs.message = available.message or "Available"
  if warning ~= nil then
    hs.message = hs.message .. ". Warning: " .. warning
  end
  return hs
end

hs.status = "Progressing"
if ready then
  -- The old voters stay ready until the upgrade starts, so readiness alone does not mean the new version runs.
  hs.message = "Waiting for the cluster to report version " .. desiredVersion
  if currentVersion ~= nil then
    hs.message = hs.message .. "; current version is " .. currentVersion
  end
elseif available ~= nil and available.status ~= "True" then
  hs.message = available.message
elseif available ~= nil and not availableNow then
  hs.message = "Waiting for the operator to observe the latest spec"
else
  hs.message = "Cluster phase is " .. (obj.status.phase or "not reported")
end
return hs
