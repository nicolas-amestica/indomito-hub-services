#!/usr/bin/env bash
set -euo pipefail
export AWS_PAGER=""

PROFILE="pa-dev"
REGION="us-east-1"
STACK="indomito-hub-infra-ddb-dev"
MODULE_SK="APP#INDOMITO_HUB#LV1#ADM#LV2#CONFIGURATION"
PERMISSION_SK="PFL#ADMIN#APP#INDOMITO_HUB#LV1#ADM#LV2#CONFIGURATION"
ENDPOINT="/configuracion/acceso-maestro"

TABLE="$(aws cloudformation describe-stacks \
  --stack-name "$STACK" \
  --profile "$PROFILE" \
  --region "$REGION" \
  --query "Stacks[0].Outputs[?OutputKey=='UsuariosTableName'].OutputValue | [0]" \
  --output text)"

if [[ -z "$TABLE" || "$TABLE" == "None" ]]; then
  echo "No se pudo resolver la tabla de usuarios desde $STACK" >&2
  exit 1
fi

read_item() {
  aws dynamodb get-item \
    --table-name "$TABLE" \
    --key "{\"pk\":{\"S\":\"$1\"},\"sk\":{\"S\":\"$2\"}}" \
    --consistent-read \
    --profile "$PROFILE" \
    --region "$REGION" \
    --output json
}

# AWS CLI v2 puede indicar cero reintentos con AWS_MAX_ATTEMPTS=1.
cli_error='^[[:space:]]*(aws: \[ERROR\]: )?An error occurred '
operation='when calling the TransactWriteItems operation( \(reached max retries: [0-9]+\))?: '
conflict="$cli_error"'\(TransactionConflictException\) '"$operation"$'[^\n]+$'
canceled="$cli_error"'\(TransactionCanceledException\) '"$operation"'Transaction cancelled, please refer cancellation reasons for specific reasons '
empty_reasons='\[None, None, None\]$'
retryable_reasons='\[(None|ConditionalCheckFailed|TransactionConflict), (None|ConditionalCheckFailed|TransactionConflict), (None|TransactionConflict)\]$'

for attempt in 1 2 3; do
  module="$(read_item 'APP#INDOMITO_HUB' "$MODULE_SK")"
  permission="$(read_item 'APP#PROFILE#PERMISSIONS' "$PERMISSION_SK")"
  writes=$(python3 - "$TABLE" "$MODULE_SK" "$PERMISSION_SK" "$ENDPOINT" "$module" "$permission" <<'PYTHON'
import json
import sys

table, module_sk, permission_sk, endpoint, module_json, permission_json = sys.argv[1:]
module = (json.loads(module_json or "{}") or {}).get("Item")
permission = (json.loads(permission_json or "{}") or {}).get("Item")
if not module or not permission:
    sys.exit("Se requieren el módulo CONFIGURATION y su permiso ADMIN existente.")

entry = {"S": endpoint}
endpoint_exists = entry in module.get("endpoints", {}).get("L", [])
desired = [{"S": verb} for verb in ("c", "r", "u", "d")]
previous = permission.get("allowances")
current = (previous or {}).get("L", [])
if endpoint_exists and {item.get("S") for item in current} == set("crud"):
    sys.exit(0)

def target(pk, sk):
    return {"TableName": table, "Key": {"pk": {"S": pk}, "sk": {"S": sk}}}

exists = "attribute_exists(pk) AND attribute_exists(sk)"
# Con el endpoint presente se conserva la lista y se verifica su presencia
# en la misma transacción que actualiza el permiso y la revisión.
endpoint_condition = "contains(endpoints, :entry)" if endpoint_exists else "NOT contains(endpoints, :entry)"
writes = [{"Update": {
    **target("APP#INDOMITO_HUB", module_sk),
    "UpdateExpression": "SET endpoints = list_append(if_not_exists(endpoints, :empty), :append)",
    "ConditionExpression": f"{exists} AND {endpoint_condition}",
    "ExpressionAttributeValues": {
        ":entry": entry,
        ":empty": {"L": []},
        ":append": {"L": [] if endpoint_exists else [entry]},
    },
}}]

permission_values = {":allowances": {"L": desired}}
permission_condition = exists + " AND attribute_not_exists(allowances)"
if previous is not None:
    permission_condition = exists + " AND allowances = :previous"
    permission_values[":previous"] = previous

writes.extend([{"Update": {
    **target("APP#PROFILE#PERMISSIONS", permission_sk),
    "UpdateExpression": "SET allowances = :allowances",
    "ConditionExpression": permission_condition,
    "ExpressionAttributeValues": permission_values,
}}, {"Update": {
    **target("IAM#REVISION", "PERMISSIONS"),
    "UpdateExpression": "ADD #revision :one",
    "ExpressionAttributeNames": {"#revision": "revision"},
    "ExpressionAttributeValues": {":one": {"N": "1"}},
}}])
print(json.dumps(writes))
PYTHON
)
  if [[ -z "$writes" ]]; then
    break
  fi
  if write_error=$(AWS_MAX_ATTEMPTS=1 aws dynamodb transact-write-items --profile "$PROFILE" --region "$REGION" --transact-items "$writes" 2>&1); then
    break
  else
    status=$?
  fi

  # Los motivos se informan en el orden módulo, permiso ADMIN, revisión.
  if (( attempt < 3 )) && [[ "$write_error" =~ $conflict ||
      ( "$write_error" =~ ${canceled}${retryable_reasons} &&
        ! "$write_error" =~ $empty_reasons ) ]]; then
    sleep "$attempt"
    continue
  fi

  printf '%s\n' "$write_error" >&2
  exit "$status"
done

echo "Acceso maestro configurado en el módulo CONFIGURATION para ADMIN en $TABLE."
echo "Cierra sesión y vuelve a ingresar para emitir un token con el endpoint actualizado."
