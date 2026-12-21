# Requirements Document

Estado: especificación pendiente de implementación.

## Introduction

### Objetivo

Incorporar la modalidad contractual `MANUAL`: el contrato se cobra exclusivamente en efectivo, sin Khipu ni Indómito Pay. Es independiente de `INDIVIDUAL` y `GROUP`: no altera su comportamiento y la ausencia de `paymentMode` sigue interpretándose como `INDIVIDUAL`.

Un contrato `MANUAL` tiene una cuenta única con cuotas exactas idénticas a las de `GROUP`. Los pagos se registran de forma administrativa en el Hub y generan comprobante interno por correo y una solicitud tributaria con origen efectivo.

## Repos involucrados

| Repositorio | Responsabilidad |
| --- | --- |
| services / `api-contract` | Modalidad `MANUAL`, aprobación, cuenta única y cuotas, cuota individual equivalente informativa, PDF contractual, cláusula DÉCIMO SÉPTIMO y plantilla `HEAD#MANUAL` |
| services / `api-payment` | Operaciones `RECORD_CASH_INSTALLMENT`, `RECORD_CASH_DEPOSIT` y `VOID_CASH_PAYMENT`, cuenta contable `CASH`, solicitud tributaria con `paymentMethod` `CASH`, reenvío de comprobante y aislamiento de rutas públicas |
| services / `payment-receipts` | Comprobante interno con leyenda de efectivo y entrega por correo, una por destinatario |
| app-ngx-hub | Selección y visualización de la modalidad, tercera pestaña de plantillas en Gestión de contrato, operaciones de efectivo, reenvío y columna Origen en Factura electrónica |

Sin cambios en `authorizer`, API Gateway, `app-ngx-pay` ni infraestructura. La spec vive únicamente en `services`; los commits de cada repositorio se hacen por separado.

## Glossary

- **Modalidad `MANUAL`**: estrategia contractual de cobranza exclusivamente en efectivo.
- **Cuenta única**: la única cuenta financiera del contrato `MANUAL`, igual que en `GROUP`.
- **Cuota individual equivalente**: monto por pasajero que se muestra en el contrato solo como referencia informativa.
- **Cuenta contable `CASH`**: cuenta que acumula el efectivo recibido y depositado.
- **Efectivo en caja**: línea que expresa el efectivo recibido aún no depositado.
- **Operación de cuenta**: acción enviada a `POST /pagos/cuentas/{id}/operaciones`.

## Requirements

### 1. Modalidad contractual

1. Todo contrato nuevo acepta `INDIVIDUAL`, `GROUP` o `MANUAL`.
2. Un contrato sin `paymentMode` se interpreta como `INDIVIDUAL`.
3. Cualquier otro valor es inválido y no puede aprobarse.
4. La modalidad queda congelada en la instantánea aprobada y no cambia después.
5. `MANUAL` no se infiere por colegio, curso, cantidad de pasajeros ni forma de ingreso.

### 2. Cuenta única y cuotas

1. Un contrato `MANUAL` publica una sola cuenta y no crea cuentas por pasajero.
2. El total de la cuenta coincide con el total contractual aprobado.
3. Las cuotas son idénticas a las de `GROUP`: mismo algoritmo de reparto, enteros CLP, suma exacta, resto determinista y mismos vencimientos.
4. El cálculo reutiliza la función pura de `GROUP`; no se duplica ni se reimplementa.
5. Reintentos, concurrencia o respuestas perdidas no crean una segunda cuenta ni cuotas duplicadas.

### 3. Contrato y cuota individual equivalente

1. El contrato `MANUAL` muestra la cuota individual equivalente solo como información.
2. Ese valor no genera cuentas, cuotas ni obligaciones por pasajero.
3. El valor se calcula en backend con enteros CLP, de forma determinista, y queda congelado en la instantánea aprobada.

### 4. Cláusula DÉCIMO SÉPTIMO y plantilla

1. El PDF `MANUAL` incluye una cláusula DÉCIMO SÉPTIMO propia, que establece el pago exclusivamente en efectivo.
2. La cláusula no menciona el portal de pagos, Khipu ni Indómito Pay, ni instrucciones de acceso con código de gira.
3. La frase de descuento es condicional: solo aparece cuando el contrato tiene descuento.
4. Si el contrato exige datos bancarios para depósitos, el correo bancario se toma de la variable de cuenta configurada. No se escribe en la plantilla.
5. Gestión de contrato agrega una tercera pestaña con la plantilla propia de `MANUAL`, con clave `HEAD#MANUAL`.
6. Las plantillas de `INDIVIDUAL` y `GROUP` y los PDFs históricos no cambian.

### 5. Operaciones de efectivo

Las operaciones viajan en `POST /pagos/cuentas/{id}/operaciones`. Solo aplican a cuentas `MANUAL`; en cuentas de otra modalidad se rechazan.

1. `RECORD_CASH_INSTALLMENT` registra el pago en efectivo de una cuota de la cuenta.
2. `RECORD_CASH_DEPOSIT` registra el depósito del efectivo reunido, que reduce el saldo de Efectivo en caja.
3. `VOID_CASH_PAYMENT` anula un pago en efectivo registrado.
4. Toda operación exige idempotencia durable, actor, fecha, referencia y auditoría inmutable.
5. El monto y la cuota se validan en backend. Un replay devuelve el resultado persistido y una entrada distinta con la misma clave se rechaza.
6. Un pago no puede registrarse sobre una cuota ya pagada ni exceder el saldo.
7. Un depósito no puede exceder el efectivo en caja.

