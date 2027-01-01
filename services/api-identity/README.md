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

### Contrato de renovación para Hub (IH-18)

Identity reconoce este contrato únicamente con `IDENTITY_REFRESH_ENABLED=true`. Para optar por la renovación, Hub envía `X-Identity-Refresh: 1` en el inicio y la verificación final del ingreso, incluyendo el inicio de una ceremonia passkey sin contraseña. El navegador debe enviar credenciales. El origen HTTPS debe coincidir exactamente con una entrada de `PASSKEY_ORIGINS`. El desafío de MFA sigue sin entregar sesión mientras haya un factor pendiente.

| Operación | Solicitud | Respuesta |
| --- | --- | --- |
| Ingreso completo con renovación | Flujo de ingreso existente con el encabezado de opt-in | `200` con el mismo `data` de Identity más `data.csrfToken`, `Set-Cookie` y `Cache-Control: no-store` |
| Alta TOTP confirmada con apertura de refresh fallida | Verificación final del alta con opt-in | `200` con `data.step: "mfa-enrolled"`, `data.recoveryCodes` y `Cache-Control: no-store`. Hub debe mostrar los códigos y solicitar un nuevo ingreso. La respuesta no incluye JWT, CSRF ni cookie. |
| Renovar | `POST /auth/sesion/renovacion`, cookie vigente y `X-CSRF-Token` con el valor de la última respuesta | `200` con un JWT, los datos de sesión habituales y un par cookie/CSRF nuevo |
| Revocar | `POST /auth/sesion/revocacion`, con la misma autenticación de la renovación | `204` sin cuerpo y con borrado de la cookie |

`401 REFRESH_INVALID` indica que la sesión debe iniciarse de nuevo. `403 REFRESH_FORBIDDEN` indica que la solicitud incumple el control de origen o CSRF. `503 REFRESH_UNAVAILABLE` indica que Identity no pudo completar la operación. Las respuestas de renovación y revocación usan `Cache-Control: no-store`. La reutilización de un par consumido y auténtico devuelve `401` y revoca toda su familia de refresh. La respuesta de rechazo no incluye una cookie sucesora. Las demás familias conservan su sesión. Hub debe serializar la renovación y el cierre de sesión, y conservar el CSRF que corresponde a la cookie vigente. Ante un conflicto de escritura, Identity vuelve a leer con consistencia fuerte el marcador del par presentado durante un intervalo breve. Si confirma el consumo y el CSRF coincide, elimina la familia y devuelve `401`. Ante un conflicto en ese borrado, vuelve a leer la sesión con consistencia fuerte y reintenta hasta tres veces si la misma familia sigue vigente. Si el conflicto persiste, devuelve `503`. Si no encuentra el marcador en el intervalo de reconciliación, devuelve `503` y conserva la sesión.

La cookie `__Secure-identity-refresh` es host-only y usa `Secure`, `HttpOnly`, `SameSite=None` y `Path=/auth/sesion`. Tiene un máximo absoluto de 24 horas desde el ingreso. La tabla de usuarios guarda hashes de las credenciales de renovación y marcadores de pares consumidos con el mismo TTL `expiresAt`. La operación que crea o rota la sesión comprueba en su transacción el estado de la cuenta, el perfil y, cuando corresponde, la llave usada durante el ingreso. Identity lee todas las páginas de permisos y módulos con consistencia fuerte. La transacción comprueba las filas relevantes al perfil y la revisión de permisos, que los escritores de Identity y los scripts IAM incrementan en la misma transacción que modifica el catálogo. Si las comprobaciones superan las 100 operaciones, una revisión positiva permite cubrir las filas canónicas. Las filas legacy conservan sus condiciones individuales. Si falta una revisión válida o las condiciones restantes todavía exceden el límite, el ingreso con renovación y la renovación responden `503 REFRESH_UNAVAILABLE` con `Cache-Control: no-store`, sin cookie ni token. Todo escritor del catálogo canónico debe mantener la revisión en la misma transacción que la escritura, incluidas las inserciones que desplazan datos legacy. Identity prepara la respuesta antes del commit y, tras confirmarlo, devuelve la cookie y el CSRF sucesores sin más lecturas. Si falla una lectura previa o una condición de la transacción, esa operación no consume el par vigente. La revocación elimina la sesión de renovación. Los JWT ya emitidos conservan su vencimiento de 8 horas y su validación actual por el Authorizer.

#### Confirmación de cada generación

