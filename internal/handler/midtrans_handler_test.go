package handler_test

import (
	"bytes"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/config"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/handler"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/midtrans"
)

const testMidtransWebhookPath = "/api/v1/payments/midtrans/webhook"

// The API credential and webhook signature credential must be
// configured independently.
func setupTestWebhookRouter(
	serverKey string,
	signatureSecretKey string,
) *gin.Engine {
	gin.SetMode(gin.TestMode)

	cfg := &config.Config{
		MidtransServerKey:          serverKey,
		MidtransSignatureSecretKey: signatureSecretKey,
		MidtransIsProduction:       false,
	}

	client := midtrans.NewClient(cfg)
	webhook := handler.NewMidtransHandler(client, nil)

	r := gin.New()

	r.POST(
		testMidtransWebhookPath,
		webhook.HandleWebhook,
	)

	return r
}

// computeSignature preserves the original amount representation.
// Example: "25000.00" must not be normalized before verification.
func computeSignature(
	orderID string,
	statusCode string,
	grossAmount string,
	signatureSecretKey string,
) string {
	raw := orderID +
		statusCode +
		grossAmount +
		signatureSecretKey

	sum := sha512.Sum512([]byte(raw))

	return hex.EncodeToString(sum[:])
}

// TestMidtransWebhookEdgeCases checks request validation,
// signature verification, monetary input validation,
// payload boundaries, and unavailable persistence.
//
// A nil payment service deliberately prevents durable processing.
// Valid notifications must not receive a successful acknowledgement.
func TestMidtransWebhookEdgeCases(t *testing.T) {
	const (
		serverKey = "synthetic-midtrans-api-key"

		signatureSecretKey = "synthetic-midtrans-signature-secret"

		wrongSecretKey = "synthetic-unrelated-signature-secret"

		maxBodyBytes = 64 << 10

		statusCode  = "200"
		grossAmount = "25000.00"
	)

	r := setupTestWebhookRouter(
		serverKey,
		signatureSecretKey,
	)

	orderID := uuid.NewString()

	payload := func(
		id string,
		code string,
		amount string,
		secret string,
	) map[string]string {
		return map[string]string{
			"order_id":           id,
			"status_code":        code,
			"gross_amount":       amount,
			"transaction_status": "settlement",
			"currency":           "IDR",
			"signature_key": computeSignature(
				id,
				code,
				amount,
				secret,
			),
		}
	}

	marshal := func(
		t *testing.T,
		body any,
	) []byte {
		t.Helper()

		data, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("encode webhook payload: %v", err)
		}

		return data
	}

	post := func(
		t *testing.T,
		body []byte,
	) *httptest.ResponseRecorder {
		t.Helper()

		req := httptest.NewRequestWithContext(
			t.Context(),
			http.MethodPost,
			testMidtransWebhookPath,
			bytes.NewReader(body),
		)

		req.Header.Set("Content-Type", "application/json")

		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		return rec
	}

	requireStatus := func(
		t *testing.T,
		rec *httptest.ResponseRecorder,
		want int,
	) {
		t.Helper()

		if rec.Code != want {
			t.Fatalf(
				"HTTP status=%d, want=%d",
				rec.Code,
				want,
			)
		}

		for _, secret := range []string{
			serverKey,
			signatureSecretKey,
			wrongSecretKey,
		} {
			if strings.Contains(rec.Body.String(), secret) {
				t.Fatal("webhook response leaked a credential")
			}
		}
	}

	validPayload := func() map[string]string {
		return payload(
			orderID,
			statusCode,
			grossAmount,
			signatureSecretKey,
		)
	}

	t.Run("PayloadSizeBoundary", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			size int
			want int
		}{
			{
				name: "below_limit",
				size: maxBodyBytes - 1,
				want: http.StatusServiceUnavailable,
			},
			{
				name: "exact_limit",
				size: maxBodyBytes,
				want: http.StatusServiceUnavailable,
			},
			{
				name: "above_limit",
				size: maxBodyBytes + 1,
				want: http.StatusRequestEntityTooLarge,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				body := validPayload()
				body["future_field"] = ""

				base := marshal(t, body)
				padding := tc.size - len(base)

				if padding < 0 {
					t.Fatal("invalid size-boundary fixture")
				}

				body["future_field"] = strings.Repeat(
					"A",
					padding,
				)

				data := marshal(t, body)

				if len(data) != tc.size {
					t.Fatalf(
						"payload size=%d, want=%d",
						len(data),
						tc.size,
					)
				}

				requireStatus(t, post(t, data), tc.want)
			})
		}
	})

	t.Run("MalformedJSON", func(t *testing.T) {
		cases := []struct {
			name string
			body string
		}{
			{"empty", ""},
			{"malformed", "{invalid-json"},
			{"truncated", `{"order_id":`},
			{"invalid_array", `[]`},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				requireStatus(
					t,
					post(t, []byte(tc.body)),
					http.StatusBadRequest,
				)
			})
		}
	})

	t.Run("InvalidOrderID", func(t *testing.T) {
		for _, invalidID := range []string{
			"",
			"x",
			"xy",
		} {
			body := payload(
				invalidID,
				statusCode,
				grossAmount,
				signatureSecretKey,
			)

			requireStatus(
				t,
				post(t, marshal(t, body)),
				http.StatusBadRequest,
			)
		}
	})

	t.Run("InvalidSignature", func(t *testing.T) {
		cases := []struct {
			name      string
			signature string
		}{
			{
				name:      "malformed_signature",
				signature: "invalid-signature",
			},
			{
				name:      "incorrect_sha512_digest",
				signature: strings.Repeat("0", 128),
			},
			{
				name: "unrelated_signature_secret",
				signature: computeSignature(
					orderID,
					statusCode,
					grossAmount,
					wrongSecretKey,
				),
			},
			{
				name: "api_server_key_is_not_signature_secret",
				signature: computeSignature(
					orderID,
					statusCode,
					grossAmount,
					serverKey,
				),
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				body := validPayload()
				body["signature_key"] = tc.signature

				requireStatus(
					t,
					post(t, marshal(t, body)),
					http.StatusUnauthorized,
				)
			})
		}
	})

	t.Run("TamperedSignedFields", func(t *testing.T) {
		cases := []struct {
			field string
			value string
		}{
			{"order_id", uuid.NewString()},
			{"status_code", "201"},
			{"gross_amount", "99000.00"},
		}

		for _, tc := range cases {
			t.Run(tc.field, func(t *testing.T) {
				body := validPayload()

				// Modify a signed field without recomputing the signature.
				body[tc.field] = tc.value

				requireStatus(
					t,
					post(t, marshal(t, body)),
					http.StatusUnauthorized,
				)
			})
		}
	})

	t.Run("RejectsInvalidMonetaryValues", func(t *testing.T) {
		cases := []struct {
			name   string
			amount string
		}{
			{"fractional_rupiah", "25000.50"},
			{"negative_amount", "-25000.00"},
			{"non_numeric", "invalid"},
			{"integer_overflow", "9223372036854775808.00"},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				body := payload(
					orderID,
					statusCode,
					tc.amount,
					signatureSecretKey,
				)

				requireStatus(
					t,
					post(t, marshal(t, body)),
					http.StatusBadRequest,
				)
			})
		}
	})

	t.Run("UnknownProviderFieldsAreForwardCompatible", func(t *testing.T) {
		body := validPayload()

		body["future_provider_field"] = "future-value"

		rec := post(t, marshal(t, body))

		requireStatus(
			t,
			rec,
			http.StatusServiceUnavailable,
		)

		if got := rec.Header().Get("Retry-After"); got != "60" {
			t.Fatalf("Retry-After=%q, want=60", got)
		}
	})

	t.Run("ValidSignatureWithoutPersistenceFailsClosed", func(t *testing.T) {
		data := marshal(t, validPayload())

		for i := 0; i < 2; i++ {
			rec := post(t, data)

			requireStatus(
				t,
				rec,
				http.StatusServiceUnavailable,
			)

			if got := rec.Header().Get("Retry-After"); got != "60" {
				t.Fatalf(
					"attempt %d: Retry-After=%q, want=60",
					i+1,
					got,
				)
			}
		}
	})
}

