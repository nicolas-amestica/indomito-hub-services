package functions

import (
	"ind-hub-api-gox-sls-pri-gh/bootstrap"
)

const ProgramsTableNameEnv = "PROGRAMS_TABLE_NAME"

// Config contiene los nombres de tabla y los parámetros del servicio.
type Config struct {
	ProgramsTableName string
	UsersTableName    string
	// FunctionName es el nombre de la funcion en ejecucion
	// (`fn-generar-presupuesto-v1`). Lo publica serverless.ts por funcion y
	// viaja en cada linea de log.
	FunctionName string

	// Port es el puerto del servidor local de desarrollo. No se usa en AWS.
	//
	// Mientras el authorizer compartido no exista, ese servidor es la unica
	// forma de ejercitar este servicio de punta a punta (Requirement 19.5).
	Port string
}

// LoadConfig carga la configuración desde el entorno del servicio.
func LoadConfig(base bootstrap.Config) Config {
	return Config{
		ProgramsTableName: bootstrap.GetRequiredEnv(ProgramsTableNameEnv),
		UsersTableName:    bootstrap.GetEnv("USERS_TABLE_NAME", ""),
		FunctionName:      bootstrap.GetEnv("APP_FUNCTION_NAME", base.AppName),
		Port:              base.Port,
	}
}
