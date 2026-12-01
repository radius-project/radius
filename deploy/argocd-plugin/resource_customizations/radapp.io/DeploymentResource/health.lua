hs = {}
if obj.metadata ~= nil and obj.metadata.deletionTimestamp ~= nil then
  hs.status = "Progressing"
  hs.message = "Cleanup in progress: removed from the desired template"
  return hs
end

local st = obj.status
if st == nil or st.phrase == nil or st.phrase == "" then
  hs.status = "Progressing"
  hs.message = "Waiting for Radius"
  return hs
end

if st.phrase == "Deleting" or st.phrase == "Deleted" then
  hs.status = "Progressing"
  hs.message = "Cleanup in progress: removed from the desired template"
  return hs
end

if obj.metadata ~= nil and obj.metadata.annotations ~= nil then
  local rev = obj.metadata.annotations["radapp.io/deploying-generation"]
  if rev ~= nil and rev ~= "" then
    hs.status = "Progressing"
    hs.message = "Deploying revision " .. tostring(rev)
    return hs
  end
end

if st.phrase == "Ready" then
  hs.status = "Healthy"
  hs.message = "Output provisioned (not runtime health)"
elseif st.phrase == "Failed" then
  hs.status = "Degraded"
  hs.message = "Radius operation failed"
else
  hs.status = "Progressing"
  hs.message = "Radius is " .. tostring(st.phrase)
end
return hs