### 6. Contabilidad

1. Existe la cuenta contable `CASH` para los contratos `MANUAL`.
2. El estado de cuenta muestra la línea Efectivo en caja, calculada como efectivo recibido menos efectivo depositado menos efectivo anulado.
3. Cada operación actualiza `CASH` de forma transaccional con la cuenta y la cuota, sin estados intermedios visibles.

### 7. Comprobante interno y reenvío

1. Un pago en efectivo confirmado genera un comprobante interno, enviado por correo, con una leyenda que indica pago en efectivo.
2. El comprobante sigue siendo un objeto independiente de la solicitud tributaria.
3. El reenvío acepta hasta 5 correos separados por coma. Se rechaza un sexto, un duplicado o un formato inválido.
4. El sistema hace una entrega por destinatario. El fallo de un destinatario no cancela ni repite los demás.
5. No se registran correos ni contenido del comprobante en logs.

### 8. Solicitud tributaria

1. Un pago en efectivo confirmado crea una solicitud tributaria con `paymentMethod` `CASH`.
2. La solicitud no entra a la cola automática. Se queda disponible para registro manual de la boleta.
3. La pantalla Factura electrónica agrega la columna Origen con el valor "Efectivo" para estas solicitudes.
4. Un pago confirmado crea como máximo una solicitud, aun con reintentos.
5. La identidad documental se toma de la instantánea aprobada, igual que en `GROUP`.

### 9. Anulación

1. `VOID_CASH_PAYMENT` exige un motivo no vacío, que queda en la auditoría.
2. Se rechaza si la boleta de la solicitud ya fue emitida o registrada.
3. La anulación revierte cuota, saldo y `CASH` de forma atómica y deja la solicitud tributaria sin efecto.
4. Anular dos veces el mismo pago es idempotente.

### 10. Permisos y aislamiento

1. Las tres operaciones y el reenvío requieren el permiso `PAYMENT_OPERATIONS`.
2. Las rutas públicas de Pay rechazan cuentas `MANUAL` con una respuesta genérica.
3. No existe lookup público, sesión pública ni checkout para `MANUAL`.
4. Una operación de efectivo no se ejecuta sobre cuentas `INDIVIDUAL` ni `GROUP`.

### 11. No regresión

1. Khipu, `INDIVIDUAL` y `GROUP` conservan cuentas, cuotas, lookup, checkout, PDFs, comprobantes y solicitudes tributarias.
2. Los contratos históricos no se migran ni se recalculan.

### 12. Seguridad y auditoría

1. Los endpoints usan JWT administrativo.
2. No se registran tokens, RUT, correos ni eventos crudos en logs.
3. Los secretos siguen en SSM `SecureString`. No se agregan variables planas, Secrets Manager, claves KMS propias ni WAF.
4. No se usa `Scan`.

### 13. Integración aprobar → cobranza

1. La aprobación de un contrato `MANUAL` publica la cuenta única por el flujo de cobranza.
2. Esta integración solo se habilita en `dev` durante esta etapa. En `prd` queda deshabilitada hasta aceptación explícita.

## Supuestos acordados

- La frase de descuento del contrato es condicional.
- El correo bancario se toma de la variable de cuenta, no de la plantilla.
- El reenvío admite como máximo 5 correos.
- La anulación se bloquea cuando la boleta ya fue emitida o registrada.

## Criterios de aceptación

- Un contrato `MANUAL` crea una única cuenta con las mismas cuotas que `GROUP` para el mismo total y calendario, incluidos casos con resto CLP.
- El PDF `MANUAL` contiene la cláusula DÉCIMO SÉPTIMO, la cuota individual equivalente informativa y ninguna mención al portal.
- La tercera pestaña de Gestión de contrato edita y guarda `HEAD#MANUAL` sin afectar las otras plantillas.
- `RECORD_CASH_INSTALLMENT`, `RECORD_CASH_DEPOSIT` y `VOID_CASH_PAYMENT` son idempotentes y actualizan `CASH` y Efectivo en caja de forma consistente.
- El comprobante lleva la leyenda de efectivo y el reenvío entrega una vez por destinatario, hasta 5.
- La solicitud tributaria queda con `paymentMethod` `CASH`, sin cola automática, y Factura electrónica muestra Origen "Efectivo".
- La anulación exige motivo y se bloquea con boleta emitida o registrada.
- Un usuario sin `PAYMENT_OPERATIONS` recibe rechazo.
- Las rutas públicas de Pay rechazan cuentas `MANUAL`.
- Las suites de regresión de Khipu, `INDIVIDUAL` y `GROUP` pasan sin cambios.
- La habilitación se valida en `dev` antes de cualquier despliegue en `prd`.

## Fuera de alcance

- Convertir contratos o cuentas existentes a `MANUAL`.
- Pagos por Khipu, Indómito Pay o cualquier medio distinto del efectivo en esta modalidad.
- Emisión automática de boletas.
- Cambios en `authorizer`, API Gateway, `app-ngx-pay` e infraestructura.
- Habilitar la integración aprobar → cobranza en `prd`.
