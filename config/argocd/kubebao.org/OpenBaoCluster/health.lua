local hs = {}

if obj.status == nil then
  hs.status = "Progressing"
  hs.message = "Waiting for the operator to report status"
  return hs
end

local generation = obj.metadata.generation or 0
if (obj.status.observedGeneration or 0) < generation then
  hs.status = "Progressing"
  hs.message = "Waiting for the operator to observe the latest spec"
  return hs
end

local conditions = {}
for _, condition in ipairs(obj.status.conditions or {}) do
  conditions[condition.type] = condition
end

local available = conditions.Available
local availableCurrent = available ~= nil and
  (available.observedGeneration == nil or available.observedGeneration == generation)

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
