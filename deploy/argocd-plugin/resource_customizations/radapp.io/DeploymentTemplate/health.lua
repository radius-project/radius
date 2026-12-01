hs = {}
if obj.metadata ~= nil and obj.metadata.deletionTimestamp ~= nil then
  hs.status = "Progressing"
  hs.message = "Deleting Radius deployment template"
  return hs
end

local st = obj.status
local gen = 0
if obj.metadata ~= nil and obj.metadata.generation ~= nil then
  gen = obj.metadata.generation
end

if st == nil or st.observedGeneration == nil or st.observedGeneration < gen then
  hs.status = "Progressing"
  hs.message = "Waiting for Radius to pick up this revision"
  return hs
end

local n = 0
if st.coordinator ~= nil and st.coordinator.outputs ~= nil then
  n = #st.coordinator.outputs
elseif st.outputResources ~= nil then
  n = #st.outputResources
end

local rev = "generation " .. tostring(st.observedGeneration)
if obj.metadata ~= nil and obj.metadata.annotations ~= nil then
  local srcRev = obj.metadata.annotations["radapp.io/source-revision"]
  if srcRev ~= nil and srcRev ~= "" then
    rev = tostring(srcRev)
  end
end

local errMsg = ""
if st.coordinator ~= nil and st.coordinator.message ~= nil and st.coordinator.message ~= "" then
  errMsg = ": " .. st.coordinator.message
end

if st.phrase == "Ready" then
  hs.status = "Healthy"
  hs.message = "Ready (" .. rev .. "): " .. n .. " outputs provisioned"
elseif st.phrase == "ReadyPendingCleanup" then
  hs.status = "Progressing"
  hs.message = "Cleaning up removed resources (" .. rev .. ")" .. errMsg
elseif st.phrase == "Updating" then
  hs.status = "Progressing"
  hs.message = "Deploying revision " .. rev .. errMsg
elseif st.phrase == "Failed" then
  hs.status = "Degraded"
  hs.message = "Failed (" .. rev .. ")" .. errMsg
elseif st.phrase == "Deleting" or st.phrase == "Deleted" then
  hs.status = "Progressing"
  hs.message = "Deleting Radius deployment template" .. errMsg
else
  hs.status = "Progressing"
  hs.message = "Radius is " .. tostring(st.phrase) .. errMsg
end
return hs
