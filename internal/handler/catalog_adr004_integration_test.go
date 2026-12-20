package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jmoiron/sqlx"

	"github.com/s9mcqytn4y-sys/cassy-backend/internal/config"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/handler"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/database"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/repository/postgres"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/service"
)

const (
	catalogADR004Timeout = 2 * time.Minute

	catalogADR004TestPIN = "482913"

	// Synthetic signing secret used exclusively for integration testing.
	catalogADR004JWTSecret = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	catalogADR004CheckViolation = "23514"
	catalogADR004SingleMaxCheck = "chk_modifier_groups_single_max"
)

// TestCatalogADR004Integration verifies the pricing and modifier-group
// invariants defined by ADR-004.
//
// Coverage includes:
//
//   - Product variants are the authoritative source of selling prices.
//   - Legacy products.base_price values do not influence order pricing.
//   - Explicit variant selection uses the selected variant price.
//   - Single-choice modifier groups require max_select = 1.
//   - Valid optional and required single-choice groups remain supported.
//   - Invalid modifier groups are rejected by the database constraint.
//
// Each execution creates an independent tenant with synthetic accounts.
// No shared seed tenant, personal email address, or legacy account is required.
//
// Run exclusively against a dedicated integration database with the
// complete migration chain applied. Never use production credentials.
func TestCatalogADR004Integration(t *testing.T) {
	dsn := strings.TrimSpace(
		os.Getenv("TEST_APP_DATABASE_URL"),
	)

	migratorDSN := strings.TrimSpace(
		os.Getenv("TEST_MIGRATOR_DATABASE_URL"),
	)

	switch {
	case dsn == "" && migratorDSN == "":
		t.Skip("ADR-004 integration database is not configured")

	case dsn == "" || migratorDSN == "":
		t.Fatal(
			"both TEST_APP_DATABASE_URL and " +
				"TEST_MIGRATOR_DATABASE_URL must be configured",
		)

	case dsn == migratorDSN:
		t.Fatal("application and migrator DSNs must be distinct")
	}

	ctx, cancel := context.WithTimeout(
		t.Context(),
		catalogADR004Timeout,
	)
	defer cancel()

	db, err := database.NewPostgresDB(&config.Config{
		DatabaseURL: dsn,
	})
	if err != nil {
		t.Fatal("failed to initialize application database")
	}

	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error("failed to close application database")
		}
	})

	migratorDB, err := database.NewPostgresDB(&config.Config{
		DatabaseURL: migratorDSN,
	})
	if err != nil {
		t.Fatal("failed to initialize migration database")
	}

	t.Cleanup(func() {
		if err := migratorDB.Close(); err != nil {
			t.Error("failed to close migration database")
		}
	})

	assertCatalogADR004DatabaseRoles(
		t,
		ctx,
		db,
		migratorDB,
	)

	suffix := uuid.NewString()[:8]
	slug := "adr004-" + suffix

	ownerEmail := "owner.adr004." + suffix + "@cassy.example"
	cashierEmail := "cashier.adr004." + suffix + "@cassy.example"

	storeID, ownerID, err := service.BootstrapStore(
		ctx,
		migratorDB,
		service.BootstrapStoreInput{
			Slug:       slug,
			StoreName:  "Kafe ADR004",
			OwnerName:  "Pemilik ADR004",
			OwnerEmail: ownerEmail,
			PIN:        catalogADR004TestPIN,
		},
	)
	if err != nil {
		t.Fatalf("bootstrap ADR-004 tenant: %v", err)
	}

	if storeID == uuid.Nil || ownerID == uuid.Nil {
		t.Fatal("bootstrap returned invalid fixture identifiers")
	}

	inStore := func(
		tb testing.TB,
		fn func(tx *sqlx.Tx) error,
	) {
		tb.Helper()

		if err := database.WithTenantTx(
			ctx,
			db,
			storeID,
			fn,
		); err != nil {
			tb.Fatalf("tenant transaction failed: %v", err)
		}
	}

	inStore(t, func(tx *sqlx.Tx) error {
		result, err := tx.ExecContext(
			ctx,
			`INSERT INTO users (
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
				'Kasir ADR004',
				'cashier',
				pin_hash,
				true,
				NOW()
			FROM users
			WHERE store_id = $1
			  AND id = $2`,
			storeID,
			ownerID,
			cashierEmail,
		)
		if err != nil {
			return fmt.Errorf("insert cashier fixture: %w", err)
		}

		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}

		if affected != 1 {
			return fmt.Errorf(
				"expected one cashier fixture, inserted %d",
				affected,
			)
		}

		return nil
	})

	previousGinMode := gin.Mode()
	gin.SetMode(gin.TestMode)

	t.Cleanup(func() {
		gin.SetMode(previousGinMode)
	})

	authSvc := service.NewAuthService(
		db,
		postgres.NewAuthRepository(),
		catalogADR004JWTSecret,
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

	orderRepo := postgres.NewOrderRepository()
	paymentRepo := postgres.NewPaymentRepository()

	pos := handler.NewPOSHandler(
		service.NewOrderService(db, orderRepo),
		service.NewPaymentService(
			db,
			paymentRepo,
			orderRepo,
			nil,
		),
		service.NewSettingsService(db),
	)

	router := gin.New()

	router.POST("/login", ah.Login)

	router.POST(
		"/pos/orders",
		ah.RequireStaff(),
		pos.CreateOrder,
	)

	call := func(
		tb testing.TB,
		path string,
		token string,
		body any,
	) *httptest.ResponseRecorder {
		tb.Helper()

		var buf bytes.Buffer

		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			tb.Fatalf("encode request body: %v", err)
		}

		req := httptest.NewRequest(
			http.MethodPost,
			path,
			&buf,
		).WithContext(ctx)

		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", "application/json")

		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}

		recorder := httptest.NewRecorder()

		router.ServeHTTP(recorder, req)

		return recorder
	}

	loginRes := call(
		t,
		"/login",
		"",
		map[string]string{
			"store_slug": slug,
			"email":      cashierEmail,
			"pin":        catalogADR004TestPIN,
		},
	)

	assertCatalogADR004HTTPStatus(
		t,
		loginRes,
		http.StatusOK,
	)

	var session struct {
		AccessToken string `json:"access_token"`
	}

	decodeCatalogADR004Response(
		t,
		loginRes,
		&session,
	)

	if strings.TrimSpace(session.AccessToken) == "" {
		t.Fatal("login returned an empty access token")
	}

	type productFixture struct {
		ProductID        uuid.UUID
		DefaultVariantID uuid.UUID
		LargeVariantID   uuid.UUID
	}

	const (
		defaultVariantPrice int64 = 15_000
		largeVariantPrice   int64 = 22_000
	)

	newProductFixture := func(
		tb testing.TB,
		legacyBasePrice int64,
	) productFixture {
		tb.Helper()

		fixture := productFixture{
			ProductID:        uuid.New(),
			DefaultVariantID: uuid.New(),
			LargeVariantID:   uuid.New(),
		}

		inStore(tb, func(tx *sqlx.Tx) error {
			if _, err := tx.ExecContext(
				ctx,
				`INSERT INTO products (
					id,
					store_id,
					name,
					base_price,
					is_available
				)
				VALUES ($1, $2, $3, $4, true)`,
				fixture.ProductID,
				storeID,
				"ADR004 Teh "+fixture.ProductID.String()[:8],
				legacyBasePrice,
			); err != nil {
				return fmt.Errorf("insert product fixture: %w", err)
			}

			_, err := tx.ExecContext(
				ctx,
				`INSERT INTO product_variants (
					id,
					store_id,
					product_id,
					name,
					price,
					is_default
				)
				VALUES
					($1, $3, $4, 'Reguler', $5, true),
					($2, $3, $4, 'Besar', $6, false)`,
				fixture.DefaultVariantID,
				fixture.LargeVariantID,
				storeID,
				fixture.ProductID,
				defaultVariantPrice,
				largeVariantPrice,
			)
			if err != nil {
				return fmt.Errorf("insert variant fixtures: %w", err)
			}

			return nil
		})

		// Confirm that the legacy price actually differs from the
		// variant prices. A trigger that synchronizes base_price
		// could otherwise make the pricing assertion inconclusive.
		var persistedBasePrice int64

		inStore(tb, func(tx *sqlx.Tx) error {
			return tx.GetContext(
				ctx,
				&persistedBasePrice,
				`SELECT base_price
				 FROM products
				 WHERE store_id = $1
				   AND id = $2`,
				storeID,
				fixture.ProductID,
			)
		})

		if persistedBasePrice != legacyBasePrice {
			tb.Fatalf(
				"legacy base price = %d, want %d; "+
					"fixture does not establish independent pricing sources",
				persistedBasePrice,
				legacyBasePrice,
			)
		}

		return fixture
	}

	t.Run("OrderPricesFromVariantNotBasePrice", func(t *testing.T) {
		tests := []struct {
			name            string
			legacyBasePrice int64
			explicitVariant bool
			quantity        int64
			wantUnitPrice   int64
		}{
			{
				name:            "default_variant_ignores_low_legacy_price",
				legacyBasePrice: 1,
				quantity:        2,
				wantUnitPrice:   defaultVariantPrice,
			},
			{
				name:            "default_variant_ignores_high_legacy_price",
				legacyBasePrice: 999_999,
				quantity:        3,
				wantUnitPrice:   defaultVariantPrice,
			},
			{
				name:            "default_variant_ignores_zero_legacy_price",
				legacyBasePrice: 0,
				quantity:        1,
				wantUnitPrice:   defaultVariantPrice,
			},
			{
				name:            "explicit_variant_uses_selected_price",
				legacyBasePrice: 1,
				explicitVariant: true,
				quantity:        2,
				wantUnitPrice:   largeVariantPrice,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				fixture := newProductFixture(
					t,
					tt.legacyBasePrice,
				)

				item := map[string]any{
					"product_id": fixture.ProductID,
					"quantity":   tt.quantity,
				}

				wantVariantID := fixture.DefaultVariantID

				if tt.explicitVariant {
					item["variant_id"] = fixture.LargeVariantID
					wantVariantID = fixture.LargeVariantID
				}

				res := call(
					t,
					"/pos/orders",
					session.AccessToken,
					map[string]any{
						"idempotency_key": "adr004-" + uuid.NewString(),
						"order_type":      "takeaway",
						"items":           []map[string]any{item},
					},
				)

				assertCatalogADR004HTTPStatus(
					t,
					res,
					http.StatusCreated,
				)

				var body struct {
					Order struct {
						ID             uuid.UUID `json:"id"`
						SubtotalAmount int64     `json:"subtotal_amount"`
					} `json:"order"`
				}

				decodeCatalogADR004Response(
					t,
					res,
					&body,
				)

				if body.Order.ID == uuid.Nil {
					t.Fatal("order returned an invalid identifier")
				}

				wantSubtotal := tt.quantity * tt.wantUnitPrice

				if body.Order.SubtotalAmount != wantSubtotal {
					t.Fatalf(
						"order subtotal = %d, want %d",
						body.Order.SubtotalAmount,
						wantSubtotal,
					)
				}

				// Verify persisted financial snapshots rather than
				// relying solely on the HTTP response.
				var lines []struct {
					ProductID uuid.UUID `db:"product_id"`
					VariantID uuid.UUID `db:"variant_id"`
					Quantity  int64     `db:"quantity"`
					Subtotal  int64     `db:"subtotal_amount"`
				}

				inStore(t, func(tx *sqlx.Tx) error {
					return tx.SelectContext(
						ctx,
						&lines,
						`SELECT
							product_id,
							variant_id,
							quantity,
							subtotal_amount
						 FROM order_items
						 WHERE store_id = $1
						   AND order_id = $2`,
						storeID,
						body.Order.ID,
					)
				})

				if len(lines) != 1 {
					t.Fatalf(
						"order item count = %d, want 1",
						len(lines),
					)
				}

				line := lines[0]

				if line.ProductID != fixture.ProductID {
					t.Error("order item references an unexpected product")
				}

				if line.VariantID != wantVariantID {
					t.Errorf(
						"order item variant = %s, want %s",
						line.VariantID,
						wantVariantID,
					)
				}

				if line.Quantity != tt.quantity {
					t.Errorf(
						"order item quantity = %d, want %d",
						line.Quantity,
						tt.quantity,
					)
				}

				if line.Subtotal != wantSubtotal {
					t.Errorf(
						"persisted item subtotal = %d, want %d",
						line.Subtotal,
						wantSubtotal,
					)
				}

				var persistedSubtotal int64

				inStore(t, func(tx *sqlx.Tx) error {
					return tx.GetContext(
						ctx,
						&persistedSubtotal,
						`SELECT subtotal_amount
						 FROM orders
						 WHERE store_id = $1
						   AND id = $2`,
						storeID,
						body.Order.ID,
					)
				})

				if persistedSubtotal != wantSubtotal {
					t.Errorf(
						"persisted order subtotal = %d, want %d",
						persistedSubtotal,
						wantSubtotal,
					)
				}
			})
		}
	})

	t.Run("SingleChoiceGroupRejectsMaxSelectAboveOne", func(t *testing.T) {
		tests := []struct {
			name      string
			minSelect int
			maxSelect int
		}{
			{
				name:      "optional_single_with_max_two",
				minSelect: 0,
				maxSelect: 2,
			},
			{
				name:      "required_single_with_max_two",
				minSelect: 1,
				maxSelect: 2,
			},
			{
				name:      "single_with_max_three",
				minSelect: 1,
				maxSelect: 3,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				groupName := "ADR004 Invalid " + uuid.NewString()[:8]

				err := database.WithTenantTx(
					ctx,
					db,
					storeID,
					func(tx *sqlx.Tx) error {
						_, err := tx.ExecContext(
							ctx,
							`INSERT INTO modifier_groups (
								store_id,
								name,
								selection_type,
								min_select,
								max_select
							)
							VALUES ($1, $2, 'single', $3, $4)`,
							storeID,
							groupName,
							tt.minSelect,
							tt.maxSelect,
						)

						return err
					},
				)

				assertCatalogADR004CheckViolation(
					t,
					err,
					catalogADR004SingleMaxCheck,
				)

				// A failed INSERT must not leave a persisted group.
				var count int

				inStore(t, func(tx *sqlx.Tx) error {
					return tx.GetContext(
						ctx,
						&count,
						`SELECT COUNT(*)
						 FROM modifier_groups
						 WHERE store_id = $1
						   AND name = $2`,
						storeID,
						groupName,
					)
				})

				if count != 0 {
					t.Fatal("invalid modifier group was persisted")
				}
			})
		}
	})

	t.Run("ValidModifierGroupsAreAccepted", func(t *testing.T) {
		tests := []struct {
			name          string
			selectionType string
			minSelect     int
			maxSelect     int
		}{
			{
				name:          "optional_single",
				selectionType: "single",
				minSelect:     0,
				maxSelect:     1,
			},
			{
				name:          "required_single",
				selectionType: "single",
				minSelect:     1,
				maxSelect:     1,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				groupName := "ADR004 Valid " + uuid.NewString()[:8]

				var groupID uuid.UUID

				inStore(t, func(tx *sqlx.Tx) error {
					return tx.GetContext(
						ctx,
						&groupID,
						`INSERT INTO modifier_groups (
							store_id,
							name,
							selection_type,
							min_select,
							max_select
						)
						VALUES ($1, $2, $3, $4, $5)
						RETURNING id`,
						storeID,
						groupName,
						tt.selectionType,
						tt.minSelect,
						tt.maxSelect,
					)
				})

				if groupID == uuid.Nil {
					t.Fatal("modifier group returned an invalid identifier")
				}

				var persisted struct {
					SelectionType string `db:"selection_type"`
					MinSelect     int    `db:"min_select"`
					MaxSelect     int    `db:"max_select"`
				}

				inStore(t, func(tx *sqlx.Tx) error {
					return tx.GetContext(
						ctx,
						&persisted,
						`SELECT
							selection_type,
							min_select,
							max_select
						 FROM modifier_groups
						 WHERE store_id = $1
						   AND id = $2`,
						storeID,
						groupID,
					)
				})

				if persisted.SelectionType != tt.selectionType ||
					persisted.MinSelect != tt.minSelect ||
					persisted.MaxSelect != tt.maxSelect {
					t.Fatalf(
						"unexpected persisted modifier group: %+v",
						persisted,
					)
				}
			})
		}
	})

	t.Run("SingleChoiceConstraintAlsoRejectsInvalidUpdates", func(t *testing.T) {
		var groupID uuid.UUID

		inStore(t, func(tx *sqlx.Tx) error {
			return tx.GetContext(
				ctx,
				&groupID,
				`INSERT INTO modifier_groups (
					store_id,
					name,
					selection_type,
					min_select,
					max_select
				)
				VALUES ($1, $2, 'single', 0, 1)
				RETURNING id`,
				storeID,
				"ADR004 Update "+uuid.NewString()[:8],
			)
		})

		if groupID == uuid.Nil {
			t.Fatal("modifier group returned an invalid identifier")
		}

		err := database.WithTenantTx(
			ctx,
			db,
			storeID,
			func(tx *sqlx.Tx) error {
				_, err := tx.ExecContext(
					ctx,
					`UPDATE modifier_groups
					 SET max_select = 2
					 WHERE store_id = $1
					   AND id = $2`,
					storeID,
					groupID,
				)

				return err
			},
		)

		assertCatalogADR004CheckViolation(
			t,
			err,
			catalogADR004SingleMaxCheck,
		)

		var maxSelect int

		inStore(t, func(tx *sqlx.Tx) error {
			return tx.GetContext(
				ctx,
				&maxSelect,
				`SELECT max_select
				 FROM modifier_groups
				 WHERE store_id = $1
				   AND id = $2`,
				storeID,
				groupID,
			)
		})

		if maxSelect != 1 {
			t.Fatalf(
				"failed update changed max_select to %d, want 1",
				maxSelect,
			)
		}
	})
}

