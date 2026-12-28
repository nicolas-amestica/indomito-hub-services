# api-identity

Servicio de identidad: login, sesión, IAM (usuarios, perfiles, módulos y permisos) y verificación en dos pasos (TOTP).

## Verificación en dos pasos (TOTP y llaves de acceso)

Hay dos segundos factores, **ambos opcionales e independientes**: una cuenta puede tener uno, los dos o ninguno. Si tiene alguno, el login lo exige tras la clave. Ver más abajo la sección de llaves de acceso.

Compatible con Google Authenticator, Authy, 1Password y cualquier app RFC 6238 (SHA-1, 6 dígitos, 30 s). No usa APIs de Google.

### Flujo de inicio de sesión

| Estado de la cuenta | Respuesta de `POST /auth/login` |
| --- | --- |
| Con TOTP activo | `{ step: "mfa", challengeId }` |
| Sin TOTP y política `required` | `{ step: "mfa-setup", challengeId, otpauthUri, secret }` |
| Sin TOTP y política `optional` | Sesión (`token`, `user`, `permissions`) |

`POST /auth/mfa/verificar` (público) recibe `{ challengeId, code }` o `{ challengeId, recoveryCode }` y entrega la sesión.
En `mfa-setup` activa el TOTP y agrega `recoveryCodes` a la respuesta. El desafío dura 5 minutos, admite 5 intentos y es de un solo uso.

### Autoservicio (requiere sesión; opera siempre sobre la cuenta del token)

| Endpoint | Función |
| --- | --- |
| `GET /auth/cuenta/mfa` | Estado, política y códigos de recuperación restantes |
| `POST /auth/cuenta/mfa/inicio` | Genera un secreto pendiente (10 min) |
| `POST /auth/cuenta/mfa/confirmacion` | `{ code, currentCode? }`. Activa o cambia de dispositivo y entrega códigos nuevos |
| `POST /auth/cuenta/mfa/codigos-recuperacion` | `{ code }`. Regenera los códigos |
| `POST /auth/cuenta/mfa/desactivacion` | `{ password, code }`. Prohibido con política `required` |
| `POST /iam/usuarios/{id}/mfa/reinicio` | Solo perfil `ADMIN`. Quita el MFA a otra cuenta |

### Seguridad

- El secreto TOTP se cifra con AES-256-GCM, ligado al usuario. La clave vive en SSM SecureString `/indomito/{stage}/auth/mfa-encryption-key` (`alias/aws/ssm`, sin KMS propio).
- Los códigos de recuperación se guardan como HMAC-SHA256 con una clave derivada de la anterior.
- Un código TOTP no puede repetirse: se guarda el último paso aceptado con una actualización condicional.
- 5 fallas (clave o código) dentro de una ventana de 15 minutos bloquean la cuenta 10 minutos. Pasada la ventana el contador reinicia: fallos esporádicos de días distintos nunca se acumulan. Un administrador que edita al usuario en IAM también limpia el bloqueo.
- Los logs registran el evento y el `userId`, nunca secretos ni códigos.

### Llaves de acceso (passkeys / WebAuthn)

Huella, rostro o PIN del teléfono o del computador, sin escribir códigos. Se usan **además de la clave**, como segundo factor.

| Endpoint | Función |
| --- | --- |
| `POST /auth/mfa/passkey/opciones` | Público. `{ challengeId }` → opciones para que el navegador firme. No consume intentos |
| `POST /auth/mfa/verificar` | Acepta además `{ challengeId, passkey }` con la aserción del navegador |
| `GET /auth/cuenta/passkeys` | Lista las llaves de la cuenta |
| `POST /auth/cuenta/passkeys/registro/inicio` | `{ password }`. Pide la clave actual y devuelve las opciones de registro |
| `POST /auth/cuenta/passkeys/registro/fin` | `{ registrationId, name, credential }`. Guarda la llave |
| `POST /auth/cuenta/passkeys/eliminacion` | `{ id, password }`. Elimina una llave |

- `POST /auth/login` informa `methods: ["passkey", "totp"]` según lo que tenga la cuenta. La sesión y `/auth/permisos` incluyen `security: { totp, passkeys }`, que usa la app para mostrar el aviso cuando no hay ningún factor.
- Las llaves se guardan como ítems `PASSKEYS#<userId>` / `CRED#<id>` con **solo la clave pública**: no hay secreto que proteger ni clave de cifrado asociada. El contador `passkeyCount` del usuario evita consultarlas en cada login.
- Cada llave queda atada al dominio del sitio (`PASSKEY_RP_ID`): una llave de dev no sirve en producción. Una firma hecha para otro origen se rechaza. Si el contador de la llave retrocede (posible clon) se rechaza y se registra.
- Exigen verificación de usuario (huella, rostro o PIN) y la clave actual al agregar o eliminar una llave.
- Las llaves rechazadas cuentan para el bloqueo de la cuenta, igual que un código TOTP erróneo.
- Una cuenta que usa solo llaves **no depende de la clave `mfa-encryption-key`** de SSM.
- El reinicio administrativo (`/iam/usuarios/{id}/mfa/reinicio`) elimina también las llaves de la cuenta.
- Una cuenta con solo llaves **no tiene códigos de recuperación** (se generan con el TOTP). Se recomienda registrar una segunda llave o activar también el TOTP.

### Limpieza de registros

- Desafíos de inicio de sesión (`AUTH_CHALLENGE#`) y contadores por IP (`AUTH_RATE#`): llevan `expiresAt` y la tabla tiene TTL, así que DynamoDB los elimina solos. Los desafíos además se borran al usarse.
- El estado en el ítem del usuario (`failedLogins`, `failedLoginsAt`, `lockedUntil`, secreto TOTP pendiente) no puede llevar TTL, porque DynamoDB borraría la cuenta. Se limpia así: un ingreso correcto lo borra todo, y cada inicio de sesión, verificación o consulta de estado poda lo ya vencido. El borrado es condicional al valor leído, por lo que nunca pisa un bloqueo nuevo.
- Un secreto pendiente de un cambio de dispositivo se elimina sin tocar el factor activo ni sus códigos de recuperación.

### Operación

1. Crear la clave (una vez por stage, no sobrescribe): `scripts/configure-mfa-key.sh dev pa-dev`.
2. Perder o reemplazar la clave invalida todos los TOTP enrolados. Respaldar con el mismo cuidado que `jwt-secret`.
3. Política: constante `MFA_POLICY` en `serverless.ts` (`optional` o `required`). Pasar a `required` solo con la clave creada y los operadores ya enrolados.
4. Si un administrador pierde el teléfono y los códigos de recuperación, otro `ADMIN` puede reiniciar su MFA. Si no existe otro `ADMIN`, eliminar el atributo `mfa` del ítem `USER#<id>/IDENTITY` en DynamoDB con acceso AWS.

### Pruebas

```bash
cd services/api-identity && go test ./... -race
# Flujos reales contra DynamoDB Local:
docker run -d --rm -p 127.0.0.1:18000:8000 amazon/dynamodb-local -jar DynamoDBLocal.jar -inMemory
MFA_DYNAMODB_LOCAL_ENDPOINT=http://127.0.0.1:18000 go test ./... -race -run 'MFAIntegration|PasskeyIntegration'
# Servidor HTTP real para pruebas de punta a punta con un navegador (autenticador virtual de Chrome):
MFA_DYNAMODB_LOCAL_ENDPOINT=http://127.0.0.1:18000 E2E_ORIGIN=http://localhost:4397 go test -count=1 -tags e2e -run TestE2EServer ./functions
```
