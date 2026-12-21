# Implementation Plan: modalidad de pago manual

## Overview

Todas las tareas están inicialmente pendientes. No marcar una tarea completa por existir solo el modelo o la pantalla; debe quedar integrada y probada. Los despliegues requieren autorización y comienzan en `dev`.

## Task Dependency Graph

```json
{
  "waves": [
    { "id": 1, "tasks": ["1", "2", "3", "4"] },
    { "id": 2, "tasks": ["5", "6", "7", "8", "9"] },
    { "id": 3, "tasks": ["10", "11", "12", "13", "14", "15", "16"] },
    { "id": 4, "tasks": ["17", "18", "19", "20", "21", "22"] },
    { "id": 5, "tasks": ["23", "24", "25", "26", "27", "28"] }
  ]
}
```

## Tasks

### Fase 1: contratos y modelo

- [x] 1. Confirmar contratos HTTP, entidades y claves DynamoDB reutilizadas de `GROUP`; registrar las relaciones necesarias sin `Scan` ni migración masiva.
- [x] 2. Actualizar el OpenAPI para `paymentMode` `MANUAL`, las tres operaciones de `POST /pagos/cuentas/{id}/operaciones`, el reenvío con hasta 5 correos y `paymentMethod` `CASH`.
- [x] 3. Implementar en `api-contract` la modalidad `INDIVIDUAL | GROUP | MANUAL`, con ausencia igual a `INDIVIDUAL` y rechazo de otros valores.
- [x] 4. Congelar en la instantánea aprobada la modalidad, el total, el calendario, la identidad documental y la cuota individual equivalente.

### Fase 2: cuenta única y contrato

- [x] 5. Reutilizar la función pura de cuotas de `GROUP` para `MANUAL` y probar igualdad exacta, incluidos casos con resto CLP.
- [x] 6. Implementar el cálculo determinista de la cuota individual equivalente, informativa y sin obligaciones por pasajero.
- [ ] 7. Persistir la publicación idempotente de la cuenta única `MANUAL`; probar replay, respuesta perdida y concurrencia sin cuentas duplicadas.
- [x] 8. Implementar la variante de PDF `MANUAL` con cláusula DÉCIMO SÉPTIMO propia, sin mención al portal, frase de descuento condicional y correo bancario desde la variable de cuenta.
- [x] 9. Agregar la tercera pestaña de Gestión de contrato con la plantilla `HEAD#MANUAL`; probar que no afecta las plantillas `INDIVIDUAL` y `GROUP` ni los PDFs históricos.

### Fase 3: operaciones y contabilidad

- [x] 10. Crear la cuenta contable `CASH` y la línea Efectivo en caja derivada de recibido, depositado y anulado.
- [x] 11. Implementar `RECORD_CASH_INSTALLMENT` con idempotencia, auditoría y actualización transaccional de cuota y `CASH`.
- [x] 12. Implementar `RECORD_CASH_DEPOSIT`, rechazando montos mayores al efectivo en caja.
- [x] 13. Implementar `VOID_CASH_PAYMENT` con motivo obligatorio, bloqueada si la boleta fue emitida o registrada, y con reversión atómica.
- [ ] 14. Verificar el permiso `PAYMENT_OPERATIONS` en las tres operaciones y en el reenvío.
- [x] 15. Rechazar las operaciones de efectivo en cuentas `INDIVIDUAL` y `GROUP`, y rechazar cuentas `MANUAL` en las rutas públicas de Pay con respuesta genérica.
- [x] 16. Probar sin `Scan` los accesos por clave y las condiciones de versión y modalidad.

### Fase 4: comprobante y solicitud tributaria

- [x] 17. Implementar la variante de efectivo del comprobante en `payment-receipts`, con leyenda de efectivo y envío por correo.
- [x] 18. Implementar el reenvío a hasta 5 correos separados por coma, con una entrega por destinatario y fallo parcial aislado.
- [x] 19. Crear la solicitud tributaria con `paymentMethod` `CASH`, sin cola automática y con identidad documental de la instantánea.
- [x] 20. Probar que un pago en efectivo crea exactamente un comprobante y una solicitud, aun con reintentos.
- [x] 21. Implementar en `app-ngx-hub` la selección y visualización de `MANUAL`, la tercera pestaña de plantillas y las acciones de efectivo, reenvío y anulación con motivo.
- [x] 22. Agregar la columna Origen con "Efectivo" en Factura electrónica.

### Fase 5: validación, despliegue y cierre

- [x] 23. Ejecutar la regresión de Khipu, `INDIVIDUAL` y `GROUP` y confirmar que no cambia su comportamiento.
- [ ] 24. Ejecutar `go test -race ./...`, `go vet`, lint, builds ARM64 y validaciones de cada servicio afectado; validar el Hub con pruebas unitarias, build de producción, checks de botones e iconos, accesibilidad, modo claro y oscuro, y anchos de 320 px, 390 px, tablet y escritorio.
- [ ] 25. Confirmar que no se requieren cambios en `authorizer`, API Gateway, `app-ngx-pay` ni infraestructura, y que no hay WAF, KMS propio, Secrets Manager ni `Scan`.
- [ ] 26. Desplegar en `dev` en orden: `api-contract`, `api-payment`, `payment-receipts` y `app-ngx-hub`; habilitar la integración aprobar → cobranza solo en `dev`.
- [ ] 27. Ejecutar el smoke test en `dev`: aprobar, pagar una cuota, depositar, anular con y sin boleta, reenviar a varios correos y revisar PDF, comprobante, solicitud `CASH` y Origen "Efectivo"; registrar evidencia de idempotencia, permisos y logs redactados.
- [ ] 28. Preparar el plan de rollback y obtener aceptación explícita antes de cualquier despliegue en `prd`, que sigue el mismo orden sin migrar contratos históricos.

## Notes

- Todas las casillas comienzan pendientes.
- No se autoriza un despliegue por la sola existencia de esta spec.
- Los cambios cross-repo requieren commits separados.

## Estado de validación

- Validado automáticamente: `go vet` y `go test -race` de todos los módulos, `tsc`, build de `api-contract`, `api-payment` y `payment-receipts`; en el Hub, `ng test` (668 pruebas), `tsc`, build y `check:buttons`.
- Pendientes por falta de evidencia o validación: 7 (sin prueba explícita de concurrencia y respuesta perdida en la publicación), 14 (sin evidencia de la verificación de `PAYMENT_OPERATIONS` en el código ni en pruebas), 24 (`make validate` no ejecutado por sesión `pa-dev` expirada y sin revisión visual claro/oscuro ni 320/390/tablet/escritorio), 25 a 28 (confirmación de alcance, despliegue en `dev`, smoke tests, rollback y `prd`).

## Decisiones de implementación

- La solicitud tributaria de efectivo queda en `TAX_QUEUE#PENDING` con estado `PENDING_MANUAL_ISSUE`; la acción de emisión la promueve a `READY`. No entra a la cola automática.
- Al anular un pago en efectivo, la solicitud tributaria pendiente pasa a `CANCELLED` y se retira de la cola.
- La anulación emite el evento `CASH_PAYMENT_VOIDED` con referencia `cash-void:<receiptId>`.
- La variable de plantilla del correo bancario es `payments.bankAccount.email`.
- Una plantilla `MANUAL` sin `templateRevisionId` responde 409 al editar.
