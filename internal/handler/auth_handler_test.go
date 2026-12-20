package handler_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/s9mcqytn4y-sys/cassy-backend/internal/handler"
)

// TestAuthHandlerRejectsBeforeService verifies that malformed or
// unauthorized requests are rejected before reaching the authentication
// service.
//
// A nil service is intentional: unexpected service access must fail
// the test rather than silently accepting an invalid request.
func TestAuthHandlerRejectsBeforeService(t *testing.T) {
	previousMode := gin.Mode()
	gin.SetMode(gin.TestMode)

	t.Cleanup(func() {
		gin.SetMode(previousMode)
	})

	h := handler.NewAuthHandler(nil)

	router := gin.New()
	router.POST("/api/v1/auth/staff/login", h.Login)
	router.POST("/api/v1/auth/staff/refresh", h.Refresh)
	router.POST("/api/v1/auth/staff/logout", h.Logout)
	router.GET("/api/v1/auth/staff/me", h.Me)

	tests := []struct {
		name       string
		method     string
		path       string
		body       string
		headers    map[string]string
		wantStatus int
		wantCode   string
	}{
		{
			name:       "login_malformed_json",
			method:     http.MethodPost,
			path:       "/api/v1/auth/staff/login",
			body:       `{"store_slug":`,
			wantStatus: http.StatusBadRequest,
			wantCode:   "INVALID_REQUEST",
		},
		{
			name:       "login_empty_body",
			method:     http.MethodPost,
			path:       "/api/v1/auth/staff/login",
			wantStatus: http.StatusBadRequest,
			wantCode:   "INVALID_REQUEST",
		},
		{
			name:       "login_missing_pin",
			method:     http.MethodPost,
			path:       "/api/v1/auth/staff/login",
			body:       `{"store_slug":"central-cafe","email":"staff@cassy.example"}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   "INVALID_REQUEST",
		},
		{
			name:       "login_missing_email",
			method:     http.MethodPost,
			path:       "/api/v1/auth/staff/login",
			body:       `{"store_slug":"central-cafe","pin":"482913"}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   "INVALID_REQUEST",
		},
		{
			name:       "login_missing_store_slug",
			method:     http.MethodPost,
			path:       "/api/v1/auth/staff/login",
			body:       `{"email":"staff@cassy.example","pin":"482913"}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   "INVALID_REQUEST",
		},
		{
			name:       "login_invalid_pin_type",
			method:     http.MethodPost,
			path:       "/api/v1/auth/staff/login",
			body:       `{"store_slug":"central-cafe","email":"staff@cassy.example","pin":482913}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   "INVALID_REQUEST",
		},
		{
			name:   "refresh_without_csrf_header",
			method: http.MethodPost,
			path:   "/api/v1/auth/staff/refresh",
			headers: map[string]string{
				"Cookie": handler.RefreshCookieName + "=test-token",
			},
			wantStatus: http.StatusForbidden,
			wantCode:   "CSRF_HEADER_REQUIRED",
		},
		{
			name:   "refresh_with_invalid_csrf_header",
			method: http.MethodPost,
			path:   "/api/v1/auth/staff/refresh",
			headers: map[string]string{
				"Cookie":           handler.RefreshCookieName + "=test-token",
				handler.CSRFHeader: "0",
			},
			wantStatus: http.StatusForbidden,
			wantCode:   "CSRF_HEADER_REQUIRED",
		},
		{
			name:   "refresh_without_cookie",
			method: http.MethodPost,
			path:   "/api/v1/auth/staff/refresh",
			headers: map[string]string{
				handler.CSRFHeader: "1",
			},
			wantStatus: http.StatusUnauthorized,
			wantCode:   "SESSION_INVALID",
		},
		{
			name:   "refresh_with_empty_cookie",
			method: http.MethodPost,
			path:   "/api/v1/auth/staff/refresh",
			headers: map[string]string{
				handler.CSRFHeader: "1",
				"Cookie":           handler.RefreshCookieName + "=",
			},
			wantStatus: http.StatusUnauthorized,
			wantCode:   "SESSION_INVALID",
		},
		{
			name:       "logout_without_csrf_header",
			method:     http.MethodPost,
			path:       "/api/v1/auth/staff/logout",
			wantStatus: http.StatusForbidden,
			wantCode:   "CSRF_HEADER_REQUIRED",
		},
		{
			name:   "logout_with_invalid_csrf_header",
			method: http.MethodPost,
			path:   "/api/v1/auth/staff/logout",
			headers: map[string]string{
				handler.CSRFHeader: "0",
			},
			wantStatus: http.StatusForbidden,
			wantCode:   "CSRF_HEADER_REQUIRED",
		},
		{
			name:       "me_without_bearer",
			method:     http.MethodGet,
			path:       "/api/v1/auth/staff/me",
			wantStatus: http.StatusUnauthorized,
			wantCode:   "UNAUTHENTICATED",
		},
		{
			name:   "me_with_unsupported_auth_scheme",
			method: http.MethodGet,
			path:   "/api/v1/auth/staff/me",
			headers: map[string]string{
				"Authorization": "Basic dGVzdDp0ZXN0",
			},
			wantStatus: http.StatusUnauthorized,
			wantCode:   "UNAUTHENTICATED",
		},
		{
			name:   "me_with_empty_bearer",
			method: http.MethodGet,
			path:   "/api/v1/auth/staff/me",
			headers: map[string]string{
				"Authorization": "Bearer",
			},
			wantStatus: http.StatusUnauthorized,
			wantCode:   "UNAUTHENTICATED",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(
				tt.method,
				tt.path,
				strings.NewReader(tt.body),
			).WithContext(t.Context())

			req.Header.Set("Accept", "application/json")

			if tt.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}

			for key, value := range tt.headers {
				req.Header.Set(key, value)
			}

			recorder := httptest.NewRecorder()

			router.ServeHTTP(recorder, req)

			assertAuthHandlerError(
				t,
				recorder,
				tt.wantStatus,
				tt.wantCode,
			)
		})
	}

	t.Run("logout_without_cookie_is_idempotent", func(t *testing.T) {
		// Logout must remain safe when the client has already removed
		// its refresh cookie or has no active refresh session.
		for range 2 {
			req := httptest.NewRequest(
				http.MethodPost,
				"/api/v1/auth/staff/logout",
				nil,
			).WithContext(t.Context())

			req.Header.Set(handler.CSRFHeader, "1")

			recorder := httptest.NewRecorder()

			router.ServeHTTP(recorder, req)

			if recorder.Code != http.StatusNoContent {
				t.Fatalf(
					"logout status = %d, want %d",
					recorder.Code,
					http.StatusNoContent,
				)
			}

			if recorder.Body.Len() != 0 {
				t.Fatal("HTTP 204 logout response must not contain a body")
			}

			response := recorder.Result()
			cookies := response.Cookies()

			if err := response.Body.Close(); err != nil {
				t.Fatalf("close logout response body: %v", err)
			}

			var refreshCookie *http.Cookie
			matches := 0

			for _, cookie := range cookies {
				if cookie.Name == handler.RefreshCookieName {
					refreshCookie = cookie
					matches++
				}
			}

			if matches != 1 || refreshCookie == nil {
				t.Fatalf(
					"expected exactly one refresh cookie, got %d",
					matches,
				)
			}

			if refreshCookie.Value != "" {
				t.Error("cleared refresh cookie must have an empty value")
			}

			// net/http parses the wire representation Max-Age=0
			// as a negative MaxAge, indicating immediate deletion.
			if refreshCookie.MaxAge >= 0 {
				t.Error("refresh cookie must expire immediately")
			}

			if !refreshCookie.HttpOnly {
				t.Error("refresh cookie must be HttpOnly")
			}

			if !refreshCookie.Secure {
				t.Error("refresh cookie must be Secure")
			}

			if refreshCookie.SameSite != http.SameSiteStrictMode {
				t.Error("refresh cookie must use SameSite=Strict")
			}

			if refreshCookie.Path != "/api/v1/auth/staff" {
				t.Errorf(
					"refresh cookie path = %q, want /api/v1/auth/staff",
					refreshCookie.Path,
				)
			}

			if refreshCookie.Domain != "" {
				t.Error("refresh cookie must remain host-only")
			}
		}
	})
}