Para usar este contrato, Hub envía `X-Identity-Refresh: 2` en los mismos pasos de ingreso descritos arriba. Los clientes que envían `1` y las sesiones persistidas sin estado conservan el contrato anterior. La selección del contrato se conserva en la sesión durante cada renovación. Sin opt-in se usa el ingreso habitual sin cookie de renovación.

| Operación | Solicitud | Respuesta |
| --- | --- | --- |
| Emitir una generación | Completar el ingreso con opt-in `2`, o renovar una generación activa | `200` con la respuesta habitual, `Set-Cookie`, `data.csrfToken` y `data.refreshConfirmBy` (segundos Unix) |
| Confirmar | `POST /auth/sesion/confirmacion` con credenciales de navegador, el origen HTTPS permitido y `X-CSRF-Token` de la generación emitida. Cuerpo vacío. | `204` con `Cache-Control: no-store`, cuerpo vacío y sin `Set-Cookie` |
| Revocar | La misma solicitud de revocación del contrato anterior | `204` con borrado de la cookie cuando el par vigente es válido, también para una generación pendiente cuyo plazo de confirmación terminó y cuya vigencia absoluta continúa |

Identity emite cada generación en estado `PENDING` con dos minutos para confirmar, acotados por la vigencia absoluta de la sesión. La confirmación cambia el par vigente a `ACTIVE` de forma atómica. Reintentar la confirmación después de perder el `204` devuelve el mismo resultado mientras el par siga activo y vigente. Una confirmación tardía de una generación ya rotada obtiene `401` sin revocar al sucesor. Las solicitudes de renovación con el par vigente pendiente o vencido reciben `401`. La rotación sigue consumiendo el par anterior y conserva la regla de revocación de la familia si se reutiliza un par consumido en renovación o revocación.

Hub debe confirmar tras recibir el cuerpo de un ingreso o renovación antes de usar ese par para renovar. Si llegaron las cabeceras y se perdió el cuerpo, el navegador puede tener la nueva cookie sin su CSRF correspondiente. Hub debe solicitar un nuevo ingreso si carece del par correspondiente o recibe `401` al confirmar. Si conserva el par y solo perdió la respuesta de confirmación, puede repetir esa operación. La confirmación controla la vigencia de la renovación. El JWT de acceso se sigue emitiendo en la respuesta habitual de ingreso o renovación.

La activación requiere autorización del operador para registrar en HTTP API v2 las rutas correspondientes al contrato habilitado, habilitar la configuración de Identity y permitir CORS con credenciales solo para el origen del Hub y los encabezados `X-Identity-Refresh` y `X-CSRF-Token`. Gateway debe transportar `cookies` del evento v2. La entrega de Hub debe verificar en navegador el transporte de la cookie con el dominio efectivo de la API.

Con DynamoDB Local disponible:

```sh
MFA_DYNAMODB_LOCAL_ENDPOINT=http://127.0.0.1:18000 go test -race ./services/api-identity/functions
go test -race ./services/api-payment/...
```

La configuración de Services concede `dynamodb:ConditionCheckItem` sobre `UsuariosTableArn` a login, verificación MFA y guardado de usuarios mediante POST, PUT y PATCH. La verificación MFA también finaliza passkey. La futura función de renovación necesita el mismo permiso sobre esa tabla al registrarse.

Desde la raíz, con las dependencias Node instaladas, esta comprobación ejecuta el generador de Serverless localmente y sigue la referencia al rol de cada función. Valida el ARN exacto de Usuarios y la ausencia del permiso en el rol compartido y en los demás roles, para ambos ambientes.

