package handler_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/handler"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/service"
)

// forgedAlgNoneJWT builds an unsigned alg=none token at runtime so the repo
// carries no literal JWT for secret scanners to flag.
func forgedAlgNoneJWT() string {
	enc := base64.RawURLEncoding
	header := enc.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	payload := enc.EncodeToString([]byte(`{"sub":"admin","role":"owner"}`))
	return header + "." + payload + "."
}

// TestSecurityNegativeRejectsBeforeService verifies TB-2 and TB-3 fail-closed
// guards against auth tampering, CSRF bypass, and invalid financial payloads.
func TestSecurityNegativeRejectsBeforeService(t *testing.T) {
	gin.SetMode(gin.TestMode)
	authSvc := service.NewAuthService(nil, nil, "test-jwt-secret-at-least-32-characters-long", service.AuthPolicy{})
	authHandler := handler.NewAuthHandler(authSvc)
	posHandler := handler.NewPOSHandler(nil, nil, nil)
	guestHandler := handler.NewGuestHandler(nil)

	r := gin.New()
	r.GET("/api/v1/auth/staff/me", authHandler.Me)
	r.POST("/api/v1/pos/orders", authHandler.RequireStaff(), posHandler.CreateOrder)
	r.POST("/api/v1/public/qr/:token/session", guestHandler.StartSession)
	r.POST("/api/v1/public/guest/orders", guestHandler.RequireGuest(), guestHandler.CreateOrder)
	r.POST("/api/v1/public/guest/orders/:id/cancel", guestHandler.RequireGuest(), guestHandler.CancelOrder)

	cases := []struct {
		name    string
		method  string
		path    string
		headers map[string]string
		body    string
		want    int
	}{
		{
			name:    "alg_none_forged_jwt_rejected",
			method:  http.MethodGet,
			path:    "/api/v1/auth/staff/me",
			headers: map[string]string{"Authorization": "Bearer " + forgedAlgNoneJWT()},
			want:    http.StatusUnauthorized,
		},
		{
			name:    "empty_bearer_token_rejected",
			method:  http.MethodGet,
			path:    "/api/v1/auth/staff/me",
			headers: map[string]string{"Authorization": "Bearer    "},
			want:    http.StatusUnauthorized,
		},
		{
			name:    "non_bearer_scheme_rejected",
			method:  http.MethodGet,
			path:    "/api/v1/auth/staff/me",
			headers: map[string]string{"Authorization": "Basic YWRtaW46cGFzcw=="},
			want:    http.StatusUnauthorized,
		},
		{
			name:    "unauthenticated_pos_order_create_blocked",
			method:  http.MethodPost,
			path:    "/api/v1/pos/orders",
			headers: nil,
			body:    `{"idempotency_key":"sec-test-1","order_type":"dine_in","items":[{"product_id":"00000000-0000-0000-0000-000000000001","quantity":1}]}`,
			want:    http.StatusUnauthorized,
		},
		{
			name:    "guest_order_without_csrf_header_blocked",
			method:  http.MethodPost,
			path:    "/api/v1/public/guest/orders",
			headers: nil,
			body:    `{"idempotency_key":"sec-test-2","items":[]}`,
			want:    http.StatusForbidden,
		},
		{
			name:    "guest_cancel_without_csrf_header_blocked",
			method:  http.MethodPost,
			path:    "/api/v1/public/guest/orders/" + uuid.New().String() + "/cancel",
			headers: nil,
			body:    `{}`,
			want:    http.StatusForbidden,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Fatalf("%s: got HTTP %d (%s), want %d", tc.name, w.Code, w.Body.String(), tc.want)
			}
		})
	}
}

// TestMidtransWebhookAmountTamperSignatureRejected verifies that a signature
// computed for one gross_amount is rejected when an attacker alters gross_amount.
func TestMidtransWebhookAmountTamperSignatureRejected(t *testing.T) {
	serverKey := "SB-Mid-server-security-negative-key"
	r := setupTestWebhookRouter(serverKey, serverKey)
	orderID := uuid.New().String()

	// Signature generated for Rp 50.000, but payload claims Rp 100.
	sigForOriginal := computeSignature(orderID, "200", "50000.00", serverKey)
	payload := map[string]string{
		"order_id":           orderID,
		"status_code":        "200",
		"gross_amount":       "100.00",
		"signature_key":      sigForOriginal,
		"transaction_status": "settlement",
	}
	raw, _ := json.Marshal(payload)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/payments/midtrans/webhook", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 Unauthorized for tampered gross_amount signature, got %d (%s)", w.Code, w.Body.String())
	}
}
