# Requirements Document

Estado: especificación pendiente de implementación.

## Introduction

### Objetivo

Incorporar una modalidad de pago por contrato sin alterar el comportamiento actual de la cobranza individual. Los contratos admiten `INDIVIDUAL` y `GROUP`; la ausencia del atributo se interpreta siempre como `INDIVIDUAL` para conservar compatibilidad con contratos existentes.

## Repos involucrados

| Repositorio | Responsabilidad |
| --- | --- |
| services | Modelo contractual, aprobación, cuenta y cuotas grupales, lookup público, pagos, PDF contractual, comprobantes y solicitud de boleta |
| app-ngx-hub | Selección y visualización administrativa de la modalidad, aprobación contractual y operación de la cuenta grupal |
| app-ngx-pay | Lookup grupal y pago público de la primera cuota completa |
| authorizer | Sesión pública acotada a la cuenta grupal obtenida por el lookup |
| infrastructure | Permisos y configuración necesarios para los accesos por clave y los recursos existentes de pagos y documentos, sin `Scan` |
| orchestrator | Actualización de contratos compartidos y documentación de integración cuando se implemente la feature |

La spec vive únicamente en `services`, que es el repo principal. Los cambios y commits de cada repositorio se implementan por separado.

## Glossary

- **Modalidad**: estrategia contractual de cobranza, `INDIVIDUAL` o `GROUP`.
- **Cuenta grupal**: única cuenta financiera asociada a un contrato `GROUP`.
- **Código de acceso de gira**: código existente generado por el flujo contractual vigente.
- **Temporada**: período comercial del viaje conservado en la instantánea contractual.

## Requirements

### 1. Modalidad contractual

1. Todo contrato nuevo acepta exactamente una modalidad: `INDIVIDUAL` o `GROUP`.
2. Cuando `paymentMode` no existe en un contrato histórico o en una lectura compatible, el sistema lo interpreta como `INDIVIDUAL`.
3. Un valor distinto de `INDIVIDUAL` o `GROUP` es inválido y no puede aprobarse.
4. La modalidad queda congelada en la instantánea del contrato aprobado. No se cambia silenciosamente después de aprobar.

### 2. Compatibilidad individual

1. `INDIVIDUAL` conserva intactos el dominio, las cuentas por participación, el lookup público vigente, el orden y monto de cuotas, los pagos, los comprobantes y la operación tributaria actual.
2. Incorporar `GROUP` no modifica contratos históricos ni migra, recalcula o agrupa cuentas individuales existentes.
3. Ningún endpoint o pantalla grupal puede alterar una cuenta individual.

### 3. Cuenta y cuotas grupales

1. Un contrato `GROUP` publica una sola cuenta financiera para todo el contrato y no crea una cuenta por pasajero.
2. El total de la cuenta grupal coincide exactamente con el total contractual aprobado.
3. El calendario grupal conserva cuotas en enteros CLP y cumple igualdad exacta: la suma de las cuotas es igual al total de la cuenta, sin pérdida ni creación de pesos por redondeo.
4. Cualquier resto CLP se distribuye de forma determinista y verificable.
5. Reintentos, concurrencia o respuestas perdidas no pueden crear una segunda cuenta grupal ni duplicar cuotas.

### 4. Lookup público grupal

1. El lookup de un contrato `GROUP` exige dos datos: el ULID completo del contrato y el código de acceso de gira ya existente.
2. No se acepta un ULID parcial, abreviado o inferido. Debe validarse el formato completo antes de consultar.
3. No se crea un segundo código para la modalidad grupal: se reutiliza el código de acceso de gira generado por el flujo contractual vigente.
4. Ambos datos deben resolver el mismo contrato y la misma gira activa. Una combinación cruzada, revocada, inexistente o de modalidad `INDIVIDUAL` se rechaza con respuesta pública genérica.
5. El lookup usa accesos directos por clave o relaciones deterministas. Está prohibido usar DynamoDB `Scan`.
6. Una respuesta exitosa entrega solo la información necesaria para consultar la cuenta grupal y emitir una sesión pública acotada a esa cuenta; no expone nómina ni datos personales de pasajeros.

### 5. Pago grupal

