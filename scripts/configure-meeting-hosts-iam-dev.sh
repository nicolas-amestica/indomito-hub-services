#!/usr/bin/env bash
set -euo pipefail
export AWS_PAGER=""
PROFILE="pa-dev"
REGION="us-east-1"
STACK="indomito-hub-infra-ddb-dev"
MODULE_SK="APP#INDOMITO_HUB#LV1#ADM#LV2#CONFIGURATION"
ENDPOINT="/configuracion/anfitriones"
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
read_endpoint_count() {
  aws dynamodb get-item \
    --table-name "$TABLE" \
    --key "{\"pk\":{\"S\":\"APP#INDOMITO_HUB\"},\"sk\":{\"S\":\"$MODULE_SK\"}}" \
    --consistent-read \
    --projection-expression "endpoints" \
    --profile "$PROFILE" \
    --region "$REGION" \
    --query "length(not_null(Item.endpoints.L[?S=='$ENDPOINT'], \`[]\`))" \
    --output text
}
endpoint_count="$(read_endpoint_count)"
if [[ ! "$endpoint_count" =~ ^[0-9]+$ ]]; then
  printf 'No se pudieron leer los endpoints de CONFIGURATION: %s\n' "$endpoint_count" >&2
  exit 1
fi
# El authorizer compara con methodArn.includes(endpoint): una sola entrada cubre
# el listado, las opciones (:opciones) y las operaciones por id de anfitriones.
# Los allowances de ADMIN sobre CONFIGURATION (c,r,u,d) ya existen y no se tocan.
if [[ "$endpoint_count" == "0" ]]; then
  writes=$(python3 - "$TABLE" "$MODULE_SK" "$ENDPOINT" <<'PYTHON'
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
  conflict="$cli_error"'\(TransactionConflictException\) '"$operation"$'[^\n]+$'
  canceled="$cli_error"'\(TransactionCanceledException\) '"$operation"'Transaction cancelled, please refer cancellation reasons for specific reasons '
  conflict_reasons='\[(TransactionConflict, (None|TransactionConflict)|None, TransactionConflict)\]$'
  duplicate_reasons='\[ConditionalCheckFailed, (None|TransactionConflict)\]$'
  mixed_reasons='\[ConditionalCheckFailed, TransactionConflict\]$'

  for attempt in 1 2 3; do
    if write_error=$(AWS_MAX_ATTEMPTS=1 aws dynamodb transact-write-items --profile "$PROFILE" --region "$REGION" --transact-items "$writes" 2>&1); then
      break
    else
      status=$?
    fi

    # Los motivos se informan en el orden módulo, revisión.
    if [[ "$write_error" =~ ${canceled}${duplicate_reasons} ]]; then
      endpoint_count="$(read_endpoint_count)"
      if [[ "$endpoint_count" =~ ^[1-9][0-9]*$ ]]; then
        break
      fi
    fi

    if (( attempt < 3 )) && [[ "$write_error" =~ $conflict ||
        "$write_error" =~ ${canceled}${conflict_reasons} ||
        "$write_error" =~ ${canceled}${mixed_reasons} ]]; then
      sleep "$attempt"
      continue
    fi

    printf '%s\n' "$write_error" >&2
    exit "$status"
  done
  echo "Anfitriones agregado al módulo CONFIGURATION en $TABLE."
else
  echo "El endpoint $ENDPOINT ya está registrado en CONFIGURATION en $TABLE."
fi
echo "Cierra sesión y vuelve a ingresar para emitir un token con el endpoint actualizado."
