<!-- AUTO-GENERATED — DO NOT EDIT MANUALLY -->
<!-- Managed-By: indomito-context-compiler -->
<!-- Artifact-Format: 1 -->
<!-- Engine-Version: 1.0.0 -->
<!-- Source: ai/source/repo-overrides/ind-hub-api.md -->
# Repo Rules — ind-hub-api

# Repo Override — ind-hub-api

> Contexto específico del backend Go de Indómito Hub.
> Este archivo se combina con el Global_Context para generar los adaptadores de agente.
> NO duplica reglas globales (idioma, commits, seguridad). Solo agrega contexto del repo.

## Descripción

Backend Go de Indómito Hub. Microservicios serverless desplegados en AWS Lambda (ARM64). Gestiona autenticación, viajes, pasajeros, cotizaciones, contratos, instituciones y destinos.

## Stack

- Go 1.25 (Go workspace con múltiples módulos)
- Echo v4
- DynamoDB
- AWS Lambda (provided.al2023, ARM64)
- Serverless Framework v4 (TypeScript config)
- github.com/wneessen/go-mail (envío SMTP desde Go)
- zap (logging estructurado)
- Región: us-east-1 (Norte de Virginia)

## Estructura del Proyecto

```text
.
├── services/               — Microservicios Go (cada uno es un módulo Go independiente)
│                             VACIO hoy: los endpoints de prueba se eliminaron
│                             el 2026-08-31 para construir los reales desde cero
├── bootstrap/              — Inicialización (AWS config, env helpers)
├── common/                 — Config Serverless (TypeScript): regiones, CORS, tags, go-service builder
├── aws/policies/           — IAM policy builders reutilizables
├── configs/                — Variables de entorno (.env.example)
├── scripts/                — Scripts de build, deploy, validate, dev
└── Makefile                — Comandos de desarrollo y despliegue
```

## Paradigma: Endpoint-per-Function

Cada endpoint tiene su propio binario Lambda. La estructura de un servicio sigue:

```text
services/api-<nombre>/
├── cmd/
│   ├── fn-<endpoint>-v1/   — Entrypoint Lambda por función
│   │   └── main.go
│   └── local-api/          — Entrypoint para desarrollo local (Echo server)
│       └── main.go
├── functions/              — Lógica de la aplicación
│   ├── app.go              — Bootstrap del servicio
│   ├── config.go           — Configuración
│   ├── routes.go           — Definición de rutas (Echo)
│   └── <endpoint>/         — Un directorio por endpoint
│       └── endpoint.go     — Handler HTTP (Register + Handle)
├── domain/                 — Modelos de dominio
├── serverless.ts           — Configuración Serverless Framework
├── go.mod
└── go.sum
```

## Reglas

- Godoc en español
- Paths API: español plural kebab-case sin tildes
- IDs: ULIDs
- Logging: zap estructurado (prohibido fmt.Println)
- Sin directorio store/ ni repositories/ — persistencia directa en functions/ o domain/
- Context first: `ctx context.Context` como primer argumento
- Email vía SMTP desde Go con `github.com/wneessen/go-mail` (no usar SES). Exigir TLS 1.2 o superior, verificar certificados, usar contexto y timeout; credenciales en SSM SecureString. No agregar Node para enviar correos.
- Reservar `api-` para servicios HTTP. Los procesadores por eventos o programación, como `payment-receipts` y `payment-monitoring`, no requieren ese prefijo y usan el mismo builder Go.

- MFA en `services/api-identity`: TOTP cifrado con `/indomito/{stage}/auth/mfa-encryption-key` y passkeys con `go-webauthn` fijado en v0.18.0 (v0.18.1+ exige Go 1.26). `PASSKEY_RP_ID` es el dominio del frontend. Las pruebas de integración usan DynamoDB Local (`-tags e2e`).

## API Gateway compartido

Los servicios **no crean su propio API Gateway**: registran sus rutas en el
HTTP API v2 compartido que despliega `ind-hub-inf-aws-sls-pri-gh/api-gateway/`
(via `provider.httpApi.id` en `common/go-service.ts`). CORS, throttling,
dominio personalizado y Lambda Authorizer se configuran una sola vez ahi.

Dominios: `api.dev.girasindomito.cl` (dev) / `api.girasindomito.cl` (prd).

**Authorizer activo en dev**: los endpoints privados usan el Lambda Authorizer
compartido mediante `SHARED_AUTHORIZER_ENABLED` en `common/go-service.ts`.
Los endpoints publicos deben declarar `public: true`. La activacion de prd se
realiza junto con el stack IAM y el Gateway de ese ambiente.

## Desarrollo Local

```bash
make install                              # Instalar dependencias Node
make dev service=services/<nombre>        # Servidor local
make build service=services/<nombre>      # Compilar para Lambda
make deploy service=services/<nombre>     # Deploy a AWS (us-east-1)
make remove service=services/<nombre>     # Eliminar el stack de AWS
```

## Patrón de Referencia

Los servicios `api-catalog` y `api-program` son las referencias
actuales del paradigma endpoint-per-function. La guia paso a paso para crear un
servicio nuevo esta en `README.md`, seccion "Crear un servicio nuevo".

## Scopes de Commits

`auth`, `authorizer`, `accounting`, `balance`, `configuration`, `contract`, `entity`, `extraction`, `favorites`, `maintainer`, `meet`, `notification`, `payment`, `program`, `ticket`, `tools`, `whatsapp-agent`, `trigger`, `config`, `deps`
