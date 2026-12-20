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
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/handler"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/auth"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/database"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/mailer"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/rbac"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/repository/postgres"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/service"
)

// TestIntegrationOwnerPINGuard verifies owner PIN authorization,
// per-actor limits, atomic store-wide limits, tenant isolation,
// owner account protection, stock integrity, and warning deduplication.
//
// Policy: two failures per actor within ten minutes, with a
// store-wide limit of six failures.
//
// Run against a disposable, fully migrated integration database.
func TestIntegrationOwnerPINGuard(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TEST_APP_DATABASE_URL"))
	migratorDSN := strings.TrimSpace(
		os.Getenv("TEST_MIGRATOR_DATABASE_URL"),
	)

	if dsn == "" || migratorDSN == "" {
		t.Skip("integration database URLs not configured")
	}

	ctx, cancel := context.WithTimeout(
		t.Context(),
		90*time.Second,
	)
	defer cancel()

	db, err := database.NewPostgresDB(&config.Config{
		DatabaseURL: dsn,
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = db.Close()
	})

	migratorDB, err := database.NewPostgresDB(&config.Config{
		DatabaseURL: migratorDSN,
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = migratorDB.Close()
	})

	const (
		ownerPIN   = "482913"
		cashierPIN = "739164"
		wrongPIN   = "915827"

		pinLimit     = 2
		storeLimit   = 6
		initialStock = 5
		updatedStock = 4
	)

	gin.SetMode(gin.TestMode)

	policy := service.AuthPolicy{
		AccessTokenTTL:      15 * time.Minute,
		RefreshTokenTTL:     12 * time.Hour,
		SessionIdleTimeout:  2 * time.Hour,
		MaxSessions:         3,
		PINMaxFailures:      pinLimit,
		PINLockout:          10 * time.Minute,
		MaxConcurrentHashes: 8,
	}

	authSvc := service.NewAuthService(
		db,
		postgres.NewAuthRepository(),
		uuid.NewString()+uuid.NewString(),
		policy,
	)

	ah := handler.NewAuthHandler(authSvc)

	orderRepo := postgres.NewOrderRepository()
	paymentRepo := postgres.NewPaymentRepository()

	opSvc := service.NewOperationalService(
		db,
		orderRepo,
		paymentRepo,
		nil,
		nil,
		nil,
	)

	opSvc.SetPINPolicy(
		policy,
		service.NewEmailService(
			db,
			mailer.LogSender{},
		),
	)

	pos := handler.NewPOSHandler(
		service.NewOrderService(db, orderRepo),
		service.NewPaymentService(db, paymentRepo, orderRepo, nil),
		service.NewSettingsService(db),
	)

	pos.SetOperational(opSvc)

	r := gin.New()

	r.POST("/login", ah.Login)

	r.POST(
		"/pos/products/:id/stock-override",
		ah.RequirePermission(rbac.StockOverride),
		pos.OverrideStock,
	)

	// HTTP helpers.

	call := func(
		path, token string,
		body any,
	) *httptest.ResponseRecorder {
		t.Helper()

		var buf bytes.Buffer

		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode request: %v", err)
		}

		req := httptest.NewRequestWithContext(
			ctx,
			http.MethodPost,
			path,
			&buf,
		)

		req.Header.Set("Content-Type", "application/json")

		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}

		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		return rec
	}

	requireStatus := func(
		res *httptest.ResponseRecorder,
		want int,
	) {
		t.Helper()

		if res.Code != want {
			t.Fatalf(
				"HTTP status=%d, want=%d",
				res.Code,
				want,
			)
		}
	}

	decode := func(
		res *httptest.ResponseRecorder,
		dst any,
	) {
		t.Helper()

		if err := json.Unmarshal(res.Body.Bytes(), dst); err != nil {
			t.Fatalf("decode response: %v", err)
		}
	}

	expect := func(
		res *httptest.ResponseRecorder,
		status int,
		wantCode string,
	) {
		t.Helper()

		requireStatus(res, status)

		var body struct {
			Code string `json:"code"`
		}
		decode(res, &body)

		if body.Code != wantCode {
			t.Fatalf(
				"error code=%q, want=%q",
				body.Code,
				wantCode,
			)
		}
	}

	inStore := func(
		storeID uuid.UUID,
		fn func(tx *sqlx.Tx) error,
	) {
		t.Helper()

		if err := database.WithTenantTx(ctx, db, storeID, fn); err != nil {
			t.Fatalf("tenant transaction: %v", err)
		}
	}

	type fixture struct {
		storeID    uuid.UUID
		ownerID    uuid.UUID
		productID  uuid.UUID
		slug       string
		ownerEmail string
		emails     map[string]string
		users      map[string]uuid.UUID
		tokens     map[string]string
	}

	login := func(
		slug, email, pin string,
	) *httptest.ResponseRecorder {
		t.Helper()

		return call(
			"/login",
			"",
			map[string]string{
				"store_slug": slug,
				"email":      email,
				"pin":        pin,
			},
		)
	}

	loginToken := func(
		slug, email, pin string,
	) string {
		t.Helper()

		res := login(slug, email, pin)
		requireStatus(res, http.StatusOK)

		var body struct {
			AccessToken string `json:"access_token"`
		}
		decode(res, &body)

		if body.AccessToken == "" {
			t.Fatal("login returned an empty access token")
		}

		return body.AccessToken
	}

	newFixture := func(cashiers ...string) fixture {
		t.Helper()

		suffix := uuid.NewString()[:8]

		f := fixture{
			slug:       "pinguard-" + suffix,
			ownerEmail: "owner." + suffix + "@example.test",
			productID:  uuid.New(),
			emails:     make(map[string]string),
			users:      make(map[string]uuid.UUID),
			tokens:     make(map[string]string),
		}

		storeID, ownerID, err := service.BootstrapStore(
			ctx,
			migratorDB,
			service.BootstrapStoreInput{
				Slug:       f.slug,
				StoreName:  "PIN Guard Integration",
				OwnerName:  "Test Owner",
				OwnerEmail: f.ownerEmail,
				PIN:        ownerPIN,
			},
		)
		if err != nil {
			t.Fatalf("bootstrap store: %v", err)
		}

		f.storeID = storeID
		f.ownerID = ownerID
		f.users["owner"] = ownerID
		f.emails["owner"] = f.ownerEmail

		inStore(storeID, func(tx *sqlx.Tx) error {
			for _, name := range cashiers {
				userID := uuid.New()
				email := name + "." + suffix + "@example.test"

				hash, err := auth.HashPIN(cashierPIN)
				if err != nil {
					return err
				}

				_, err = tx.ExecContext(ctx, `
					INSERT INTO users (
						id,
						store_id,
						email,
						full_name,
						role,
						pin_hash,
						is_active,
						pin_set_at
					)
					VALUES (
						$1, $2, $3, $4,
						'cashier', $5, true, NOW()
					)`,
					userID,
					storeID,
					email,
					"Test Cashier "+name,
					hash,
				)
				if err != nil {
					return err
				}

				f.users[name] = userID
				f.emails[name] = email
			}

			_, err := tx.ExecContext(ctx, `
				WITH p AS (
					INSERT INTO products (
						id,
						store_id,
						name,
						base_price,
						is_available,
						track_stock,
						stock_quantity
					)
					VALUES (
						$1, $2, $3, 10000, true, true, $4
					)
					RETURNING store_id, id, base_price
				)
				INSERT INTO product_variants (
					store_id,
					product_id,
					name,
					price,
					is_default
				)
				SELECT
					store_id,
					id,
					'Reguler',
					base_price,
					true
				FROM p`,
				f.productID,
				storeID,
				"PIN Guard "+suffix,
				initialStock,
			)

			return err
		})

		f.tokens["owner"] = loginToken(
			f.slug,
			f.ownerEmail,
			ownerPIN,
		)

		for _, name := range cashiers {
			f.tokens[name] = loginToken(
				f.slug,
				f.emails[name],
				cashierPIN,
			)
		}

		return f
	}

	primary := newFixture("a", "b", "c", "d")
	foreign := newFixture("cashier")

	overrideBody := func(pin string, quantity int) map[string]any {
		return map[string]any{
			"new_quantity": quantity,
			"reason":       "Integration stock count",
			"owner_pin":    pin,
		}
	}

	overridePath := func(f fixture) string {
		return fmt.Sprintf(
			"/pos/products/%s/stock-override",
			f.productID,
		)
	}

	override := func(
		f fixture,
		actor, pin string,
		quantity int,
	) *httptest.ResponseRecorder {
		t.Helper()

		return call(
			overridePath(f),
			f.tokens[actor],
			overrideBody(pin, quantity),
		)
	}

	stock := func(f fixture) int {
		t.Helper()

		var quantity int

		inStore(f.storeID, func(tx *sqlx.Tx) error {
			return tx.GetContext(ctx, &quantity, `
				SELECT stock_quantity
				FROM products
				WHERE store_id = $1 AND id = $2`,
				f.storeID,
				f.productID,
			)
		})

		return quantity
	}

	requireStock := func(f fixture, want int) {
		t.Helper()

		if got := stock(f); got != want {
			t.Fatalf("stock=%d, want=%d", got, want)
		}
	}

	ownerCounter := func(f fixture) (attempts int, locked bool) {
		t.Helper()

		inStore(f.storeID, func(tx *sqlx.Tx) error {
			return tx.QueryRowxContext(ctx, `
				SELECT
					failed_pin_attempts,
					COALESCE(locked_until > NOW(), false)
				FROM users
				WHERE store_id = $1 AND id = $2`,
				f.storeID,
				f.ownerID,
			).Scan(&attempts, &locked)
		})

		return
	}

	warningEmails := func(f fixture) int {
		t.Helper()

		var count int

		inStore(f.storeID, func(tx *sqlx.Tx) error {
			return tx.GetContext(ctx, &count, `
				SELECT COUNT(*)
				FROM email_outbox
				WHERE store_id = $1
				  AND template = $2
				  AND to_email = $3`,
				f.storeID,
				mailer.TemplateOwnerPINAttempts,
				f.ownerEmail,
			)
		})

		return count
	}

	// 1. Establish a valid delegated authorization baseline.

	requireStock(primary, initialStock)

	requireStatus(
		override(primary, "a", ownerPIN, updatedStock),
		http.StatusOK,
	)

	requireStock(primary, updatedStock)

	if attempts, locked := ownerCounter(primary); attempts != 0 || locked {
		t.Fatal("successful delegated approval changed owner login state")
	}

	// 2. Owner's own wrong PIN increments their login failure counter.

	expect(
		override(primary, "owner", wrongPIN, 3),
		http.StatusUnauthorized,
		"INVALID_OWNER_PIN",
	)

	requireStock(primary, updatedStock)

	if attempts, locked := ownerCounter(primary); attempts != 1 || locked {
		t.Fatalf(
			"owner failure counter=%d locked=%v, want=1/false",
			attempts,
			locked,
		)
	}

	// 3. Cashier PIN must never authorize owner-level operations.
	// The cashier reaches its own failure limit without locking the owner.

	expect(
		override(primary, "a", cashierPIN, 3),
		http.StatusUnauthorized,
		"INVALID_OWNER_PIN",
	)

	expect(
		override(primary, "a", wrongPIN, 3),
		http.StatusUnauthorized,
		"INVALID_OWNER_PIN",
	)

	expect(
		override(primary, "a", ownerPIN, 3),
		http.StatusTooManyRequests,
		"PIN_ATTEMPTS_EXCEEDED",
	)

	requireStock(primary, updatedStock)

	if attempts, locked := ownerCounter(primary); attempts != 1 || locked {
		t.Fatal("cashier guesses modified the owner's login failure state")
	}

	// 4. Five accumulated failures remain below the store-wide cap.

	for i := 0; i < pinLimit; i++ {
		expect(
			override(primary, "b", wrongPIN, 3),
			http.StatusUnauthorized,
			"INVALID_OWNER_PIN",
		)
	}

	if warningEmails(primary) != 0 {
		t.Fatal("warning email queued before the store-wide limit")
	}

	// 5. Two concurrent failures compete for the final admission.
	//
	// Current failures: owner 1 + cashier a 2 + cashier b 2 = 5.
	// Only one additional failure may be admitted before the cap of six.

	raw, err := json.Marshal(overrideBody(wrongPIN, 3))
	if err != nil {
		t.Fatalf("encode concurrent request: %v", err)
	}

	start := make(chan struct{})
	done := make(chan *httptest.ResponseRecorder, 2)

	for _, actor := range []string{"c", "d"} {
		token := primary.tokens[actor]

		go func(accessToken string) {
			<-start

			req := httptest.NewRequestWithContext(
				ctx,
				http.MethodPost,
				overridePath(primary),
				bytes.NewReader(raw),
			)

			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(
				"Authorization",
				"Bearer "+accessToken,
			)

			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)

			done <- rec
		}(token)
	}

	close(start)

	var admittedFailure, blocked int

	for i := 0; i < 2; i++ {
		select {
		case rec := <-done:
			switch rec.Code {
			case http.StatusUnauthorized:
				expect(
					rec,
					http.StatusUnauthorized,
					"INVALID_OWNER_PIN",
				)
				admittedFailure++

			case http.StatusTooManyRequests:
				expect(
					rec,
					http.StatusTooManyRequests,
					"OWNER_PIN_STORE_LIMIT",
				)
				blocked++

			default:
				t.Fatalf(
					"unexpected concurrent HTTP status=%d",
					rec.Code,
				)
			}

		case <-ctx.Done():
			t.Fatalf(
				"PIN guard concurrency test timed out: %v",
				ctx.Err(),
			)
		}
	}

	if admittedFailure != 1 || blocked != 1 {
		t.Fatalf(
			"store cap=%d: admitted failures=%d blocked=%d",
			storeLimit,
			admittedFailure,
			blocked,
		)
	}

	// 6. Correct PINs remain blocked after the store cap.

	for _, actor := range []string{"c", "d", "c", "d"} {
		expect(
			override(primary, actor, ownerPIN, 3),
			http.StatusTooManyRequests,
			"OWNER_PIN_STORE_LIMIT",
		)
	}

	requireStock(primary, updatedStock)

	if got := warningEmails(primary); got != 1 {
		t.Fatalf(
			"warning email outbox rows=%d, want=1",
			got,
		)
	}

	if attempts, locked := ownerCounter(primary); attempts != 1 || locked {
		t.Fatal("store-wide limit must not lock the owner's login account")
	}

	// 7. Owner login remains available after the approval limit.

	requireStatus(
		login(
			primary.slug,
			primary.ownerEmail,
			ownerPIN,
		),
		http.StatusOK,
	)

	if _, locked := ownerCounter(primary); locked {
		t.Fatal("owner remained locked after successful login")
	}

	// Successful login must not bypass the store-wide approval limit.

	expect(
		override(primary, "c", ownerPIN, 3),
		http.StatusTooManyRequests,
		"OWNER_PIN_STORE_LIMIT",
	)

	requireStock(primary, updatedStock)

	if warningEmails(primary) != 1 {
		t.Fatal("repeated blocked attempts generated duplicate warnings")
	}

	// 8. The exhausted primary store limit must not affect another tenant.

	requireStock(foreign, initialStock)

	requireStatus(
		override(foreign, "cashier", ownerPIN, updatedStock),
		http.StatusOK,
	)

	requireStock(foreign, updatedStock)
	requireStock(primary, updatedStock)

	if warningEmails(foreign) != 0 {
		t.Fatal("another tenant received an unrelated warning")
	}

	if attempts, locked := ownerCounter(foreign); attempts != 0 || locked {
		t.Fatal("primary tenant failures affected another tenant's owner")
	}

	// 9. Owner self-failures must enforce the configured login lockout.
	// Use the independent tenant to avoid interference from the store cap.

	for i := 0; i < pinLimit; i++ {
		res := override(foreign, "owner", wrongPIN, 3)

		if res.Code < 400 || res.Code >= 500 {
			t.Fatalf(
				"owner wrong PIN returned HTTP %d",
				res.Code,
			)
		}
	}

	if attempts, locked := ownerCounter(foreign); attempts != 0 || !locked {
		t.Fatalf(
			"owner lockout not enforced: attempts=%d locked=%v",
			attempts,
			locked,
		)
	}

	res := login(
		foreign.slug,
		foreign.ownerEmail,
		ownerPIN,
	)

	if res.Code < 400 || res.Code >= 500 {
		t.Fatal("locked owner must not obtain a new login session")
	}

	requireStock(foreign, updatedStock)
}
