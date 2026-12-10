# Design Document: modalidad de pago grupal

## Overview

## Decisiones obligatorias

- `paymentMode` admite `INDIVIDUAL` y `GROUP`.
- La ausencia de `paymentMode` equivale a `INDIVIDUAL` en todos los límites de lectura y dominio.
- La rama individual permanece intacta; la lógica grupal se agrega como una rama explícita.
- `GROUP` tiene una cuenta única por contrato y cuotas cuya suma CLP es exacta.
- El lookup grupal usa el ULID completo del contrato más el código de acceso de gira existente.
- El alcance de pago público grupal se limita a la primera cuota completa.
- El contrato grupal usa una variante de PDF.
- El comprobante y la boleta identifican colegio, curso y temporada.

## Architecture

### Fronteras de dominio

El contrato aprobado es la fuente de la modalidad y de la identidad documental colectiva. La normalización de compatibilidad ocurre al entrar al dominio:

```text
normalizePaymentMode(undefined)    -> INDIVIDUAL
normalizePaymentMode(INDIVIDUAL)   -> INDIVIDUAL
normalizePaymentMode(GROUP)        -> GROUP
normalizePaymentMode(other)        -> error
```

La aprobación congela `paymentMode`, colegio, curso, temporada, total contractual, calendario y referencia al código de gira. No se infiere `GROUP` por cantidad de pasajeros, curso, colegio ni forma de ingreso.

La puesta en marcha despacha por modalidad:

- `INDIVIDUAL`: invoca el comportamiento existente sin cambiar cálculos, claves ni contratos HTTP vigentes.
- `GROUP`: crea idempotentemente una sola cuenta vinculada al contrato y a la gira. No genera cuentas de participantes.

## Data Models

### Modelo grupal

La cuenta grupal conserva como mínimo referencias a `contractId`, `tripId`, versión contractual aprobada, modalidad, moneda CLP, identidad documental colectiva y total aprobado. Las cuotas tienen orden estable, vencimiento, monto entero y estado.

Invariantes:

```text
numberOfGroupAccounts(contractId) = 1
account.total = approvedContract.total
sum(account.installments.amount) = account.total
installment.amount >= 0
```

El algoritmo de reparto usa división entera y asigna el resto CLP de forma determinista según el orden estable de cuotas. La implementación debe reutilizar una función pura probada; no redondea cada cuota hacia arriba ni corrige el total desde el frontend.

La publicación aplica condición sobre contrato, versión y ausencia de cuenta grupal. El replay del mismo comando devuelve el resultado persistido; una entrada diferente con el mismo comando se rechaza. Los eventos y comandos continúan separados de las proyecciones mutables.

## Accesos DynamoDB

El diseño debe integrarse con las claves vigentes de contratos, giras, códigos, cuentas, intentos, comprobantes y solicitudes tributarias. Antes de implementar se documentarán las claves exactas reutilizadas. La solución exige estos patrones, todos por `GetItem`, `Query` o escritura transaccional:

| Patrón | Resultado |
| --- | --- |
| Contrato por ULID completo | Instantánea aprobada, modalidad, gira e identidad colectiva |
| Código de acceso vigente por HMAC | Gira y estado/revocación existentes |
| Relación determinista contrato → cuenta grupal | Única cuenta pública del contrato |
| Cuenta por ID | Cuotas ordenadas y primera cuota pendiente |
| Comando/intento por ID | Replay idempotente y bloqueo concurrente |
| Comprobante/solicitud tributaria por ID | Documento y estado independientes |

No se agrega `Scan`. Si las relaciones actuales no permiten comprobar en lecturas directas que contrato y código pertenecen a la misma gira, se crea una relación determinista en la transacción de aprobación o publicación. No se busca por prefijo parcial del ULID.

## Components and Interfaces

### Contratos HTTP

Los nombres definitivos se incorporarán al OpenAPI autoritativo durante la implementación. El contrato funcional separa ambos recorridos:

