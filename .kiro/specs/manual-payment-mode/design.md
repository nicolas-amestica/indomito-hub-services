# Design Document: modalidad de pago manual

## Overview

La modalidad `MANUAL` cobra el contrato solo en efectivo. Reutiliza el dominio de cuenta única y cuotas de `GROUP`, pero no comparte con él el lookup público, la sesión ni el checkout. Los pagos se registran desde el Hub con operaciones de cuenta.

## Decisiones obligatorias

- `paymentMode` admite `INDIVIDUAL`, `GROUP` y `MANUAL`. La ausencia equivale a `INDIVIDUAL`.
- `MANUAL` es independiente de las otras dos y no modifica sus ramas.
- La cuenta única y las cuotas usan la misma función pura de reparto que `GROUP`.
- La cuota individual equivalente es solo informativa.
- Los pagos se registran por `RECORD_CASH_INSTALLMENT`, `RECORD_CASH_DEPOSIT` y `VOID_CASH_PAYMENT` en `POST /pagos/cuentas/{id}/operaciones`.
- Permiso requerido: `PAYMENT_OPERATIONS`.
- La solicitud tributaria usa `paymentMethod` `CASH` y no entra a la cola automática.
- Las rutas públicas de Pay rechazan cuentas `MANUAL`.

## Architecture

### Normalización y despacho

```text
normalizePaymentMode(undefined)    -> INDIVIDUAL
normalizePaymentMode(INDIVIDUAL)   -> INDIVIDUAL
normalizePaymentMode(GROUP)        -> GROUP
normalizePaymentMode(MANUAL)       -> MANUAL
normalizePaymentMode(other)        -> error
```

La aprobación congela `paymentMode`, total, calendario, identidad documental (colegio, curso y temporada), cuota individual equivalente y texto de la cláusula. La puesta en marcha despacha por modalidad:

- `INDIVIDUAL`: comportamiento vigente, sin cambios.
- `GROUP`: comportamiento vigente, sin cambios.
- `MANUAL`: publica idempotentemente una cuenta única mediante el dominio compartido con `GROUP`, sin relación con códigos de gira ni lookup público.

### Cuota individual equivalente

Se calcula en backend con enteros CLP a partir del total contractual y la cantidad de pasajeros aprobados, con una función pura y determinista. Se congela en la instantánea y solo se renderiza en el PDF y en la vista del Hub. No crea cuentas ni obligaciones.

## Data Models

### Cuenta manual

Conserva `contractId`, versión aprobada, modalidad `MANUAL`, moneda CLP, identidad documental y total. Las cuotas tienen orden estable, vencimiento, monto entero y estado.

Invariantes:

```text
numberOfManualAccounts(contractId) = 1
account.total = approvedContract.total
sum(account.installments.amount) = account.total
installments(MANUAL) = installments(GROUP) para el mismo total y calendario
cashInHand = received - deposited - voided
0 <= cashInHand
```

### Cuenta contable CASH

`CASH` registra tres tipos de asiento: efectivo recibido por una cuota, depósito y anulación. Efectivo en caja se deriva de ellos y no se almacena como valor editable.

### Operaciones

Cada operación se guarda con clave de idempotencia, actor, fecha, referencia y auditoría inmutable. Una anulación guarda su motivo y referencia el pago original.

## Accesos DynamoDB

Todos por `GetItem`, `Query` o escritura transaccional. No se usa `Scan`.

| Patrón | Resultado |
| --- | --- |
| Contrato por ULID | Instantánea, modalidad y plantilla |
| Relación contrato → cuenta `MANUAL` | Cuenta única del contrato |
| Cuenta por ID | Cuotas, saldo y `CASH` |
| Operación por clave de idempotencia | Replay y rechazo de entrada distinta |
| Pago en efectivo por ID | Estado, solicitud tributaria y comprobante |
| Solicitud tributaria por ID | Estado de boleta, para decidir si se puede anular |

Se reutilizan las claves existentes de `GROUP` donde corresponda. Antes de implementar se registran las claves exactas.

## Components and Interfaces

### POST /pagos/cuentas/{id}/operaciones