1. En esta etapa el portal permite pagar únicamente la primera cuota de la cuenta grupal.
2. El monto se obtiene en el backend desde la primera cuota pendiente y debe cobrarse completo. El navegador no propone ni modifica el monto.
3. No se admiten abonos parciales, división entre pagadores ni selección de otra cuota en este flujo.
4. Se reutilizan las garantías vigentes de checkout, Khipu, idempotencia, bloqueo concurrente, reconciliación autoritativa y registro exacto una vez.
5. Un retorno del navegador no confirma el pago y un estado ambiguo no habilita un segundo cobro.

### 6. PDF contractual

1. Un contrato `GROUP` genera una variante explícita del PDF contractual que identifica la modalidad grupal.
2. La variante explica que existe una sola cuenta del contrato, muestra el calendario de cuotas exactas e incluye las instrucciones de acceso con ULID completo del contrato y código de acceso de gira existente.
3. Un contrato `INDIVIDUAL`, incluido uno sin `paymentMode`, conserva la variante y el contenido actuales.
4. Los PDFs aprobados históricos no se regeneran ni reemplazan.

### 7. Comprobante y boleta

1. Un pago grupal confirmado genera un comprobante interno y una solicitud de boleta mediante los flujos idempotentes vigentes.
2. El comprobante y la boleta grupales se emiten a la identidad colectiva formada por colegio, curso y temporada, no a un pasajero individual.
3. Colegio, curso y temporada se toman de la instantánea contractual aprobada. No se aceptan desde el navegador al pagar.
4. Los tres datos quedan congelados en los documentos y solicitudes generados para mantener trazabilidad histórica.
5. El comprobante interno y la boleta siguen siendo objetos independientes. Registrar o enviar uno no confirma ni sustituye al otro.

### 8. Seguridad, auditoría y compatibilidad

1. Los endpoints administrativos mantienen JWT administrativo; los endpoints públicos usan una sesión breve y acotada emitida después del lookup exitoso.
2. No se registran códigos de acceso, tokens, RUT ni eventos crudos en logs.
3. Toda escritura monetaria mantiene idempotencia durable, actor/origen, fecha, referencia y auditoría inmutable.
4. Los secretos continúan en SSM `SecureString`; no se agregan variables planas, Secrets Manager, claves KMS administradas por el proyecto ni WAF.
5. La solución no usa `Scan`, no requiere migración masiva y no introduce una consulta global para encontrar contratos.

## Criterios de aceptación

- Un contrato sin `paymentMode` recorre exactamente el flujo individual actual.
- Un contrato `INDIVIDUAL` produce las mismas cuentas, cuotas, lookup, PDF, pagos y documentos que antes del cambio.
- Un contrato `GROUP` crea una única cuenta y la suma exacta de sus cuotas coincide con el total contractual, incluidos casos con resto CLP.
- Repetir o ejecutar concurrentemente la publicación grupal no duplica la cuenta ni sus cuotas.
- El lookup solo funciona con ULID completo del contrato y el código vigente de su propia gira; combinaciones cruzadas y ULID parciales entregan respuesta genérica.
- La sesión grupal no permite consultar otra cuenta ni rutas administrativas.
- El portal solo ofrece la primera cuota pendiente completa y el backend rechaza montos, cuotas o identidades documentales aportadas por el cliente.
- Dos intentos simultáneos no producen dos cobros; timeout, retorno, webhook duplicado y notificación fuera de orden conservan las garantías actuales.
- El PDF grupal contiene modalidad, cuenta única, calendario exacto e instrucciones de acceso; el PDF individual no cambia.
- El comprobante y la solicitud de boleta de un pago grupal conservan colegio, curso y temporada de la instantánea aprobada.
- Las suites de regresión individual, dominio grupal, API, autorización, frontend y documentos pasan antes del despliegue.
- La habilitación se valida en `dev` antes de cualquier despliegue en `prd`.

## Fuera de alcance

- Convertir contratos aprobados o cuentas individuales existentes a `GROUP`.
- Pagos parciales, reparto de una cuota entre múltiples pagadores o pago de cuotas grupales posteriores a la primera en esta etapa.
- Crear un código de acceso adicional para grupos.
- Cambiar la emisión manual vigente de boletas por una integración tributaria automática.
