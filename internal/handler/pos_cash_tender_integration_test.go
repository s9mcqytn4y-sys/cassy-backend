package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/config"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/domain"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/handler"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/auth"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/database"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/rbac"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/repository/postgres"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/service"
)

// TestPOSCashTenderIntegration verifies cash tender, shift binding,
// atomic cash movements, payment idempotency, non-cash settlement,
// and X-report reconciliation on an isolated tenant.
func TestPOSCashTenderIntegration(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TEST_APP_DATABASE_URL"))
	migratorDSN := strings.TrimSpace(os.Getenv("TEST_MIGRATOR_DATABASE_URL"))

	if dsn == "" || migratorDSN == "" {
		t.Skip("TEST_APP_DATABASE_URL and TEST_MIGRATOR_DATABASE_URL required")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()

	db, err := database.NewPostgresDB(&config.Config{
		DatabaseURL: dsn,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	migratorDB, err := database.NewPostgresDB(&config.Config{
		DatabaseURL: migratorDSN,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = migratorDB.Close() })

	const (
		ownerPIN     = "739164"
		cashierPIN   = "628395"
		productPrice = int64(24000)
		openingFloat = int64(150000)
		cashTendered = int64(50000)
	)

	suffix := uuid.NewString()[:8]
	slug := "cash-tender-" + suffix
	ownerEmail := "owner." + suffix + "@example.test"
	cashierEmail := "cashier." + suffix + "@example.test"

	storeID, _, err := service.BootstrapStore(
		ctx,
		migratorDB,
		service.BootstrapStoreInput{
			Slug:       slug,
			StoreName:  "Kafe Uji Kas",
			OwnerName:  "Owner Test",
			OwnerEmail: ownerEmail,
			PIN:        ownerPIN,
		},
	)
	if err != nil {
		t.Fatalf("bootstrap store: %v", err)
	}

	if _, err := migratorDB.ExecContext(ctx, `UPDATE stores SET enabled_payment_methods = '["cash", "static_qris"]'::jsonb
		WHERE id = $1`, storeID); err != nil {
		t.Fatalf("enable cash and static QRIS for the fixture: %v", err)
	}

	inStore := func(fn func(*sqlx.Tx) error) {
		t.Helper()

		if err := database.WithTenantTx(ctx, db, storeID, fn); err != nil {
			t.Fatalf("tenant transaction: %v", err)
		}
	}

	cashierID := uuid.New()
	productID := uuid.New()
	variantID := uuid.New()

	pinHash, err := auth.HashPIN(cashierPIN)
	if err != nil {
		t.Fatal(err)
	}

	// Create independent cashier and catalog fixtures.
	inStore(func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO users (
				id, store_id, email, full_name,
				role, pin_hash, is_active, pin_set_at
			)
			VALUES (
				$1, $2, $3, 'Kasir Test',
				'cashier', $4, true, NOW()
			)
		`, cashierID, storeID, cashierEmail, pinHash); err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO products (
				id, store_id, name,
				base_price, is_available, track_stock
			)
			VALUES ($1, $2, 'Latte Test', $3, true, false)
		`, productID, storeID, productPrice); err != nil {
			return err
		}

		_, err := tx.ExecContext(ctx, `
			INSERT INTO product_variants (
				id, store_id, product_id,
				name, price, is_default
			)
			VALUES ($1, $2, $3, 'Reguler', $4, true)
		`, variantID, storeID, productID, productPrice)

		return err
	})

	gin.SetMode(gin.TestMode)

	authSvc := service.NewAuthService(
		db,
		postgres.NewAuthRepository(),
		uuid.NewString()+uuid.NewString(),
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
	shiftRepo := postgres.NewShiftRepository()

	orderSvc := service.NewOrderService(db, orderRepo)

	paymentSvc := service.NewPaymentService(
		db,
		paymentRepo,
		orderRepo,
		nil,
		service.WithShiftRepository(shiftRepo),
	)

	pos := handler.NewPOSHandler(
		orderSvc,
		paymentSvc,
		service.NewSettingsService(db),
	)

	sh := handler.NewShiftHandler(
		service.NewShiftService(db),
	)

	const (
		loginPath  = "/api/v1/auth/staff/login"
		drawerPath = "/api/v1/pos/drawers"
		shiftPath  = "/api/v1/pos/shifts"
		orderPath  = "/api/v1/pos/orders"
	)

	r := gin.New()

	r.POST(loginPath, ah.Login)

	r.POST(
		drawerPath,
		ah.RequirePermission(rbac.CashDrawerManage),
		sh.CreateDrawer,
	)

	r.POST(
		shiftPath,
		ah.RequirePermission(rbac.ShiftOpen),
		sh.OpenShift,
	)

	r.GET(
		shiftPath+"/:id/x-report",
		ah.RequireStaff(),
		sh.GetXReport,
	)

	r.POST(
		shiftPath+"/:id/force-close",
		ah.RequirePermission(rbac.ShiftForceClose),
		sh.ForceCloseShift,
	)

	r.POST(
		orderPath,
		ah.RequirePermission(rbac.OrderPOSCreate),
		pos.CreateOrder,
	)

	r.POST(
		orderPath+"/:id/payments",
		ah.RequireStaff(),
		pos.InitiatePayment,
	)

	newRequest := func(
		method, path, token string,
		body any,
	) *http.Request {
		t.Helper()

		var buf bytes.Buffer

		if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatalf("encode request: %v", err)
			}
		}

		req := httptest.NewRequest(method, path, &buf).
			WithContext(ctx)

		req.Header.Set("Content-Type", "application/json")

		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}

		return req
	}

	serve := func(req *http.Request) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	call := func(
		method, path, token string,
		body any,
	) *httptest.ResponseRecorder {
		t.Helper()

		return serve(newRequest(method, path, token, body))
	}

	decode := func(res *httptest.ResponseRecorder, dst any) {
		t.Helper()

		if err := json.Unmarshal(res.Body.Bytes(), dst); err != nil {
			t.Fatalf("decode response: %v", err)
		}
	}

	expect := func(
		res *httptest.ResponseRecorder,
		status int,
		code string,
	) {
		t.Helper()

		if res.Code != status {
			t.Fatalf("status = %d, want %d", res.Code, status)
		}

		if code != "" {
			var body struct {
				Code string `json:"code"`
			}

			decode(res, &body)

			if body.Code != code {
				t.Fatalf("code = %q, want %q", body.Code, code)
			}
		}
	}

	login := func(email, pin string) string {
		t.Helper()

		res := call(http.MethodPost, loginPath, "", map[string]string{
			"store_slug": slug,
			"email":      email,
			"pin":        pin,
		})

		expect(res, http.StatusOK, "")

		var session struct {
			AccessToken string `json:"access_token"`
		}

		decode(res, &session)

		if session.AccessToken == "" {
			t.Fatal("login returned empty access token")
		}

		return session.AccessToken
	}

	expectCount := func(want int, query string, args ...any) {
		t.Helper()

		var got int

		inStore(func(tx *sqlx.Tx) error {
			return tx.GetContext(ctx, &got, query, args...)
		})

		if got != want {
			t.Fatalf("persisted count = %d, want %d", got, want)
		}
	}

	expectPayments := func(orderID uuid.UUID, want int) {
		t.Helper()

		expectCount(want, `
			SELECT COUNT(*)
			FROM payments
			WHERE store_id = $1
			  AND order_id = $2
		`, storeID, orderID)
	}

	expectMovements := func(orderID uuid.UUID, want int) {
		t.Helper()

		expectCount(want, `
			SELECT COUNT(*)
			FROM cash_movements
			WHERE store_id = $1
			  AND order_id = $2
		`, storeID, orderID)
	}

	ownerToken := login(ownerEmail, ownerPIN)
	cashierToken := login(cashierEmail, cashierPIN)

	// 1. Create an isolated cash drawer.
	res := call(
		http.MethodPost,
		drawerPath,
		ownerToken,
		map[string]any{
			"name":       "Laci Test " + suffix,
			"is_default": false,
		},
	)

	expect(res, http.StatusCreated, "")

	var drawer domain.CashDrawer
	decode(res, &drawer)

	if drawer.ID == uuid.Nil {
		t.Fatal("drawer has empty ID")
	}

	createOrder := func() domain.Order {
		t.Helper()

		res := call(
			http.MethodPost,
			orderPath,
			cashierToken,
			map[string]any{
				"idempotency_key": uuid.NewString(),
				"order_type":      "takeaway",
				"customer_name":   "Pelanggan Test",
				"items": []map[string]any{
					{
						"product_id": productID,
						"variant_id": variantID,
						"quantity":   1,
					},
				},
			},
		)

		expect(res, http.StatusCreated, "")

		var body struct {
			Order domain.Order `json:"order"`
		}

		decode(res, &body)

		if body.Order.ID == uuid.Nil ||
			body.Order.SubtotalAmount != productPrice ||
			body.Order.TotalAmount <= 0 ||
			body.Order.TotalAmount > cashTendered {
			t.Fatal("unexpected order price or identity")
		}

		return body.Order
	}

	paymentPath := func(orderID uuid.UUID) string {
		return orderPath + "/" + orderID.String() + "/payments"
	}

	cashBody := func(key string, amount int64) map[string]any {
		return map[string]any{
			"idempotency_key":      key,
			"method":               "cash",
			"cash_tendered_amount": amount,
			"drawer_id":            drawer.ID.String(),
		}
	}

	payCash := func(
		orderID uuid.UUID,
		key string,
		amount int64,
	) *httptest.ResponseRecorder {
		t.Helper()

		return call(
			http.MethodPost,
			paymentPath(orderID),
			cashierToken,
			cashBody(key, amount),
		)
	}

	order := createOrder()

	// 2. Fail closed without an open shift.
	expect(
		payCash(order.ID, uuid.NewString(), cashTendered),
		http.StatusConflict,
		"NO_OPEN_SHIFT",
	)

	expectPayments(order.ID, 0)
	expectMovements(order.ID, 0)

	// 3. Open the cashier shift.
	res = call(
		http.MethodPost,
		shiftPath,
		cashierToken,
		map[string]any{
			"drawer_id":     drawer.ID.String(),
			"opening_float": openingFloat,
		},
	)

	expect(res, http.StatusCreated, "")

	var opened service.OpenShiftResult
	decode(res, &opened)

	if opened.Shift == nil ||
		opened.Shift.ID == uuid.Nil ||
		opened.Shift.StoreID != storeID {
		t.Fatal("invalid shift returned")
	}

	shift := *opened.Shift

	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(
			context.Background(),
			10*time.Second,
		)
		defer cleanupCancel()

		req := httptest.NewRequest(
			http.MethodPost,
			shiftPath+"/"+shift.ID.String()+"/force-close",
			strings.NewReader(`{"reason":"Integration test cleanup"}`),
		).WithContext(cleanupCtx)

		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+ownerToken)

		res := serve(req)

		if res.Code < 200 || res.Code >= 300 {
			t.Errorf("shift cleanup failed: status=%d", res.Code)
		}
	})

	// 4. Insufficient tender must not mutate payment or cash ledger.
	expect(
		payCash(
			order.ID,
			uuid.NewString(),
			order.TotalAmount-1,
		),
		http.StatusBadRequest,
		"",
	)

	expectPayments(order.ID, 0)
	expectMovements(order.ID, 0)

	// 5. Concurrent submission of the same idempotent payment.
	payKey := uuid.NewString()

	type paymentResponse struct {
		OpenDrawer         bool           `json:"open_drawer"`
		IsIdempotentReplay bool           `json:"is_idempotent_replay"`
		Payment            domain.Payment `json:"payment"`
		Order              domain.Order   `json:"order"`
	}

	requests := []*http.Request{
		newRequest(
			http.MethodPost,
			paymentPath(order.ID),
			cashierToken,
			cashBody(payKey, cashTendered),
		),
		newRequest(
			http.MethodPost,
			paymentPath(order.ID),
			cashierToken,
			cashBody(payKey, cashTendered),
		),
	}

	results := make([]*httptest.ResponseRecorder, len(requests))

	var wg sync.WaitGroup
	start := make(chan struct{})

	for i, req := range requests {
		wg.Add(1)

		go func(i int, req *http.Request) {
			defer wg.Done()

			<-start

			results[i] = serve(req)
		}(i, req)
	}

	close(start)
	wg.Wait()

	var paymentID uuid.UUID
	fresh, replays := 0, 0

	for _, res := range results {
		expect(res, http.StatusOK, "")

		var body paymentResponse
		decode(res, &body)

		if body.Payment.ID == uuid.Nil ||
			body.Payment.Method != domain.PaymentMethodCash ||
			body.Payment.Status != domain.PaymentStatusPaid {
			t.Fatal("invalid paid cash response")
		}

		if body.Order.ID != order.ID ||
			body.Order.TotalAmount != order.TotalAmount {
			t.Fatal("payment changed order identity or total")
		}

		if body.Payment.CashTenderedAmount != cashTendered ||
			body.Payment.ChangeGivenAmount != cashTendered-order.TotalAmount {
			t.Fatal("incorrect cash tender or change")
		}

		if body.Order.ShiftID == nil ||
			*body.Order.ShiftID != shift.ID {
			t.Fatal("paid order is not bound to the active shift")
		}

		if !body.OpenDrawer {
			t.Fatal("cash payment must return open_drawer=true")
		}

		if paymentID == uuid.Nil {
			paymentID = body.Payment.ID
		} else if body.Payment.ID != paymentID {
			t.Fatal("concurrent replay returned a different payment ID")
		}

		if body.IsIdempotentReplay {
			replays++
		} else {
			fresh++
		}
	}

	if fresh != 1 || replays != 1 {
		t.Fatalf(
			"fresh payments=%d, replays=%d; want 1 and 1",
			fresh,
			replays,
		)
	}

	expectPayments(order.ID, 1)
	expectMovements(order.ID, 1)

	// 6. Verify persisted cash movement and accounting identity.
	expectCount(1, `
		SELECT COUNT(*)
		FROM cash_movements
		WHERE store_id = $1
		  AND shift_id = $2
		  AND order_id = $3
		  AND payment_id = $4
		  AND actor_id = $5
		  AND movement_type = 'sale'
		  AND amount = $6
	`,
		storeID,
		shift.ID,
		order.ID,
		paymentID,
		cashierID,
		order.TotalAmount,
	)

	expectCount(1, `
		SELECT COUNT(*)
		FROM orders
		WHERE store_id = $1
		  AND id = $2
		  AND shift_id = $3
		  AND payment_status = 'paid'
	`, storeID, order.ID, shift.ID)

	// 7. Repeated retry must return the original payment.
	res = payCash(order.ID, payKey, cashTendered)
	expect(res, http.StatusOK, "")

	var replay paymentResponse
	decode(res, &replay)

	if !replay.IsIdempotentReplay ||
		replay.Payment.ID != paymentID ||
		!replay.OpenDrawer {
		t.Fatal("invalid idempotent replay response")
	}

	expectPayments(order.ID, 1)
	expectMovements(order.ID, 1)

	// Reusing an idempotency key with a different payload must fail.
	expect(
		payCash(order.ID, payKey, cashTendered+10000),
		http.StatusConflict,
		"",
	)

	expectPayments(order.ID, 1)
	expectMovements(order.ID, 1)

	// 8. Static QRIS settlement does not increase physical cash.
	staticOrder := createOrder()

	res = call(
		http.MethodPost,
		paymentPath(staticOrder.ID),
		cashierToken,
		map[string]any{
			"idempotency_key":    uuid.NewString(),
			"method":             "static_qris",
			"reconciliation_ref": "RRN-" + suffix,
			"drawer_id":          drawer.ID.String(),
		},
	)

	expect(res, http.StatusOK, "")

	var staticPayment paymentResponse
	decode(res, &staticPayment)

	if staticPayment.Payment.ID == uuid.Nil ||
		staticPayment.Payment.Status != domain.PaymentStatusPaid ||
		string(staticPayment.Payment.Method) != "static_qris" {
		t.Fatal("invalid static QRIS payment")
	}

	if staticPayment.OpenDrawer {
		t.Fatal("static QRIS must not open the cash drawer")
	}

	if staticPayment.Order.ShiftID == nil ||
		*staticPayment.Order.ShiftID != shift.ID {
		t.Fatal("static QRIS order must be bound to the shift")
	}

	expectPayments(staticOrder.ID, 1)
	expectMovements(staticOrder.ID, 0)

	expectCount(1, `
		SELECT COUNT(*)
		FROM orders
		WHERE store_id = $1
		  AND id = $2
		  AND shift_id = $3
		  AND payment_status = 'paid'
	`, storeID, staticOrder.ID, shift.ID)

	// 9. Verify the actual cash sales ledger.
	var cashSales int64

	inStore(func(tx *sqlx.Tx) error {
		return tx.GetContext(ctx, &cashSales, `
			SELECT COALESCE(SUM(amount), 0)
			FROM cash_movements
			WHERE store_id = $1
			  AND shift_id = $2
			  AND movement_type = 'sale'
		`, storeID, shift.ID)
	})

	if cashSales != order.TotalAmount {
		t.Fatalf(
			"persisted cash sales = %d, want %d",
			cashSales,
			order.TotalAmount,
		)
	}

	expectCount(1, `
		SELECT COUNT(*)
		FROM cash_movements
		WHERE store_id = $1
		  AND shift_id = $2
		  AND movement_type = 'sale'
	`, storeID, shift.ID)

	// 10. Owner X-report must reconcile with the cash ledger.
	reportPath := shiftPath + "/" + shift.ID.String() + "/x-report"

	res = call(http.MethodGet, reportPath, ownerToken, nil)
	expect(res, http.StatusOK, "")

	var report domain.XReport
	decode(res, &report)

	expectedCash := openingFloat + cashSales

	if report.ExpectedCash == nil ||
		*report.ExpectedCash != expectedCash {
		t.Fatalf(
			"expected_cash does not reconcile with %d",
			expectedCash,
		)
	}

	if report.Summary.CashSales != cashSales {
		t.Fatalf(
			"reported cash sales = %d, want %d",
			report.Summary.CashSales,
			cashSales,
		)
	}

	// 11. Cashier blind count must not reveal expected cash.
	res = call(http.MethodGet, reportPath, cashierToken, nil)
	expect(res, http.StatusOK, "")

	var blindReport struct {
		ExpectedCash     *int64 `json:"expected_cash"`
		ExpectedRedacted bool   `json:"expected_redacted"`
	}

	decode(res, &blindReport)

	if !blindReport.ExpectedRedacted ||
		blindReport.ExpectedCash != nil {
		t.Fatal("cashier can see expected cash before blind count")
	}
}