El tipo de operación va en el cuerpo. El backend carga la cuenta, verifica la modalidad `MANUAL` y el permiso `PAYMENT_OPERATIONS`, y despacha:

| Operación | Efecto |
| --- | --- |
| `RECORD_CASH_INSTALLMENT` | Marca la cuota pagada, suma a `CASH`, crea comprobante y solicitud tributaria `CASH` |
| `RECORD_CASH_DEPOSIT` | Resta de Efectivo en caja; rechaza si excede lo disponible |
| `VOID_CASH_PAYMENT` | Exige motivo; revierte cuota, `CASH` y solicitud; bloqueada con boleta emitida o registrada |

Una operación sobre cuenta `INDIVIDUAL` o `GROUP` se rechaza. Los montos y cuotas se derivan en el backend.

### Reenvío de comprobante

El endpoint de reenvío recibe una lista de correos separados por coma. Valida formato, elimina espacios, rechaza duplicados y limita a 5. Envía una entrega por destinatario. El resultado informa el estado por destinatario y un fallo no revierte los demás.

### Aislamiento de Pay

Los handlers públicos de Pay verifican la modalidad de la cuenta resuelta y responden con el error público genérico existente si es `MANUAL`. No se agrega un lookup ni un checkout para `MANUAL`.

## PDF contractual MANUAL

El renderer selecciona la variante por modalidad. La variante `MANUAL`:

- usa la plantilla `HEAD#MANUAL`;
- incluye la cláusula DÉCIMO SÉPTIMO propia, con pago exclusivo en efectivo y sin mención al portal;
- agrega la frase de descuento solo si el contrato tiene descuento;
- toma el correo bancario de la variable de cuenta;
- muestra el calendario de cuotas exactas y la cuota individual equivalente informativa.

La generación sigue las garantías vigentes de huella e inmutabilidad. No se regeneran PDFs históricos.

## Plantillas en Gestión de contrato

Gestión de contrato agrega una tercera pestaña para la plantilla `MANUAL`, con clave `HEAD#MANUAL`, junto a las de `INDIVIDUAL` y `GROUP`. Guardar una pestaña no modifica las otras.

## Comprobante interno

El worker `payment-receipts` agrega una variante de efectivo dentro del renderer común: leyenda de pago en efectivo, identidad documental de la instantánea y detalle de la cuota. Se entrega por correo, una vez por destinatario. El comprobante sigue siendo independiente de la solicitud tributaria.

## Solicitud tributaria

Un pago en efectivo crea una solicitud con `paymentMethod` `CASH`. Esta solicitud no se encola en el flujo automático y queda disponible para el registro manual de la boleta. Factura electrónica muestra la columna Origen con "Efectivo". La creación es idempotente por pago.

## Anulación

La anulación verifica en una misma frontera transaccional que la solicitud no tenga boleta emitida o registrada. Si pasa, revierte cuota, `CASH` y solicitud, y guarda el motivo. Si la boleta existe, se rechaza sin cambios. Un replay devuelve el resultado persistido.

## Cambios por repositorio

### services / api-contract

- Aceptar y normalizar `MANUAL`.
- Congelar la cuota individual equivalente y los datos de la cláusula.
- Publicar la cuenta única `MANUAL` reutilizando el dominio de `GROUP`.
- Variante de PDF, cláusula DÉCIMO SÉPTIMO y plantilla `HEAD#MANUAL`.

### services / api-payment

- Operaciones de efectivo, cuenta `CASH` y Efectivo en caja.
- Solicitud tributaria `CASH` sin cola automática.
- Reenvío con hasta 5 destinatarios.
- Rechazo de cuentas `MANUAL` en rutas públicas de Pay.
- Verificación del permiso `PAYMENT_OPERATIONS`.

### services / payment-receipts

- Variante de efectivo del comprobante y entrega por destinatario.

### app-ngx-hub

- Selección y visualización de `MANUAL`.
- Tercera pestaña de plantillas.
- Acciones de efectivo, reenvío y anulación con motivo.
- Columna Origen en Factura electrónica.
- Validación en claro y oscuro, y en 320 px, 390 px, tablet y escritorio.

### Sin cambios

`authorizer`, API Gateway, `app-ngx-pay` e infraestructura no cambian: `MANUAL` no tiene recorrido público y reutiliza las tablas, workers y permisos existentes.

