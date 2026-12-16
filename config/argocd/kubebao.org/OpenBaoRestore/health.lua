local healthByPhase = {
  Pending = "Progressing",
  Validating = "Progressing",
  Running = "Progressing",
  Completed = "Healthy",
  Failed = "Degraded",
  -- The operator could not confirm the outcome, so an administrator must review the restore.
  Unknown = "Degraded",
}

local hs = {}

if obj.status == nil or obj.status.phase == nil then
  hs.status = "Progressing"
  hs.message = "Waiting for the operator to report status"
  return hs
end

hs.status = healthByPhase[obj.status.phase] or "Progressing"
hs.message = obj.status.message or ("Restore phase is " .. obj.status.phase)
return hs
