package handler

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/getsentry/sentry-go"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/metrics"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/service"
)

// observabilityLogBuffer provides synchronized writes and reads.
type observabilityLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *observabilityLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *observabilityLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// captureLogs replaces the global slog logger temporarily.
// Tests using this helper must not call t.Parallel.
func captureLogs(t *testing.T) *observabilityLogBuffer {
	t.Helper()

	buf := &observabilityLogBuffer{}
	previous := slog.Default()

	logger := slog.New(
		slog.NewJSONHandler(buf, nil),
	)

	slog.SetDefault(logger)

	t.Cleanup(func() {
		slog.SetDefault(previous)
	})

	return buf
}

func decodeObservabilityLog(
	t *testing.T,
	logs *observabilityLogBuffer,
) map[string]any {
	t.Helper()

	var entry map[string]any

	if err := json.Unmarshal(
		[]byte(strings.TrimSpace(logs.String())),
		&entry,
	); err != nil {
		t.Fatalf("expected one valid JSON log entry: %v", err)
	}

	if entry == nil {
		t.Fatal("log entry must not be null")
	}

	return entry
}

func assertObservabilitySecretsAbsent(
	t *testing.T,
	output string,
	secrets ...string,
) {
	t.Helper()

	for i, secret := range secrets {
		if secret != "" && strings.Contains(output, secret) {
			t.Errorf(
				"sensitive fixture #%d leaked into output",
				i+1,
			)
		}
	}
}

func TestAccessLogUsesRouteTemplateAndStaffContext(t *testing.T) {
	gin.SetMode(gin.TestMode)

	logs := captureLogs(t)

	storeID := uuid.New()
	userID := uuid.New()

	const (
		route       = "/public/qr/:token"
		token       = "synthetic-qr-secret"
		ticket      = "synthetic-ws-ticket"
		bearerToken = "synthetic-access-token"
	)

	r := gin.New()
	r.Use(RequestID(), AccessLog())

	r.GET(route, func(c *gin.Context) {
		c.Set(
			staffContextKey,
			&service.AuthenticatedStaff{
				Staff: service.StaffIdentity{
					UserID: userID,
					Store: service.StaffStore{
						ID: storeID,
					},
				},
			},
		)

		c.Status(http.StatusTeapot)
	})

	counter := metrics.HTTPRequests.WithLabelValues(
		http.MethodGet,
		route,
		"418",
	)

	before := testutil.ToFloat64(counter)

	req := httptest.NewRequest(
		http.MethodGet,
		"/public/qr/"+token+"?ticket="+ticket,
		nil,
	)

	req.Header.Set(
		"Authorization",
		"Bearer "+bearerToken,
	)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusTeapot {
		t.Fatalf(
			"HTTP status=%d, want=%d",
			rec.Code,
			http.StatusTeapot,
		)
	}

	assertObservabilitySecretsAbsent(
		t,
		logs.String(),
		token,
		ticket,
		bearerToken,
	)

	entry := decodeObservabilityLog(t, logs)

	if entry["route"] != route {
		t.Error("access log must use the registered route template")
	}

	if entry["status"] != float64(http.StatusTeapot) {
		t.Error("access log contains an incorrect HTTP status")
	}

	if entry["method"] != http.MethodGet {
		t.Error("access log contains an incorrect HTTP method")
	}

	if entry["store_id"] != storeID.String() {
		t.Error("access log contains an incorrect store ID")
	}

	if entry["staff_id"] != userID.String() {
		t.Error("access log contains an incorrect staff ID")
	}

	requestID, ok := entry["request_id"].(string)

	if !ok || strings.TrimSpace(requestID) == "" {
		t.Fatal("request_id must be a non-empty string")
	}

	if got := rec.Header().Get(RequestIDHeader); got != requestID {
		t.Error("response and access log request IDs must match")
	}

	if latency, ok := entry["latency_ms"].(float64); !ok ||
		math.IsNaN(latency) ||
		math.IsInf(latency, 0) ||
		latency < 0 {
		t.Error("latency_ms must be a finite non-negative number")
	}

	if got := testutil.ToFloat64(counter); got != before+1 {
		t.Fatalf(
			"request counter=%v, want=%v",
			got,
			before+1,
		)
	}
}

func TestAccessLogDoesNotLeakUnmatchedRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)

	logs := captureLogs(t)

	const (
		pathToken  = "synthetic-unmatched-path-secret"
		queryToken = "synthetic-unmatched-query-secret"
	)

	r := gin.New()
	r.Use(RequestID(), AccessLog())

	req := httptest.NewRequest(
		http.MethodGet,
		"/unregistered/"+pathToken+"?token="+queryToken,
		nil,
	)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("HTTP status=%d, want=404", rec.Code)
	}

	assertObservabilitySecretsAbsent(
		t,
		logs.String(),
		pathToken,
		queryToken,
	)

	entry := decodeObservabilityLog(t, logs)

	if entry["status"] != float64(http.StatusNotFound) {
		t.Fatal("access log must record HTTP 404")
	}
}

