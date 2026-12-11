#!/usr/bin/env bash
# Hand off one legacy Radius chart object's apply ownership to standalone Helm.
set -euo pipefail

if [[ $# != 4 || -z $1 || $4 != ?*/?* || $4 == -* ]]; then
    echo "Usage: $0 CONTEXT RELEASE_NAMESPACE RELEASE RESOURCE/NAME" >&2
    exit 2
fi

kubectl_args=(--context "$1" --namespace "$2")
patch=$(kubectl "${kubectl_args[@]}" get "$4" --show-managed-fields -o json |
    jq -ce --arg namespace "$2" --arg release "$3" '
      .metadata as $m |
      if $m.annotations["meta.helm.sh/release-name"] != $release or
         $m.annotations["meta.helm.sh/release-namespace"] != $namespace or
         $m.labels["app.kubernetes.io/managed-by"] != "Helm"
      then error("object is not owned by the specified Helm release") else . end |
      def entries($manager): [$m.managedFields | to_entries[] |
        select(.value.manager == $manager and .value.operation == "Apply" and
               (.value.subresource // "") == "")];
      # FieldsV1 encodes membership as a leaf or as "." alongside child fields.
      def owned_paths: [paths(. == {}) | if last == "." then .[:-1] else . end];
      entries("rad") as $old | entries("helm") as $new |
      if ($old | length) == 0 then []
      elif ($old | length) != 1 or $old[0].value.fieldsType != "FieldsV1"
      then error("unrecognized rad apply ownership; leaving object unchanged")
      else
        ($old[0].key | tostring) as $i |
        [{op:"test", path:"/metadata/uid", value:$m.uid},
         {op:"test", path:"/metadata/resourceVersion", value:$m.resourceVersion}] +
        (if ($new | length) == 0 then
           [{op:"replace", path:("/metadata/managedFields/"+$i+"/manager"), value:"helm"}]
         elif ($new | length) == 1 and
              $new[0].value.apiVersion == $old[0].value.apiVersion and
              $new[0].value.fieldsType == "FieldsV1" and
              (($old[0].value.fieldsV1 | owned_paths) - ($new[0].value.fieldsV1 | owned_paths) == []) then
           [{op:"remove", path:("/metadata/managedFields/"+$i)}]
         else error("cannot confirm helm owns every rad apply field; leaving object unchanged")
         end)
      end')

if [[ $patch == '[]' ]]; then
    echo "$4 has no legacy rad apply ownership."
else
    kubectl "${kubectl_args[@]}" patch "$4" --type=json --patch "$patch" -o name
fi
