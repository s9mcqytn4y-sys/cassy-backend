package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/s9mcqytn4y-sys/cassy-backend/internal/config"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/domain"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/handler"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/database"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/rbac"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/realtime"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/repository/postgres"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/service"
)

// TestQueueDisplayIntegration verifies owner-managed display tokens,
// tenant isolation, public queue privacy, realtime ticket authorization,
// token revocation, audit logging, and active display limits.
//
// The test uses isolated synthetic stores in a disposable integration
// database. It does not depend on development seed accounts.
//
// Realtime assertions cover ticket redemption, channel authorization,
// event replay, and grant validity. They do not verify the physical
// WebSocket connection lifecycle or live event delivery.
func TestQueueDisplayIntegration(t *testing.T) {
	const (
		testPIN       = "482913"
		testPhone     = "+6281299990000"
		testSecret    = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		publicURL     = "https://order.example.test/"
		displayLimit  = 10
		testTimeout   = 2 * time.Minute
		cleanupPeriod = 10 * time.Second
	)

	dsn := strings.TrimSpace(
		os.Getenv("TEST_APP_DATABASE_URL"),
	)

	migratorDSN := strings.TrimSpace(
		os.Getenv("TEST_MIGRATOR_DATABASE_URL"),
	)

	if dsn == "" {
		t.Skip("TEST_APP_DATABASE_URL not configured")
	}

	if migratorDSN == "" {
		t.Fatal("TEST_MIGRATOR_DATABASE_URL must be configured")
	}

	ctx, cancel := context.WithTimeout(
		t.Context(),
		testTimeout,
	)
	defer cancel()

	// Open the runtime database connection.
	db, err := database.NewPostgresDB(
		&config.Config{
			DatabaseURL: dsn,
		},
	)
	if err != nil {
		t.Fatal("cannot open integration runtime database")
	}

	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close runtime database: %v", err)
		}
	})

	// Open the migrator connection for fixture provisioning only.
	migratorDB, err := database.NewPostgresDB(
		&config.Config{
			DatabaseURL: migratorDSN,
		},
	)
	if err != nil {
		t.Fatal("cannot open integration migrator database")
	}

	t.Cleanup(func() {
		if err := migratorDB.Close(); err != nil {
			t.Errorf("close migrator database: %v", err)
		}
	})

	// Ensure that RLS tests are not accidentally executed with
	// a privileged database role.
	var runtimeRole struct {
		Name      string `db:"rolname"`
		Superuser bool   `db:"rolsuper"`
		BypassRLS bool   `db:"rolbypassrls"`
	}

	if err := db.GetContext(
		ctx,
		&runtimeRole,
		`
		SELECT rolname, rolsuper, rolbypassrls
		FROM pg_roles
		WHERE rolname = current_user
		`,
	); err != nil {
		t.Fatalf("inspect runtime database role: %v", err)
	}

	if runtimeRole.Name != "cassy_app" ||
		runtimeRole.Superuser ||
		runtimeRole.BypassRLS {
		t.Fatal("integration test requires cassy_app without RLS bypass")
	}

	var appDBName, migratorDBName string

	if err := db.GetContext(
		ctx,
		&appDBName,
		`SELECT current_database()`,
	); err != nil {
		t.Fatalf("inspect runtime database name: %v", err)
	}

	if err := migratorDB.GetContext(
		ctx,
		&migratorDBName,
		`SELECT current_database()`,
	); err != nil {
		t.Fatalf("inspect migrator database name: %v", err)
	}

	if appDBName != migratorDBName {
		t.Fatal("runtime and migrator must target the same test database name")
	}

	// Create isolated tenant fixtures.
	type storeFixture struct {
		ID         uuid.UUID
		OwnerID    uuid.UUID
		Slug       string
		OwnerEmail string
	}

	suffix := strings.ToLower(uuid.NewString()[:8])

	bootstrapStore := func(label string) storeFixture {
		t.Helper()

		slug := "queue-test-" + label + "-" + suffix
		email := "owner." + label + "." + suffix + "@example.test"

		storeID, ownerID, err := service.BootstrapStore(
			ctx,
			migratorDB,
			service.BootstrapStoreInput{
				Slug:       slug,
				StoreName:  "Queue Test " + label,
				OwnerName:  "Synthetic Owner",
				OwnerEmail: email,
				PIN:        testPIN,
			},
		)
		if err != nil {
			t.Fatalf("bootstrap store %s: %v", label, err)
		}

		if storeID == uuid.Nil || ownerID == uuid.Nil {
			t.Fatal("bootstrap returned an empty identifier")
		}

		return storeFixture{
			ID:         storeID,
			OwnerID:    ownerID,
			Slug:       slug,
			OwnerEmail: email,
		}
	}

	storeA := bootstrapStore("a")
	storeB := bootstrapStore("b")

	cashierEmail := "cashier." + suffix + "@example.test"

	result, err := migratorDB.ExecContext(
		ctx,
		`
		INSERT INTO users (
			store_id,
			email,
			full_name,
			role,
			pin_hash,
			is_active,
			pin_set_at
		)
		SELECT
			store_id,
			$3,
			'Synthetic Cashier',
			'cashier',
			pin_hash,
			TRUE,
			NOW()
		FROM users
		WHERE store_id = $1
		  AND id = $2
		`,
		storeA.ID,
		storeA.OwnerID,
		cashierEmail,
	)
	if err != nil {
		t.Fatalf("create cashier fixture: %v", err)
	}

	affected, err := result.RowsAffected()
	if err != nil {
		t.Fatalf("inspect cashier fixture: %v", err)
	}

	if affected != 1 {
		t.Fatalf("expected one cashier fixture, got %d", affected)
	}

	// Configure the service and HTTP handler layer.
	gin.SetMode(gin.TestMode)

	authSvc := service.NewAuthService(
		db,
		postgres.NewAuthRepository(),
		testSecret,
		service.AuthPolicy{
			AccessTokenTTL:      15 * time.Minute,
			RefreshTokenTTL:     12 * time.Hour,
			SessionIdleTimeout:  2 * time.Hour,
			MaxSessions:         3,
			PINMaxFailures:      5,
			PINLockout:          15 * time.Minute,
			MaxConcurrentHashes: 8,
		},
	)

	ah := handler.NewAuthHandler(authSvc)

	rt := service.NewRealtimeService(db)

	displaySvc := service.NewDisplayService(db)
	displaySvc.PublicURL = publicURL

	dh := handler.NewDisplayHandler(displaySvc, rt)

	router := gin.New()

	router.POST("/login", ah.Login)

	displays := router.Group(
		"/store/display-tokens",
		ah.RequirePermission(rbac.StoreSettingsManage),
	)

	displays.GET("", dh.ListTokens)
	displays.POST("", dh.CreateToken)
	displays.POST("/:id/revoke", dh.RevokeToken)

	router.GET("/public/queue", dh.Queue)
	router.POST("/public/queue/ws-ticket", dh.IssueTicket)

	// Perform direct in-process HTTP requests.
	request := func(
		requestCtx context.Context,
		method string,
		path string,
		auth string,
		body any,
	) (*httptest.ResponseRecorder, error) {
		var payload []byte

		if body != nil {
			encoded, err := json.Marshal(body)
			if err != nil {
				return nil, err
			}

			payload = encoded
		}

		req := httptest.NewRequestWithContext(
			requestCtx,
			method,
			path,
			bytes.NewReader(payload),
		)

		if body != nil {
			req.Header.Set(
				"Content-Type",
				"application/json",
			)
		}

		if auth != "" {
			req.Header.Set("Authorization", auth)
		}

		recorder := httptest.NewRecorder()

		router.ServeHTTP(recorder, req)

		return recorder, nil
	}

	call := func(
		t *testing.T,
		method string,
		path string,
		auth string,
		body any,
	) *httptest.ResponseRecorder {
		t.Helper()

		res, err := request(
			ctx,
			method,
			path,
			auth,
			body,
		)
		if err != nil {
			t.Fatalf("encode HTTP request: %v", err)
		}

		return res
	}

	requireStatus := func(
		t *testing.T,
		res *httptest.ResponseRecorder,
		want int,
	) {
		t.Helper()

		if res.Code != want {
			t.Fatalf(
				"HTTP status = %d, want %d",
				res.Code,
				want,
			)
		}
	}

	decode := func(
		t *testing.T,
		res *httptest.ResponseRecorder,
		target any,
	) {
		t.Helper()

		if err := json.Unmarshal(
			res.Body.Bytes(),
			target,
		); err != nil {
			t.Fatalf("decode HTTP response: %v", err)
		}
	}

	login := func(
		t *testing.T,
		slug string,
		email string,
	) string {
		t.Helper()

		res := call(
			t,
			http.MethodPost,
			"/login",
			"",
			map[string]string{
				"store_slug": slug,
				"email":      email,
				"pin":        testPIN,
			},
		)

		requireStatus(t, res, http.StatusOK)

		var session struct {
			AccessToken string `json:"access_token"`
		}

		decode(t, res, &session)

		if strings.TrimSpace(session.AccessToken) == "" {
			t.Fatal("login returned an empty access token")
		}

		return "Bearer " + session.AccessToken
	}

	ownerA := login(t, storeA.Slug, storeA.OwnerEmail)
	ownerB := login(t, storeB.Slug, storeB.OwnerEmail)
	cashier := login(t, storeA.Slug, cashierEmail)

	inStore := func(
		t *testing.T,
		storeID uuid.UUID,
		fn func(tx *sqlx.Tx) error,
	) {
		t.Helper()

		if err := database.WithTenantTx(
			ctx,
			db,
			storeID,
			fn,
		); err != nil {
			t.Fatalf("tenant transaction failed: %v", err)
		}
	}

	revokePath := func(id uuid.UUID) string {
		return fmt.Sprintf(
			"/store/display-tokens/%s/revoke",
			id,
		)
	}

	createDisplay := func(
		t *testing.T,
		auth string,
		name string,
	) service.DisplayToken {
		t.Helper()

		res := call(
			t,
			http.MethodPost,
			"/store/display-tokens",
			auth,
			map[string]string{
				"name": name,
			},
		)

		requireStatus(t, res, http.StatusCreated)

		var token service.DisplayToken

		decode(t, res, &token)

		if token.ID == uuid.Nil {
			t.Fatal("display creation returned an empty ID")
		}

		// Cleanup must use a separate context because t.Context()
		// may already be cancelled when cleanup begins.
		t.Cleanup(func() {
			cleanupCtx, cleanupCancel := context.WithTimeout(
				context.Background(),
				cleanupPeriod,
			)
			defer cleanupCancel()

			res, err := request(
				cleanupCtx,
				http.MethodPost,
				revokePath(token.ID),
				auth,
				nil,
			)
			if err != nil {
				t.Errorf("display cleanup request failed: %v", err)
				return
			}

			if res.Code != http.StatusNoContent {
				t.Errorf(
					"display cleanup status = %d, want %d",
					res.Code,
					http.StatusNoContent,
				)
			}
		})

		if strings.TrimSpace(token.Token) == "" {
			t.Fatal("display creation returned an empty token")
		}

		return token
	}

	// Create read-model fixtures without invoking payment services.
	// These fixtures do not represent complete financial transactions.
	secretName := "Synthetic Guest " + suffix

	createOrder := func(
		storeID uuid.UUID,
		status string,
		paymentStatus string,
		queueNumber string,
	) uuid.UUID {
		t.Helper()

		id := uuid.New()

		inStore(t, storeID, func(tx *sqlx.Tx) error {
			_, err := tx.ExecContext(
				ctx,
				`
				INSERT INTO orders (
					id,
					store_id,
					idempotency_key,
					request_hash,
					order_number,
					queue_number,
					customer_name,
					customer_phone,
					order_type,
					status,
					payment_status,
					subtotal_amount,
					total_amount
				)
				VALUES (
					$1, $2, $3, $4,
					$5, $6, $7, $8,
					'takeaway',
					$9, $10,
					30000, 30000
				)
				`,
				id,
				storeID,
				"queue-test-"+id.String(),
				strings.Repeat("d", 64),
				"TV-"+id.String()[:8],
				queueNumber,
				secretName,
				testPhone,
				status,
				paymentStatus,
			)

			return err
		})

		return id
	}

	upperSuffix := strings.ToUpper(suffix[:5])

	readyQueue := "R" + upperSuffix
	unpaidQueue := "U" + upperSuffix
	foreignQueue := "F" + upperSuffix

	readyOrder := createOrder(
		storeA.ID,
		"ready",
		"paid",
		readyQueue,
	)

	createOrder(
		storeA.ID,
		"pending_payment",
		"unpaid",
		unpaidQueue,
	)

	createOrder(
		storeB.ID,
		"ready",
		"paid",
		foreignQueue,
	)

	// Walk decoded JSON objects without assuming a specific
	// response envelope.
	var walkObjects func(any, func(map[string]any))

	walkObjects = func(
		value any,
		visit func(map[string]any),
	) {
		switch v := value.(type) {
		case map[string]any:
			visit(v)

			for _, child := range v {
				walkObjects(child, visit)
			}

		case []any:
			for _, child := range v {
				walkObjects(child, visit)
			}
		}
	}

	decodeDocument := func(
		t *testing.T,
		raw []byte,
	) any {
		t.Helper()

		var document any

		if err := json.Unmarshal(raw, &document); err != nil {
			t.Fatalf("invalid JSON document: %v", err)
		}

		return document
	}

	assertQueuePrivacy := func(
		t *testing.T,
		raw []byte,
		document any,
	) {
		t.Helper()

		for _, secret := range []string{
			secretName,
			testPhone,
		} {
			if bytes.Contains(raw, []byte(secret)) {
				t.Fatal("queue response contains private fixture data")
			}
		}

		forbiddenFields := map[string]struct{}{
			"customer":        {},
			"customer_id":     {},
			"customer_name":   {},
			"customer_phone":  {},
			"customer_email":  {},
			"email":           {},
			"phone":           {},
			"subtotal_amount": {},
			"total_amount":    {},
			"payment_amount":  {},
			"pin":             {},
			"pin_hash":        {},
			"access_token":    {},
			"refresh_token":   {},
			"display_token":   {},
			"credential_hash": {},
		}

		walkObjects(document, func(object map[string]any) {
			for field := range object {
				if _, forbidden := forbiddenFields[field]; forbidden {
					t.Errorf(
						"queue response exposes forbidden field %q",
						field,
					)
				}
			}
		})
	}

	countQueue := func(
		document any,
		number string,
		status string,
	) int {
		count := 0

		walkObjects(document, func(object map[string]any) {
			actualNumber, _ := object["queue_number"].(string)
			actualStatus, _ := object["status"].(string)

			if actualNumber == number &&
				(status == "" || actualStatus == status) {
				count++
			}
		})

		return count
	}

	t.Run("OwnerCreatesAndListsCashierCannot", func(t *testing.T) {
		res := call(
			t,
			http.MethodPost,
			"/store/display-tokens",
			cashier,
			map[string]string{"name": "Unauthorized TV"},
		)

		requireStatus(t, res, http.StatusForbidden)

		res = call(
			t,
			http.MethodGet,
			"/store/display-tokens",
			cashier,
			nil,
		)

		requireStatus(t, res, http.StatusForbidden)

		res = call(
			t,
			http.MethodPost,
			"/store/display-tokens",
			ownerA,
			map[string]string{"name": "  "},
		)

		requireStatus(
			t,
			res,
			http.StatusUnprocessableEntity,
		)

		tv := createDisplay(t, ownerA, "TV Kasir")

		prefix := storeA.ID.String() + "."

		if !strings.HasPrefix(tv.Token, prefix) ||
			len(tv.Token) <= len(prefix) {
			t.Fatal("display token has an invalid store binding")
		}

		expectedURL := publicURL + "antrean#t=" + tv.Token

		if tv.DisplayURL != expectedURL {
			t.Fatal("invalid display URL")
		}

		res = call(
			t,
			http.MethodGet,
			"/store/display-tokens",
			ownerA,
			nil,
		)

		requireStatus(t, res, http.StatusOK)

		if bytes.Contains(
			res.Body.Bytes(),
			[]byte(tv.Token),
		) {
			t.Fatal("display list exposes its raw token")
		}

		document := decodeDocument(t, res.Body.Bytes())

		found := false

		walkObjects(document, func(object map[string]any) {
			if _, exists := object["display_url"]; exists {
				t.Error("display list exposes display_url")
			}

			if value, exists := object["token"]; exists &&
				value != nil &&
				value != "" {
				t.Error("display list exposes token data")
			}

			if object["id"] == tv.ID.String() {
				found = true
			}
		})

		if !found {
			t.Fatal("created display is missing from owner list")
		}
	})

	t.Run("QueueShowsPaidOrdersWithoutPrivateData", func(t *testing.T) {
		tv := createDisplay(t, ownerA, "Queue Privacy TV")

		auth := "Display " + tv.Token

		res := call(
			t,
			http.MethodGet,
			"/public/queue",
			"",
			nil,
		)

		requireStatus(t, res, http.StatusUnauthorized)

		res = call(
			t,
			http.MethodGet,
			"/public/queue",
			"Bearer "+tv.Token,
			nil,
		)

		requireStatus(t, res, http.StatusUnauthorized)

		res = call(
			t,
			http.MethodGet,
			"/public/queue",
			auth,
			nil,
		)

		requireStatus(t, res, http.StatusOK)

		document := decodeDocument(t, res.Body.Bytes())

		root, ok := document.(map[string]any)
		if !ok {
			t.Fatal("expected queue response JSON object")
		}

		timezone, ok := root["store_timezone"].(string)
		if !ok || strings.TrimSpace(timezone) == "" {
			t.Fatal("queue response is missing store_timezone")
		}

		assertQueuePrivacy(t, res.Body.Bytes(), document)

		if count := countQueue(document, readyQueue, "ready"); count != 1 {
			t.Errorf("ready queue entry count = %d, want 1", count)
		}

		if countQueue(document, unpaidQueue, "") != 0 {
			t.Error("unpaid order is visible in the public queue")
		}

		if countQueue(document, foreignQueue, "") != 0 {
			t.Error("foreign tenant order is visible in the public queue")
		}

		var lastSeen *time.Time

		inStore(t, storeA.ID, func(tx *sqlx.Tx) error {
			return tx.GetContext(
				ctx,
				&lastSeen,
				`
				SELECT last_seen_at
				FROM display_tokens
				WHERE store_id = $1
				  AND id = $2
				`,
				storeA.ID,
				tv.ID,
			)
		})

		if lastSeen == nil || lastSeen.IsZero() {
			t.Fatal("queue access did not update last_seen_at")
		}
	})

	t.Run("CrossTenantIsolation", func(t *testing.T) {
		tvA := createDisplay(t, ownerA, "Tenant A TV")
		tvB := createDisplay(t, ownerB, "Tenant B TV")

		prefix := storeA.ID.String() + "."

		if !strings.HasPrefix(tvA.Token, prefix) {
			t.Fatal("unexpected display token format")
		}

		forged := storeB.ID.String() + "." +
			strings.TrimPrefix(tvA.Token, prefix)

		res := call(
			t,
			http.MethodGet,
			"/public/queue",
			"Display "+forged,
			nil,
		)

		requireStatus(t, res, http.StatusUnauthorized)

		res = call(
			t,
			http.MethodGet,
			"/public/queue",
			"Display "+tvB.Token,
			nil,
		)

		requireStatus(t, res, http.StatusOK)

		document := decodeDocument(t, res.Body.Bytes())

		assertQueuePrivacy(t, res.Body.Bytes(), document)

		if countQueue(document, foreignQueue, "ready") != 1 {
			t.Error("tenant B cannot see its own ready order")
		}

		if countQueue(document, readyQueue, "") != 0 {
			t.Error("tenant B can see tenant A order")
		}

		res = call(
			t,
			http.MethodPost,
			revokePath(tvB.ID),
			ownerA,
			nil,
		)

		requireStatus(t, res, http.StatusNotFound)

		// A rejected cross-tenant revoke must not invalidate
		// the legitimate display.
		res = call(
			t,
			http.MethodGet,
			"/public/queue",
			"Display "+tvB.Token,
			nil,
		)

		requireStatus(t, res, http.StatusOK)
	})

	t.Run("RealtimeTicketIsSingleUseAndQueueOnly", func(t *testing.T) {
		tv := createDisplay(t, ownerA, "Realtime TV")

		res := call(
			t,
			http.MethodPost,
			"/public/queue/ws-ticket",
			"",
			nil,
		)

		requireStatus(t, res, http.StatusUnauthorized)

		res = call(
			t,
			http.MethodPost,
			"/public/queue/ws-ticket",
			"Display "+tv.Token,
			nil,
		)

		requireStatus(t, res, http.StatusCreated)

		var ticket service.WSTicket

		decode(t, res, &ticket)

		if strings.TrimSpace(ticket.Ticket) == "" {
			t.Fatal("server issued an empty WebSocket ticket")
		}

		grant, err := rt.Redeem(ctx, ticket.Ticket)
		if err != nil {
			t.Fatal("cannot redeem WebSocket ticket")
		}

		if grant == nil {
			t.Fatal("ticket redemption returned a nil grant")
		}

		if len(grant.Channels) != 1 ||
			grant.Channels[0] != realtime.ChannelQueue {
			t.Fatal("display grant must authorize only the queue channel")
		}

		if grant.DisplayTokenID == nil ||
			*grant.DisplayTokenID != tv.ID {
			t.Fatal("grant is not bound to its display token")
		}

		live, err := rt.Alive(ctx, grant)
		if err != nil {
			t.Fatalf("inspect grant validity: %v", err)
		}

		if !live {
			t.Fatal("newly issued grant must be active")
		}

		if _, err := rt.Redeem(ctx, ticket.Ticket); err == nil {
			t.Fatal("WebSocket ticket can be redeemed more than once")
		}

		payload, err := json.Marshal(map[string]any{
			"customer_name":  secretName,
			"customer_phone": testPhone,
			"total_amount":   int64(30000),
		})
		if err != nil {
			t.Fatalf("encode outbox fixture: %v", err)
		}

		var lastSeq int64

		inStore(t, storeA.ID, func(tx *sqlx.Tx) error {
			if err := tx.GetContext(
				ctx,
				&lastSeq,
				`
				SELECT COALESCE(MAX(store_seq), 0)
				FROM outbox_events
				WHERE store_id = $1
				`,
				storeA.ID,
			); err != nil {
				return err
			}

			return postgres.NewOrderRepository().InsertOutboxEvent(
				ctx,
				tx,
				&domain.OutboxEvent{
					ID:            uuid.New(),
					StoreID:       storeA.ID,
					EventType:     "kds.ticket_updated",
					AggregateType: "order",
					AggregateID:   readyOrder.String(),
					Payload:       string(payload),
					CreatedAt:     time.Now().UTC(),
				},
			)
		})

		messages, err := rt.Replay(
			ctx,
			storeA.ID,
			grant.Channels,
			lastSeq,
		)
		if err != nil {
			t.Fatalf("queue event replay: %v", err)
		}

		found := 0

		for _, message := range messages {
			if message.Type != "queue.updated" {
				t.Errorf(
					"unexpected event type %q on public queue",
					message.Type,
				)
			}

			raw, err := json.Marshal(message)
			if err != nil {
				t.Fatalf("encode replayed event: %v", err)
			}

			document := decodeDocument(t, raw)

			assertQueuePrivacy(t, raw, document)

			found += countQueue(
				document,
				readyQueue,
				"ready",
			)
		}

		if found != 1 {
			t.Fatalf(
				"expected one projected ready event, got %d",
				found,
			)
		}
	})

	t.Run("RevocationInvalidatesAccessAndGrant", func(t *testing.T) {
		tv := createDisplay(t, ownerA, "Revocation TV")

		auth := "Display " + tv.Token

		res := call(
			t,
			http.MethodPost,
			"/public/queue/ws-ticket",
			auth,
			nil,
		)

		requireStatus(t, res, http.StatusCreated)

		var ticket service.WSTicket

		decode(t, res, &ticket)

		if ticket.Ticket == "" {
			t.Fatal("empty WebSocket ticket")
		}

		grant, err := rt.Redeem(ctx, ticket.Ticket)
		if err != nil || grant == nil {
			t.Fatal("cannot redeem display ticket")
		}

		res = call(
			t,
			http.MethodPost,
			revokePath(tv.ID),
			ownerA,
			nil,
		)

		requireStatus(t, res, http.StatusNoContent)

		// Repeated revocation must be idempotent.
		res = call(
			t,
			http.MethodPost,
			revokePath(tv.ID),
			ownerA,
			nil,
		)

		requireStatus(t, res, http.StatusNoContent)

		res = call(
			t,
			http.MethodPost,
			revokePath(uuid.New()),
			ownerA,
			nil,
		)

		requireStatus(t, res, http.StatusNotFound)

		res = call(
			t,
			http.MethodGet,
			"/public/queue",
			auth,
			nil,
		)

		requireStatus(t, res, http.StatusUnauthorized)

		res = call(
			t,
			http.MethodPost,
			"/public/queue/ws-ticket",
			auth,
			nil,
		)

		requireStatus(t, res, http.StatusUnauthorized)

		live, err := rt.Alive(ctx, grant)
		if err != nil {
			t.Fatalf("inspect revoked grant: %v", err)
		}

		if live {
			t.Fatal("revoked display grant remains active")
		}

		var audit struct {
			Created int `db:"created_count"`
			Revoked int `db:"revoked_count"`
		}

		inStore(t, storeA.ID, func(tx *sqlx.Tx) error {
			return tx.GetContext(
				ctx,
				&audit,
				`
				SELECT
					COUNT(*) FILTER (
						WHERE action = 'DISPLAY_TOKEN_CREATED'
					) AS created_count,
					COUNT(*) FILTER (
						WHERE action = 'DISPLAY_TOKEN_REVOKED'
					) AS revoked_count
				FROM audit_logs
				WHERE store_id = $1
				  AND reference_id = $2
				`,
				storeA.ID,
				tv.ID.String(),
			)
		})

		if audit.Created != 1 || audit.Revoked != 1 {
			t.Fatalf(
				"unexpected audit counts: created=%d revoked=%d",
				audit.Created,
				audit.Revoked,
			)
		}
	})

	t.Run("ActiveDisplayLimitAndQuotaReuse", func(t *testing.T) {
		// The enterprise plan has no subscription quota, so this tests the display service cap.
		if _, err := migratorDB.ExecContext(ctx, `UPDATE platform_tenant_registry
			SET plan_code = 'enterprise_whitelabel', subscription_status = 'active'
			WHERE store_id = $1`, storeA.ID); err != nil {
			t.Fatal(err)
		}
		var active int

		inStore(t, storeA.ID, func(tx *sqlx.Tx) error {
			return tx.GetContext(
				ctx,
				&active,
				`
				SELECT COUNT(*)
				FROM display_tokens
				WHERE store_id = $1
				  AND revoked_at IS NULL
				`,
				storeA.ID,
			)
		})

		if active != 0 {
			t.Fatalf(
				"expected an empty active display quota, got %d",
				active,
			)
		}

		tokens := make(
			[]service.DisplayToken,
			0,
			displayLimit,
		)

		for i := 0; i < displayLimit; i++ {
			token := createDisplay(
				t,
				ownerA,
				fmt.Sprintf("Quota TV %d", i+1),
			)

			tokens = append(tokens, token)
		}

		res := call(
			t,
			http.MethodPost,
			"/store/display-tokens",
			ownerA,
			map[string]string{
				"name": "Quota Overflow TV",
			},
		)

		requireStatus(t, res, http.StatusConflict)

		var response struct {
			Code string `json:"code"`
		}

		decode(t, res, &response)

		if response.Code != "DISPLAY_TOKEN_LIMIT" {
			t.Error("unexpected display quota error code")
		}

		// Revocation must release one active display slot.
		res = call(
			t,
			http.MethodPost,
			revokePath(tokens[0].ID),
			ownerA,
			nil,
		)

		requireStatus(t, res, http.StatusNoContent)

		replacement := createDisplay(
			t,
			ownerA,
			"Replacement TV",
		)

		if replacement.ID == tokens[0].ID {
			t.Fatal("replacement display must have a new ID")
		}

		inStore(t, storeA.ID, func(tx *sqlx.Tx) error {
			return tx.GetContext(
				ctx,
				&active,
				`
				SELECT COUNT(*)
				FROM display_tokens
				WHERE store_id = $1
				  AND revoked_at IS NULL
				`,
				storeA.ID,
			)
		})

		if active != displayLimit {
			t.Fatalf(
				"active display count = %d, want %d",
				active,
				displayLimit,
			)
		}
	})
}
