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
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/repository/postgres"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/service"
)

const (
	bundleTestTimeout = 3 * time.Minute
	bundleTestPIN     = "482913"

	bundleTestJWTSecret = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	bundleCoffeePrice  int64 = 25_000
	bundleBreadPrice   int64 = 20_000
	bundlePrice        int64 = 35_000
	bundleQuantity           = 2
	bundleInitialStock       = 5
)

// TestBundleIntegration covers v0.11 PR 11.2 (X4).
//
// Coverage includes:
//
//   - Owner-only bundle configuration.
//   - Rejection of self-referencing bundles.
//   - Rejection of bundle slots on regular products.
//   - Rejection of stock tracking on bundle products.
//   - Bundle slot visibility in the staff catalog.
//   - Server-authoritative bundle pricing.
//   - Component-level order lines and preparation stations.
//   - Component stock consumption.
//   - Cash payment and order idempotency.
//
// Each execution creates an independent tenant and synthetic staff accounts.
// This avoids relying on shared seed accounts, existing cash shifts,
// personal email addresses, or mutable catalog fixtures.
//
// A dedicated integration database with the complete migration chain
// applied is required. Never use production database credentials.
func TestBundleIntegration(t *testing.T) {
	dsn := strings.TrimSpace(
		os.Getenv("TEST_APP_DATABASE_URL"),
	)

	migratorDSN := strings.TrimSpace(
		os.Getenv("TEST_MIGRATOR_DATABASE_URL"),
	)

	switch {
	case dsn == "" && migratorDSN == "":
		t.Skip("bundle integration database is not configured")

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
		bundleTestTimeout,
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

	assertBundleDatabaseRoles(t, ctx, db, migratorDB)

	suffix := uuid.NewString()[:8]
	slug := "bundle-" + suffix

	ownerEmail := "owner.bundle." + suffix + "@cassy.example"
	cashierEmail := "cashier.bundle." + suffix + "@cassy.example"

	storeID, ownerID, err := service.BootstrapStore(
		ctx,
		migratorDB,
		service.BootstrapStoreInput{
			Slug:       slug,
			StoreName:  "Kafe Paket",
			OwnerName:  "Pemilik Paket",
			OwnerEmail: ownerEmail,
			PIN:        bundleTestPIN,
		},
	)
	if err != nil {
		t.Fatalf("bootstrap bundle tenant: %v", err)
	}

	if storeID == uuid.Nil || ownerID == uuid.Nil {
		t.Fatal("bootstrap returned invalid fixture identifiers")
	}

	result, err := migratorDB.ExecContext(
		ctx,
		`UPDATE stores
		 SET enabled_payment_methods = '["cash"]'::jsonb
		 WHERE id = $1`,
		storeID,
	)
	if err != nil {
		t.Fatal("failed to configure cash payment")
	}

	affected, err := result.RowsAffected()
	if err != nil || affected != 1 {
		t.Fatal("expected exactly one updated store")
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
				'Kasir Paket',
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
		bundleTestJWTSecret,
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

	ch := handler.NewCatalogHandler(
		service.NewCatalogService(db),
	)

	sh := handler.NewShiftHandler(
		service.NewShiftService(db),
	)

	router := gin.New()

	router.POST("/login", ah.Login)

	router.POST(
		"/pos/drawers",
		ah.RequirePermission(rbac.CashDrawerManage),
		sh.CreateDrawer,
	)

	router.POST(
		"/pos/shifts",
		ah.RequireStaff(),
		sh.OpenShift,
	)

	router.POST(
		"/pos/shifts/:id/force-close",
		ah.RequireStaff(),
		sh.ForceCloseShift,
	)

	router.POST(
		"/pos/orders",
		ah.RequireStaff(),
		pos.CreateOrder,
	)

	router.POST(
		"/pos/orders/:id/payments",
		ah.RequireStaff(),
		pos.InitiatePayment,
	)

	router.GET(
		"/pos/catalog",
		ah.RequireStaff(),
		ch.StaffCatalog,
	)

	router.POST(
		"/catalog/products",
		ah.RequirePermission(rbac.CatalogManage),
		ch.CreateProduct,
	)

	router.DELETE(
		"/catalog/products/:id",
		ah.RequirePermission(rbac.CatalogManage),
		ch.ArchiveProduct,
	)

	router.PUT(
		"/catalog/products/:id/bundle-slots",
		ah.RequirePermission(rbac.CatalogManage),
		ch.SetBundleSlots,
	)

	callWithContext := func(
		tb testing.TB,
		requestCtx context.Context,
		method string,
		path string,
		token string,
		body any,
	) *httptest.ResponseRecorder {
		tb.Helper()

		var buf bytes.Buffer

		if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				tb.Fatalf("encode request body: %v", err)
			}
		}

		req := httptest.NewRequest(
			method,
			path,
			&buf,
		).WithContext(requestCtx)

		req.Header.Set("Accept", "application/json")

		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}

		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}

		recorder := httptest.NewRecorder()

		router.ServeHTTP(recorder, req)

		return recorder
	}

	call := func(
		tb testing.TB,
		method string,
		path string,
		token string,
		body any,
	) *httptest.ResponseRecorder {
		tb.Helper()

		return callWithContext(
			tb,
			ctx,
			method,
			path,
			token,
			body,
		)
	}

	login := func(tb testing.TB, email string) string {
		tb.Helper()

		res := call(
			tb,
			http.MethodPost,
			"/login",
			"",
			map[string]string{
				"store_slug": slug,
				"email":      email,
				"pin":        bundleTestPIN,
			},
		)

		assertBundleHTTPStatus(tb, res, http.StatusOK)

		var session struct {
			AccessToken string `json:"access_token"`
		}

		decodeBundleResponse(tb, res, &session)

		if strings.TrimSpace(session.AccessToken) == "" {
			tb.Fatal("login returned an empty access token")
		}

		return session.AccessToken
	}

	owner := login(t, ownerEmail)
	cashier := login(t, cashierEmail)

	newProduct := func(
		tb testing.TB,
		body map[string]any,
	) uuid.UUID {
		tb.Helper()

		res := call(
			tb,
			http.MethodPost,
			"/catalog/products",
			owner,
			body,
		)

		assertBundleHTTPStatus(
			tb,
			res,
			http.StatusCreated,
		)

		var product struct {
			ID uuid.UUID `json:"id"`
		}

		decodeBundleResponse(tb, res, &product)

		if product.ID == uuid.Nil {
			tb.Fatal("product creation returned an invalid identifier")
		}

		// Cleanup runs after the test context is cancelled.
		// Use an independent, bounded context.
		t.Cleanup(func() {
			cleanupCtx, cleanupCancel := context.WithTimeout(
				context.Background(),
				15*time.Second,
			)
			defer cleanupCancel()

			res := callWithContext(
				t,
				cleanupCtx,
				http.MethodDelete,
				"/catalog/products/"+product.ID.String(),
				owner,
				nil,
			)

			if res.Code != http.StatusOK &&
				res.Code != http.StatusNoContent {
				t.Errorf(
					"archive product %s: unexpected HTTP status %d",
					product.ID,
					res.Code,
				)
			}
		})

		return product.ID
	}

	variants := func(price int64) []map[string]any {
		return []map[string]any{
			{
				"name":       "Reguler",
				"price":      price,
				"is_default": true,
			},
		}
	}

	coffee := newProduct(
		t,
		map[string]any{
			"name":         "Paket Kopi " + suffix,
			"product_type": "ready_to_serve",
			"prep_station": "bar",
			"variants":     variants(bundleCoffeePrice),
		},
	)

	bread := newProduct(
		t,
		map[string]any{
			"name":           "Paket Roti " + suffix,
			"product_type":   "ready_to_serve",
			"prep_station":   "kitchen",
			"track_stock":    true,
			"stock_quantity": bundleInitialStock,
			"variants":       variants(bundleBreadPrice),
		},
	)

	readBreadStock := func(tb testing.TB) int64 {
		tb.Helper()

		var stock int64

		inStore(tb, func(tx *sqlx.Tx) error {
			return tx.GetContext(
				ctx,
				&stock,
				`SELECT stock_quantity
				 FROM products
				 WHERE store_id = $1
				   AND id = $2`,
				storeID,
				bread,
			)
		})

		return stock
	}

	if got := readBreadStock(t); got != bundleInitialStock {
		t.Fatalf(
			"initial component stock = %d, want %d",
			got,
			bundleInitialStock,
		)
	}

	if !t.Run("BundleCannotTrackItsOwnStock", func(t *testing.T) {
		res := call(
			t,
			http.MethodPost,
			"/catalog/products",
			owner,
			map[string]any{
				"name":         "Paket Stok " + suffix,
				"product_type": "bundle",
				"track_stock":  true,
				"variants":     variants(bundlePrice),
			},
		)

		assertBundleHTTPStatus(
			t,
			res,
			http.StatusUnprocessableEntity,
		)

		var count int

		inStore(t, func(tx *sqlx.Tx) error {
			return tx.GetContext(
				ctx,
				&count,
				`SELECT COUNT(*)
				 FROM products
				 WHERE store_id = $1
				   AND name = $2`,
				storeID,
				"Paket Stok "+suffix,
			)
		})

		if count != 0 {
			t.Fatal("invalid bundle configuration persisted a product")
		}
	}) {
		return
	}

	bundle := newProduct(
		t,
		map[string]any{
			"name":         "Paket Hemat " + suffix,
			"product_type": "bundle",
			"variants":     variants(bundlePrice),
		},
	)

	var coffeeSlotID uuid.UUID
	var breadSlotID uuid.UUID

	if !t.Run("OwnerDefinesTheBundle", func(t *testing.T) {
		path := "/catalog/products/" +
			bundle.String() +
			"/bundle-slots"

		valid := map[string]any{
			"slots": []map[string]any{
				{
					"name":        "Kopi",
					"quantity":    1,
					"product_ids": []uuid.UUID{coffee},
				},
				{
					"name":        "Roti",
					"quantity":    1,
					"product_ids": []uuid.UUID{bread},
				},
			},
		}

		res := call(
			t,
			http.MethodPut,
			path,
			cashier,
			valid,
		)

		assertBundleHTTPStatus(
			t,
			res,
			http.StatusForbidden,
		)

		res = call(
			t,
			http.MethodPut,
			path,
			owner,
			map[string]any{
				"slots": []map[string]any{
					{
						"name":        "Paket",
						"quantity":    1,
						"product_ids": []uuid.UUID{bundle},
					},
				},
			},
		)

		assertBundleHTTPStatus(
			t,
			res,
			http.StatusUnprocessableEntity,
		)

		res = call(
			t,
			http.MethodPut,
			"/catalog/products/"+coffee.String()+"/bundle-slots",
			owner,
			valid,
		)

		assertBundleHTTPStatus(
			t,
			res,
			http.StatusUnprocessableEntity,
		)

		res = call(
			t,
			http.MethodPut,
			path,
			owner,
			valid,
		)

		assertBundleHTTPStatus(
			t,
			res,
			http.StatusOK,
		)

		var out struct {
			Slots []struct {
				ID   uuid.UUID `json:"id"`
				Name string    `json:"name"`
			} `json:"slots"`
		}

		decodeBundleResponse(t, res, &out)

		if len(out.Slots) != 2 {
			t.Fatalf(
				"bundle slot count = %d, want 2",
				len(out.Slots),
			)
		}

		// Resolve slots by identity rather than response array order.
		for _, slot := range out.Slots {
			if slot.ID == uuid.Nil {
				t.Fatal("bundle slot has an invalid identifier")
			}

			switch slot.Name {
			case "Kopi":
				if coffeeSlotID != uuid.Nil {
					t.Fatal("duplicate coffee slot")
				}

				coffeeSlotID = slot.ID

			case "Roti":
				if breadSlotID != uuid.Nil {
					t.Fatal("duplicate bread slot")
				}

				breadSlotID = slot.ID

			default:
				t.Fatalf(
					"unexpected bundle slot name: %q",
					slot.Name,
				)
			}
		}

		if coffeeSlotID == uuid.Nil ||
			breadSlotID == uuid.Nil ||
			coffeeSlotID == breadSlotID {
			t.Fatal("bundle slot identifiers are missing or duplicated")
		}

		menu := call(
			t,
			http.MethodGet,
			"/pos/catalog",
			cashier,
			nil,
		)

		assertBundleHTTPStatus(
			t,
			menu,
			http.StatusOK,
		)

		var catalog any

		decodeBundleResponse(t, menu, &catalog)

		for _, id := range []uuid.UUID{
			bundle,
			coffeeSlotID,
			breadSlotID,
		} {
			if !bundleJSONContainsString(catalog, id.String()) {
				t.Fatalf(
					"staff catalog does not contain identifier %s",
					id,
				)
			}
		}
	}) {
		return
	}

	drawerRes := call(
		t,
		http.MethodPost,
		"/pos/drawers",
		owner,
		map[string]any{
			"name": "Laci Paket " + suffix,
		},
	)

	assertBundleHTTPStatus(
		t,
		drawerRes,
		http.StatusCreated,
	)

	var drawer domain.CashDrawer

	decodeBundleResponse(t, drawerRes, &drawer)

	if drawer.ID == uuid.Nil {
		t.Fatal("drawer creation returned an invalid identifier")
	}

	shiftRes := call(
		t,
		http.MethodPost,
		"/pos/shifts",
		cashier,
		map[string]any{
			"drawer_id":     drawer.ID,
			"opening_float": int64(0),
		},
	)

	assertBundleHTTPStatus(
		t,
		shiftRes,
		http.StatusCreated,
	)

	var opened struct {
		Shift domain.Shift `json:"shift"`
	}

	decodeBundleResponse(t, shiftRes, &opened)

	if opened.Shift.ID == uuid.Nil {
		t.Fatal("shift creation returned an invalid identifier")
	}

	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(
			context.Background(),
			15*time.Second,
		)
		defer cleanupCancel()

		res := callWithContext(
			t,
			cleanupCtx,
			http.MethodPost,
			fmt.Sprintf(
				"/pos/shifts/%s/force-close",
				opened.Shift.ID,
			),
			owner,
			map[string]any{
				"reason": "Akhir pengujian paket",
			},
		)

		if res.Code != http.StatusOK &&
			res.Code != http.StatusNoContent {
			t.Errorf(
				"force-close test shift: unexpected HTTP status %d",
				res.Code,
			)
		}
	})

	newOrderBody := func(
		idempotencyKey string,
		quantity int,
		selections []map[string]any,
	) map[string]any {
		return map[string]any{
			"idempotency_key": idempotencyKey,
			"order_type":      "takeaway",
			"customer_name":   "Paket",
			"items": []map[string]any{
				{
					"product_id":   bundle,
					"quantity":     quantity,
					"bundle_items": selections,
				},
			},
		}
	}

	validSelections := func() []map[string]any {
		return []map[string]any{
			{
				"slot_id":    coffeeSlotID,
				"product_id": coffee,
			},
			{
				"slot_id":    breadSlotID,
				"product_id": bread,
			},
		}
	}

	readOrderCount := func(tb testing.TB) int {
		tb.Helper()

		var count int

		inStore(tb, func(tx *sqlx.Tx) error {
			return tx.GetContext(
				ctx,
				&count,
				`SELECT COUNT(*)
				 FROM orders
				 WHERE store_id = $1`,
				storeID,
			)
		})

		return count
	}

	if !t.Run("RejectsInvalidBundleSelections", func(t *testing.T) {
		tests := []struct {
			name       string
			selections []map[string]any
		}{
			{
				name: "missing_required_slot",
				selections: []map[string]any{
					{
						"slot_id":    coffeeSlotID,
						"product_id": coffee,
					},
				},
			},
			{
				name: "product_not_allowed_in_slot",
				selections: []map[string]any{
					{
						"slot_id":    coffeeSlotID,
						"product_id": bread,
					},
					{
						"slot_id":    breadSlotID,
						"product_id": bread,
					},
				},
			},
			{
				name: "unknown_slot",
				selections: []map[string]any{
					{
						"slot_id":    uuid.New(),
						"product_id": coffee,
					},
					{
						"slot_id":    breadSlotID,
						"product_id": bread,
					},
				},
			},
			{
				name: "duplicate_slot",
				selections: []map[string]any{
					{
						"slot_id":    coffeeSlotID,
						"product_id": coffee,
					},
					{
						"slot_id":    coffeeSlotID,
						"product_id": coffee,
					},
					{
						"slot_id":    breadSlotID,
						"product_id": bread,
					},
				},
			},
		}

		for _, tt := range tests {
			if !t.Run(tt.name, func(t *testing.T) {
				stockBefore := readBreadStock(t)
				ordersBefore := readOrderCount(t)

				res := call(
					t,
					http.MethodPost,
					"/pos/orders",
					cashier,
					newOrderBody(
						"bundle-invalid-"+uuid.NewString(),
						1,
						tt.selections,
					),
				)

				assertBundleHTTPStatus(
					t,
					res,
					http.StatusBadRequest,
				)

				if got := readBreadStock(t); got != stockBefore {
					t.Fatalf(
						"rejected order changed stock: before=%d after=%d",
						stockBefore,
						got,
					)
				}

				if got := readOrderCount(t); got != ordersBefore {
					t.Fatalf(
						"rejected order changed order count: before=%d after=%d",
						ordersBefore,
						got,
					)
				}
			}) {
				return
			}
		}
	}) {
		return
	}

	t.Run("BundleSellsAsComponentLines", func(t *testing.T) {
		const expectedSubtotal = bundlePrice * bundleQuantity

		ordersBefore := readOrderCount(t)

		body := newOrderBody(
			"bundle-"+uuid.NewString(),
			bundleQuantity,
			validSelections(),
		)

		res := call(
			t,
			http.MethodPost,
			"/pos/orders",
			cashier,
			body,
		)

		assertBundleHTTPStatus(
			t,
			res,
			http.StatusCreated,
		)

		var created struct {
			Order domain.Order `json:"order"`
		}

		decodeBundleResponse(t, res, &created)

		if created.Order.ID == uuid.Nil {
			t.Fatal("bundle order returned an invalid identifier")
		}

		if created.Order.SubtotalAmount != expectedSubtotal {
			t.Fatalf(
				"bundle subtotal = %d, want %d",
				created.Order.SubtotalAmount,
				expectedSubtotal,
			)
		}

		if created.Order.TotalAmount <= 0 {
			t.Fatal("bundle order total must be positive")
		}

		if got := readOrderCount(t); got != ordersBefore+1 {
			t.Fatalf(
				"expected one new order, got %d",
				got-ordersBefore,
			)
		}

		stockAfterCreate := readBreadStock(t)

		// Retry the same logical order before payment.
		// Both HTTP 200 and 201 are accepted replay representations,
		// provided the original order is returned without mutation.
		replay := call(
			t,
			http.MethodPost,
			"/pos/orders",
			cashier,
			body,
		)

		if replay.Code != http.StatusOK &&
			replay.Code != http.StatusCreated {
			t.Fatalf(
				"idempotent order replay returned HTTP %d",
				replay.Code,
			)
		}

		var replayed struct {
			Order domain.Order `json:"order"`
		}

		decodeBundleResponse(t, replay, &replayed)

		if replayed.Order.ID != created.Order.ID {
			t.Fatal("idempotent replay returned a different order")
		}

		if replayed.Order.SubtotalAmount != expectedSubtotal ||
			replayed.Order.TotalAmount != created.Order.TotalAmount {
			t.Fatal("idempotent replay changed order pricing")
		}

		if got := readOrderCount(t); got != ordersBefore+1 {
			t.Fatal("idempotent replay created another order")
		}

		if got := readBreadStock(t); got != stockAfterCreate {
			t.Fatal("idempotent replay consumed additional stock")
		}

		paymentPath := fmt.Sprintf(
			"/pos/orders/%s/payments",
			created.Order.ID,
		)

		paymentBody := map[string]any{
			"idempotency_key":      "pay-" + uuid.NewString(),
			"method":               "cash",
			"cash_tendered_amount": created.Order.TotalAmount,
		}

		payRes := call(
			t,
			http.MethodPost,
			paymentPath,
			cashier,
			paymentBody,
		)

		assertBundleHTTPStatus(
			t,
			payRes,
			http.StatusOK,
		)

		var paid struct {
			Payment struct {
				ID uuid.UUID `json:"id"`
			} `json:"payment"`
		}

		decodeBundleResponse(t, payRes, &paid)

		if paid.Payment.ID == uuid.Nil {
			t.Fatal("cash payment returned an invalid identifier")
		}

		type componentLine struct {
			ProductID uuid.UUID `db:"product_id"`
			Quantity  int64     `db:"quantity"`
			Subtotal  int64     `db:"subtotal_amount"`
			GroupID   uuid.UUID `db:"bundle_group_id"`
			Station   string    `db:"snapshot_prep_station"`
		}

		var lines []componentLine

		inStore(t, func(tx *sqlx.Tx) error {
			return tx.SelectContext(
				ctx,
				&lines,
				`SELECT
					product_id,
					quantity,
					subtotal_amount,
					bundle_group_id,
					snapshot_prep_station
				 FROM order_items
				 WHERE store_id = $1
				   AND order_id = $2`,
				storeID,
				created.Order.ID,
			)
		})

		if len(lines) != 2 {
			t.Fatalf(
				"component line count = %d, want 2",
				len(lines),
			)
		}

		if lines[0].GroupID == uuid.Nil ||
			lines[0].GroupID != lines[1].GroupID {
			t.Fatal("component lines must share a non-zero bundle group")
		}

		type expectedComponent struct {
			station string
			price   int64
		}

		expected := map[uuid.UUID]expectedComponent{
			coffee: {
				station: "bar",
				price:   bundleCoffeePrice,
			},
			bread: {
				station: "kitchen",
				price:   bundleBreadPrice,
			},
		}

		const componentPriceTotal = bundleCoffeePrice +
			bundleBreadPrice

		seen := make(map[uuid.UUID]struct{}, len(expected))

		var allocatedSubtotal int64

		for _, line := range lines {
			want, ok := expected[line.ProductID]
			if !ok {
				t.Fatalf(
					"unexpected bundle component %s",
					line.ProductID,
				)
			}

			if _, duplicate := seen[line.ProductID]; duplicate {
				t.Fatalf(
					"duplicate component line for %s",
					line.ProductID,
				)
			}

			seen[line.ProductID] = struct{}{}

			if line.Quantity != bundleQuantity {
				t.Errorf(
					"component %s quantity = %d, want %d",
					line.ProductID,
					line.Quantity,
					bundleQuantity,
				)
			}

			if line.Station != want.station {
				t.Errorf(
					"component %s station = %q, want %q",
					line.ProductID,
					line.Station,
					want.station,
				)
			}

			// Validate proportional allocation using integer arithmetic.
			// Allow up to one rupiah of rounding per bundle because
			// allocation may occur per unit or per aggregated line.
			numerator := expectedSubtotal * want.price
			lower := numerator / componentPriceTotal
			upper := lower

			if numerator%componentPriceTotal != 0 {
				upper++
			}

			if line.Subtotal < lower-bundleQuantity ||
				line.Subtotal > upper+bundleQuantity {
				t.Errorf(
					"component %s subtotal = %d, expected approximately %d",
					line.ProductID,
					line.Subtotal,
					lower,
				)
			}

			if line.Subtotal <= 0 {
				t.Errorf(
					"component %s has a non-positive subtotal",
					line.ProductID,
				)
			}

			allocatedSubtotal += line.Subtotal
		}

		if len(seen) != len(expected) {
			t.Fatal("one or more required components are missing")
		}

		if allocatedSubtotal != expectedSubtotal {
			t.Fatalf(
				"allocated subtotal = %d, want %d",
				allocatedSubtotal,
				expectedSubtotal,
			)
		}

		const expectedStock = bundleInitialStock - bundleQuantity

		if got := readBreadStock(t); got != expectedStock {
			t.Fatalf(
				"component stock = %d, want %d",
				got,
				expectedStock,
			)
		}

		var paymentCount int

		inStore(t, func(tx *sqlx.Tx) error {
			return tx.GetContext(
				ctx,
				&paymentCount,
				`SELECT COUNT(*)
				 FROM payments
				 WHERE store_id = $1
				   AND order_id = $2`,
				storeID,
				created.Order.ID,
			)
		})

		if paymentCount != 1 {
			t.Fatalf(
				"payment count = %d, want 1",
				paymentCount,
			)
		}

		var paymentStatus string

		inStore(t, func(tx *sqlx.Tx) error {
			return tx.GetContext(
				ctx,
				&paymentStatus,
				`SELECT status
				 FROM payments
				 WHERE store_id = $1
				   AND order_id = $2
				   AND id = $3`,
				storeID,
				created.Order.ID,
				paid.Payment.ID,
			)
		})

		if paymentStatus != "paid" {
			t.Fatalf(
				"cash payment status = %q, want paid",
				paymentStatus,
			)
		}
	})
}

// assertBundleDatabaseRoles verifies effective PostgreSQL identities.
// Role and database-name checks are not substitutes for a dedicated,
// disposable integration database.
func assertBundleDatabaseRoles(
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

// decodeBundleResponse rejects malformed JSON without exposing
// complete response bodies or authentication credentials.
func decodeBundleResponse(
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

func assertBundleHTTPStatus(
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

// bundleJSONContainsString searches decoded JSON values for an exact
// string match instead of matching arbitrary response substrings.
//
// This verifies identifier presence, not the complete catalog schema
// or the parent-child relationship between products and bundle slots.
func bundleJSONContainsString(value any, want string) bool {
	switch v := value.(type) {
	case string:
		return v == want

	case []any:
		for _, item := range v {
			if bundleJSONContainsString(item, want) {
				return true
			}
		}

	case map[string]any:
		for _, item := range v {
			if bundleJSONContainsString(item, want) {
				return true
			}
		}
	}

	return false
}