- El lookup individual vigente no cambia.
- El lookup grupal recibe JSON con `contractId` y el código de acceso existente. `contractId` debe ser un ULID completo válido.
- La respuesta pública de error es genérica para formato válido pero combinación inexistente, cruzada, revocada, inactiva o no grupal.
- La respuesta exitosa no devuelve nómina, RUT, nombres de pasajeros ni el código.
- El checkout grupal no recibe monto, identidad del comprobante/boleta ni un ID arbitrario de cuota. El backend deriva la primera cuota pendiente completa desde la cuenta autorizada.

El authorizer emite y valida una sesión pública distinta del JWT administrativo, acotada a la cuenta grupal, modalidad y operaciones públicas necesarias. Una sesión grupal no amplía permisos a cuentas individuales ni a administración.

## Pago e idempotencia

El flujo grupal reutiliza los componentes existentes de reserva, checkout Khipu, reCAPTCHA, notificación autenticada, consulta autoritativa, reconciliación durable y deduplicación. La única selección válida en este alcance es la primera cuota pendiente de la cuenta grupal.

La reserva congela cuenta, cuota, monto y versión. Una condición transaccional evita dos reservas compatibles. La confirmación registra una sola vez el monto auténtico, actualiza la cuota solo conforme a las reglas de pago completo y crea en la misma frontera transaccional los trabajos documentales vigentes. Redirección, cancelación o timeout no acreditan dinero.

## PDF grupal

El renderer contractual selecciona una variante por modalidad normalizada:

- `INDIVIDUAL`: renderer y contenido vigentes.
- `GROUP`: texto explícito de cuenta única, calendario exacto, ULID completo del contrato y código vigente de la gira como credenciales de acceso.

Los datos se toman de la misma instantánea que se aprueba. El PDF se genera antes de publicar la aprobación siguiendo las garantías actuales de huella, clave S3 inmutable y recuperación ante respuesta perdida. No se regeneran documentos históricos.

## Comprobante y solicitud de boleta

El evento de pago grupal aporta una identidad documental inmutable:

```json
{
  "recipientType": "GROUP",
  "school": "<colegio contractual>",
  "course": "<curso contractual>",
  "season": "<temporada contractual>"
}
```

Los nombres JSON definitivos deben seguir las convenciones existentes, pero el significado no cambia. El trabajador de comprobantes usa una variante grupal dentro del renderer común verificable. La solicitud de boleta toma el mismo snapshot; el navegador no puede reemplazarlo. Comprobante, solicitud tributaria y boleta registrada conservan IDs y estados separados.

## Cambios por repositorio

### services

- Agregar y normalizar `paymentMode` en contrato, aprobación y lecturas compatibles.
- Mantener sin cambios la rama individual y agregar dominio puro para cuenta/cuotas grupales.
- Persistir relación de cuenta única y publicar de forma idempotente.
- Implementar lookup grupal, sesión solicitada al authorizer y checkout de primera cuota completa.
- Agregar variante de PDF contractual y snapshot colectivo para comprobante/boleta.
- Actualizar fragmentos OpenAPI y pruebas Go.

### app-ngx-hub

- Permitir elegir `INDIVIDUAL` o `GROUP` antes de aprobar, con `INDIVIDUAL` como interpretación compatible.
- Mostrar modalidad y, para `GROUP`, cuenta única, cuotas exactas e identidad colegio/curso/temporada.
- No mezclar acciones grupales con cuentas individuales.

### app-ngx-pay

- Agregar entrada grupal con ULID completo de contrato y código de gira.
- Mostrar la cuenta grupal sin nómina y ofrecer solo la primera cuota completa.
- Conservar el recorrido individual existente sin cambios.
- Validar temas claro/oscuro y 320 px, 390 px, tablet y escritorio.

### authorizer

- Emitir/validar alcance público grupal limitado a la cuenta resuelta y rutas necesarias.
- Conservar aislamiento respecto de JWT administrativos y sesiones individuales.

### infrastructure

- Ajustar únicamente permisos y configuración requeridos por relaciones deterministas, documentos y workers existentes.
- No agregar WAF, claves KMS administradas por el proyecto, Secrets Manager ni accesos `Scan`.

### orchestrator

- Publicar los contratos de integración compartidos y actualizar documentación canónica cuando el contrato HTTP quede implementado.

## Despliegue

El orden minimiza incompatibilidades y mantiene el default individual:

1. Validar localmente dominio, persistencia, API, documentos, authorizer y ambos frontends.
2. Desplegar cambios de infraestructura compatibles y SSM solo si fueran necesarios, en `dev`, perfil `pa-dev`, región `us-east-1`.
3. Desplegar `authorizer`; si cambia su contrato con el Gateway, respetar `authorizer` → `infrastructure/api-gateway` → `services`.
4. Desplegar `services` con lectura compatible de ausencia como `INDIVIDUAL` antes de exponer formularios que escriban `GROUP`.
5. Desplegar `app-ngx-hub` y luego `app-ngx-pay` como artefactos independientes.
6. Ejecutar smoke tests en `dev` con contrato individual histórico, individual explícito y grupal.
7. Habilitar `prd` solo con aceptación documentada, respaldo operativo y el mismo orden. No migrar contratos históricos.

El rollback de frontends no invalida contratos individuales. Si se deshabilita la UI grupal, backend debe seguir leyendo de forma segura los contratos `GROUP` ya creados; no se convierten a individual ni se eliminan cuentas o eventos.

## Correctness Properties

### Property 1: Compatibilidad individual

**Validates: Requirements 1.2, 2.1, 2.2**

La modalidad ausente es observacionalmente equivalente a `INDIVIDUAL`.

### Property 2: Unicidad grupal

**Validates: Requirements 3.1, 3.5**

Cada contrato `GROUP` tiene como máximo una cuenta grupal.

### Property 3: Exactitud monetaria

**Validates: Requirements 3.2, 3.3, 3.4**

La suma de cuotas grupales siempre coincide con el total contractual aprobado.

### Property 4: Idempotencia documental

**Validates: Requirements 7.1, 7.5, 8.3**

Una confirmación financiera crea como máximo un comprobante y una solicitud de boleta.

### Property 5: Aislamiento público

**Validates: Requirements 4.4, 4.6, 8.1**

Una sesión pública grupal autoriza únicamente la cuenta resuelta por el lookup.

## Error Handling

Los errores públicos no distinguen contrato inexistente, código incorrecto, combinación cruzada, revocación o modalidad incompatible. Los errores administrativos y de dominio usan el contrato de errores vigente y conservan trazabilidad sin registrar secretos. Ante ambigüedad financiera se bloquea un segundo cobro y se mantiene la reconciliación autoritativa.

## Testing Strategy

### Dominio y persistencia

- Normalización ausente/`INDIVIDUAL`/`GROUP` y rechazo de otros valores.
- Regresión completa del flujo individual.
- Una cuenta por contrato, reparto exacto con y sin resto, cero/uno/múltiples vencimientos según reglas contractuales.
- Replay, respuesta perdida y concurrencia de publicación.
- Accesos por clave sin `Scan` y condiciones de versión/modalidad.

### API y seguridad

- ULID completo válido; rechazo de parcial, inválido y contrato inexistente.
- Código correcto, incorrecto, revocado, cruzado y perteneciente a contrato individual.
- Errores públicos genéricos y ausencia de PII en respuesta/logs.
- Sesión grupal limitada a una cuenta; rechazo de otra cuenta y rutas administrativas.
- Cliente no puede fijar monto, cuota ni colegio/curso/temporada.

### Pagos y documentos

- Primera cuota completa, intento simultáneo, timeout, replay, webhook duplicado/fuera de orden y estado ambiguo.
- Confirmación crea exactamente un comprobante y una solicitud de boleta.
- PDF individual sin cambios y PDF grupal con modalidad, cuenta única, calendario y credenciales acordadas.
- Comprobante/boleta grupal muestran colegio, curso y temporada de la aprobación, incluso si datos editables cambian después.

### Frontend e integración

- Hub crea y aprueba ambas modalidades sin alterar históricos.
- Pay conserva lookup individual y ejecuta lookup grupal con los dos datos acordados.
- La UI grupal solo permite la primera cuota completa.
- Pruebas unitarias, builds de producción, checks de botones/iconos y revisión accesible/responsive en ambos temas.
- Recorrido integrado en `dev` con Khipu de demostración y verificación de PDF, comprobante, solicitud de boleta, logs redactados y ausencia de duplicados.