func TestRecoverReturns500AndLogsPanic(t *testing.T) {
	gin.SetMode(gin.TestMode)

	logs := captureLogs(t)

	const panicMessage = "synthetic-internal-panic-detail"

	r := gin.New()
	r.Use(RequestID(), Recover())

	r.GET("/boom", func(c *gin.Context) {
		panic(panicMessage)
	})

	r.GET("/healthy", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	rec := httptest.NewRecorder()

	r.ServeHTTP(
		rec,
		httptest.NewRequest(http.MethodGet, "/boom", nil),
	)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("HTTP status=%d, want=500", rec.Code)
	}

	var body struct {
		Code string `json:"code"`
	}

	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error response: %v", err)
	}

	if body.Code != "INTERNAL_ERROR" {
		t.Fatalf(
			"error code=%q, want INTERNAL_ERROR",
			body.Code,
		)
	}

	assertObservabilitySecretsAbsent(
		t,
		rec.Body.String(),
		panicMessage,
		"goroutine ",
		"runtime/debug.Stack",
	)

	if !strings.HasPrefix(
		rec.Header().Get("Content-Type"),
		"application/json",
	) {
		t.Error("panic recovery must return a JSON error")
	}

	if rec.Header().Get(RequestIDHeader) == "" {
		t.Error("panic response must retain its request ID")
	}

	entry := decodeObservabilityLog(t, logs)

	if entry["msg"] != "panic" {
		t.Fatal("panic recovery must produce a structured panic log")
	}

	if !strings.Contains(logs.String(), panicMessage) {
		t.Fatal("synthetic panic detail was not logged")
	}

	// A recovered panic must not prevent subsequent requests.

	healthy := httptest.NewRecorder()

	r.ServeHTTP(
		healthy,
		httptest.NewRequest(http.MethodGet, "/healthy", nil),
	)

	if healthy.Code != http.StatusOK {
		t.Fatalf(
			"HTTP status after panic=%d, want=200",
			healthy.Code,
		)
	}
}

func TestScrubSentryEventRedactsCredentialsAndPII(t *testing.T) {
	for _, tc := range []struct {
		name          string
		authorization string
		cookie        string
	}{
		{
			"canonical_headers",
			"Authorization",
			"Cookie",
		},
		{
			"lowercase_headers",
			"authorization",
			"cookie",
		},
		{
			"uppercase_headers",
			"AUTHORIZATION",
			"COOKIE",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const (
				jwtSecret     = "synthetic-jwt-secret"
				refreshSecret = "synthetic-refresh-secret"
				ticketSecret  = "synthetic-ticket-secret"
				pinSecret     = "739284"
			)

			ev := &sentry.Event{
				Request: &sentry.Request{
					URL: "https://example.test/api/v1/auth/staff/login",

					QueryString: "ticket=" + ticketSecret,
					Cookies:     "refresh=" + refreshSecret,

					Data: `{"pin":"` + pinSecret + `"}`,

					Headers: map[string]string{
						tc.authorization: "Bearer " + jwtSecret,
						tc.cookie:        "refresh=" + refreshSecret,
						"User-Agent":     "Mozilla/5.0",
						"Content-Type":   "application/json",
					},
				},
			}

			scrubbed := ScrubSentryEvent(ev, nil)

			if scrubbed == nil || scrubbed.Request == nil {
				t.Fatal("scrubber unexpectedly removed the entire request")
			}

			request := scrubbed.Request

			if request.Cookies != "" {
				t.Error("request cookies must be removed")
			}

			if request.QueryString != "" {
				t.Error("query string must be removed")
			}

			if request.Data != "[REDACTED]" {
				t.Error("request body must be redacted")
			}

			for name, value := range request.Headers {
				if strings.EqualFold(name, "Authorization") ||
					strings.EqualFold(name, "Cookie") {
					if value != "[REDACTED]" {
						t.Error("sensitive request header was not redacted")
					}
				}
			}

			if request.Headers["User-Agent"] != "Mozilla/5.0" {
				t.Error("non-sensitive User-Agent must be preserved")
			}

			if request.Headers["Content-Type"] != "application/json" {
				t.Error("non-sensitive Content-Type must be preserved")
			}

			encoded, err := json.Marshal(scrubbed)
			if err != nil {
				t.Fatalf("encode scrubbed event: %v", err)
			}

			assertObservabilitySecretsAbsent(
				t,
				string(encoded),
				jwtSecret,
				refreshSecret,
				ticketSecret,
				pinSecret,
			)
		})
	}
}

func TestScrubSentryEventRedactsBearerTokensInURL(t *testing.T) {
	const (
		pathSecret  = "synthetic-public-path-secret"
		querySecret = "synthetic-url-query-secret"
	)

	routes := []string{
		"/api/v1/public/qr/",
		"/api/v1/public/receipts/",
		"/api/v1/public/split-shares/",
		"/order/",
		"/r/",
		"/bagian/",
	}

	for _, route := range routes {
		t.Run(strings.Trim(route, "/"), func(t *testing.T) {
			ev := &sentry.Event{
				Request: &sentry.Request{
					URL: "https://example.test" +
						route +
						pathSecret +
						"?ticket=" +
						querySecret,

					QueryString: "ticket=" + querySecret,
				},
			}

			scrubbed := ScrubSentryEvent(ev, nil)

			if scrubbed == nil || scrubbed.Request == nil {
				t.Fatal("scrubber returned an empty request")
			}

			encoded, err := json.Marshal(scrubbed)
			if err != nil {
				t.Fatalf("encode Sentry event: %v", err)
			}

			assertObservabilitySecretsAbsent(
				t,
				string(encoded),
				pathSecret,
				querySecret,
			)
		})
	}
}

func TestScrubSentryEventWithoutRequest(t *testing.T) {
	ev := &sentry.Event{
		Message: "background worker failure",
		Level:   sentry.LevelError,
	}

	scrubbed := ScrubSentryEvent(ev, nil)

	if scrubbed == nil {
		t.Fatal("background worker event must not be discarded")
	}

	if scrubbed.Message != ev.Message {
		t.Error("non-sensitive event message must be preserved")
	}

	if scrubbed.Level != sentry.LevelError {
		t.Error("event severity must be preserved")
	}

	if scrubbed.Request != nil {
		t.Error("scrubber must not create an artificial HTTP request")
	}
}
