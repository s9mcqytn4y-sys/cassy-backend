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
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/rbac"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/repository/postgres"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/service"
)

// TestIntegrationManagerRole verifies K-04 manager authorization,
// delegated PIN approval, stock integrity, tenant isolation,
// owner-only permission boundaries, and blind cash count.
//
// Run against a disposable, fully migrated integration database.
func TestIntegrationManagerRole(t *testing.T) {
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

	gin.SetMode(gin.TestMode)

	policy := service.AuthPolicy{
		AccessTokenTTL:      15 * time.Minute,
		RefreshTokenTTL:     12 * time.Hour,
		SessionIdleTimeout:  2 * time.Hour,
		MaxSessions:         3,
		PINMaxFailures:      5,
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

	opSvc.SetPINPolicy(policy, nil)

	pos := handler.NewPOSHandler(
		service.NewOrderService(db, orderRepo),
		service.NewPaymentService(db, paymentRepo, orderRepo, nil),
		service.NewSettingsService(db),
	)

	pos.SetOperational(opSvc)

	sh := handler.NewShiftHandler(
		service.NewShiftService(db),
	)

	r := gin.New()

	r.POST("/login", ah.Login)

	r.POST(
		"/pos/products/:id/stock-override",
		ah.RequirePermission(rbac.StockOverride),
		pos.OverrideStock,
	)

	r.POST(
		"/pos/shifts",
		ah.RequirePermission(rbac.ShiftOpen),
		sh.OpenShift,
	)

	r.GET(
		"/pos/shifts/:id/x-report",
		ah.RequireStaff(),
		sh.GetXReport,
	)

	r.POST(
		"/pos/shifts/:id/force-close",
		ah.RequirePermission(rbac.ShiftForceClose),
		sh.ForceCloseShift,
	)

	r.GET(
		"/owner-only",
		ah.RequirePermission(rbac.StoreSettingsManage),
		func(c *gin.Context) {
			c.Status(http.StatusNoContent)
		},
	)

	r.GET(
		"/force-close-gate",
		ah.RequirePermission(rbac.ShiftForceClose),
		func(c *gin.Context) {
			c.Status(http.StatusNoContent)
		},
	)

	// HTTP helpers.

	request := func(
		t *testing.T,
		requestCtx context.Context,
		method, path, token string,
		body any,
	) *httptest.ResponseRecorder {
		t.Helper()

		var buf bytes.Buffer

		if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatalf("encode request: %v", err)
			}
		}

		req := httptest.NewRequestWithContext(
			requestCtx,
			method,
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

	call := func(
		t *testing.T,
		method, path, token string,
		body any,
	) *httptest.ResponseRecorder {
		t.Helper()

		return request(t, ctx, method, path, token, body)
	}

	requireStatus := func(
		t *testing.T,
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
		t *testing.T,
		res *httptest.ResponseRecorder,
		dst any,
	) {
		t.Helper()

		if err := json.Unmarshal(res.Body.Bytes(), dst); err != nil {
			t.Fatalf("decode response: %v", err)
		}
	}

	// Isolated tenant fixtures.

	suffix := uuid.NewString()[:8]
	slug := "manager-" + suffix
	foreignSlug := "foreign-" + suffix

	email := func(name string) string {
		return name + "." + suffix + "@example.test"
	}

	const (
		ownerPIN        = "482913"
		managerPIN      = "739164"
		cashierPIN      = "528307"
		foreignOwnerPIN = "618427"
		wrongPIN        = "891573"
	)

	storeID, _, err := service.BootstrapStore(
		ctx,
		migratorDB,
		service.BootstrapStoreInput{
			Slug:       slug,
			StoreName:  "Kafe Manajer",
			OwnerName:  "Test Owner",
			OwnerEmail: email("owner"),
			PIN:        ownerPIN,
		},
	)
	if err != nil {
		t.Fatalf("bootstrap primary store: %v", err)
	}

	foreignStoreID, _, err := service.BootstrapStore(
		ctx,
		migratorDB,
		service.BootstrapStoreInput{
			Slug:       foreignSlug,
			StoreName:  "Foreign Integration Store",
			OwnerName:  "Foreign Test Owner",
			OwnerEmail: email("foreign-owner"),
			PIN:        foreignOwnerPIN,
		},
	)
	if err != nil {
		t.Fatalf("bootstrap foreign store: %v", err)
	}

	if foreignStoreID == storeID {
		t.Fatal("tenant fixtures must have distinct IDs")
	}

	productID := uuid.New()

	err = database.WithTenantTx(
		ctx,
		db,
		storeID,
		func(tx *sqlx.Tx) error {
			for _, user := range []struct {
				name string
				role string
				pin  string
			}{
				{"manager", "manager", managerPIN},
				{"cashier", "cashier", cashierPIN},
			} {
				hash, err := auth.HashPIN(user.pin)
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
					VALUES ($1, $2, $3, $4, $5, $6, true, NOW())`,
					uuid.New(),
					storeID,
					email(user.name),
					"Test "+user.name,
					user.role,
					hash,
				)
				if err != nil {
					return err
				}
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
					VALUES ($1, $2, $3, 10000, true, true, 5)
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
				productID,
				storeID,
				"Manager "+suffix,
			)

			return err
		},
	)
	if err != nil {
		t.Fatalf("seed primary store: %v", err)
	}

	login := func(t *testing.T, storeSlug, name, pin string) string {
		t.Helper()

		res := call(t, http.MethodPost, "/login", "", map[string]string{
			"store_slug": storeSlug,
			"email":      email(name),
			"pin":        pin,
		})

		requireStatus(t, res, http.StatusOK)

		var session struct {
			AccessToken string `json:"access_token"`
		}

		decode(t, res, &session)

		if session.AccessToken == "" {
			t.Fatal("login returned an empty access token")
		}

		return session.AccessToken
	}

	managerToken := login(t, slug, "manager", managerPIN)
	cashierToken := login(t, slug, "cashier", cashierPIN)
	ownerToken := login(t, slug, "owner", ownerPIN)

	foreignToken := login(
		t,
		foreignSlug,
		"foreign-owner",
		foreignOwnerPIN,
	)

	stock := func(t *testing.T) int {
		t.Helper()

		var quantity int

		err := database.WithTenantTx(
			ctx,
			db,
			storeID,
			func(tx *sqlx.Tx) error {
				return tx.GetContext(ctx, &quantity, `
					SELECT stock_quantity
					FROM products
					WHERE store_id = $1 AND id = $2`,
					storeID,
					productID,
				)
			},
		)

		if err != nil {
			t.Fatalf("read stock: %v", err)
		}

		return quantity
	}

	requireStock := func(t *testing.T, want int) {
		t.Helper()

		if got := stock(t); got != want {
			t.Fatalf("stock=%d, want=%d", got, want)
		}
	}

	override := func(
		t *testing.T,
		token string,
		quantity int,
		approverPIN string,
	) *httptest.ResponseRecorder {
		t.Helper()

		body := map[string]any{
			"new_quantity": quantity,
			"reason":       "Integration stock count",
		}

		if approverPIN != "" {
			body["owner_pin"] = approverPIN
		}

		return call(
			t,
			http.MethodPost,
			fmt.Sprintf("/pos/products/%s/stock-override", productID),
			token,
			body,
		)
	}

	requireInvalidPIN := func(
		t *testing.T,
		res *httptest.ResponseRecorder,
	) {
		t.Helper()

		requireStatus(t, res, http.StatusUnauthorized)

		var body struct {
			Code string `json:"code"`
		}
		decode(t, res, &body)

		if body.Code != "INVALID_OWNER_PIN" {
			t.Fatalf(
				"error code=%q, want INVALID_OWNER_PIN",
				body.Code,
			)
		}
	}

	requireStock(t, 5)

	t.Run("ManagerPINAuthorisesCashierOverride", func(t *testing.T) {
		res := override(t, cashierToken, 4, managerPIN)

		requireStatus(t, res, http.StatusOK)
		requireStock(t, 4)
	})

	t.Run("InvalidApproverPINDoesNotChangeStock", func(t *testing.T) {
		cases := []struct {
			name string
			pin  string
		}{
			{"cashier_pin", cashierPIN},
			{"wrong_pin", wrongPIN},
			{"foreign_owner_pin", foreignOwnerPIN},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				before := stock(t)

				res := override(t, cashierToken, 3, tc.pin)

				requireInvalidPIN(t, res)
				requireStock(t, before)
			})
		}
	})

	t.Run("ManagerActsWithOwnPIN", func(t *testing.T) {
		res := override(t, managerToken, 2, managerPIN)

		requireStatus(t, res, http.StatusOK)
		requireStock(t, 2)
	})

	t.Run("OwnerRetainsOverrideAuthority", func(t *testing.T) {
		res := override(t, ownerToken, 6, ownerPIN)

		requireStatus(t, res, http.StatusOK)
		requireStock(t, 6)
	})

	t.Run("UnauthenticatedOverrideIsRejected", func(t *testing.T) {
		before := stock(t)

		res := override(t, "", 99, managerPIN)

		requireStatus(t, res, http.StatusUnauthorized)
		requireStock(t, before)
	})

	t.Run("CrossTenantOverrideIsRejected", func(t *testing.T) {
		before := stock(t)

		res := override(
			t,
			foreignToken,
			99,
			foreignOwnerPIN,
		)

		if res.Code != http.StatusForbidden &&
			res.Code != http.StatusNotFound {
			t.Fatalf(
				"cross-tenant override returned HTTP %d",
				res.Code,
			)
		}

		requireStock(t, before)
	})

	t.Run("PermissionBoundary", func(t *testing.T) {
		cases := []struct {
			name       string
			token      string
			ownerOnly  int
			forceClose int
		}{
			{
				name:       "owner",
				token:      ownerToken,
				ownerOnly:  http.StatusNoContent,
				forceClose: http.StatusNoContent,
			},
			{
				name:       "manager",
				token:      managerToken,
				ownerOnly:  http.StatusForbidden,
				forceClose: http.StatusNoContent,
			},
			{
				name:       "cashier",
				token:      cashierToken,
				ownerOnly:  http.StatusForbidden,
				forceClose: http.StatusForbidden,
			},
			{
				name:       "unauthenticated",
				token:      "",
				ownerOnly:  http.StatusUnauthorized,
				forceClose: http.StatusUnauthorized,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				requireStatus(
					t,
					call(t, http.MethodGet, "/owner-only", tc.token, nil),
					tc.ownerOnly,
				)

				requireStatus(
					t,
					call(t, http.MethodGet, "/force-close-gate", tc.token, nil),
					tc.forceClose,
				)
			})
		}
	})

	t.Run("BlindCountHoldsOnManagersOwnShift", func(t *testing.T) {
		res := call(
			t,
			http.MethodPost,
			"/pos/shifts",
			managerToken,
			map[string]any{
				"opening_float": 100000,
			},
		)

		requireStatus(t, res, http.StatusCreated)

		var opened struct {
			Shift struct {
				ID uuid.UUID `json:"id"`
			} `json:"shift"`
		}

		decode(t, res, &opened)

		if opened.Shift.ID == uuid.Nil {
			t.Fatal("open shift returned an empty ID")
		}

		t.Cleanup(func() {
			cleanupCtx, cleanupCancel := context.WithTimeout(
				context.Background(),
				10*time.Second,
			)
			defer cleanupCancel()

			res := request(
				t,
				cleanupCtx,
				http.MethodPost,
				fmt.Sprintf(
					"/pos/shifts/%s/force-close",
					opened.Shift.ID,
				),
				ownerToken,
				map[string]any{
					"reason": "Manager integration test cleanup",
				},
			)

			if res.Code < 200 || res.Code >= 300 {
				t.Errorf("close test shift: HTTP %d", res.Code)
			}
		})

		reportPath := fmt.Sprintf(
			"/pos/shifts/%s/x-report",
			opened.Shift.ID,
		)

		expectedRedacted := func(t *testing.T, token string) bool {
			t.Helper()

			res := call(
				t,
				http.MethodGet,
				reportPath,
				token,
				nil,
			)
			requireStatus(t, res, http.StatusOK)

			var report struct {
				ExpectedRedacted *bool `json:"expected_redacted"`
			}

			decode(t, res, &report)

			if report.ExpectedRedacted == nil {
				t.Fatal("x-report omitted expected_redacted")
			}

			return *report.ExpectedRedacted
		}

		if !expectedRedacted(t, managerToken) {
			t.Fatal("manager must not see expected cash on their own shift")
		}

		if expectedRedacted(t, ownerToken) {
			t.Fatal("owner must see expected cash on the manager's shift")
		}

		requireStatus(
			t,
			call(t, http.MethodGet, reportPath, "", nil),
			http.StatusUnauthorized,
		)

		foreignReport := call(
			t,
			http.MethodGet,
			reportPath,
			foreignToken,
			nil,
		)

		if foreignReport.Code != http.StatusForbidden &&
			foreignReport.Code != http.StatusNotFound {
			t.Fatalf(
				"cross-tenant x-report returned HTTP %d",
				foreignReport.Code,
			)
		}
	})
}
