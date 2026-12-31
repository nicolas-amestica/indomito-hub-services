#!/usr/bin/env bash
set -euo pipefail
export AWS_PAGER=""
PROFILE="${AWS_PROFILE:-}"
AWS_PROFILE_ARGS=()
if [[ -n "$PROFILE" ]]; then AWS_PROFILE_ARGS=(--profile "$PROFILE"); fi
REGION="${AWS_REGION:-us-east-1}"
STACK="indomito-hub-infra-ddb-dev"
TABLE="$(aws cloudformation describe-stacks --stack-name "$STACK" ${AWS_PROFILE_ARGS[@]+"${AWS_PROFILE_ARGS[@]}"} --region "$REGION" --query "Stacks[0].Outputs[?OutputKey=='UsuariosTableName'].OutputValue | [0]" --output text)"
[[ -n "$TABLE" && "$TABLE" != "None" ]] || { echo "No se pudo resolver UsuariosTableName" >&2; exit 1; }
# Permisos del operador: cloudformation:DescribeStacks sobre el stack seleccionado.
# En UsuariosTableName: dynamodb:GetItem para las dos filas y dynamodb:UpdateItem
# para el módulo, el permiso ADMIN y IAM#REVISION / PERMISSIONS, mediante transacciones.
python3 - "$TABLE" "$REGION" ${AWS_PROFILE_ARGS[@]+"${AWS_PROFILE_ARGS[@]}"} <<'PYTHON'
import json
import os
import re
import subprocess
import sys
import time
from datetime import datetime, timezone

table, region, *profile_args = sys.argv[1:]
aws = ["aws", "dynamodb"]
options = [*profile_args, "--region", region]

module_sk = "APP#INDOMITO_HUB#LV1#ADM#LV2#MEET_AGENDA"
module_key = {"pk": {"S": "APP#INDOMITO_HUB"}, "sk": {"S": module_sk}}
admin_key = {"pk": {"S": "APP#PROFILE#PERMISSIONS"}, "sk": {"S": f"PFL#ADMIN#{module_sk}"}}
module = {
    "code": {"S": "MEET_AGENDA"},
    "title": {"S": "Agenda de Videollamadas"},
    "category": {"S": "Administración"},
    "path": {"S": "/agenda/videollamadas"},
    "icon": {"S": "icon-[tabler--video]"},
    "order": {"N": "6"},
    "active": {"BOOL": True},
    "level": {"S": "LV2"},
    "parentCode": {"S": "ADM"},
}
admin = {
    "moduleCode": {"S": "MEET_AGENDA"},
    "parentCode": {"S": "ADM"},
    "allowances": {"L": [{"S": verb} for verb in ("c", "r", "u", "d")]},
}
required_endpoints = [{"S": path} for path in ("/v1/reuniones", "/v1/reuniones/{eventId}")]


