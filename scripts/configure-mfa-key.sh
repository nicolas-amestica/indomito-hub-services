#!/usr/bin/env bash
# Crea la clave AES-256 que cifra los secretos TOTP de api-identity.
#
# Uso: scripts/configure-mfa-key.sh <stage> <perfil-aws>   (por ejemplo: dev pa-dev)
#
# - Guarda 32 bytes aleatorios en base64 como SecureString con la clave administrada por AWS (alias/aws/ssm).
#   No se indica KeyId: el proyecto prohíbe claves KMS propias.
# - NUNCA sobrescribe una clave existente. Reemplazarla invalida todos los TOTP ya enrolados.
set -euo pipefail
STAGE="${1:?Indica el stage: dev o prd}"
PROFILE="${2:?Indica el perfil AWS: pa-dev o pa-prd}"
REGION="${AWS_REGION:-us-east-1}"
NAME="/indomito/${STAGE}/auth/mfa-encryption-key"
case "$STAGE:$PROFILE" in
  dev:pa-dev | prd:pa-prd) ;;
  *) echo "Error: el stage $STAGE no corresponde al perfil $PROFILE." >&2; exit 1 ;;
esac
if aws ssm get-parameter --name "$NAME" --profile "$PROFILE" --region "$REGION" --no-cli-pager >/dev/null 2>&1; then
  echo "La clave $NAME ya existe en $STAGE; no se modifica." >&2
  exit 0
fi
KEY="$(openssl rand -base64 32)"
aws ssm put-parameter --name "$NAME" --type SecureString --value "$KEY" \
  --description "Clave AES-256 (base64) que cifra los secretos TOTP de api-identity" \
  --profile "$PROFILE" --region "$REGION" --no-cli-pager >/dev/null
echo "Clave MFA creada en $NAME ($STAGE, $REGION)."
