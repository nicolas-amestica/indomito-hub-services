package logger

import (
	"go.uber.org/zap"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

// PrivacyLogger registra eventos de privacidad mediante una allowlist cerrada.
type PrivacyLogger struct{ log *zap.Logger }

// NewPrivacyLogger construye un logger sin campos de la petición ni diagnósticos.
func NewPrivacyLogger() PrivacyLogger { return newPrivacyLogger("stdout") }

func newPrivacyLogger(outputPath string) PrivacyLogger {
	return PrivacyLogger{log: build(false, outputPath)}
}

// Log registra un código reconocido y la correlación interna.
func (p PrivacyLogger) Log(correlation privacy.Correlation, code privacy.Code) {
	if p.log == nil || correlation.ID() == "" {
		return
	}
	fields := []zap.Field{
		zap.String("code", code.Error()),
		zap.String("correlationId", string(correlation.ID())),
	}
	if code.HTTPStatus() < 500 {
		p.log.Warn("privacy", fields...)
		return
	}
	p.log.Error("privacy", fields...)
}