// assertCatalogADR004CheckViolation validates PostgreSQL's structured
// error information instead of relying on localized error messages.
//
// SQLSTATE 23514 identifies a check-constraint violation.
func assertCatalogADR004CheckViolation(
	t testing.TB,
	err error,
	wantConstraint string,
) {
	t.Helper()

	if err == nil {
		t.Fatal("expected PostgreSQL check-constraint violation")
	}

	var pgErr *pgconn.PgError

	if !errors.As(err, &pgErr) {
		t.Fatalf(
			"expected PostgreSQL error, got %T",
			err,
		)
	}

	if pgErr.Code != catalogADR004CheckViolation {
		t.Errorf(
			"SQLSTATE = %q, want %q",
			pgErr.Code,
			catalogADR004CheckViolation,
		)
	}

	if pgErr.ConstraintName != wantConstraint {
		t.Errorf(
			"constraint = %q, want %q",
			pgErr.ConstraintName,
			wantConstraint,
		)
	}
}

// assertCatalogADR004DatabaseRoles verifies effective database roles.
//
// These checks do not prove that both connections target the same
// PostgreSQL instance or that the database is safe for integration tests.
// Dedicated database isolation remains an environment requirement.
func assertCatalogADR004DatabaseRoles(
	t testing.TB,
	ctx context.Context,
	appDB *sqlx.DB,
	migratorDB *sqlx.DB,
) {
	t.Helper()

	var appRole struct {
		Name      string `db:"role_name"`
		Superuser bool   `db:"rolsuper"`
		BypassRLS bool   `db:"rolbypassrls"`
	}

	if err := appDB.GetContext(
		ctx,
		&appRole,
		`SELECT
			rolname AS role_name,
			rolsuper,
			rolbypassrls
		 FROM pg_roles
		 WHERE rolname = current_user`,
	); err != nil {
		t.Fatal("failed to inspect application database role")
	}

	if appRole.Name != "cassy_app" {
		t.Fatalf(
			"unexpected application database role: %q",
			appRole.Name,
		)
	}

	if appRole.Superuser || appRole.BypassRLS {
		t.Fatal("application database role must not bypass RLS")
	}

	var migratorRole string

	if err := migratorDB.GetContext(
		ctx,
		&migratorRole,
		`SELECT current_user`,
	); err != nil {
		t.Fatal("failed to inspect migration database role")
	}

	if migratorRole != "cassy_migrator" {
		t.Fatalf(
			"unexpected migration database role: %q",
			migratorRole,
		)
	}

	var appDatabase string
	var migratorDatabase string

	if err := appDB.GetContext(
		ctx,
		&appDatabase,
		`SELECT current_database()`,
	); err != nil {
		t.Fatal("failed to inspect application database name")
	}

	if err := migratorDB.GetContext(
		ctx,
		&migratorDatabase,
		`SELECT current_database()`,
	); err != nil {
		t.Fatal("failed to inspect migration database name")
	}

	if appDatabase != migratorDatabase {
		t.Fatal("application and migrator database names do not match")
	}
}

func decodeCatalogADR004Response(
	t testing.TB,
	res *httptest.ResponseRecorder,
	dst any,
) {
	t.Helper()

	if err := json.Unmarshal(res.Body.Bytes(), dst); err != nil {
		t.Fatalf(
			"decode response with HTTP status %d: %v",
			res.Code,
			err,
		)
	}
}

func assertCatalogADR004HTTPStatus(
	t testing.TB,
	res *httptest.ResponseRecorder,
	want int,
) {
	t.Helper()

	if res.Code == want {
		return
	}

	var body struct {
		Code string `json:"code"`
	}

	if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
		t.Fatalf(
			"HTTP status = %d, want %d; response is not valid JSON",
			res.Code,
			want,
		)
	}

	t.Fatalf(
		"HTTP status = %d, want %d; error code = %q",
		res.Code,
		want,
		body.Code,
	)
}
