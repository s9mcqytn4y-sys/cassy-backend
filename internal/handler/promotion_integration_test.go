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

// TestPromotionIntegration verifies promotion management, best-promotion
// selection, immutable order snapshots, atomic quota consumption,
// payment idempotency, deactivation, and auditability.
func TestPromotionIntegration(t *testing.T) {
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
		unitPrice    = int64(20000)
		quantity     = 2
		baseSubtotal = unitPrice * quantity
	)

	suffix := uuid.NewString()[:8]
	slug := "promo-" + suffix
	ownerEmail := "owner." + suffix + "@example.test"
	cashierEmail := "cashier." + suffix + "@example.test"

	storeID, _, err := service.BootstrapStore(
		ctx,
		migratorDB,
		service.BootstrapStoreInput{
			Slug:       slug,
			StoreName:  "Kafe Promo Test",
			OwnerName:  "Owner Test",
			OwnerEmail: ownerEmail,
			PIN:        ownerPIN,
		},
	)
	if err != nil {
		t.Fatalf("bootstrap store: %v", err)
	}

	result, err := migratorDB.ExecContext(ctx, `
		UPDATE platform_tenant_registry
		SET plan_code = 'pro_cafe',
		    subscription_status = 'active'
		WHERE store_id = $1
	`, storeID)
	if err != nil {
		t.Fatal(err)
	}

	if n, err := result.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("subscription fixture update: rows=%d err=%v", n, err)
	}

	inStore := func(fn func(*sqlx.Tx) error) {
		t.Helper()

		if err := database.WithTenantTx(ctx, db, storeID, fn); err != nil {
			t.Fatalf("tenant transaction: %v", err)
		}
	}

	pinHash, err := auth.HashPIN(cashierPIN)
	if err != nil {
		t.Fatal(err)
	}

	cashierID := uuid.New()

	inStore(func(tx *sqlx.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO users (
				id, store_id, email, full_name,
				role, pin_hash, is_active, pin_set_at
			)
			VALUES (
				$1, $2, $3, 'Kasir Test',
				'cashier', $4, true, NOW()
			)
		`, cashierID, storeID, cashierEmail, pinHash)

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

	pos := handler.NewPOSHandler(
		service.NewOrderService(db, orderRepo),
		service.NewPaymentService(
			db,
			paymentRepo,
			orderRepo,
			nil,
			service.WithShiftRepository(postgres.NewShiftRepository()),
		),
		service.NewSettingsService(db),
	)

	ch := handler.NewCatalogHandler(service.NewCatalogService(db))
	sh := handler.NewShiftHandler(service.NewShiftService(db))

	const (
		loginPath     = "/api/v1/auth/staff/login"
		drawerPath    = "/api/v1/pos/drawers"
		shiftPath     = "/api/v1/pos/shifts"
		orderPath     = "/api/v1/pos/orders"
		catalogPath   = "/api/v1/pos/catalog"
		productPath   = "/api/v1/catalog/products"
		promotionPath = "/api/v1/catalog/promotions"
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

	r.GET(
		catalogPath,
		ah.RequireStaff(),
		ch.StaffCatalog,
	)

	r.POST(
		productPath,
		ah.RequirePermission(rbac.CatalogManage),
		ch.CreateProduct,
	)

	r.DELETE(
		productPath+"/:id",
		ah.RequirePermission(rbac.CatalogManage),
		ch.ArchiveProduct,
	)

	r.GET(
		promotionPath,
		ah.RequirePermission(rbac.CatalogManage),
		ch.ListPromotions,
	)

	r.POST(
		promotionPath,
		ah.RequirePermission(rbac.CatalogManage),
		ch.CreatePromotion,
	)

	r.PATCH(
		promotionPath+"/:id",
		ah.RequirePermission(rbac.CatalogManage),
		ch.UpdatePromotion,
	)

	newRequest := func(method, path, authz string, body any) *http.Request {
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

		if authz != "" {
			req.Header.Set("Authorization", authz)
		}

		return req
	}

	serve := func(req *http.Request) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	call := func(
		method, path, authz string,
		body any,
	) *httptest.ResponseRecorder {
		t.Helper()

		return serve(newRequest(method, path, authz, body))
	}

	expect := func(res *httptest.ResponseRecorder, want int) {
		t.Helper()

		if res.Code != want {
			t.Fatalf("status=%d, want=%d", res.Code, want)
		}
	}

	decode := func(res *httptest.ResponseRecorder, dst any) {
		t.Helper()

		if err := json.Unmarshal(res.Body.Bytes(), dst); err != nil {
			t.Fatalf("decode response: %v", err)
		}
	}

	login := func(email, pin string) string {
		t.Helper()

		res := call(http.MethodPost, loginPath, "", map[string]string{
			"store_slug": slug,
			"email":      email,
			"pin":        pin,
		})

		expect(res, http.StatusOK)

		var session struct {
			AccessToken string `json:"access_token"`
		}

		decode(res, &session)

		if session.AccessToken == "" {
			t.Fatal("empty access token")
		}

		return "Bearer " + session.AccessToken
	}

	owner := login(ownerEmail, ownerPIN)
	cashier := login(cashierEmail, cashierPIN)

	// 1. Create an isolated catalog product.
	res := call(http.MethodPost, productPath, owner, map[string]any{
		"name":         "Promo Latte",
		"product_type": "ready_to_serve",
		"prep_station": "none",
		"variants": []map[string]any{
			{
				"name":       "Reguler",
				"price":      unitPrice,
				"is_default": true,
			},
		},
	})

	expect(res, http.StatusCreated)

	var product struct {
		ID uuid.UUID `json:"id"`
	}

	decode(res, &product)

	if product.ID == uuid.Nil {
		t.Fatal("product ID is empty")
	}

	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(
			context.Background(),
			10*time.Second,
		)
		defer cleanupCancel()

		req := newRequest(
			http.MethodDelete,
			productPath+"/"+product.ID.String(),
			owner,
			nil,
		).WithContext(cleanupCtx)

		if res := serve(req); res.Code < 200 || res.Code >= 300 {
			t.Errorf("archive product: status=%d", res.Code)
		}
	})

	promotionBody := func(name string, value int) map[string]any {
		return map[string]any{
			"name":        name,
			"kind":        "percent",
			"value":       value,
			"product_ids": []uuid.UUID{product.ID},
		}
	}

	// 2. Verify promotion authorization and validation.
	valid := promotionBody("Latte 50%", 5000)
	valid["quota"] = 1

	expect(
		call(http.MethodPost, promotionPath, "", valid),
		http.StatusUnauthorized,
	)

	expect(
		call(http.MethodPost, promotionPath, cashier, valid),
		http.StatusForbidden,
	)

	expect(
		call(http.MethodGet, promotionPath, cashier, nil),
		http.StatusForbidden,
	)

	invalid := []map[string]any{
		{
			"name":  "Missing target",
			"kind":  "percent",
			"value": 5000,
		},
		{
			"name":        "Above 100 percent",
			"kind":        "percent",
			"value":       20000,
			"product_ids": []uuid.UUID{product.ID},
		},
		{
			"name":        "Unknown product",
			"kind":        "amount",
			"value":       1000,
			"product_ids": []uuid.UUID{uuid.New()},
		},
		{
			"name":         "Incomplete happy hour",
			"kind":         "percent",
			"value":        1000,
			"product_ids":  []uuid.UUID{product.ID},
			"start_minute": 600,
		},
	}

	for _, body := range invalid {
		expect(
			call(http.MethodPost, promotionPath, owner, body),
			http.StatusUnprocessableEntity,
		)
	}

	newPromotion := func(body map[string]any) domain.Promotion {
		t.Helper()

		res := call(http.MethodPost, promotionPath, owner, body)
		expect(res, http.StatusCreated)

		var p domain.Promotion
		decode(res, &p)

		if p.ID == uuid.Nil {
			t.Fatal("promotion ID is empty")
		}

		return p
	}

	// Two competing promotions must not stack.
	primary := newPromotion(valid)

	fallback := newPromotion(
		promotionBody("Latte 25%", 2500),
	)

	expect(
		call(
			http.MethodPatch,
			promotionPath+"/"+primary.ID.String(),
			cashier,
			map[string]bool{"is_active": false},
		),
		http.StatusForbidden,
	)

	res = call(http.MethodGet, promotionPath, owner, nil)
	expect(res, http.StatusOK)

	if !strings.Contains(res.Body.String(), primary.ID.String()) ||
		!strings.Contains(res.Body.String(), fallback.ID.String()) {
		t.Fatal("owner list is missing created promotions")
	}

	res = call(http.MethodGet, catalogPath, cashier, nil)
	expect(res, http.StatusOK)

	if !strings.Contains(res.Body.String(), primary.ID.String()) ||
		!strings.Contains(res.Body.String(), fallback.ID.String()) ||
		strings.Contains(res.Body.String(), `"used_count"`) {
		t.Fatal("invalid staff catalog promotion representation")
	}

	// 3. Open a cashier shift.
	res = call(http.MethodPost, drawerPath, owner, map[string]any{
		"name": "Laci Promo",
	})

	expect(res, http.StatusCreated)

	var drawer domain.CashDrawer
	decode(res, &drawer)

	if drawer.ID == uuid.Nil {
		t.Fatal("empty drawer ID")
	}

	res = call(http.MethodPost, shiftPath, cashier, map[string]any{
		"drawer_id":     drawer.ID,
		"opening_float": 0,
	})

	expect(res, http.StatusCreated)

	var opened service.OpenShiftResult
	decode(res, &opened)

	if opened.Shift == nil || opened.Shift.ID == uuid.Nil {
		t.Fatal("empty shift")
	}

	shiftID := opened.Shift.ID

	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(
			context.Background(),
			10*time.Second,
		)
		defer cleanupCancel()

		req := newRequest(
			http.MethodPost,
			shiftPath+"/"+shiftID.String()+"/force-close",
			owner,
			map[string]string{"reason": "Integration test cleanup"},
		).WithContext(cleanupCtx)

		if res := serve(req); res.Code < 200 || res.Code >= 300 {
			t.Errorf("shift cleanup: status=%d", res.Code)
		}
	})

	createOrder := func() domain.Order {
		t.Helper()

		res := call(http.MethodPost, orderPath, cashier, map[string]any{
			"idempotency_key": uuid.NewString(),
			"order_type":      "takeaway",
			"customer_name":   "Pelanggan Promo",
			"items": []map[string]any{
				{
					"product_id": product.ID,
					"quantity":   quantity,
				},
			},
		})

		expect(res, http.StatusCreated)

		var body struct {
			Order domain.Order `json:"order"`
		}

		decode(res, &body)

		if body.Order.ID == uuid.Nil || body.Order.TotalAmount <= 0 {
			t.Fatal("invalid order")
		}

		return body.Order
	}

	expectLine := func(
		orderID uuid.UUID,
		promotionID uuid.UUID,
		discount, subtotal int64,
	) {
		t.Helper()

		var line struct {
			Promo    *string `db:"promotion_id"`
			Discount int64   `db:"promo_discount_amount"`
			Subtotal int64   `db:"subtotal_amount"`
		}

		inStore(func(tx *sqlx.Tx) error {
			return tx.GetContext(ctx, &line, `
				SELECT
					promotion_id,
					promo_discount_amount,
					subtotal_amount
				FROM order_items
				WHERE store_id = $1
				  AND order_id = $2
				  AND product_id = $3
			`, storeID, orderID, product.ID)
		})

		if promotionID == uuid.Nil {
			if line.Promo != nil {
				t.Fatal("unexpected promotion on normal-price order")
			}
		} else if line.Promo == nil ||
			*line.Promo != promotionID.String() {
			t.Fatal("incorrect promotion applied to order line")
		}

		if line.Discount != discount || line.Subtotal != subtotal {
			t.Fatalf(
				"discount=%d subtotal=%d, want %d and %d",
				line.Discount,
				line.Subtotal,
				discount,
				subtotal,
			)
		}
	}

	expectUsed := func(promotionID uuid.UUID, want int) {
		t.Helper()

		var used int

		inStore(func(tx *sqlx.Tx) error {
			return tx.GetContext(ctx, &used, `
				SELECT used_count
				FROM promotions
				WHERE store_id = $1 AND id = $2
			`, storeID, promotionID)
		})

		if used != want {
			t.Fatalf("promotion used_count=%d, want %d", used, want)
		}
	}

	paidCount := func(orderID uuid.UUID) int {
		t.Helper()

		var count int

		inStore(func(tx *sqlx.Tx) error {
			return tx.GetContext(ctx, &count, `
				SELECT COUNT(*)
				FROM payments
				WHERE store_id = $1
				  AND order_id = $2
				  AND status = 'paid'
			`, storeID, orderID)
		})

		return count
	}

	paymentPath := func(orderID uuid.UUID) string {
		return orderPath + "/" + orderID.String() + "/payments"
	}

	paymentBody := func(o domain.Order, key string) map[string]any {
		return map[string]any{
			"idempotency_key":      key,
			"method":               "cash",
			"cash_tendered_amount": o.TotalAmount,
			"drawer_id":            drawer.ID,
		}
	}

	// 4. Both unpaid orders receive the best promotion.
	// 2 x 20,000 less 50% = 20,000.
	first := createOrder()
	second := createOrder()

	for _, o := range []domain.Order{first, second} {
		if o.SubtotalAmount != 20000 {
			t.Fatalf(
				"best promotion subtotal=%d, want 20000",
				o.SubtotalAmount,
			)
		}

		expectLine(o.ID, primary.ID, 20000, 20000)
	}

	expectUsed(primary.ID, 0)
	expectUsed(fallback.ID, 0)

	// 5. Compete concurrently for the final promotion quota.
	orders := []domain.Order{first, second}

	keys := []string{
		uuid.NewString(),
		uuid.NewString(),
	}

	requests := make([]*http.Request, len(orders))

	for i, o := range orders {
		requests[i] = newRequest(
			http.MethodPost,
			paymentPath(o.ID),
			cashier,
			paymentBody(o, keys[i]),
		)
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

	for i, res := range results {
		expect(res, http.StatusOK)
		var body struct {
			Payment domain.Payment `json:"payment"`
			Order   domain.Order   `json:"order"`
		}
		decode(res, &body)
		if body.Payment.ID == uuid.Nil || body.Payment.Status != domain.PaymentStatusPaid ||
			body.Order.ID != orders[i].ID || body.Order.TotalAmount != orders[i].TotalAmount {
			t.Fatal("settlement must keep the order's pricing snapshot")
		}
		if paidCount(orders[i].ID) != 1 {
			t.Fatal("each order must have one paid payment")
		}
	}

	// X3: two orders already priced with the promotion can both settle.
	// Exactly the over-quota order is flagged, and new orders use the fallback.
	var overQuota int
	inStore(func(tx *sqlx.Tx) error {
		return tx.GetContext(ctx, &overQuota, `SELECT count(*) FROM orders
			WHERE store_id = $1 AND id IN ($2, $3) AND promo_over_quota`, storeID, first.ID, second.ID)
	})
	if overQuota != 1 {
		t.Fatalf("over-quota orders=%d, want 1", overQuota)
	}
	expectUsed(primary.ID, 2)
	expectUsed(fallback.ID, 0)

	// 6. Retrying settlement must preserve the ledger and promotion count.
	paidOrder := first
	res = call(http.MethodPost, paymentPath(paidOrder.ID), cashier, paymentBody(paidOrder, keys[0]))
	expect(res, http.StatusOK)
	var replay struct {
		IsIdempotentReplay bool `json:"is_idempotent_replay"`
	}
	decode(res, &replay)
	if !replay.IsIdempotentReplay || paidCount(paidOrder.ID) != 1 {
		t.Fatal("retry was not idempotent")
	}
	expectUsed(primary.ID, 2)

	// 7. Exhausted best promotion falls back to the next eligible one.
	fallbackOrder := createOrder()

	if fallbackOrder.SubtotalAmount != 30000 {
		t.Fatalf(
			"25 percent fallback subtotal=%d, want 30000",
			fallbackOrder.SubtotalAmount,
		)
	}

	expectLine(fallbackOrder.ID, fallback.ID, 10000, 30000)
	expectUsed(fallback.ID, 0)

	// 8. Deactivating the fallback returns the normal price.
	deactivate := func(id uuid.UUID) {
		t.Helper()

		expect(
			call(
				http.MethodPatch,
				promotionPath+"/"+id.String(),
				owner,
				map[string]any{
					"is_active":   false,
					"clear_quota": true,
				},
			),
			http.StatusOK,
		)
	}

	deactivate(fallback.ID)

	normal := createOrder()

	if normal.SubtotalAmount != baseSubtotal {
		t.Fatalf(
			"normal subtotal=%d, want %d",
			normal.SubtotalAmount,
			baseSubtotal,
		)
	}

	expectLine(normal.ID, uuid.Nil, 0, baseSubtotal)

	// 9. Clearing the quota must not reactivate an inactive promotion.
	deactivate(primary.ID)

	afterDeactivate := createOrder()

	if afterDeactivate.SubtotalAmount != baseSubtotal {
		t.Fatal("inactive promotion still affects pricing")
	}

	expectLine(afterDeactivate.ID, uuid.Nil, 0, baseSubtotal)

	// 10. Historical paid orders retain the original pricing snapshot.
	expectLine(paidOrder.ID, primary.ID, 20000, 20000)
	expectUsed(primary.ID, 2)

	// 11. Verify promotion deactivation is persisted.
	for _, id := range []uuid.UUID{primary.ID, fallback.ID} {
		var active bool

		inStore(func(tx *sqlx.Tx) error {
			return tx.GetContext(ctx, &active, `
				SELECT is_active
				FROM promotions
				WHERE store_id = $1
				  AND id = $2
			`, storeID, id)
		})

		if active {
			t.Fatal("deactivated promotion is still active")
		}
	}

	// 12. Each promotion must have exactly one create and update audit.
	for _, id := range []uuid.UUID{primary.ID, fallback.ID} {
		var counts struct {
			Created int `db:"created"`
			Updated int `db:"updated"`
		}

		inStore(func(tx *sqlx.Tx) error {
			return tx.GetContext(ctx, &counts, `
				SELECT
					COUNT(*) FILTER (
						WHERE action = 'PROMOTION_CREATED'
					) AS created,
					COUNT(*) FILTER (
						WHERE action = 'PROMOTION_UPDATED'
					) AS updated
				FROM audit_logs
				WHERE store_id = $1
				  AND reference_id = $2
			`, storeID, id.String())
		})

		if counts.Created != 1 || counts.Updated != 1 {
			t.Fatalf("unexpected promotion audit counts: %+v", counts)
		}
	}
}
