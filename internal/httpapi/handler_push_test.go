package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/orvice/loki-gateway/internal/service"
)

type pushProcessorMock struct{ err error }

func (m *pushProcessorMock) HandlePush(context.Context, []byte, http.Header) error { return m.err }

func TestPushHandlerValidPayload(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	RegisterPushRoutes(r, &pushProcessorMock{})

	req := httptest.NewRequest(http.MethodPost, "/loki/api/v1/push", strings.NewReader(`{"streams":[]}`))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d", w.Code)
	}
}

func TestPushHandlerInvalidPayload(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	RegisterPushRoutes(r, &pushProcessorMock{err: service.ErrInvalidPushPayload})

	req := httptest.NewRequest(http.MethodPost, "/loki/api/v1/push", strings.NewReader(`bad`))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}

func TestPushHandlerInternalError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	RegisterPushRoutes(r, &pushProcessorMock{err: errors.New("boom")})

	req := httptest.NewRequest(http.MethodPost, "/loki/api/v1/push", strings.NewReader(`{"streams":[]}`))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d", w.Code)
	}
}

func TestPushHandlerPayloadTooLarge(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	wrapped := fmt.Errorf("limit: %w", service.ErrWebhookPayloadTooLarge)
	RegisterPushRoutes(r, &pushProcessorMock{err: wrapped})

	req := httptest.NewRequest(http.MethodPost, "/loki/api/v1/push", strings.NewReader(`x`))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413, got %d", w.Code)
	}
}

func TestPushHandlerWebhookUnavailable(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	RegisterPushRoutes(r, &pushProcessorMock{err: fmt.Errorf("x: %w", service.ErrWebhookUnavailable)})

	req := httptest.NewRequest(http.MethodPost, "/loki/api/v1/push", strings.NewReader(`x`))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
		t.Fatalf("expected 503 with Retry-After, got %d", w.Code)
	}
}
