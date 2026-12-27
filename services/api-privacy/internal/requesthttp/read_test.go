package requesthttp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
)

func TestReadHandlerRejectsUnsupportedMethod(t *testing.T) {
	handler := NewReadHandler(func(context.Context, privacy.Ref, domain.ReadSession) (domain.RequestView, error) {
		t.Fatal("unsupported method reached the reader")
		return domain.RequestView{}, nil
	})
	request := httptest.NewRequest(http.MethodHead, "/", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	assertOpenAPIResponse(t, readPath, http.MethodGet, response)
	if response.Code != http.StatusMethodNotAllowed || response.Header().Get("Allow") != http.MethodGet ||
		response.Header().Get("Cache-Control") != "no-store" || response.Body.Len() != 0 {
		t.Fatal("unexpected response to unsupported method")
	}
}

func TestReadHandlerSanitizesUnexpectedError(t *testing.T) {
	const privateCause = "synthetic-private-cause"
	handler := NewReadHandler(func(context.Context, privacy.Ref, domain.ReadSession) (domain.RequestView, error) {
		return domain.RequestView{ID: privateCause}, errors.New(privateCause)
	})
	session := domain.ReadSession{Actor: privacy.NewCorrelation().ID(), ID: privacy.NewCorrelation().ID(), Version: 1, Kind: domain.ReadOperator}
	request := httptest.NewRequestWithContext(WithReadSession(context.Background(), session), http.MethodGet, "/", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	assertOpenAPIResponse(t, readPath, http.MethodGet, response)

	var envelope struct {
		Code privacy.Code `json:"code"`
	}
	if response.Code != http.StatusInternalServerError || response.Header().Get("Cache-Control") != "no-store" ||
		json.Unmarshal(response.Body.Bytes(), &envelope) != nil || envelope.Code != privacy.Internal ||
		strings.Contains(response.Body.String(), privateCause) {
		t.Fatal("unexpected internal error response")
	}
}
