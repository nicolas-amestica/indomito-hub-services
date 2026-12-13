#!/usr/bin/env bash
set -euo pipefail

STAGE=${1:-dev}
PROFILE=${2:-pa-dev}
REGION=${3:-us-east-1}
if [[ $# -ge 4 ]]; then
  ACCESS_PROFILE=$4
elif [[ "$STAGE" == "prd" ]]; then
  ACCESS_PROFILE=ADM
else
  ACCESS_PROFILE=ADMIN
fi
STACK="indomito-hub-infra-ddb-${STAGE}"
TABLE=${IAM_TABLE_NAME:-$(aws cloudformation describe-stacks --stack-name "$STACK" --profile "$PROFILE" --region "$REGION" --query "Stacks[0].Outputs[?OutputKey=='UsuariosTableName'].OutputValue | [0]" --output text --no-cli-pager)}
NOW=$(date -u +%Y-%m-%dT%H:%M:%SZ)

if [[ -z "$TABLE" || "$TABLE" == "None" ]]; then
  echo "Error: no se pudo resolver UsuariosTableName desde $STACK." >&2
  exit 1
fi

aws_args=(--profile "$PROFILE" --region "$REGION" --no-cli-pager)
module_key='{"pk":{"S":"APP#INDOMITO_HUB"},"sk":{"S":"APP#INDOMITO_HUB#LV1#PRG#LV2#CONTRACT_MANAGEMENT"}}'
permission_key=$(jq -cn --arg profile "$ACCESS_PROFILE" '{pk:{S:"APP#PROFILE#PERMISSIONS"},sk:{S:("PFL#"+$profile+"#APP#INDOMITO_HUB#LV1#PRG#LV2#CONTRACT_MANAGEMENT")}}')
parent_key='{"pk":{"S":"APP#INDOMITO_HUB"},"sk":{"S":"APP#INDOMITO_HUB#LV1#PRG"}}'

parent=$(aws dynamodb get-item "${aws_args[@]}" --table-name "$TABLE" --consistent-read --key "$parent_key" --output json)
if [[ $(jq -r '.Item.active.BOOL // false' <<<"$parent") != true ]]; then
  echo "Error: el módulo LV1 PRG no existe o no está activo." >&2
  exit 1
fi

profile_key=$(jq -cn --arg profile "$ACCESS_PROFILE" '{pk:{S:"PROFILES"},sk:{S:("PROFILE#"+$profile)}}')
profile=$(aws dynamodb get-item "${aws_args[@]}" --table-name "$TABLE" --consistent-read \
  --key "$profile_key" --output json)
if [[ $(jq -r '.Item.active.BOOL // false' <<<"$profile") != true ]]; then
  echo "Error: el perfil $ACCESS_PROFILE no existe o no está activo." >&2
  exit 1
fi

existing=$(aws dynamodb get-item "${aws_args[@]}" --table-name "$TABLE" --consistent-read --key "$module_key" --output json)
created_at=$(jq -r --arg now "$NOW" '.Item.createdAt.S // $now' <<<"$existing")

module_item=$(jq -cn --arg createdAt "$created_at" '{
  pk:{S:"APP#INDOMITO_HUB"},
  sk:{S:"APP#INDOMITO_HUB#LV1#PRG#LV2#CONTRACT_MANAGEMENT"},
  code:{S:"CONTRACT_MANAGEMENT"},
  title:{S:"Gestión de contrato"},
  category:{S:"Programas"},
  path:{S:"/gestion-contrato"},
  icon:{S:"icon-[tabler--file-settings]"},
  order:{N:"40"},
  active:{BOOL:true},
  level:{S:"LV2"},
  parentCode:{S:"PRG"},
  endpoints:{L:[{S:"/plantillas-contrato"}]},
  tooltip:{S:"Gestionar plantillas y revisiones de contratos"},
  isDeprecated:{BOOL:false},
  createdAt:{S:$createdAt}
}')

aws dynamodb put-item "${aws_args[@]}" --table-name "$TABLE" --item "$module_item" \
  --condition-expression 'attribute_not_exists(pk) OR #code = :code' \
  --expression-attribute-names '{"#code":"code"}' \
  --expression-attribute-values '{":code":{"S":"CONTRACT_MANAGEMENT"}}'

permission_item=$(jq -cn --arg profile "$ACCESS_PROFILE" '{
  pk:{S:"APP#PROFILE#PERMISSIONS"},
  sk:{S:("PFL#"+$profile+"#APP#INDOMITO_HUB#LV1#PRG#LV2#CONTRACT_MANAGEMENT")},
  moduleCode:{S:"CONTRACT_MANAGEMENT"},
  parentCode:{S:"PRG"},
  allowances:{L:[{S:"c"},{S:"r"},{S:"u"},{S:"d"}]}
}')
aws dynamodb put-item "${aws_args[@]}" --table-name "$TABLE" --item "$permission_item" \
  --condition-expression 'attribute_not_exists(pk) OR moduleCode = :moduleCode' \
  --expression-attribute-values '{":moduleCode":{"S":"CONTRACT_MANAGEMENT"}}'

# Verifica el resultado por claves conocidas. No enumera perfiles ni usa Scan.
aws dynamodb get-item "${aws_args[@]}" --table-name "$TABLE" --consistent-read --key "$module_key" --output json >/dev/null
aws dynamodb get-item "${aws_args[@]}" --table-name "$TABLE" --consistent-read --key "$permission_key" --output json >/dev/null

echo "CONTRACT_MANAGEMENT registrado idempotentemente para $ACCESS_PROFILE en $STAGE; renueva permisos o inicia sesión nuevamente."
