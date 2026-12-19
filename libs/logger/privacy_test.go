package logger

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

func TestPrivacyLoggerJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "privacy.json")
	logger := newPrivacyLogger(path)
	correlation := privacy.NewCorrelation()
	logger.Log(correlation, privacy.Code("synthetic-private-value"))
	logger.Log(correlation, privacy.NotFound)
	logger.Log(privacy.Correlation{}, privacy.Invalid)
	if err := logger.log.Sync(); err != nil {
		t.Fatal(err)
	}

	output, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := output.Close(); err != nil {
			t.Error(err)
		}
	})
	decoder := json.NewDecoder(output)
	for _, want := range []struct {
		level string
		code  privacy.Code
	}{{"error", privacy.Internal}, {"warn", privacy.NotFound}} {
		var fields map[string]string
		if err := decoder.Decode(&fields); err != nil {
			t.Fatal(err)
		}
		if len(fields) != 5 || fields["timestamp"] == "" || fields["level"] != want.level ||
			fields["msg"] != "privacy" || fields["code"] != string(want.code) ||
			fields["correlationId"] != string(correlation.ID()) {
			t.Fatalf("unexpected JSON log: %v", fields)
		}
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != io.EOF {
		t.Fatalf("expected end of log, got %s, %v", extra, err)
	}
}

func TestPrivacyLogAllowlist(t *testing.T) {
	core, observed := observer.New(zap.WarnLevel)
	logger := PrivacyLogger{log: zap.New(core)}
	correlation := privacy.NewCorrelation()
	logger.Log(correlation, privacy.Code("synthetic-run:00.000.000-0;phone:+56000000000;token:fixture;provider:{fixture}"))
	logger.Log(correlation, privacy.NotFound)
	logger.Log(privacy.Correlation{}, privacy.Unavailable)
	entries := observed.All()
	if len(entries) != 2 {
		t.Fatalf("unexpected log count %d", len(entries))
	}
	for i, want := range []struct {
		code  privacy.Code
		level zap.AtomicLevel
	}{
		{privacy.Internal, zap.NewAtomicLevelAt(zap.ErrorLevel)},
		{privacy.NotFound, zap.NewAtomicLevelAt(zap.WarnLevel)},
	} {
		entry := entries[i]
		fields := entry.ContextMap()
		if entry.Message != "privacy" || entry.Level != want.level.Level() || len(fields) != 2 ||
			fields["code"] != string(want.code) || fields["correlationId"] != string(correlation.ID()) {
			t.Fatalf("unexpected log entry %+v", entry)
		}
	}
}
