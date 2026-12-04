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

local readyPhases = { Running = true, BackingUp = true }
local available = conditions.Available
local availableNow = available ~= nil and available.status == "True" and
  (available.observedGeneration == nil or available.observedGeneration == generation)
if availableNow and readyPhases[obj.status.phase] then
  hs.status = "Healthy"
  hs.message = available.message or "Available"
  if warning ~= nil then
    hs.message = hs.message .. ". Warning: " .. warning
  end
  return hs
end

hs.status = "Progressing"
if available ~= nil and available.status ~= "True" then
  hs.message = available.message
elseif available ~= nil and not availableNow then
  hs.message = "Waiting for the operator to observe the latest spec"
else
  hs.message = "Cluster phase is " .. (obj.status.phase or "not reported")
end
return hs