// TestRequestIDAndBodyLimit verifies request correlation and bounded
// request-body consumption independently of application services.
func TestRequestIDAndBodyLimit(t *testing.T) {
	previousMode := gin.Mode()
	gin.SetMode(gin.TestMode)

	t.Cleanup(func() {
		gin.SetMode(previousMode)
	})

	const bodyLimit = 16

	router := gin.New()

	router.Use(
		handler.RequestID(),
		handler.LimitBody(bodyLimit),
	)

	router.POST("/echo", func(c *gin.Context) {
		_, err := io.ReadAll(c.Request.Body)

		if err != nil {
			var maxBytesErr *http.MaxBytesError

			if errors.As(err, &maxBytesErr) {
				c.Status(http.StatusRequestEntityTooLarge)
				return
			}

			c.Status(http.StatusInternalServerError)
			return
		}

		c.Status(http.StatusOK)
	})

	t.Run("request_id", func(t *testing.T) {
		tests := []struct {
			name      string
			requestID string
			preserve  bool
		}{
			{
				name:      "valid_inbound_id",
				requestID: "nginx-req-12345678",
				preserve:  true,
			},
			{
				name:      "valid_uuid",
				requestID: uuid.NewString(),
				preserve:  true,
			},
			{
				name: "missing_id",
			},
			{
				name:      "whitespace_only",
				requestID: "   ",
			},
			{
				name:      "embedded_whitespace",
				requestID: "invalid request id",
			},
			{
				name:      "header_injection",
				requestID: "bad id\r\nX-Injected: 1",
			},
			{
				name:      "control_character",
				requestID: "invalid\x00request",
			},
			{
				name:      "excessively_long_id",
				requestID: strings.Repeat("x", 4096),
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				req := httptest.NewRequest(
					http.MethodPost,
					"/echo",
					strings.NewReader("small"),
				).WithContext(t.Context())

				if tt.requestID != "" {
					req.Header.Set(
						handler.RequestIDHeader,
						tt.requestID,
					)
				}

				recorder := httptest.NewRecorder()

				router.ServeHTTP(recorder, req)

				if recorder.Code != http.StatusOK {
					t.Fatalf(
						"status = %d, want %d",
						recorder.Code,
						http.StatusOK,
					)
				}

				got := recorder.Header().Get(
					handler.RequestIDHeader,
				)

				if tt.preserve {
					if got != tt.requestID {
						t.Fatalf(
							"valid request ID was not preserved: got %q, want %q",
							got,
							tt.requestID,
						)
					}

					return
				}

				assertGeneratedRequestID(t, got)

				if got == tt.requestID {
					t.Fatal("invalid request ID was preserved")
				}

				if recorder.Header().Get("X-Injected") != "" {
					t.Fatal("unexpected injected response header")
				}
			})
		}
	})

	t.Run("generated_request_ids_are_distinct", func(t *testing.T) {
		seen := make(map[string]struct{}, 16)

		for range 16 {
			req := httptest.NewRequest(
				http.MethodPost,
				"/echo",
				nil,
			).WithContext(t.Context())

			recorder := httptest.NewRecorder()

			router.ServeHTTP(recorder, req)

			if recorder.Code != http.StatusOK {
				t.Fatalf(
					"status = %d, want %d",
					recorder.Code,
					http.StatusOK,
				)
			}

			id := recorder.Header().Get(
				handler.RequestIDHeader,
			)

			assertGeneratedRequestID(t, id)

			if _, exists := seen[id]; exists {
				t.Fatalf("duplicate generated request ID: %q", id)
			}

			seen[id] = struct{}{}
		}
	})

	t.Run("body_limit", func(t *testing.T) {
		tests := []struct {
			name          string
			body          string
			unknownLength bool
			wantStatus    int
		}{
			{
				name:       "empty_body",
				wantStatus: http.StatusOK,
			},
			{
				name:       "below_limit",
				body:       strings.Repeat("x", bodyLimit-1),
				wantStatus: http.StatusOK,
			},
			{
				name:       "exact_limit",
				body:       strings.Repeat("x", bodyLimit),
				wantStatus: http.StatusOK,
			},
			{
				name:       "one_byte_above_limit",
				body:       strings.Repeat("x", bodyLimit+1),
				wantStatus: http.StatusRequestEntityTooLarge,
			},
			{
				name:       "oversized_body",
				body:       strings.Repeat("x", bodyLimit*4),
				wantStatus: http.StatusRequestEntityTooLarge,
			},
			{
				name:          "unknown_length_below_limit",
				body:          strings.Repeat("x", bodyLimit-1),
				unknownLength: true,
				wantStatus:    http.StatusOK,
			},
			{
				name:          "unknown_length_exact_limit",
				body:          strings.Repeat("x", bodyLimit),
				unknownLength: true,
				wantStatus:    http.StatusOK,
			},
			{
				name:          "unknown_length_above_limit",
				body:          strings.Repeat("x", bodyLimit+1),
				unknownLength: true,
				wantStatus:    http.StatusRequestEntityTooLarge,
			},
			{
				name:       "multibyte_body_exact_limit",
				body:       strings.Repeat("é", bodyLimit/2),
				wantStatus: http.StatusOK,
			},
			{
				name:       "multibyte_body_above_limit",
				body:       strings.Repeat("é", bodyLimit/2+1),
				wantStatus: http.StatusRequestEntityTooLarge,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				req := httptest.NewRequest(
					http.MethodPost,
					"/echo",
					strings.NewReader(tt.body),
				).WithContext(t.Context())

				if tt.unknownLength {
					req.ContentLength = -1
					req.Header.Del("Content-Length")
				}

				const requestID = "nginx-req-12345678"

				req.Header.Set(
					handler.RequestIDHeader,
					requestID,
				)

				recorder := httptest.NewRecorder()

				router.ServeHTTP(recorder, req)

				if recorder.Code != tt.wantStatus {
					t.Fatalf(
						"body length = %d bytes; status = %d, want %d",
						len(tt.body),
						recorder.Code,
						tt.wantStatus,
					)
				}

				if got := recorder.Header().Get(
					handler.RequestIDHeader,
				); got != requestID {
					t.Fatalf(
						"request ID = %q, want %q",
						got,
						requestID,
					)
				}
			})
		}
	})

	t.Run("oversized_body_with_invalid_request_id", func(t *testing.T) {
		req := httptest.NewRequest(
			http.MethodPost,
			"/echo",
			strings.NewReader(
				strings.Repeat("x", bodyLimit*4),
			),
		).WithContext(t.Context())

		req.Header.Set(
			handler.RequestIDHeader,
			"bad id\r\nX-Injected: 1",
		)

		recorder := httptest.NewRecorder()

		router.ServeHTTP(recorder, req)

		if recorder.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf(
				"status = %d, want %d",
				recorder.Code,
				http.StatusRequestEntityTooLarge,
			)
		}

		assertGeneratedRequestID(
			t,
			recorder.Header().Get(handler.RequestIDHeader),
		)

		if recorder.Header().Get("X-Injected") != "" {
			t.Fatal("unexpected injected response header")
		}
	})
}