```sh
for stage in dev prd; do
  STAGE="$stage" node --import tsx - <<'JS' || exit 1
const assert = require("node:assert/strict");
const config = require("./services/api-identity/serverless.ts");
const action = "dynamodb:ConditionCheckItem";
const table = '${cf:indomito-hub-infra-ddb-' + process.env.STAGE + '.UsuariosTableArn}';
const expectedRoutes = new Map([
  ["fn-login-v1", ["POST", "/auth/login"]],
  ["fn-verificar-mfa-v1", ["POST", "/auth/mfa/verificar"]],
  ["fn-guardar-usuario-v1", ["POST", "/iam/usuarios"]],
  ["fn-actualizar-usuario-v1", ["PUT", "/iam/usuarios/{id}"]],
  ["fn-cambiar-estado-usuario-v1", ["PATCH", "/iam/usuarios/{id}"]],
]);
const conditionChecks = (statements) => statements.filter(
  ({ Action }) => [Action].flat().includes(action),
);
assert.deepEqual(conditionChecks(config.provider.iam?.role?.statements ?? []), []);
for (const [name, [method, path]] of expectedRoutes) {
  const { role, events } = config.functions[name];
  assert.equal(config.resources.Resources[role].Type, "AWS::IAM::Role");
  assert.equal(events.length, 1);
  const { httpApi } = events[0];
  assert.equal(httpApi.method, method);
  assert.equal(httpApi.path, path);
  assert.equal(httpApi.authorizer?.type, path.startsWith("/iam/") ? "request" : undefined);
}
const conditionCheckRoles = [...expectedRoutes.keys()].map((name) => config.functions[name].role);
assert.equal(new Set(conditionCheckRoles).size, expectedRoutes.size);
for (const [name, { role, events }] of Object.entries(config.functions)) {
  assert.equal(conditionCheckRoles.includes(role), expectedRoutes.has(name), name);
  assert.ok(events.every(({ httpApi }) => !httpApi?.path.startsWith("/auth/sesion/")), name);
}
for (const [role, resource] of Object.entries(config.resources.Resources)) {
  if (resource.Type !== "AWS::IAM::Role") continue;
  const statements = resource.Properties.Policies.flatMap(
    ({ PolicyDocument }) => PolicyDocument.Statement,
  );
  assert.deepEqual(conditionChecks(statements), conditionCheckRoles.includes(role)
    ? [{ Effect: "Allow", Action: [action], Resource: table }]
    : [], role);
}
console.log(`OK Identity ${process.env.STAGE} · IAM por función y rutas HTTP`);
JS
done
```

Los scripts de Services para Analítica, contratos, gestión de contrato, factura electrónica, Inbox, agenda de videollamadas, anfitriones, acceso maestro y catálogo IAM incrementan `IAM#REVISION / PERMISSIONS` en la misma transacción que sus escrituras en Usuarios. La revisión es un contador de cambios y puede avanzar con una reejecución que vuelva a escribir los mismos permisos. El script de agenda consulta el módulo y el permiso de ADMIN en una sola lectura transaccional. Si coinciden los campos funcionales, el permiso y los endpoints requeridos, termina sin escribir. Si hay cambios, conserva los endpoints adicionales y condiciona la escritura y el incremento de la revisión al estado funcional que leyó. Los scripts de formularios de contrato y del catálogo de cotización escriben en Catalogos.

`DELETE /iam/perfiles/{codigo}` elimina las filas del perfil canónico y legacy y actualiza la revisión IAM en una sola transacción. Lee la revisión antes de consultar las asignaciones. El guardado de usuarios comprueba la existencia del perfil canónico o legacy, incrementa la misma revisión y guarda la identidad, los accesos y las proyecciones en una transacción. Si el perfil ya fue eliminado, devuelve `400 VALIDATION_ERROR` y conserva el estado previo. Devuelve `200` con `{"data":{"deleted":true}}` al completar el borrado y conserva `409 PROFILE_HAS_USERS` cuando hay usuarios asignados. Un fallo de lectura o escritura, un conflicto de revisión o un perfil con más de 99 filas entre ambos modelos devuelve `500 INTERNAL_ERROR` sin un borrado parcial.

La prueba `TestRefreshIntegrationWithPaymentIAMScript` requiere AWS CLI y un DynamoDB Local en `http://127.0.0.1:<puerto>`. Simula el descubrimiento de la tabla y usa la CLI con credenciales ficticias para ejecutar las transacciones reales. Fuerza la carrera del alta del endpoint y comprueba que se completan los permisos de ADMIN, que el endpoint aparece una sola vez y que la revisión sube una vez por cada mutación confirmada. La prueba del handler de Identity comprueba que la renovación basada en la revisión anterior devuelve `503` y permite reintentar con el mismo par.

Antes de activar, coordinar la migración o retiro de estos escritores directos de Infrastructure:

- `scripts/register-agent-management-iam.sh`
- `scripts/register-meet-iam-dev.sh`
- `scripts/register-meeting-hosts-iam-dev.sh`

El mismo requisito transaccional se aplica a cualquier seed, migración o escritura manual que modifique permisos o módulos en Usuarios.


Serverless mantiene estas rutas fuera del Gateway compartido. Las pruebas locales verifican el handler y el formato de eventos HTTP API v2 mediante un adaptador de prueba. La activación queda pendiente de verificar en conjunto el preflight con credenciales, el transporte de cookies en el Gateway compartido y los roles por función para las transacciones.

Desde la raíz del repositorio, `go test ./services/api-identity/functions -run 'TestRefreshHTTP|TestIAMScriptCancellation' -count=1` verifica el contrato HTTP local y las respuestas de cancelación de AWS CLI v1 y v2 con un doble que no se conecta a AWS.
