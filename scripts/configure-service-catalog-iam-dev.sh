#!/usr/bin/env bash
set -euo pipefail
export AWS_PAGER=""

PROFILE="pa-dev"
REGION="us-east-1"
STACK="indomito-hub-infra-ddb-dev"
TABLE="$(aws cloudformation describe-stacks --stack-name "$STACK" --profile "$PROFILE" --region "$REGION" --query "Stacks[0].Outputs[?OutputKey=='UsuariosTableName'].OutputValue | [0]" --output text)"
NOW="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

if [[ -z "$TABLE" || "$TABLE" == "None" ]]; then
  echo "No se pudo resolver la tabla de usuarios desde $STACK" >&2
  exit 1
fi

item_1="{\"pk\":{\"S\":\"APP#INDOMITO_HUB\"},\"sk\":{\"S\":\"APP#INDOMITO_HUB#LV1#ADM#LV2#SERVICE_CATALOG\"},\"code\":{\"S\":\"SERVICE_CATALOG\"},\"title\":{\"S\":\"Catálogo de servicios\"},\"category\":{\"S\":\"Administración\"},\"path\":{\"S\":\"/administracion/catalogo-servicios\"},\"icon\":{\"S\":\"icon-[tabler--list-details]\"},\"order\":{\"N\":\"3\"},\"active\":{\"BOOL\":true},\"level\":{\"S\":\"LV2\"},\"parentCode\":{\"S\":\"ADM\"},\"endpoints\":{\"L\":[{\"S\":\"/catalogo:servicios\"},{\"S\":\"/catalogo:servicios/{id}\"}]},\"createdAt\":{\"S\":\"$NOW\"}}"
item_2='{"pk":{"S":"APP#PROFILE#PERMISSIONS"},"sk":{"S":"PFL#ADMIN#APP#INDOMITO_HUB#LV1#ADM#LV2#SERVICE_CATALOG"},"moduleCode":{"S":"SERVICE_CATALOG"},"parentCode":{"S":"ADM"},"allowances":{"L":[{"S":"c"},{"S":"r"},{"S":"u"}]}}'

writes=$(python3 - "$TABLE" "$item_1" "$item_2" <<'PYTHON'
import json
import sys

table = sys.argv[1]
writes = [{"Put": {"TableName": table, "Item": json.loads(item)}} for item in sys.argv[2:]]
writes.append({"Update": {
    "TableName": table,
    "Key": {"pk": {"S": "IAM#REVISION"}, "sk": {"S": "PERMISSIONS"}},
    "UpdateExpression": "ADD #revision :one",
    "ExpressionAttributeNames": {"#revision": "revision"},
    "ExpressionAttributeValues": {":one": {"N": "1"}},
}})
print(json.dumps(writes))
PYTHON
)
aws dynamodb transact-write-items --profile "$PROFILE" --region "$REGION" --transact-items "$writes"

# La lectura activa también pertenece al flujo Crear cotización. Se agrega al
# módulo PROGRAMS sin reemplazar su lista vigente ni conceder escrituras.
PROGRAMS_SK="APP#INDOMITO_HUB#LV1#PRG#LV2#PROGRAMS"
read_endpoint_count() {
  aws dynamodb get-item \
    --table-name "$TABLE" \
    --key "{\"pk\":{\"S\":\"APP#INDOMITO_HUB\"},\"sk\":{\"S\":\"$PROGRAMS_SK\"}}" \
    --consistent-read \
    --projection-expression "endpoints" \
    --profile "$PROFILE" \
    --region "$REGION" \
    --query "length(not_null(Item.endpoints.L[?S=='/catalogo:servicios'], \`[]\`))" \
    --output text
}
endpoint_count="$(read_endpoint_count)"

if [[ "$endpoint_count" == "0" ]]; then
  writes=$(python3 - "$TABLE" "$PROGRAMS_SK" "/catalogo:servicios" <<'PYTHON'
import json
import sys

table = sys.argv[1]
sk, endpoint = sys.argv[2:]
writes = [{"Update": {
    "TableName": table,
    "Key": {"pk": {"S": "APP#INDOMITO_HUB"}, "sk": {"S": sk}},
    "UpdateExpression": "SET endpoints = list_append(if_not_exists(endpoints, :empty), :endpoint)",
    "ConditionExpression": "attribute_exists(pk) AND attribute_exists(sk) AND NOT contains(endpoints, :entry)",
    "ExpressionAttributeValues": {":empty": {"L": []}, ":endpoint": {"L": [{"S": endpoint}]}, ":entry": {"S": endpoint}},
}}]
writes.append({"Update": {
    "TableName": table,
    "Key": {"pk": {"S": "IAM#REVISION"}, "sk": {"S": "PERMISSIONS"}},
    "UpdateExpression": "ADD #revision :one",
    "ExpressionAttributeNames": {"#revision": "revision"},
    "ExpressionAttributeValues": {":one": {"N": "1"}},
}})
print(json.dumps(writes))
PYTHON
)
  cli_error='^[[:space:]]*(aws: \[ERROR\]: )?An error occurred '
  operation='when calling the TransactWriteItems operation( \(reached max retries: [0-9]+\))?: '
  canceled="$cli_error"'\(TransactionCanceledException\) '"$operation"'Transaction cancelled, please refer cancellation reasons for specific reasons '
  duplicate_reasons='\[ConditionalCheckFailed, None\]$'
  if ! write_error=$(AWS_MAX_ATTEMPTS=1 aws dynamodb transact-write-items --profile "$PROFILE" --region "$REGION" --transact-items "$writes" 2>&1); then
    if [[ ! "$write_error" =~ ${canceled}${duplicate_reasons} ]] ||
       ! endpoint_count="$(read_endpoint_count)" || [[ ! "$endpoint_count" =~ ^[1-9][0-9]*$ ]]; then
      printf '%s\n' "$write_error" >&2
      exit 1
    fi
  fi
fi

echo "Módulo SERVICE_CATALOG configurado para ADMIN y lectura agregada a PROGRAMS en $TABLE."
