# Implementation Plan: modalidad de pago grupal

## Overview

Todas las tareas están inicialmente pendientes. No marcar una tarea completa por existir solo el modelo o la pantalla; debe quedar integrada y probada. Los despliegues requieren autorización y comienzan en `dev`.

## Task Dependency Graph

```json
{
  "waves": [
    { "id": 1, "tasks": ["1", "2", "3", "4", "5", "6"] },
    { "id": 2, "tasks": ["7", "8", "9", "10", "11", "12"] },
    { "id": 3, "tasks": ["13", "14", "15", "16", "17", "18"] },
    { "id": 4, "tasks": ["19", "20", "21", "22", "23"] },
    { "id": 5, "tasks": ["24", "25", "26", "27", "28"] }
  ]
}
```

## Tasks

- [x] 1. Confirmar contratos HTTP, entidades vigentes y claves DynamoDB reutilizadas; registrar las relaciones directas necesarias sin `Scan` ni migración masiva.
- [x] 2. Actualizar el contrato compartido/OpenAPI para `paymentMode`, lookup grupal, sesión grupal, cuenta y checkout, sin modificar el lookup individual vigente.
- [x] 3. Implementar en `services/api-contract` la modalidad `INDIVIDUAL | GROUP`, normalizando ausencia a `INDIVIDUAL` y rechazando otros valores.
- [x] 4. Congelar modalidad, colegio, curso, temporada, total y calendario en la instantánea aprobada; impedir cambios silenciosos posteriores.
- [x] 5. Agregar pruebas de regresión que demuestren que contratos ausentes e `INDIVIDUAL` conservan el comportamiento actual completo.
- [x] 6. Implementar el dominio puro de cuenta grupal única y reparto determinista de cuotas en enteros CLP con suma exacta.
- [x] 7. Persistir publicación grupal idempotente y condicionada por contrato/versión/modalidad; probar replay, respuesta perdida y concurrencia sin cuentas duplicadas.
- [x] 8. Implementar relación determinista entre contrato grupal y cuenta, usando `GetItem`/`Query` y transacciones, nunca `Scan`.
- [x] 9. Implementar lookup público grupal con ULID completo del contrato y código de acceso de gira existente; validar pertenencia a la misma gira, vigencia, modalidad y estado activo.
- [x] 10. Mantener errores públicos genéricos, límites de abuso y logs redactados; probar ULID parcial/inválido, código erróneo/revocado y combinaciones cruzadas.
- [x] 11. Extender `authorizer` con sesión pública acotada a una cuenta grupal y a sus rutas; probar aislamiento de cuentas individuales, otras cuentas grupales y administración.
- [x] 12. Implementar consulta pública de cuenta grupal sin nómina ni datos personales.
- [x] 13. Implementar reserva y checkout de la primera cuota pendiente completa, derivando cuota, monto e identidad documental en backend.
- [x] 14. Reutilizar reCAPTCHA, Khipu, bloqueo, idempotencia y reconciliación vigentes; probar solicitudes simultáneas, timeout, replay, webhook duplicado/fuera de orden y ambigüedad.
- [x] 15. Implementar variante de PDF contractual `GROUP` con cuenta única, calendario exacto, ULID completo y código de gira; conservar sin cambios la variante individual y los PDFs históricos.
- [x] 16. Extender el comprobante verificable grupal para usar colegio, curso y temporada de la instantánea aprobada, sin duplicar el renderer común.
- [x] 17. Extender la solicitud y registro manual de boleta para conservar colegio, curso y temporada; mantener comprobante y boleta como objetos independientes.
- [x] 18. Probar que un pago confirmado crea exactamente un comprobante y una solicitud de boleta, aun con reintentos y notificaciones duplicadas.
- [x] 19. Implementar en `app-ngx-hub` selección, validación y visualización de modalidad antes de aprobar; mostrar cuenta y cuotas grupales sin mezclar acciones individuales.
- [x] 20. Implementar en `app-ngx-pay` el lookup con ULID completo + código existente y el pago exclusivo de la primera cuota completa; conservar intacto el recorrido individual.
- [ ] 21. Validar ambos frontends con pruebas unitarias, build de producción, checks de botones/iconos, accesibilidad, modo claro/oscuro y anchos 320 px, 390 px, tablet y escritorio.
- [x] 22. Verificar que no se requieren recursos ni permisos nuevos en `infrastructure`: las funciones reutilizan tabla, workers y documentos existentes, sin WAF, KMS propio, Secrets Manager ni `Scan`.
- [x] 23. Ejecutar pruebas Go con `go test -race ./...`, `go vet`, lint, builds ARM64 y validaciones estructurales de cada servicio afectado, sin credenciales ni AWS real en tests unitarios.
- [ ] 24. Desplegar en `dev` en orden: infraestructura compatible/SSM si aplica, authorizer, API Gateway si aplica, services, app-ngx-hub y app-ngx-pay.
- [ ] 25. Ejecutar smoke test `dev` con contrato histórico sin modalidad, contrato `INDIVIDUAL` explícito y contrato `GROUP`; verificar cuenta única, cuotas exactas, lookup, primera cuota, PDF, comprobante y solicitud de boleta.
- [ ] 26. Registrar evidencia de idempotencia, concurrencia, logs redactados, permisos efectivos y Khipu de demostración en `dev`.
- [ ] 27. Preparar plan de rollback que no convierta ni elimine contratos/cuentas grupales y obtener aceptación antes de cualquier despliegue en `prd`.
- [ ] 28. Desplegar en `prd` con el mismo orden únicamente después de aceptación explícita y repetir smoke tests sin migrar contratos históricos.

## Notes

- Todas las casillas comienzan pendientes.
- No se autoriza un despliegue por la sola existencia de esta spec.
- Los cambios cross-repo requieren commits separados.