def guarded_update(key, current, desired, *, initialize_created_at=False):
    # Compara los atributos funcionales de la lectura. Los demás atributos se conservan.
    names = {"#pk": "pk"}
    values = {}
    conditions = ["attribute_exists(#pk)" if current else "attribute_not_exists(#pk)"]
    assignments = []
    for index, (field, value) in enumerate(desired.items()):
        name = f"#field{index}"
        names[name] = field
        if field in current:
            previous = f":old{index}"
            values[previous] = current[field]
            conditions.append(f"{name} = {previous}")
        else:
            conditions.append(f"attribute_not_exists({name})")
        replacement = f":new{index}"
        values[replacement] = value
        assignments.append(f"{name} = {replacement}")
    if initialize_created_at:
        names["#createdAt"] = "createdAt"
        values[":now"] = {"S": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")}
        assignments.append("#createdAt = if_not_exists(#createdAt, :now)")
    return {"Update": {
        "TableName": table,
        "Key": key,
        "ConditionExpression": " AND ".join(conditions),
        "UpdateExpression": "SET " + ", ".join(assignments),
        "ExpressionAttributeNames": names,
        "ExpressionAttributeValues": values,
    }}


def retryable(error, *, read):
    operation = "TransactGetItems" if read else "TransactWriteItems"
    match = re.fullmatch(
        r"\s*(?:aws: \[ERROR\]: )?An error occurred "
        r"\((TransactionConflictException|TransactionCanceledException)\) "
        rf"when calling the {operation} operation(?: \(reached max retries: [0-9]+\))?: ([^\n]+)",
        error.strip("\n"),
    )
    if not match:
        return False
    if match[1] == "TransactionConflictException":
        return True
    reasons = re.fullmatch(
        r"Transaction cancelled, please refer cancellation reasons for specific reasons \[([^\[\]]+)\]",
        match[2],
    )
    if not reasons:
        return False
    codes = reasons[1].split(", ")
    allowed = {"None", "TransactionConflict"}
    if not read:
        allowed.add("ConditionalCheckFailed")
    return len(codes) == (2 if read else 3) and set(codes) <= allowed and any(code != "None" for code in codes)


def projected_get(key, fields):
    names = {f"#field{index}": field for index, field in enumerate(fields)}
    return {"Get": {
        "TableName": table,
        "Key": key,
        "ProjectionExpression": ", ".join(names),
        "ExpressionAttributeNames": names,
    }}


read_items = [
    projected_get(module_key, ("pk", *module, "endpoints")),
    projected_get(admin_key, ("pk", *admin)),
]
single_attempt_env = {**os.environ, "AWS_MAX_ATTEMPTS": "1"}
for attempt in range(3):
    # TransactGetItems entrega una lectura serializable de las dos filas.
    result = subprocess.run(
        [*aws, "transact-get-items", "--transact-items", json.dumps(read_items), "--output", "json", *options],
        capture_output=True, text=True, env=single_attempt_env,
    )
    if result.returncode != 0:
        if attempt == 2 or not retryable(result.stderr, read=True):
            sys.stderr.write(result.stderr)
            sys.exit(result.returncode)
        time.sleep(attempt + 1)
        continue
    current_module, current_admin = (entry.get("Item", {}) for entry in json.loads(result.stdout)["Responses"])
    endpoints = current_module.get("endpoints", {"L": []}).get("L")
    if not isinstance(endpoints, list):
        sys.exit("MEET_AGENDA tiene un atributo endpoints que no es una lista.")
    missing = [entry for entry in required_endpoints if entry not in endpoints]
    if (not missing and all(current_module.get(key) == value for key, value in module.items())
            and all(current_admin.get(key) == value for key, value in admin.items())):
        print("MEET_AGENDA ya está configurado para ADMIN.")
        break

    writes = [
        guarded_update(module_key, current_module, {**module, "endpoints": {"L": endpoints + missing}},
                       initialize_created_at=True),
        guarded_update(admin_key, current_admin, admin),
        {"Update": {
            "TableName": table,
            "Key": {"pk": {"S": "IAM#REVISION"}, "sk": {"S": "PERMISSIONS"}},
            "UpdateExpression": "ADD #revision :increment",
            "ExpressionAttributeNames": {"#revision": "revision"},
            "ExpressionAttributeValues": {":increment": {"N": "1"}},
        }},
    ]
    write = subprocess.run(
        [*aws, "transact-write-items", "--transact-items", json.dumps(writes), *options],
        capture_output=True, text=True, env=single_attempt_env,
    )
    if write.returncode == 0:
        print("MEET_AGENDA registrado para ADMIN. Requiere refresh de permisos.")
        break
    if attempt == 2 or not retryable(write.stderr, read=False):
        print(f"No se pudo registrar MEET_AGENDA: {write.stderr.strip()}", file=sys.stderr)
        sys.exit(write.returncode)
    time.sleep(attempt + 1)
PYTHON
