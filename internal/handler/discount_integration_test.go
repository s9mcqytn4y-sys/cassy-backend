package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/s9mcqytn4y-sys/cassy-backend/internal/config"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/domain"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/handler"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/database"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/rbac"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/repository/postgres"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/service"
)

const (
	discountIntegrationTimeout = 3 * time.Minute

	discountTestPIN       = "482913"
	discountTestJWTSecret = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	discountTestProductPrice  int64 = 50_000
	discountTestSubtotal      int64 = 100_000
	discountTestTaxBPS              = 1_000
	discountTestCashierMaxBPS       = 1_000
	discountTestOriginalTax   int64 = 10_000
	discountTestOriginalTotal int64 = 110_000
)

// TestIntegrationOrderDiscounts verifies order-level discount behavior
// using real PostgreSQL repositories and authenticated HTTP handlers.
//
// Coverage:
//
//   - Invalid discount requests.
//   - Cashier discounts within the configured limit.
//   - Fixed-amount and basis-point discounts.
//   - Tax recalculation after discounts.
//   - Payment using the discounted total.
//   - Duplicate discount rejection.
//   - Paid-order discount rejection.
//   - Owner approval for discounts above the cashier limit.
//   - Approval binding to the requested amount.
//   - Approval replay rejection.
//   - Full complimentary orders without payment.
//   - Persisted order state and discount audit records.
//
// The test provisions an independent tenant to avoid modifying shared
// seed accounts, catalog products, cash drawers, or store settings.
//
// Application requests must use the restricted application database
// role. The migration connection is reserved for fixture provisioning
// and independent persistence assertions.
//
// Run only against a dedicated, disposable integration database.
// Never configure production database credentials for this test.
func TestIntegrationOrderDiscounts(t *testing.T) {
	appDSN := strings.TrimSpace(
		os.Getenv("TEST_APP_DATABASE_URL"),
	)
	migratorDSN := strings.TrimSpace(
		os.Getenv("TEST_MIGRATOR_DATABASE_URL"),
	)

	switch {
	case appDSN == "" && migratorDSN == "":
		t.Skip("discount integration database is not configured")

	case appDSN == "" || migratorDSN == "":
		t.Fatal(
			"both TEST_APP_DATABASE_URL and " +
				"TEST_MIGRATOR_DATABASE_URL must be configured",
		)

	case appDSN == migratorDSN:
		t.Fatal("application and migration DSNs must be distinct")
	}

	ctx, cancel := context.WithTimeout(
		t.Context(),
		discountIntegrationTimeout,
	)
	defer cancel()

	db, err := database.NewPostgresDB(&config.Config{
		DatabaseURL: appDSN,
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

	type databaseRole struct {
		Name      string `db:"role_name"`
		Superuser bool   `db:"rolsuper"`
		BypassRLS bool   `db:"rolbypassrls"`
	}

	const roleQuery = `
		SELECT
			rolname AS role_name,
			rolsuper,
			rolbypassrls
		FROM pg_roles
		WHERE rolname = current_user`

	var appRole databaseRole

	if err := db.GetContext(
		ctx,
		&appRole,
		roleQuery,
	); err != nil {
		t.Fatal("failed to inspect application database role")
	}

	if appRole.Name != "cassy_app" ||
		appRole.Superuser ||
		appRole.BypassRLS {
		t.Fatal("application role must be cassy_app without RLS bypass")
	}

	var migratorRole databaseRole

	if err := migratorDB.GetContext(
		ctx,
		&migratorRole,
		roleQuery,
	); err != nil {
		t.Fatal("failed to inspect migration database role")
	}

	if migratorRole.Name != "cassy_migrator" ||
		migratorRole.Superuser {
		t.Fatal("unexpected migration database role")
	}

	var appDatabase string
	var migratorDatabase string

	if err := db.GetContext(
		ctx,
		&appDatabase,
		`SELECT current_database()`,
	); err != nil {
		t.Fatal("failed to inspect application database")
	}

	if err := migratorDB.GetContext(
		ctx,
		&migratorDatabase,
		`SELECT current_database()`,
	); err != nil {
		t.Fatal("failed to inspect migration database")
	}

	if appDatabase != migratorDatabase {
		t.Fatal("application and migration database names do not match")
	}

	suffix := uuid.NewString()[:8]
	slug := "disc-" + suffix

	email := func(name string) string {
		return name + ".disc." + suffix + "@cassy.example"
	}

	storeID, ownerID, err := service.BootstrapStore(
		ctx,
		migratorDB,
		service.BootstrapStoreInput{
			Slug:       slug,
			StoreName:  "Kafe Diskon Test",
			OwnerName:  "Pemilik Diskon Test",
			OwnerEmail: email("owner"),
			PIN:        discountTestPIN,
		},
	)
	if err != nil {
		t.Fatalf("bootstrap discount tenant: %v", err)
	}

	if storeID == uuid.Nil || ownerID == uuid.Nil {
		t.Fatal("tenant bootstrap returned invalid identifiers")
	}

	// Provision explicit financial settings rather than depending on
	// migration defaults that may change independently of this test.
	result, err := migratorDB.ExecContext(
		ctx,
		`UPDATE stores
		 SET tax_bps = $2,
		     service_bps = 0,
		     enabled_payment_methods = '["cash"]'::jsonb
		 WHERE id = $1`,
		storeID,
		discountTestTaxBPS,
	)
	if err != nil {
		t.Fatalf("configure store financial settings: %v", err)
	}

	affected, err := result.RowsAffected()
	if err != nil {
		t.Fatalf("inspect store fixture update: %v", err)
	}

	if affected != 1 {
		t.Fatalf("updated stores = %d, want 1", affected)
	}

	result, err = migratorDB.ExecContext(
		ctx,
		`INSERT INTO store_settings (store_id, cashier_max_discount_bps)
		 VALUES ($1, $2) ON CONFLICT (store_id)
		 DO UPDATE SET cashier_max_discount_bps = EXCLUDED.cashier_max_discount_bps`,
		storeID,
		discountTestCashierMaxBPS,
	)
	if err != nil {
		t.Fatalf("configure cashier discount limit: %v", err)
	}

	affected, err = result.RowsAffected()
	if err != nil {
		t.Fatalf("inspect cashier discount configuration: %v", err)
	}

	if affected != 1 {
		t.Fatalf("updated store settings = %d, want 1", affected)
	}

	result, err = migratorDB.ExecContext(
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
			'Kasir Diskon Test',
			'cashier',
			pin_hash,
			true,
			NOW()
		FROM users
		WHERE store_id = $1
		  AND id = $2`,
		storeID,
		ownerID,
		email("cashier"),
	)
	if err != nil {
		t.Fatalf("create cashier fixture: %v", err)
	}

	affected, err = result.RowsAffected()
	if err != nil {
		t.Fatalf("inspect cashier fixture: %v", err)
	}

	if affected != 1 {
		t.Fatalf("created cashiers = %d, want 1", affected)
	}

	productID := uuid.New()

	result, err = migratorDB.ExecContext(
		ctx,
		`WITH product AS (
			INSERT INTO products (
				id,
				store_id,
				name,
				base_price,
				is_available
			)
			VALUES ($1, $2, 'Kopi Diskon Test', 0, true)
			RETURNING store_id, id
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
			$3,
			true
		FROM product`,
		productID,
		storeID,
		discountTestProductPrice,
	)
	if err != nil {
		t.Fatalf("create product fixture: %v", err)
	}

	affected, err = result.RowsAffected()
	if err != nil {
		t.Fatalf("inspect product fixture: %v", err)
	}

	if affected != 1 {
		t.Fatalf("created product variants = %d, want 1", affected)
	}

	// Gin mode is process-global. Keep this integration test sequential
	// and restore the previous mode when the test completes.
	previousGinMode := gin.Mode()
	gin.SetMode(gin.TestMode)

	t.Cleanup(func() {
		gin.SetMode(previousGinMode)
	})

	authService := service.NewAuthService(
		db,
		postgres.NewAuthRepository(),
		discountTestJWTSecret,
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

	authHandler := handler.NewAuthHandler(authService)

	orderRepo := postgres.NewOrderRepository()
	paymentRepo := postgres.NewPaymentRepository()

	orderService := service.NewOrderService(
		db,
		orderRepo,
	)

	paymentService := service.NewPaymentService(
		db,
		paymentRepo,
		orderRepo,
		nil,
	)

	operationalService := service.NewOperationalService(
		db,
		orderRepo,
		paymentRepo,
		nil,
		nil,
		nil,
	)

	posHandler := handler.NewPOSHandler(
		orderService,
		paymentService,
		service.NewSettingsService(db),
	)

	posHandler.SetOperational(operationalService)

	shiftHandler := handler.NewShiftHandler(
		service.NewShiftService(db),
	)

	approvalHandler := handler.NewApprovalHandler(
		service.NewApprovalService(
			db,
			operationalService,
		),
	)

	router := gin.New()

	router.POST(
		"/login",
		authHandler.Login,
	)

	router.POST(
		"/pos/drawers",
		authHandler.RequirePermission(rbac.CashDrawerManage),
		shiftHandler.CreateDrawer,
	)

	router.POST(
		"/pos/shifts",
		authHandler.RequireStaff(),
		shiftHandler.OpenShift,
	)

	router.POST(
		"/pos/shifts/:id/force-close",
		authHandler.RequireStaff(),
		shiftHandler.ForceCloseShift,
	)

	router.POST(
		"/pos/orders",
		authHandler.RequireStaff(),
		posHandler.CreateOrder,
	)

	router.POST(
		"/pos/orders/:id/payments",
		authHandler.RequireStaff(),
		posHandler.InitiatePayment,
	)

	router.POST(
		"/pos/orders/:id/discount",
		authHandler.RequirePermission(rbac.OrderDiscountApply),
		posHandler.ApplyDiscount,
	)

	router.POST(
		"/pos/approvals",
		authHandler.RequireStaff(),
		approvalHandler.Create,
	)

	router.POST(
		"/approvals/:id/approve",
		authHandler.RequirePermission(rbac.ApprovalDecide),
		approvalHandler.Approve,
	)

	call := func(
		tb testing.TB,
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

		req := httptest.NewRequestWithContext(
			ctx,
			http.MethodPost,
			path,
			&buf,
		)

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

	login := func(tb testing.TB, who string) string {
		tb.Helper()

		res := call(
			tb,
			"/login",
			"",
			map[string]string{
				"store_slug": slug,
				"email":      email(who),
				"pin":        discountTestPIN,
			},
		)

		assertDiscountIntegrationStatus(
			tb,
			res,
			http.StatusOK,
		)

		var session struct {
			AccessToken string `json:"access_token"`
		}

		decodeDiscountIntegrationJSON(
			tb,
			res,
			&session,
		)

		if strings.TrimSpace(session.AccessToken) == "" {
			tb.Fatal("fixture login returned an empty access token")
		}

		return session.AccessToken
	}

	owner := login(t, "owner")
	cashier := login(t, "cashier")

	drawerRes := call(
		t,
		"/pos/drawers",
		owner,
		map[string]any{
			"name": "Laci Diskon Test",
		},
	)

	assertDiscountIntegrationStatus(
		t,
		drawerRes,
		http.StatusCreated,
	)

	var drawer domain.CashDrawer

	decodeDiscountIntegrationJSON(
		t,
		drawerRes,
		&drawer,
	)

	if drawer.ID == uuid.Nil {
		t.Fatal("drawer creation returned an invalid identifier")
	}

	shiftRes := call(
		t,
		"/pos/shifts",
		cashier,
		map[string]any{
			"drawer_id":     drawer.ID,
			"opening_float": int64(100_000),
		},
	)

	assertDiscountIntegrationStatus(
		t,
		shiftRes,
		http.StatusCreated,
	)

	var opened struct {
		Shift domain.Shift `json:"shift"`
	}

	decodeDiscountIntegrationJSON(
		t,
		shiftRes,
		&opened,
	)

	if opened.Shift.ID == uuid.Nil {
		t.Fatal("shift creation returned an invalid identifier")
	}

	// Cleanup must not depend on t.Context(), which is canceled
	// before registered cleanup functions execute.
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(
			context.Background(),
			15*time.Second,
		)
		defer cleanupCancel()

		body, err := json.Marshal(map[string]string{
			"reason": "Selesai pengujian integrasi diskon",
		})
		if err != nil {
			t.Error("failed to encode shift cleanup request")
			return
		}

		req := httptest.NewRequestWithContext(
			cleanupCtx,
			http.MethodPost,
			"/pos/shifts/"+opened.Shift.ID.String()+"/force-close",
			bytes.NewReader(body),
		)

		req.Header.Set("Authorization", "Bearer "+owner)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")

		recorder := httptest.NewRecorder()

		router.ServeHTTP(recorder, req)

		if recorder.Code < http.StatusOK ||
			recorder.Code >= http.StatusMultipleChoices {
			t.Errorf(
				"shift cleanup returned HTTP %d",
				recorder.Code,
			)
		}
	})

	newOrder := func(tb testing.TB) domain.Order {
		tb.Helper()

		res := call(
			tb,
			"/pos/orders",
			cashier,
			map[string]any{
				"idempotency_key": "disc-" + uuid.NewString(),
				"order_type":      "takeaway",
				"items": []map[string]any{
					{
						"product_id": productID,
						"quantity":   2,
					},
				},
			},
		)

		assertDiscountIntegrationStatus(
			tb,
			res,
			http.StatusCreated,
		)

		var created struct {
			Order domain.Order `json:"order"`
		}

		decodeDiscountIntegrationJSON(
			tb,
			res,
			&created,
		)

		order := created.Order

		if order.ID == uuid.Nil {
			tb.Fatal("order creation returned an invalid identifier")
		}

		if strings.TrimSpace(order.OrderNumber) == "" {
			tb.Fatal("order creation returned an empty order number")
		}

		if order.SubtotalAmount != discountTestSubtotal {
			tb.Fatalf(
				"initial subtotal = %d, want %d",
				order.SubtotalAmount,
				discountTestSubtotal,
			)
		}

		if order.DiscountAmount != 0 {
			tb.Fatalf(
				"initial discount = %d, want 0",
				order.DiscountAmount,
			)
		}

		if order.TaxAmount != discountTestOriginalTax {
			tb.Fatalf(
				"initial tax = %d, want %d",
				order.TaxAmount,
				discountTestOriginalTax,
			)
		}

		if order.TotalAmount != discountTestOriginalTotal {
			tb.Fatalf(
				"initial total = %d, want %d",
				order.TotalAmount,
				discountTestOriginalTotal,
			)
		}

		return order
	}

	discount := func(
		tb testing.TB,
		token string,
		orderID uuid.UUID,
		body map[string]any,
	) *httptest.ResponseRecorder {
		tb.Helper()

		return call(
			tb,
			"/pos/orders/"+orderID.String()+"/discount",
			token,
			body,
		)
	}

	applyDiscount := func(
		tb testing.TB,
		token string,
		orderID uuid.UUID,
		body map[string]any,
	) service.ApplyDiscountResult {
		tb.Helper()

		res := discount(
			tb,
			token,
			orderID,
			body,
		)

		assertDiscountIntegrationStatus(
			tb,
			res,
			http.StatusOK,
		)

		var out service.ApplyDiscountResult

		decodeDiscountIntegrationJSON(
			tb,
			res,
			&out,
		)

		if out.Order.ID != orderID {
			tb.Fatal("discount response returned an unexpected order")
		}

		return out
	}

	type persistedOrderAmounts struct {
		Subtotal int64 `db:"subtotal_amount"`
		Discount int64 `db:"discount_amount"`
		Tax      int64 `db:"tax_amount"`
		Total    int64 `db:"total_amount"`
	}

	loadAmounts := func(
		tb testing.TB,
		orderID uuid.UUID,
	) persistedOrderAmounts {
		tb.Helper()

		var amounts persistedOrderAmounts

		if err := migratorDB.GetContext(
			ctx,
			&amounts,
			`SELECT
				subtotal_amount,
				discount_amount,
				tax_amount,
				total_amount
			 FROM orders
			 WHERE store_id = $1
			   AND id = $2`,
			storeID,
			orderID,
		); err != nil {
			tb.Fatalf("load persisted order amounts: %v", err)
		}

		return amounts
	}

	assertAmounts := func(
		tb testing.TB,
		orderID uuid.UUID,
		want persistedOrderAmounts,
	) {
		tb.Helper()

		got := loadAmounts(tb, orderID)

		if got != want {
			tb.Fatalf(
				"persisted order amounts = %+v, want %+v",
				got,
				want,
			)
		}
	}

	originalAmounts := persistedOrderAmounts{
		Subtotal: discountTestSubtotal,
		Discount: 0,
		Tax:      discountTestOriginalTax,
		Total:    discountTestOriginalTotal,
	}

	payCash := func(
		tb testing.TB,
		orderID uuid.UUID,
		amount int64,
	) {
		tb.Helper()

		res := call(
			tb,
			"/pos/orders/"+orderID.String()+"/payments",
			cashier,
			map[string]any{
				"idempotency_key":      "disc-pay-" + uuid.NewString(),
				"method":               "cash",
				"cash_tendered_amount": amount,
			},
		)

		assertDiscountIntegrationStatus(
			tb,
			res,
			http.StatusOK,
		)

		// Assert the persisted financial state rather than matching
		// an arbitrary substring in the payment response.
		var paymentStatus string

		if err := migratorDB.GetContext(
			ctx,
			&paymentStatus,
			`SELECT payment_status
			 FROM orders
			 WHERE store_id = $1
			   AND id = $2`,
			storeID,
			orderID,
		); err != nil {
			tb.Fatalf("load order payment status: %v", err)
		}

		if paymentStatus != string(domain.OrderPaymentStatusPaid) {
			tb.Fatalf(
				"payment status = %q, want paid",
				paymentStatus,
			)
		}

		var paidAmount int64

		if err := migratorDB.GetContext(
			ctx,
			&paidAmount,
			`SELECT COALESCE(SUM(amount), 0)
			 FROM payments
			 WHERE store_id = $1
			   AND order_id = $2
			   AND status = 'paid'`,
			storeID,
			orderID,
		); err != nil {
			tb.Fatalf("load confirmed payment amount: %v", err)
		}

		if paidAmount != amount {
			tb.Fatalf(
				"confirmed payment amount = %d, want %d",
				paidAmount,
				amount,
			)
		}
	}

	countDiscountAudits := func(
		tb testing.TB,
		orderNumber string,
	) int64 {
		tb.Helper()

		var count int64

		if err := migratorDB.GetContext(
			ctx,
			&count,
			`SELECT COUNT(*)
			 FROM audit_logs
			 WHERE store_id = $1
			   AND action = 'ORDER_DISCOUNT'
			   AND reference_id = $2`,
			storeID,
			orderNumber,
		); err != nil {
			tb.Fatalf("load discount audit count: %v", err)
		}

		return count
	}

	t.Run("UnauthenticatedDiscountRejected", func(t *testing.T) {
		order := newOrder(t)

		res := discount(
			t,
			"",
			order.ID,
			map[string]any{
				"discount_amount": int64(5_000),
				"reason":          "Promo",
			},
		)

		assertDiscountIntegrationStatus(
			t,
			res,
			http.StatusUnauthorized,
		)

		assertAmounts(t, order.ID, originalAmounts)

		if count := countDiscountAudits(t, order.OrderNumber); count != 0 {
			t.Fatalf("unauthorized discount audits = %d, want 0", count)
		}
	})

	t.Run("InvalidDiscountRequests", func(t *testing.T) {
		order := newOrder(t)

		tests := []struct {
			name string
			body map[string]any
		}{
			{
				name: "missing_amount_and_bps",
				body: map[string]any{
					"reason": "Promo",
				},
			},
			{
				name: "zero_amount",
				body: map[string]any{
					"discount_amount": int64(0),
					"reason":          "Promo",
				},
			},
			{
				name: "negative_amount",
				body: map[string]any{
					"discount_amount": int64(-1),
					"reason":          "Promo",
				},
			},
			{
				name: "negative_bps",
				body: map[string]any{
					"discount_bps": -1,
					"reason":       "Promo",
				},
			},
			{
				name: "amount_exceeds_subtotal",
				body: map[string]any{
					"discount_amount": discountTestSubtotal + 1,
					"reason":          "Promo",
				},
			},
			{
				name: "bps_exceeds_one_hundred_percent",
				body: map[string]any{
					"discount_bps": 10_001,
					"reason":       "Promo",
				},
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				// Use the owner to isolate input validation from
				// cashier discount-limit enforcement.
				res := discount(
					t,
					owner,
					order.ID,
					tt.body,
				)

				assertDiscountIntegrationStatus(
					t,
					res,
					http.StatusUnprocessableEntity,
				)

				assertAmounts(
					t,
					order.ID,
					originalAmounts,
				)
			})
		}

		if count := countDiscountAudits(t, order.OrderNumber); count != 0 {
			t.Fatalf("invalid discount audits = %d, want 0", count)
		}
	})

	t.Run("WithinCashierLimitRetotals", func(t *testing.T) {
		order := newOrder(t)

		out := applyDiscount(
			t,
			cashier,
			order.ID,
			map[string]any{
				"discount_bps": discountTestCashierMaxBPS,
				"reason":       "Member",
			},
		)

		if out.Compliment {
			t.Fatal("partial discount must not be a compliment")
		}

		if out.Order.SubtotalAmount != 100_000 ||
			out.Order.DiscountAmount != 10_000 ||
			out.Order.TaxAmount != 9_000 ||
			out.Order.TotalAmount != 99_000 {
			t.Fatalf(
				"unexpected discounted amounts: "+
					"subtotal=%d discount=%d tax=%d total=%d",
				out.Order.SubtotalAmount,
				out.Order.DiscountAmount,
				out.Order.TaxAmount,
				out.Order.TotalAmount,
			)
		}

		want := persistedOrderAmounts{
			Subtotal: 100_000,
			Discount: 10_000,
			Tax:      9_000,
			Total:    99_000,
		}

		assertAmounts(t, order.ID, want)

		res := discount(
			t,
			cashier,
			order.ID,
			map[string]any{
				"discount_amount": int64(1_000),
				"reason":          "Diskon kedua",
			},
		)

		assertDiscountIntegrationErrorCode(
			t,
			res,
			"ORDER_NOT_DISCOUNTABLE",
		)

		assertAmounts(t, order.ID, want)

		if count := countDiscountAudits(t, order.OrderNumber); count != 1 {
			t.Fatalf("successful discount audits = %d, want 1", count)
		}

		payCash(t, order.ID, 99_000)

		assertAmounts(t, order.ID, want)
	})

	t.Run("FixedAmountWithinCashierLimit", func(t *testing.T) {
		order := newOrder(t)

		out := applyDiscount(
			t,
			cashier,
			order.ID,
			map[string]any{
				"discount_amount": int64(5_000),
				"reason":          "Promo nominal",
			},
		)

		if out.Compliment ||
			out.Order.DiscountAmount != 5_000 ||
			out.Order.TaxAmount != 9_500 ||
			out.Order.TotalAmount != 104_500 {
			t.Fatal("fixed-amount discount produced incorrect totals")
		}

		assertAmounts(
			t,
			order.ID,
			persistedOrderAmounts{
				Subtotal: 100_000,
				Discount: 5_000,
				Tax:      9_500,
				Total:    104_500,
			},
		)
	})

	t.Run("CashierLimitBoundary", func(t *testing.T) {
		order := newOrder(t)

		res := discount(
			t,
			cashier,
			order.ID,
			map[string]any{
				"discount_amount": int64(10_001),
				"reason":          "Melebihi batas kasir",
			},
		)

		assertDiscountIntegrationErrorCode(
			t,
			res,
			"OWNER_PIN_REQUIRED",
		)

		assertAmounts(t, order.ID, originalAmounts)

		out := applyDiscount(
			t,
			cashier,
			order.ID,
			map[string]any{
				"discount_amount": int64(10_000),
				"reason":          "Batas diskon kasir",
			},
		)

		if out.Order.DiscountAmount != 10_000 ||
			out.Order.TotalAmount != 99_000 {
			t.Fatal("cashier discount limit boundary is incorrect")
		}
	})

	t.Run("AboveLimitNeedsOwnerApproval", func(t *testing.T) {
		order := newOrder(t)

		const approvedAmount int64 = 30_000
		const reason = "Komplain rasa"

		res := discount(
			t,
			cashier,
			order.ID,
			map[string]any{
				"discount_amount": approvedAmount,
				"reason":          reason,
			},
		)

		assertDiscountIntegrationErrorCode(
			t,
			res,
			"OWNER_PIN_REQUIRED",
		)

		assertAmounts(t, order.ID, originalAmounts)

		approvalRes := call(
			t,
			"/pos/approvals",
			cashier,
			map[string]any{
				"action":       "discount",
				"reference_id": order.ID,
				"reason":       reason,
				"params": map[string]any{
					"amount": approvedAmount,
				},
			},
		)

		assertDiscountIntegrationStatus(
			t,
			approvalRes,
			http.StatusCreated,
		)

		var approval service.Approval

		decodeDiscountIntegrationJSON(
			t,
			approvalRes,
			&approval,
		)

		if approval.ID == uuid.Nil {
			t.Fatal("approval returned an invalid identifier")
		}

		if approval.Amount != approvedAmount {
			t.Fatalf(
				"approval amount = %d, want %d",
				approval.Amount,
				approvedAmount,
			)
		}

		if approval.ReferenceLabel != order.OrderNumber {
			t.Fatal("approval reference label does not match the order")
		}

		approvePath := "/approvals/" +
			approval.ID.String() +
			"/approve"

		t.Run("PendingApprovalCannotAuthorizeDiscount", func(t *testing.T) {
			res := discount(
				t,
				cashier,
				order.ID,
				map[string]any{
					"discount_amount": approvedAmount,
					"reason":          reason,
					"approval_id":     approval.ID,
				},
			)

			assertDiscountIntegrationErrorCode(
				t,
				res,
				"APPROVAL_INVALID",
			)

			assertAmounts(t, order.ID, originalAmounts)
		})

		t.Run("CashierCannotApproveOwnRequest", func(t *testing.T) {
			res := call(
				t,
				approvePath,
				cashier,
				map[string]string{
					"pin": discountTestPIN,
				},
			)

			assertDiscountIntegrationStatus(
				t,
				res,
				http.StatusForbidden,
			)

			assertAmounts(t, order.ID, originalAmounts)
		})

		approveRes := call(
			t,
			approvePath,
			owner,
			map[string]string{
				"pin": discountTestPIN,
			},
		)

		if approveRes.Code < http.StatusOK ||
			approveRes.Code >= http.StatusMultipleChoices {
			t.Fatalf(
				"owner approval returned HTTP %d",
				approveRes.Code,
			)
		}

		t.Run("ApprovalIsBoundToAmount", func(t *testing.T) {
			res := discount(
				t,
				cashier,
				order.ID,
				map[string]any{
					"discount_amount": int64(35_000),
					"reason":          reason,
					"approval_id":     approval.ID,
				},
			)

			assertDiscountIntegrationErrorCode(
				t,
				res,
				"APPROVAL_INVALID",
			)

			assertAmounts(t, order.ID, originalAmounts)
		})

		t.Run("ApprovalIsBoundToOrder", func(t *testing.T) {
			otherOrder := newOrder(t)

			res := discount(
				t,
				cashier,
				otherOrder.ID,
				map[string]any{
					"discount_amount": approvedAmount,
					"reason":          reason,
					"approval_id":     approval.ID,
				},
			)

			assertDiscountIntegrationErrorCode(
				t,
				res,
				"APPROVAL_INVALID",
			)

			assertAmounts(
				t,
				otherOrder.ID,
				originalAmounts,
			)
		})

		out := applyDiscount(
			t,
			cashier,
			order.ID,
			map[string]any{
				"discount_amount": approvedAmount,
				"reason":          reason,
				"approval_id":     approval.ID,
			},
		)

		if out.Compliment ||
			out.Order.DiscountAmount != approvedAmount ||
			out.Order.TaxAmount != 7_000 ||
			out.Order.TotalAmount != 77_000 {
			t.Fatal("approved discount produced incorrect financial totals")
		}

		want := persistedOrderAmounts{
			Subtotal: 100_000,
			Discount: 30_000,
			Tax:      7_000,
			Total:    77_000,
		}

		assertAmounts(t, order.ID, want)

		t.Run("ConsumedApprovalCannotAuthorizeAnotherOrder", func(t *testing.T) {
			otherOrder := newOrder(t)

			res := discount(
				t,
				cashier,
				otherOrder.ID,
				map[string]any{
					"discount_amount": approvedAmount,
					"reason":          reason,
					"approval_id":     approval.ID,
				},
			)

			assertDiscountIntegrationErrorCode(
				t,
				res,
				"APPROVAL_INVALID",
			)

			assertAmounts(
				t,
				otherOrder.ID,
				originalAmounts,
			)
		})

		t.Run("RepeatedDiscountWithSameApprovalRejected", func(t *testing.T) {
			res := discount(
				t,
				cashier,
				order.ID,
				map[string]any{
					"discount_amount": approvedAmount,
					"reason":          reason,
					"approval_id":     approval.ID,
				},
			)

			assertDiscountIntegrationRejected(t, res)

			assertAmounts(t, order.ID, want)
		})

		if count := countDiscountAudits(t, order.OrderNumber); count != 1 {
			t.Fatalf("approved discount audits = %d, want 1", count)
		}
	})

	t.Run("ApprovalNotNeededWithinCashierLimit", func(t *testing.T) {
		order := newOrder(t)

		res := call(
			t,
			"/pos/approvals",
			cashier,
			map[string]any{
				"action":       "discount",
				"reference_id": order.ID,
				"reason":       "Promo",
				"params": map[string]any{
					"amount": int64(5_000),
				},
			},
		)

		assertDiscountIntegrationErrorCode(
			t,
			res,
			"APPROVAL_NOT_NEEDED",
		)

		assertAmounts(t, order.ID, originalAmounts)
	})

	t.Run("OwnerCanApplyDiscountAboveCashierLimit", func(t *testing.T) {
		order := newOrder(t)

		out := applyDiscount(
			t,
			owner,
			order.ID,
			map[string]any{
				"discount_amount": int64(30_000),
				"reason":          "Kebijakan pemilik",
			},
		)

		if out.Compliment ||
			out.Order.DiscountAmount != 30_000 ||
			out.Order.TaxAmount != 7_000 ||
			out.Order.TotalAmount != 77_000 {
			t.Fatal("owner discount produced incorrect financial totals")
		}

		assertAmounts(
			t,
			order.ID,
			persistedOrderAmounts{
				Subtotal: 100_000,
				Discount: 30_000,
				Tax:      7_000,
				Total:    77_000,
			},
		)
	})

	t.Run("PaidOrderCannotBeDiscounted", func(t *testing.T) {
		order := newOrder(t)

		payCash(
			t,
			order.ID,
			discountTestOriginalTotal,
		)

		res := discount(
			t,
			owner,
			order.ID,
			map[string]any{
				"discount_amount": int64(5_000),
				"reason":          "Diskon setelah pembayaran",
			},
		)

		assertDiscountIntegrationErrorCode(
			t,
			res,
			"ORDER_NOT_DISCOUNTABLE",
		)

		assertAmounts(t, order.ID, originalAmounts)

		if count := countDiscountAudits(t, order.OrderNumber); count != 0 {
			t.Fatalf("paid-order discount audits = %d, want 0", count)
		}
	})

	t.Run("ComplimentSettlesWithoutPayment", func(t *testing.T) {
		order := newOrder(t)

		// A cashier must not bypass the approval policy by applying
		// a full complimentary discount.
		res := discount(
			t,
			cashier,
			order.ID,
			map[string]any{
				"discount_bps": 10_000,
				"reason":       "Tamu pemilik",
			},
		)

		assertDiscountIntegrationErrorCode(
			t,
			res,
			"OWNER_PIN_REQUIRED",
		)

		assertAmounts(t, order.ID, originalAmounts)

		out := applyDiscount(
			t,
			owner,
			order.ID,
			map[string]any{
				"discount_bps": 10_000,
				"reason":       "Tamu pemilik",
			},
		)

		if !out.Compliment {
			t.Fatal("full discount must be marked as a compliment")
		}

		if out.Order.SubtotalAmount != discountTestSubtotal {
			t.Fatal("compliment must preserve the original subtotal")
		}

		if out.Order.DiscountAmount != discountTestSubtotal {
			t.Fatal("compliment must discount the full subtotal")
		}

		if out.Order.TaxAmount != 0 ||
			out.Order.TotalAmount != 0 {
			t.Fatal("compliment must have zero tax and payable total")
		}

		if out.Order.PaymentStatus != domain.OrderPaymentStatusPaid {
			t.Fatal("compliment must settle the order")
		}

		if out.Order.Status == domain.OrderStatusPendingPayment {
			t.Fatal("compliment must leave pending-payment state")
		}

		want := persistedOrderAmounts{
			Subtotal: discountTestSubtotal,
			Discount: discountTestSubtotal,
			Tax:      0,
			Total:    0,
		}

		assertAmounts(t, order.ID, want)

		var persisted struct {
			Status        string `db:"status"`
			PaymentStatus string `db:"payment_status"`
		}

		if err := migratorDB.GetContext(
			ctx,
			&persisted,
			`SELECT status, payment_status
			 FROM orders
			 WHERE store_id = $1
			   AND id = $2`,
			storeID,
			order.ID,
		); err != nil {
			t.Fatalf("load complimentary order state: %v", err)
		}

		if persisted.PaymentStatus != string(domain.OrderPaymentStatusPaid) {
			t.Fatalf(
				"persisted compliment payment status = %q, want paid",
				persisted.PaymentStatus,
			)
		}

		if persisted.Status == string(domain.OrderStatusPendingPayment) {
			t.Fatal("persisted compliment remains pending payment")
		}

		var paymentCount int64

		if err := migratorDB.GetContext(
			ctx,
			&paymentCount,
			`SELECT COUNT(*)
			 FROM payments
			 WHERE store_id = $1
			   AND order_id = $2`,
			storeID,
			order.ID,
		); err != nil {
			t.Fatalf("load complimentary order payment count: %v", err)
		}

		if paymentCount != 0 {
			t.Fatalf(
				"complimentary order payment rows = %d, want 0",
				paymentCount,
			)
		}

		if count := countDiscountAudits(t, order.OrderNumber); count != 1 {
			t.Fatalf("compliment discount audits = %d, want 1", count)
		}

		repeated := discount(
			t,
			owner,
			order.ID,
			map[string]any{
				"discount_bps": 10_000,
				"reason":       "Pengulangan compliment",
			},
		)

		assertDiscountIntegrationErrorCode(
			t,
			repeated,
			"ORDER_NOT_DISCOUNTABLE",
		)

		assertAmounts(t, order.ID, want)

		if count := countDiscountAudits(t, order.OrderNumber); count != 1 {
			t.Fatalf("repeated compliment audits = %d, want 1", count)
		}
	})
}

// decodeDiscountIntegrationJSON decodes a response without printing
// response bodies that may contain authentication material.
func decodeDiscountIntegrationJSON(
	t testing.TB,
	res *httptest.ResponseRecorder,
	dst any,
) {
	t.Helper()

	if err := json.Unmarshal(res.Body.Bytes(), dst); err != nil {
		t.Fatalf(
			"decode JSON response with HTTP status %d: %v",
			res.Code,
			err,
		)
	}
}

// assertDiscountIntegrationStatus verifies an exact HTTP status.
func assertDiscountIntegrationStatus(
	t testing.TB,
	res *httptest.ResponseRecorder,
	want int,
) {
	t.Helper()

	if res.Code == want {
		return
	}

	var response struct {
		Code string `json:"code"`
	}

	if err := json.Unmarshal(
		res.Body.Bytes(),
		&response,
	); err != nil {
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
		response.Code,
	)
}

// assertDiscountIntegrationRejected requires a client-error response.
// Server errors must never satisfy a business-rule rejection test.
func assertDiscountIntegrationRejected(
	t testing.TB,
	res *httptest.ResponseRecorder,
) {
	t.Helper()

	if res.Code < http.StatusBadRequest ||
		res.Code >= http.StatusInternalServerError {
		t.Fatalf(
			"HTTP status = %d, want a 4xx rejection",
			res.Code,
		)
	}
}

// assertDiscountIntegrationErrorCode verifies both the HTTP error class
// and the structured application error code.
//
// Exact status assertions should replace the generic 4xx check once
// the corresponding OpenAPI response contract has been verified.
func assertDiscountIntegrationErrorCode(
	t testing.TB,
	res *httptest.ResponseRecorder,
	want string,
) {
	t.Helper()

	assertDiscountIntegrationRejected(t, res)

	var response struct {
		Code string `json:"code"`
	}

	decodeDiscountIntegrationJSON(
		t,
		res,
		&response,
	)

	if response.Code != want {
		t.Fatalf(
			"HTTP %d error code = %q, want %q",
			res.Code,
			response.Code,
			want,
		)
	}
}
