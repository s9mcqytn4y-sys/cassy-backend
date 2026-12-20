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
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/handler"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/auth"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/database"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/rbac"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/repository/postgres"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/service"
)

// TestPurchasingIntegration verifies supplier management, purchase order
// lifecycle, partial receipts, concurrent receiving, atomic stock updates,
// direct purchases, and moving-average inventory valuation.
func TestPurchasingIntegration(t *testing.T) {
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
		ownerPIN   = "739164"
		cashierPIN = "628395"
	)

	suffix := uuid.NewString()[:8]
	slug := "purchasing-" + suffix
	ownerEmail := "owner." + suffix + "@example.test"
	cashierEmail := "cashier." + suffix + "@example.test"

	storeID, _, err := service.BootstrapStore(
		ctx,
		migratorDB,
		service.BootstrapStoreInput{
			Slug:       slug,
			StoreName:  "Kafe Purchasing Test",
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
		t.Fatalf("subscription fixture: rows=%d err=%v", n, err)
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
		`, uuid.New(), storeID, cashierEmail, pinHash)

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

	ch := handler.NewCatalogHandler(
		service.NewCatalogService(db),
	)

	ih := handler.NewInventoryHandler(
		service.NewInventoryService(db),
	)

	const (
		loginPath      = "/api/v1/auth/staff/login"
		productPath    = "/api/v1/catalog/products"
		inventoryPath  = "/api/v1/inventory"
		ingredientPath = inventoryPath + "/ingredients"
		supplierPath   = inventoryPath + "/suppliers"
		poPath         = inventoryPath + "/purchase-orders"
		purchasePath   = inventoryPath + "/purchases"
		receiptPath    = inventoryPath + "/receipts"
	)

	r := gin.New()

	r.POST(loginPath, ah.Login)

	r.POST(
		productPath,
		ah.RequirePermission(rbac.CatalogManage),
		ch.CreateProduct,
	)

	inv := r.Group(
		inventoryPath,
		ah.RequirePermission(rbac.InventoryManage),
	)

	inv.GET("/ingredients", ih.ListIngredients)
	inv.POST("/ingredients", ih.CreateIngredient)
	inv.PATCH("/ingredients/:id", ih.UpdateIngredient)

	inv.GET("/suppliers", ih.ListSuppliers)
	inv.POST("/suppliers", ih.CreateSupplier)

	inv.POST("/purchase-orders", ih.CreatePurchaseOrder)
	inv.PATCH("/purchase-orders/:id", ih.UpdatePurchaseOrder)

	inv.POST(
		"/purchase-orders/:id/send",
		ih.TransitionPurchaseOrder("send"),
	)

	inv.POST(
		"/purchase-orders/:id/close",
		ih.TransitionPurchaseOrder("close"),
	)

	inv.POST(
		"/purchase-orders/:id/receipts",
		ih.ReceivePurchaseOrder,
	)

	inv.POST("/purchases", ih.DirectPurchase)
	inv.GET("/receipts", ih.ListReceipts)

	newRequest := func(
		method, path, authz string,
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

	created := func(res *httptest.ResponseRecorder) uuid.UUID {
		t.Helper()

		expect(res, http.StatusCreated)

		var body struct {
			ID uuid.UUID `json:"id"`
		}

		decode(res, &body)

		if body.ID == uuid.Nil {
			t.Fatal("created entity has empty ID")
		}

		return body.ID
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

	// 1. Create independent ingredient and finished-product fixtures.
	milk := created(
		call(http.MethodPost, ingredientPath, owner, map[string]any{
			"name":             "Susu PO",
			"unit":             "ml",
			"opening_quantity": 1000,
			"opening_cost":     20000,
		}),
	)

	water := created(
		call(http.MethodPost, productPath, owner, map[string]any{
			"name":           "Air PO",
			"product_type":   "ready_to_serve",
			"prep_station":   "none",
			"track_stock":    true,
			"stock_quantity": 0,
			"variants": []map[string]any{
				{
					"name":       "Botol",
					"price":      5000,
					"is_default": true,
				},
			},
		}),
	)

	type inventoryState struct {
		milkStock  int64
		milkCost   int64
		waterStock int64
		waterCost  int64
	}

	state := func() inventoryState {
		t.Helper()

		var out inventoryState

		inStore(func(tx *sqlx.Tx) error {
			if err := tx.QueryRowxContext(ctx, `
				SELECT stock_quantity, cost_per_1000
				FROM ingredients
				WHERE store_id = $1 AND id = $2
			`, storeID, milk).Scan(
				&out.milkStock,
				&out.milkCost,
			); err != nil {
				return err
			}

			return tx.QueryRowxContext(ctx, `
				SELECT stock_quantity, COALESCE(unit_cost, 0)
				FROM products
				WHERE store_id = $1 AND id = $2
			`, storeID, water).Scan(
				&out.waterStock,
				&out.waterCost,
			)
		})

		return out
	}

	expectState := func(want inventoryState) {
		t.Helper()

		if got := state(); got != want {
			t.Fatalf("inventory state=%+v, want=%+v", got, want)
		}
	}

	expectMovements := func(want int) {
		t.Helper()

		var got int

		inStore(func(tx *sqlx.Tx) error {
			return tx.GetContext(ctx, &got, `
				SELECT COUNT(*)
				FROM ingredient_movements
				WHERE store_id = $1
				  AND ingredient_id = $2
				  AND kind = 'purchase'
			`, storeID, milk)
		})

		if got != want {
			t.Fatalf("purchase movements=%d, want=%d", got, want)
		}
	}

	initial := inventoryState{
		milkStock: 1000,
		milkCost:  20000,
	}

	expectState(initial)
	expectMovements(0)

	// 2. Supplier authorization and uniqueness.
	expect(
		call(http.MethodGet, supplierPath, "", nil),
		http.StatusUnauthorized,
	)

	expect(
		call(http.MethodPost, supplierPath, cashier, map[string]any{
			"name": "Unauthorized supplier",
		}),
		http.StatusForbidden,
	)

	supplier := created(
		call(http.MethodPost, supplierPath, owner, map[string]any{
			"name":         "Dairy Test",
			"contact":      "081200000000",
			"payment_days": 14,
		}),
	)

	expect(
		call(http.MethodPost, supplierPath, owner, map[string]any{
			"name": "Dairy Test",
		}),
		http.StatusConflict,
	)

	res := call(http.MethodGet, supplierPath, owner, nil)
	expect(res, http.StatusOK)

	if !strings.Contains(res.Body.String(), supplier.String()) {
		t.Fatal("supplier missing from owner list")
	}

	// 3. Create a draft purchase order.
	poBody := map[string]any{
		"supplier_id": supplier,
		"expected_date": time.Now().AddDate(0, 0, 7).
			Format(time.DateOnly),
		"lines": []map[string]any{
			{
				"ingredient_id": milk,
				"purchase_unit": "karton",
				"conversion":    12000,
				"quantity":      2,
				"unit_price":    216000,
			},
			{
				"product_id":    water,
				"purchase_unit": "dus",
				"conversion":    24,
				"quantity":      1,
				"unit_price":    72000,
			},
		},
	}

	expect(
		call(http.MethodPost, poPath, cashier, poBody),
		http.StatusForbidden,
	)

	res = call(http.MethodPost, poPath, owner, poBody)
	expect(res, http.StatusCreated)

	var po struct {
		ID    uuid.UUID `json:"id"`
		Lines []struct {
			ID           uuid.UUID  `json:"id"`
			IngredientID *uuid.UUID `json:"ingredient_id"`
		} `json:"lines"`
	}

	decode(res, &po)

	if po.ID == uuid.Nil || len(po.Lines) != 2 {
		t.Fatal("invalid purchase order response")
	}

	var milkLine, waterLine uuid.UUID

	for _, line := range po.Lines {
		if line.IngredientID != nil {
			if *line.IngredientID != milk {
				t.Fatal("unexpected ingredient on purchase order")
			}

			milkLine = line.ID
		} else {
			waterLine = line.ID
		}
	}

	if milkLine == uuid.Nil ||
		waterLine == uuid.Nil ||
		milkLine == waterLine {
		t.Fatal("invalid purchase order line IDs")
	}

	poURL := poPath + "/" + po.ID.String()
	receiveURL := poURL + "/receipts"

	receive := func(body any) *httptest.ResponseRecorder {
		t.Helper()

		return call(http.MethodPost, receiveURL, owner, body)
	}

	receipts := func() []int64 {
		t.Helper()

		res := call(
			http.MethodGet,
			receiptPath+"?purchase_order_id="+po.ID.String(),
			owner,
			nil,
		)

		expect(res, http.StatusOK)

		var body struct {
			Receipts []struct {
				ID          uuid.UUID `json:"id"`
				TotalAmount int64     `json:"total_amount"`
			} `json:"receipts"`
		}

		decode(res, &body)

		totals := make([]int64, 0, len(body.Receipts))
		seen := make(map[uuid.UUID]bool)

		for _, receipt := range body.Receipts {
			if receipt.ID == uuid.Nil || seen[receipt.ID] {
				t.Fatal("invalid or duplicate receipt ID")
			}

			seen[receipt.ID] = true
			totals = append(totals, receipt.TotalAmount)
		}

		return totals
	}

	firstDelivery := map[string]any{
		"lines": []map[string]any{
			{
				"purchase_order_line_id": milkLine,
				"quantity":               1,
			},
		},
	}

	// Draft POs cannot receive stock.
	expect(receive(firstDelivery), http.StatusConflict)

	expectState(initial)
	expectMovements(0)

	if len(receipts()) != 0 {
		t.Fatal("draft purchase order generated a receipt")
	}

	// 4. Send the PO and reject unauthorized or invalid transitions.
	expect(
		call(http.MethodPost, poURL+"/send", cashier, nil),
		http.StatusForbidden,
	)

	expect(
		call(http.MethodPost, poURL+"/send", owner, nil),
		http.StatusOK,
	)

	expect(
		call(
			http.MethodPatch,
			poURL,
			owner,
			map[string]string{"notes": "Invalid edit"},
		),
		http.StatusConflict,
	)

	expect(
		call(http.MethodPost, receiveURL, cashier, firstDelivery),
		http.StatusForbidden,
	)

	expectState(initial)

	// 5. Receive the first carton.
	created(receive(firstDelivery))

	afterFirst := inventoryState{
		milkStock: 13000,
		milkCost:  18154,
	}

	expectState(afterFirst)
	expectMovements(1)

	totals := receipts()

	if len(totals) != 1 || totals[0] != 216000 {
		t.Fatal("incorrect first receipt amount")
	}

	// 6. Receiving an unknown line must fail.
	expect(
		receive(map[string]any{
			"lines": []map[string]any{
				{
					"purchase_order_line_id": uuid.New(),
					"quantity":               1,
				},
			},
		}),
		http.StatusUnprocessableEntity,
	)

	// A valid water receipt followed by excess milk must roll back
	// the entire transaction rather than partially changing stock.
	expect(
		receive(map[string]any{
			"lines": []map[string]any{
				{
					"purchase_order_line_id": waterLine,
					"quantity":               1,
				},
				{
					"purchase_order_line_id": milkLine,
					"quantity":               2,
				},
			},
		}),
		http.StatusUnprocessableEntity,
	)

	expectState(afterFirst)
	expectMovements(1)

	if len(receipts()) != 1 {
		t.Fatal("rejected receipt created a persisted receipt")
	}

	// 7. Concurrent receiving of the final shipment.
	// Corrected milk price: Rp228,000 per carton.
	secondDelivery := map[string]any{
		"lines": []map[string]any{
			{
				"purchase_order_line_id": milkLine,
				"quantity":               1,
				"unit_price":             228000,
			},
			{
				"purchase_order_line_id": waterLine,
				"quantity":               1,
			},
		},
	}

	requests := []*http.Request{
		newRequest(
			http.MethodPost,
			receiveURL,
			owner,
			secondDelivery,
		),
		newRequest(
			http.MethodPost,
			receiveURL,
			owner,
			secondDelivery,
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

	successes := 0

	for _, res := range results {
		switch res.Code {
		case http.StatusCreated:
			created(res)
			successes++

		case http.StatusConflict, http.StatusUnprocessableEntity:
			// The remaining PO quantity has already been received.

		default:
			t.Fatalf("unexpected concurrent receipt status=%d", res.Code)
		}
	}

	if successes != 1 {
		t.Fatalf("successful concurrent receipts=%d, want 1", successes)
	}

	afterSecond := inventoryState{
		milkStock:  25000,
		milkCost:   18560,
		waterStock: 24,
		waterCost:  3000,
	}

	expectState(afterSecond)
	expectMovements(2)

	totals = receipts()

	if len(totals) != 2 {
		t.Fatalf("receipt count=%d, want 2", len(totals))
	}

	amountCounts := make(map[int64]int)

	for _, total := range totals {
		amountCounts[total]++
	}

	if amountCounts[216000] != 1 ||
		amountCounts[300000] != 1 {
		t.Fatalf("unexpected receipt totals: %v", totals)
	}

	// 8. A fully received PO cannot be received or closed again.
	res = receive(secondDelivery)

	if res.Code != http.StatusConflict &&
		res.Code != http.StatusUnprocessableEntity {
		t.Fatalf("completed PO accepted another receipt: %d", res.Code)
	}

	expect(
		call(http.MethodPost, poURL+"/close", owner, nil),
		http.StatusConflict,
	)

	expectState(afterSecond)
	expectMovements(2)

	// 9. Direct purchases require a supplier identity.
	directLines := []map[string]any{
		{
			"ingredient_id": milk,
			"purchase_unit": "liter",
			"conversion":    1000,
			"quantity":      1,
			"unit_price":    25000,
		},
	}

	expect(
		call(http.MethodPost, purchasePath, owner, map[string]any{
			"lines": directLines,
		}),
		http.StatusUnprocessableEntity,
	)

	directBody := map[string]any{
		"supplier_name": "Pasar Test",
		"lines":         directLines,
	}

	expect(
		call(http.MethodPost, purchasePath, cashier, directBody),
		http.StatusForbidden,
	)

	expectState(afterSecond)
	expectMovements(2)

	// 10. Successful direct purchase recalculates moving-average cost.
	created(
		call(http.MethodPost, purchasePath, owner, directBody),
	)

	expectState(inventoryState{
		milkStock:  26000,
		milkCost:   18808,
		waterStock: 24,
		waterCost:  3000,
	})

	expectMovements(3)

	// Direct purchases must not appear in the original PO receipt list.
	if len(receipts()) != 2 {
		t.Fatal("direct purchase was attached to an unrelated purchase order")
	}
}