// assertAuthHandlerError checks the structured API error contract
// instead of searching for an arbitrary substring in the response.
func assertAuthHandlerError(
	t testing.TB,
	recorder *httptest.ResponseRecorder,
	wantStatus int,
	wantCode string,
) {
	t.Helper()

	var response struct {
		Code string `json:"code"`
	}

	if err := json.Unmarshal(
		recorder.Body.Bytes(),
		&response,
	); err != nil {
		t.Fatalf(
			"HTTP %d returned an invalid JSON error response: %v",
			recorder.Code,
			err,
		)
	}

	if recorder.Code != wantStatus {
		t.Errorf(
			"HTTP status = %d, want %d",
			recorder.Code,
			wantStatus,
		)
	}

	if response.Code != wantCode {
		t.Errorf(
			"error code = %q, want %q",
			response.Code,
			wantCode,
		)
	}
}

// assertGeneratedRequestID verifies that the middleware generated
// a canonical, non-zero UUID rather than an arbitrary 36-byte string.
func assertGeneratedRequestID(t testing.TB, value string) {
	t.Helper()

	id, err := uuid.Parse(value)
	if err != nil {
		t.Fatalf("generated request ID is not a valid UUID: %q", value)
	}

	if id == uuid.Nil {
		t.Fatal("generated request ID must not be a zero UUID")
	}

	if id.String() != value {
		t.Fatalf(
			"generated request ID is not in canonical UUID format: %q",
			value,
		)
	}
}