func TestHealthHandler_LivenessAndReadiness(t *testing.T) {
	gin.SetMode(gin.TestMode)

	r := gin.New()

	const serviceName = "Cassy POS Backend"

	environments := []struct {
		name      string
		readiness int
	}{
		{
			name:      "development",
			readiness: http.StatusOK,
		},
		{
			name:      "staging",
			readiness: http.StatusServiceUnavailable,
		},
		{
			name:      "production",
			readiness: http.StatusServiceUnavailable,
		},
	}

	for _, env := range environments {
		h := handler.NewHealthHandler(
			serviceName,
			env.name,
		)

		r.GET(
			"/"+env.name+"/health/live",
			h.Liveness,
		)

		r.GET(
			"/"+env.name+"/health/ready",
			h.Check,
		)
	}

	for _, env := range environments {
		t.Run(env.name, func(t *testing.T) {
			cases := []struct {
				name string
				path string
				want int
			}{
				{
					name: "liveness",
					path: "/" + env.name + "/health/live",
					want: http.StatusOK,
				},
				{
					name: "readiness_without_database",
					path: "/" + env.name + "/health/ready",
					want: env.readiness,
				},
			}

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					req := httptest.NewRequestWithContext(
						t.Context(),
						http.MethodGet,
						tc.path,
						nil,
					)

					rec := httptest.NewRecorder()
					r.ServeHTTP(rec, req)

					if rec.Code != tc.want {
						t.Fatalf(
							"HTTP status=%d, want=%d",
							rec.Code,
							tc.want,
						)
					}

					if !json.Valid(rec.Body.Bytes()) {
						t.Fatal("health response must contain valid JSON")
					}

					if !strings.HasPrefix(
						rec.Header().Get("Content-Type"),
						"application/json",
					) {
						t.Fatal("health response must use application/json")
					}
				})
			}
		})
	}
}
