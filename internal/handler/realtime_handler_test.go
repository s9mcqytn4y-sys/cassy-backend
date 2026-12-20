package handler_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/handler"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/realtime"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/service"
)

// TestWebSocketRequiresTicket verifies ADR-003 F3:
// only a valid WebSocket ticket may authorize a connection.
func TestWebSocketRequiresTicket(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const (
		allowedOrigin = "http://localhost:3000"
		fakeBearer    = "synthetic.jwt.token"
		fakeSecret    = "synthetic-ticket-secret"
	)

	hub := realtime.NewHub([]string{allowedOrigin})

	go hub.Run()
	t.Cleanup(hub.Shutdown)

	// Invalid tickets must be rejected before database access.
	realtimeSvc := service.NewRealtimeService(nil)
	h := handler.NewRealtimeHandler(hub, realtimeSvc)

	r := gin.New()
	r.GET("/ws", h.Connect)

	server := httptest.NewServer(r)
	t.Cleanup(server.Close)

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/ws"

	storeID := uuid.NewString()
	ticketID := uuid.NewString()

	dialer := websocket.Dialer{
		HandshakeTimeout: 3 * time.Second,
	}

	ticketQuery := func(ticket string) string {
		return url.Values{
			"ticket": []string{ticket},
		}.Encode()
	}

	cases := []struct {
		name    string
		query   string
		headers http.Header
	}{
		{
			name: "missing_ticket",
		},
		{
			name:  "empty_ticket",
			query: "ticket=",
		},
		{
			name: "bearer_header_only",
			headers: http.Header{
				"Authorization": []string{"Bearer " + fakeBearer},
			},
		},
		{
			name:  "legacy_token_query",
			query: "token=" + fakeBearer,
		},
		{
			name:  "access_token_query",
			query: "access_token=" + fakeBearer,
		},
		{
			name: "refresh_cookie_only",
			headers: http.Header{
				"Cookie": []string{
					handler.RefreshCookieName + "=" + fakeBearer,
				},
			},
		},
		{
			name:  "malformed_ticket",
			query: ticketQuery("not-a-ticket"),
		},
		{
			name:  "jwt_used_as_ticket",
			query: ticketQuery(fakeBearer),
		},
		{
			name: "nil_store_id",
			query: ticketQuery(
				uuid.Nil.String() + "." + ticketID + "." + fakeSecret,
			),
		},
		{
			name: "invalid_store_uuid",
			query: ticketQuery(
				"invalid-store." + ticketID + "." + fakeSecret,
			),
		},
		{
			name: "missing_store_id",
			query: ticketQuery(
				"." + ticketID + "." + fakeSecret,
			),
		},
		{
			name: "invalid_ticket_uuid",
			query: ticketQuery(
				storeID + ".invalid-ticket." + fakeSecret,
			),
		},
		{
			name: "missing_ticket_id",
			query: ticketQuery(
				storeID + ".." + fakeSecret,
			),
		},
		{
			name: "empty_secret",
			query: ticketQuery(
				storeID + "." + ticketID + ".",
			),
		},
		{
			name:  "whitespace_ticket",
			query: ticketQuery("   "),
		},
		{
			name:  "malformed_ticket_with_bearer_fallback",
			query: ticketQuery("invalid-ticket"),
			headers: http.Header{
				"Authorization": []string{"Bearer " + fakeBearer},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(
				t.Context(),
				5*time.Second,
			)
			defer cancel()

			target := wsURL

			if tc.query != "" {
				target += "?" + tc.query
			}

			headers := make(http.Header)

			for key, values := range tc.headers {
				headers[key] = append([]string(nil), values...)
			}

			headers.Set("Origin", allowedOrigin)

			conn, resp, err := dialer.DialContext(
				ctx,
				target,
				headers,
			)

			if conn != nil {
				_ = conn.Close()
				t.Fatal("unauthorized WebSocket connection accepted")
			}

			if resp == nil {
				t.Fatal("missing HTTP handshake response")
			}
			defer resp.Body.Close()

			if !errors.Is(err, websocket.ErrBadHandshake) {
				t.Fatal("expected rejected WebSocket handshake")
			}

			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf(
					"status=%d, want %d",
					resp.StatusCode,
					http.StatusUnauthorized,
				)
			}

			if resp.Header.Get("Sec-WebSocket-Accept") != "" {
				t.Fatal("unauthorized request received upgrade acceptance")
			}

			body, err := io.ReadAll(
				io.LimitReader(resp.Body, 64*1024),
			)
			if err != nil {
				t.Fatalf("read handshake response: %v", err)
			}

			for _, secret := range []string{
				fakeBearer,
				fakeSecret,
			} {
				if strings.Contains(string(body), secret) {
					t.Fatal("handshake response leaked credential material")
				}
			}
		})
	}
}