## Despliegue

El orden en `dev` (perfil `pa-dev`, región `us-east-1`) respeta las dependencias de datos:

1. `api-contract`, que escribe `MANUAL`, la cuenta y el PDF.
2. `api-payment`, que lee la cuenta y registra las operaciones.
3. `payment-receipts`, que entrega los comprobantes.
4. `app-ngx-hub`, que expone la modalidad y las acciones.

La integración aprobar → cobranza solo se habilita en `dev`. `prd` requiere aceptación explícita y el mismo orden. No se migran contratos históricos.

El rollback de `app-ngx-hub` oculta la UI sin tocar datos. Las cuentas `MANUAL` creadas siguen siendo legibles. No se convierten ni se eliminan.

## Correctness Properties

### Property 1: Compatibilidad

**Validates: Requirements 1.2, 11.1, 11.2**

La ausencia de modalidad equivale a `INDIVIDUAL`; `GROUP` y Khipu no cambian.

### Property 2: Unicidad e igualdad con GROUP

**Validates: Requirements 2.1, 2.3, 2.5**

Cada contrato `MANUAL` tiene una sola cuenta y sus cuotas son idénticas a las de `GROUP`.

### Property 3: Exactitud monetaria

**Validates: Requirements 2.2, 2.3**

La suma de cuotas coincide con el total contractual.

### Property 4: Consistencia de CASH

**Validates: Requirements 5.2, 5.7, 6.2, 6.3**

Efectivo en caja es siempre recibido menos depositado menos anulado y nunca es negativo.

### Property 5: Idempotencia

**Validates: Requirements 5.4, 5.5, 8.4, 9.4**

Una operación con la misma clave produce un solo efecto, una sola solicitud tributaria y un solo comprobante.

### Property 6: Anulación segura

**Validates: Requirements 9.1, 9.2, 9.3**

Un pago con boleta emitida o registrada no puede anularse.

### Property 7: Aislamiento

**Validates: Requirements 10.2, 10.3, 10.4**

Las rutas públicas rechazan cuentas `MANUAL` y las operaciones de efectivo rechazan otras modalidades.

## Error Handling

Los errores administrativos usan el contrato de errores vigente: modalidad incorrecta, cuota ya pagada, depósito mayor al efectivo en caja, motivo ausente, boleta ya emitida, más de 5 correos o formato inválido, y permiso insuficiente. Los errores públicos para cuentas `MANUAL` son genéricos. No se registran correos, RUT ni tokens.

## Testing Strategy

### Dominio y persistencia

- Normalización de las tres modalidades y rechazo de otros valores.
- Igualdad de cuotas con `GROUP` en casos con y sin resto CLP.
- Cuota individual equivalente determinista.
- Publicación idempotente y concurrente sin cuentas duplicadas.
- Invariantes de `CASH` y Efectivo en caja.

### Operaciones y API

- Cada operación con éxito, replay y entrada distinta con la misma clave.
- Cuota ya pagada, depósito excesivo y modalidad incorrecta.
- Anulación con motivo, sin motivo y con boleta emitida o registrada.
- Rechazo sin `PAYMENT_OPERATIONS`.
- Rutas públicas de Pay con cuenta `MANUAL`.
- Ausencia de `Scan`.

### Documentos y correo

- PDF `MANUAL`: cláusula DÉCIMO SÉPTIMO, sin mención al portal, frase de descuento condicional, correo bancario desde la variable y cuota individual informativa.
- PDF `INDIVIDUAL` y `GROUP` sin cambios.
- Comprobante con leyenda de efectivo.
- Reenvío: 1 a 5 correos, duplicados, sexto rechazado, fallo parcial.
- Solicitud `CASH` sin cola automática y columna Origen "Efectivo".

### Frontend e integración

- Selección de modalidad, tercera pestaña y acciones de efectivo.
- Pruebas unitarias, build de producción, checks de botones e iconos.
- Revisión accesible y responsive en ambos temas.
- Recorrido integrado en `dev`: aprobar, pagar cuota, depositar, anular y reenviar.
- Regresión de Khipu, `INDIVIDUAL` y `GROUP`.
