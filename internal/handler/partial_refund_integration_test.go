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
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/auth"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/database"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/rbac"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/repository/postgres"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/service"
)

// TestIntegrationPartialRefunds verifies proportional refunds,
// integer rounding, idempotency, concurrent refund protection,
// inventory compensation, outlet cash funding, and tender reversal.
//
// Run against a disposable, fully migrated integration database.
func TestIntegrationPartialRefunds(t *testing.T) {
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
	)

	suffix := uuid.NewString()[:8]
	slug := "prefund-" + suffix

	email := func(name string) string {
		return name + ".prefund." + suffix + "@example.test"
	}

	storeID, _, err := service.BootstrapStore(
		ctx,
		migratorDB,
		service.BootstrapStoreInput{
			Slug:       slug,
			StoreName:  "Partial Refund Integration",
			OwnerName:  "Test Owner",
			OwnerEmail: email("owner"),
			PIN:        ownerPIN,
		},
	)
	if err != nil {
		t.Fatalf("bootstrap store: %v", err)
	}

	_, err = migratorDB.ExecContext(ctx, `
		UPDATE stores
		SET tax_bps = 1000,
		    service_bps = 0,
		    enabled_payment_methods = '["cash","edc"]'::jsonb
		WHERE id = $1`,
		storeID,
	)
	if err != nil {
		t.Fatalf("configure test store: %v", err)
	}

	inStore := func(fn func(tx *sqlx.Tx) error) {
		t.Helper()

		if err := database.WithTenantTx(ctx, db, storeID, fn); err != nil {
			t.Fatalf("tenant transaction: %v", err)
		}
	}

	cashierHash, err := auth.HashPIN(cashierPIN)
	if err != nil {
		t.Fatal(err)
	}

	inStore(func(tx *sqlx.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO users (
				store_id,
				email,
				full_name,
				role,
				pin_hash,
				is_active,
				pin_set_at
			)
			VALUES ($1, $2, 'Test Cashier', 'cashier', $3, true, NOW())`,
			storeID,
			email("cashier"),
			cashierHash,
		)

		return err
	})

	// Catalog fixtures.

	newProduct := func(
		name string,
		price int64,
		tracked bool,
		quantity int,
	) uuid.UUID {
		t.Helper()

		id := uuid.New()

		inStore(func(tx *sqlx.Tx) error {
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
					VALUES ($1, $2, $3, 0, true, $4, $5)
					RETURNING store_id, id
				)
				INSERT INTO product_variants (
					store_id,
					product_id,
					name,
					price,
					is_default
				)
				SELECT store_id, id, 'Reguler', $6, true
				FROM p`,
				id,
				storeID,
				name,
				tracked,
				quantity,
				price,
			)

			return err
		})

		return id
	}

	latteID := newProduct("Latte", 20000, true, 10)
	cakeID := newProduct("Kue", 10000, false, 0)
	roundingID := newProduct("Rounding Fixture", 10005, false, 0)

	gin.SetMode(gin.TestMode)

	policy := service.AuthPolicy{
		AccessTokenTTL:      15 * time.Minute,
		RefreshTokenTTL:     12 * time.Hour,
		SessionIdleTimeout:  2 * time.Hour,
		MaxSessions:         3,
		PINMaxFailures:      5,
		PINLockout:          15 * time.Minute,
		MaxConcurrentHashes: 8,
	}

	ah := handler.NewAuthHandler(
		service.NewAuthService(
			db,
			postgres.NewAuthRepository(),
			uuid.NewString()+uuid.NewString(),
			policy,
		),
	)

	orderRepo := postgres.NewOrderRepository()
	paymentRepo := postgres.NewPaymentRepository()

	ops := service.NewOperationalService(
		db,
		orderRepo,
		paymentRepo,
		nil,
		nil,
		nil,
	)

	ops.SetPINPolicy(policy, nil)

	pos := handler.NewPOSHandler(
		service.NewOrderService(db, orderRepo),
		service.NewPaymentService(db, paymentRepo, orderRepo, nil),
		service.NewSettingsService(db),
	)

	pos.SetOperational(ops)

	sh := handler.NewShiftHandler(
		service.NewShiftService(db),
	)

	oh := handler.NewOutletCashHandler(
		service.NewOutletCashService(db),
	)

	r := gin.New()

	r.POST("/login", ah.Login)
	r.POST("/pos/drawers", ah.RequirePermission(rbac.CashDrawerManage), sh.CreateDrawer)
	r.POST("/pos/shifts", ah.RequireStaff(), sh.OpenShift)
	r.POST("/pos/shifts/:id/force-close", ah.RequirePermission(rbac.ShiftForceClose), sh.ForceCloseShift)

	r.POST("/pos/orders", ah.RequireStaff(), pos.CreateOrder)
	r.POST("/pos/orders/:id/payments", ah.RequireStaff(), pos.InitiatePayment)
	r.POST("/pos/orders/:id/void", ah.RequirePermission(rbac.OrderVoid), pos.VoidOrder)

	r.POST(
		"/pos/orders/:id/payments/:payment_id/refund",
		ah.RequirePermission(rbac.PaymentRefund),
		pos.RefundPayment,
	)

	r.POST(
		"/pos/outlet-cash/movements",
		ah.RequirePermission(rbac.CashMovementCreate),
		oh.Record,
	)

	// HTTP helpers.

	request := func(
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
		method, path, token string,
		body any,
	) *httptest.ResponseRecorder {
		t.Helper()

		return request(ctx, method, path, token, body)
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

	requireClientError := func(res *httptest.ResponseRecorder) {
		t.Helper()

		if res.Code < 400 || res.Code >= 500 {
			t.Fatalf(
				"expected client rejection, got HTTP %d",
				res.Code,
			)
		}
	}

	requireError := func(
		res *httptest.ResponseRecorder,
		wantCode string,
	) {
		t.Helper()

		requireClientError(res)

		var body struct {
			Code string `json:"code"`
		}
		decode(res, &body)

		if body.Code != wantCode {
			t.Fatalf(
				"error=%q, want=%q",
				body.Code,
				wantCode,
			)
		}
	}

	login := func(who, pin string) string {
		t.Helper()

		res := call(
			http.MethodPost,
			"/login",
			"",
			map[string]string{
				"store_slug": slug,
				"email":      email(who),
				"pin":        pin,
			},
		)
		requireStatus(res, http.StatusOK)

		var body struct {
			AccessToken string `json:"access_token"`
		}
		decode(res, &body)

		if body.AccessToken == "" {
			t.Fatal("empty access token")
		}

		return body.AccessToken
	}

	owner := login("owner", ownerPIN)
	cashier := login("cashier", cashierPIN)

	// Drawer and shift fixtures.

	res := call(
		http.MethodPost,
		"/pos/drawers",
		owner,
		map[string]any{
			"name": "Refund Drawer " + suffix,
		},
	)
	requireStatus(res, http.StatusCreated)

	var drawer domain.CashDrawer
	decode(res, &drawer)

	if drawer.ID == uuid.Nil {
		t.Fatal("empty drawer ID")
	}

	res = call(
		http.MethodPost,
		"/pos/shifts",
		cashier,
		map[string]any{
			"drawer_id":     drawer.ID,
			"opening_float": 500000,
		},
	)
	requireStatus(res, http.StatusCreated)

	var opened struct {
		Shift domain.Shift `json:"shift"`
	}
	decode(res, &opened)

	if opened.Shift.ID == uuid.Nil {
		t.Fatal("empty shift ID")
	}

	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(
			context.Background(),
			10*time.Second,
		)
		defer cleanupCancel()

		rec := request(
			cleanupCtx,
			http.MethodPost,
			fmt.Sprintf(
				"/pos/shifts/%s/force-close",
				opened.Shift.ID,
			),
			owner,
			map[string]any{
				"reason": "Partial refund integration cleanup",
			},
		)

		if rec.Code < 200 || rec.Code >= 300 {
			t.Errorf("close test shift: HTTP %d", rec.Code)
		}
	})

	newOrder := func(items ...map[string]any) domain.Order {
		t.Helper()

		res := call(
			http.MethodPost,
			"/pos/orders",
			cashier,
			map[string]any{
				"idempotency_key": "pr-" + uuid.NewString(),
				"order_type":      "takeaway",
				"items":           items,
			},
		)
		requireStatus(res, http.StatusCreated)

		var body struct {
			Order domain.Order `json:"order"`
		}
		decode(res, &body)

		if body.Order.ID == uuid.Nil ||
			body.Order.TotalAmount <= 0 ||
			len(body.Order.Items) == 0 {
			t.Fatal("invalid created order")
		}

		return body.Order
	}

	pay := func(
		orderID uuid.UUID,
		method string,
		amount *int64,
	) uuid.UUID {
		t.Helper()

		body := map[string]any{
			"idempotency_key": "pr-pay-" + uuid.NewString(),
			"method":          method,
		}

		switch method {
		case "cash":
			body["cash_tendered_amount"] = 1_000_000

		case "edc":
			body["reconciliation_ref"] = "TR-" + uuid.NewString()[:8]
		}

		if amount != nil {
			body["amount"] = *amount
		}

		res := call(
			http.MethodPost,
			fmt.Sprintf("/pos/orders/%s/payments", orderID),
			cashier,
			body,
		)
		requireStatus(res, http.StatusOK)

		var bodyOut struct {
			Payment struct {
				ID uuid.UUID `json:"id"`
			} `json:"payment"`
		}
		decode(res, &bodyOut)

		if bodyOut.Payment.ID == uuid.Nil {
			t.Fatal("empty payment ID")
		}

		return bodyOut.Payment.ID
	}

	refundPath := func(orderID, paymentID uuid.UUID) string {
		return fmt.Sprintf(
			"/pos/orders/%s/payments/%s/refund",
			orderID,
			paymentID,
		)
	}

	refundBody := func(extra map[string]any) map[string]any {
		body := map[string]any{
			"reason":        "Integration refund",
			"pin":           cashierPIN,
			"restore_stock": true,
		}

		for key, value := range extra {
			body[key] = value
		}

		return body
	}

	refund := func(
		orderID, paymentID uuid.UUID,
		extra map[string]any,
	) *httptest.ResponseRecorder {
		t.Helper()

		return call(
			http.MethodPost,
			refundPath(orderID, paymentID),
			cashier,
			refundBody(extra),
		)
	}

	mustRefund := func(
		orderID, paymentID uuid.UUID,
		extra map[string]any,
	) service.RefundPaymentResult {
		t.Helper()

		res := refund(orderID, paymentID, extra)
		requireStatus(res, http.StatusOK)

		var out service.RefundPaymentResult
		decode(res, &out)

		return out
	}

	itemID := func(
		order domain.Order,
		productID uuid.UUID,
	) uuid.UUID {
		t.Helper()

		for _, item := range order.Items {
			if item.ProductID != nil &&
				*item.ProductID == productID &&
				item.ID != uuid.Nil {
				return item.ID
			}
		}

		t.Fatal("expected order line not found")
		return uuid.Nil
	}

	lines := func(id uuid.UUID, quantity int) []map[string]any {
		return []map[string]any{
			{
				"order_item_id": id,
				"quantity":      quantity,
			},
		}
	}

	stock := func(productID uuid.UUID) int {
		t.Helper()

		var quantity int

		inStore(func(tx *sqlx.Tx) error {
			return tx.GetContext(ctx, &quantity, `
				SELECT stock_quantity
				FROM products
				WHERE store_id = $1 AND id = $2`,
				storeID,
				productID,
			)
		})

		return quantity
	}

	refundedAmount := func(paymentID uuid.UUID) int64 {
		t.Helper()

		var amount int64

		inStore(func(tx *sqlx.Tx) error {
			return tx.GetContext(ctx, &amount, `
				SELECT refunded_amount
				FROM payments
				WHERE store_id = $1 AND id = $2`,
				storeID,
				paymentID,
			)
		})

		return amount
	}

	cashMovements := func(orderID uuid.UUID) int {
		t.Helper()

		var count int

		inStore(func(tx *sqlx.Tx) error {
			return tx.GetContext(ctx, &count, `
				SELECT COUNT(*)
				FROM cash_movements
				WHERE store_id = $1 AND order_id = $2`,
				storeID,
				orderID,
			)
		})

		return count
	}

	outletBalance := func() int64 {
		t.Helper()

		var balance int64

		inStore(func(tx *sqlx.Tx) error {
			return tx.GetContext(ctx, &balance, `
				SELECT COALESCE(
					SUM(
						CASE
							WHEN movement_type IN (
								'top_up', 'from_drawer'
							)
							THEN amount
							ELSE -amount
						END
					), 0
				)
				FROM outlet_cash_movements
				WHERE store_id = $1`,
				storeID,
			)
		})

		return balance
	}

	// 1. Refund by lines with proportional tax.

	initialStock := stock(latteID)

	order := newOrder(
		map[string]any{"product_id": latteID, "quantity": 2},
		map[string]any{"product_id": cakeID, "quantity": 1},
	)

	if order.TotalAmount != 55000 {
		t.Fatalf(
			"order total=%d, want=55000",
			order.TotalAmount,
		)
	}

	paymentID := pay(order.ID, "cash", nil)

	latte := itemID(order, latteID)
	cake := itemID(order, cakeID)

	beforeStock := stock(latteID)
	beforeCash := cashMovements(order.ID)

	if beforeStock != initialStock-2 {
		t.Fatal("sale did not reserve the expected stock quantity")
	}

	key := "refund-" + uuid.NewString()

	res = refund(order.ID, paymentID, map[string]any{
		"lines": lines(latte, 1),
	})
	requireStatus(res, http.StatusUnprocessableEntity)

	if !strings.Contains(res.Body.String(), "idempotency_key") {
		t.Fatal("missing idempotency key was not reported")
	}

	if stock(latteID) != beforeStock ||
		cashMovements(order.ID) != beforeCash ||
		refundedAmount(paymentID) != 0 {
		t.Fatal("invalid refund modified financial or inventory state")
	}

	firstRefund := map[string]any{
		"idempotency_key": key,
		"lines":           lines(latte, 1),
	}

	out := mustRefund(order.ID, paymentID, firstRefund)

	if out.RefundAmount != 22000 ||
		out.Payment.Status != domain.PaymentStatusPartiallyRefunded ||
		out.Order.PaymentStatus != domain.OrderPaymentStatusPartiallyRefunded ||
		!out.StockRestored ||
		stock(latteID) != beforeStock+1 ||
		refundedAmount(paymentID) != 22000 {
		t.Fatal("incorrect proportional partial refund")
	}

	// 2. Identical replay must not duplicate refunds or stock restoration.

	cashAfterFirst := cashMovements(order.ID)

	out = mustRefund(order.ID, paymentID, firstRefund)

	if !out.Replay ||
		out.Payment.RefundedAmount != 22000 ||
		refundedAmount(paymentID) != 22000 ||
		stock(latteID) != beforeStock+1 ||
		cashMovements(order.ID) != cashAfterFirst {
		t.Fatal("refund replay duplicated side effects")
	}

	// Reusing a key with a different payload must fail closed.

	requireStatus(
		refund(order.ID, paymentID, map[string]any{
			"idempotency_key": key,
			"lines":           lines(cake, 1),
		}),
		http.StatusConflict,
	)

	if refundedAmount(paymentID) != 22000 ||
		cashMovements(order.ID) != cashAfterFirst ||
		stock(latteID) != beforeStock+1 {
		t.Fatal("idempotency conflict modified financial state")
	}

	// 3. Quantity validation and over-refund protection.

	for _, quantity := range []int{0, -1, 2} {
		requireStatus(
			refund(order.ID, paymentID, map[string]any{
				"idempotency_key": uuid.NewString(),
				"lines":           lines(latte, quantity),
			}),
			http.StatusUnprocessableEntity,
		)
	}

	if refundedAmount(paymentID) != 22000 ||
		stock(latteID) != beforeStock+1 ||
		cashMovements(order.ID) != cashAfterFirst {
		t.Fatal("rejected quantity changed financial state")
	}

	out = mustRefund(order.ID, paymentID, map[string]any{
		"idempotency_key": uuid.NewString(),
		"lines": []map[string]any{
			{"order_item_id": latte, "quantity": 1},
			{"order_item_id": cake, "quantity": 1},
		},
	})

	if out.RefundAmount != 33000 ||
		out.Payment.Status != domain.PaymentStatusRefunded ||
		out.Order.PaymentStatus != domain.OrderPaymentStatusRefunded ||
		out.Order.StockStatus != domain.OrderStockStatusReleased ||
		refundedAmount(paymentID) != order.TotalAmount ||
		stock(latteID) != initialStock {
		t.Fatal("final refund did not release the remaining stock and amount")
	}

	cashAfterFull := cashMovements(order.ID)

	requireClientError(
		refund(order.ID, paymentID, map[string]any{
			"idempotency_key": uuid.NewString(),
			"lines":           lines(cake, 1),
		}),
	)

	if refundedAmount(paymentID) != order.TotalAmount ||
		cashMovements(order.ID) != cashAfterFull ||
		stock(latteID) != initialStock {
		t.Fatal("fully refunded payment accepted another refund")
	}

	// 4. Actual integer rounding residue.
	//
	// Three items at Rp10.005 with 10% tax produce a total
	// that cannot be divided equally into three integer Rupiah refunds.

	roundingOrder := newOrder(
		map[string]any{
			"product_id": roundingID,
			"quantity":   3,
		},
	)

	if roundingOrder.TotalAmount%3 == 0 {
		t.Fatal("rounding fixture must contain a Rupiah remainder")
	}

	roundingPayment := pay(roundingOrder.ID, "cash", nil)
	roundingLine := itemID(roundingOrder, roundingID)

	var accumulated int64

	for i := 0; i < 3; i++ {
		remaining := roundingOrder.TotalAmount - accumulated

		out := mustRefund(
			roundingOrder.ID,
			roundingPayment,
			map[string]any{
				"idempotency_key": uuid.NewString(),
				"lines":           lines(roundingLine, 1),
			},
		)

		if out.RefundAmount <= 0 || out.RefundAmount > remaining {
			t.Fatal("rounding generated an invalid refund amount")
		}

		if i == 2 && out.RefundAmount != remaining {
			t.Fatal("final line refund did not absorb the rounding residue")
		}

		accumulated += out.RefundAmount

		if refundedAmount(roundingPayment) != accumulated {
			t.Fatal("persisted refunded amount differs from accumulated refunds")
		}
	}

	if accumulated != roundingOrder.TotalAmount {
		t.Fatalf(
			"total refunded=%d, want=%d",
			accumulated,
			roundingOrder.TotalAmount,
		)
	}

	// 5. Concurrent over-refund prevention.
	//
	// Two distinct idempotency keys compete for one remaining item.
	// Only one transaction may successfully refund it.

	raceOrder := newOrder(
		map[string]any{
			"product_id": latteID,
			"quantity":   1,
		},
	)

	racePayment := pay(raceOrder.ID, "cash", nil)
	raceLine := itemID(raceOrder, latteID)

	raceStock := stock(latteID)
	raceCash := cashMovements(raceOrder.ID)

	start := make(chan struct{})
	done := make(chan *httptest.ResponseRecorder, 2)

	for i := 0; i < 2; i++ {
		raw, err := json.Marshal(refundBody(map[string]any{
			"idempotency_key": uuid.NewString(),
			"lines":           lines(raceLine, 1),
		}))
		if err != nil {
			t.Fatalf("encode concurrent refund: %v", err)
		}

		go func(data []byte) {
			<-start

			req := httptest.NewRequestWithContext(
				ctx,
				http.MethodPost,
				refundPath(raceOrder.ID, racePayment),
				bytes.NewReader(data),
			)

			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+cashier)

			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)

			done <- rec
		}(raw)
	}

	close(start)

	var accepted, rejected int

	for i := 0; i < 2; i++ {
		select {
		case rec := <-done:
			if rec.Code == http.StatusOK {
				accepted++
			} else {
				requireClientError(rec)
				rejected++
			}

		case <-ctx.Done():
			t.Fatalf("concurrent refund timed out: %v", ctx.Err())
		}
	}

	if accepted != 1 || rejected != 1 {
		t.Fatalf(
			"refund race: accepted=%d rejected=%d",
			accepted,
			rejected,
		)
	}

	if refundedAmount(racePayment) != raceOrder.TotalAmount ||
		stock(latteID) != raceStock+1 ||
		cashMovements(raceOrder.ID) != raceCash+1 {
		t.Fatal("concurrent refund duplicated financial or inventory effects")
	}

	// 6. Outlet cash as an alternative refund source.

	outletOrder := newOrder(
		map[string]any{
			"product_id": cakeID,
			"quantity":   1,
		},
	)

	outletPayment := pay(outletOrder.ID, "cash", nil)
	outletDrawerBefore := cashMovements(outletOrder.ID)

	if outletBalance() != 0 {
		t.Fatal("outlet fund must initially be empty")
	}

	requireError(
		refund(outletOrder.ID, outletPayment, map[string]any{
			"refund_method": "outlet_cash",
		}),
		"OUTLET_INSUFFICIENT_FUNDS",
	)

	if refundedAmount(outletPayment) != 0 ||
		outletBalance() != 0 ||
		cashMovements(outletOrder.ID) != outletDrawerBefore {
		t.Fatal("insufficient outlet funds caused a partial financial write")
	}

	// Fund the outlet through its actual authorized API.

	requireStatus(
		call(
			http.MethodPost,
			"/pos/outlet-cash/movements",
			owner,
			map[string]any{
				"movement_type": "top_up",
				"amount":        50000,
				"note":          "Test refund fund",
			},
		),
		http.StatusCreated,
	)

	if outletBalance() != 50000 {
		t.Fatal("incorrect outlet balance after top-up")
	}

	out = mustRefund(
		outletOrder.ID,
		outletPayment,
		map[string]any{
			"refund_method": "outlet_cash",
		},
	)

	if out.RefundAmount != outletOrder.TotalAmount ||
		out.OpenDrawer ||
		refundedAmount(outletPayment) != outletOrder.TotalAmount ||
		outletBalance() != 50000-outletOrder.TotalAmount ||
		cashMovements(outletOrder.ID) != outletDrawerBefore {
		t.Fatal("outlet-funded refund modified the wrong financial source")
	}

	// 7. Reverse a tender on a partially paid bill.
	// Refunding a tender alone must not release the reserved items.

	tenderInitialStock := stock(latteID)

	partialOrder := newOrder(
		map[string]any{
			"product_id": latteID,
			"quantity":   2,
		},
	)

	partial := int64(5000)
	partialPayment := pay(partialOrder.ID, "edc", &partial)

	reservedStock := stock(latteID)

	if reservedStock != tenderInitialStock-2 {
		t.Fatal("partially paid order must retain its stock reservation")
	}

	requireError(
		refund(partialOrder.ID, partialPayment, map[string]any{
			"idempotency_key": uuid.NewString(),
			"lines": lines(
				itemID(partialOrder, latteID),
				1,
			),
		}),
		"REFUND_LINES_NOT_ALLOWED",
	)

	if refundedAmount(partialPayment) != 0 ||
		stock(latteID) != reservedStock {
		t.Fatal("rejected partial bill line refund changed state")
	}

	out = mustRefund(
		partialOrder.ID,
		partialPayment,
		nil,
	)

	if out.RefundAmount != partial ||
		out.Order.PaymentStatus != domain.OrderPaymentStatusUnpaid ||
		out.Order.PaidAmount != 0 ||
		out.Payment.Status != domain.PaymentStatusRefunded ||
		refundedAmount(partialPayment) != partial ||
		stock(latteID) != reservedStock {
		t.Fatal("tender reversal did not preserve the unpaid order correctly")
	}

	requireStatus(
		call(
			http.MethodPost,
			fmt.Sprintf(
				"/pos/orders/%s/void",
				partialOrder.ID,
			),
			cashier,
			map[string]any{
				"reason": "Cancel after tender reversal",
				"pin":    cashierPIN,
			},
		),
		http.StatusOK,
	)

	if stock(latteID) != tenderInitialStock {
		t.Fatal("void after tender reversal did not restore reserved stock")
	}
}
