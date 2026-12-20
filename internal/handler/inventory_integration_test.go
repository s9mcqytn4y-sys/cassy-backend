package handler_test

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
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

// TestInventoryIntegration covers K2, X5, X6, X8 and X10:
// ingredient management, recipe substitution, payment-driven stock
// deduction, immutable COGS snapshots, low-stock notifications,
// blind stock counts, waste approval, and gross-profit reporting.
//
// The suite requires a disposable PostgreSQL integration database.
func TestInventoryIntegration(t *testing.T) {
	const (
		testPIN      = "482913"
		testSecret   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		productName  = "Fixture Latte"
		testTimeout  = 2 * time.Minute
		cleanupLimit = 10 * time.Second
	)

	dsn := strings.TrimSpace(os.Getenv("TEST_APP_DATABASE_URL"))
	migratorDSN := strings.TrimSpace(os.Getenv("TEST_MIGRATOR_DATABASE_URL"))

	if dsn == "" {
		t.Skip("TEST_APP_DATABASE_URL not configured")
	}

	if migratorDSN == "" {
		t.Fatal("TEST_MIGRATOR_DATABASE_URL not configured")
	}

	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	db, err := database.NewPostgresDB(&config.Config{
		DatabaseURL: dsn,
	})
	if err != nil {
		t.Fatal("cannot open runtime integration database")
	}

	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close runtime database: %v", err)
		}
	})

	migratorDB, err := database.NewPostgresDB(&config.Config{
		DatabaseURL: migratorDSN,
	})
	if err != nil {
		t.Fatal("cannot open migrator integration database")
	}

	t.Cleanup(func() {
		if err := migratorDB.Close(); err != nil {
			t.Errorf("close migrator database: %v", err)
		}
	})

	var validRole bool

	if err := db.GetContext(ctx, &validRole, `
		SELECT
			rolname = 'cassy_app'
			AND NOT rolsuper
			AND NOT rolbypassrls
		FROM pg_roles
		WHERE rolname = current_user
	`); err != nil {
		t.Fatalf("inspect runtime role: %v", err)
	}

	if !validRole {
		t.Fatal("expected cassy_app without superuser or BYPASSRLS")
	}

	type tenantFixture struct {
		ID      uuid.UUID
		OwnerID uuid.UUID
		Slug    string
		Email   string
	}

	suffix := uuid.NewString()[:8]

	bootstrap := func(label string) tenantFixture {
		t.Helper()

		slug := "inventory-" + label + "-" + suffix
		email := "owner." + slug + "@example.test"

		storeID, ownerID, err := service.BootstrapStore(
			ctx,
			migratorDB,
			service.BootstrapStoreInput{
				Slug:       slug,
				StoreName:  "Inventory Fixture " + label,
				OwnerName:  "Synthetic Owner",
				OwnerEmail: email,
				PIN:        testPIN,
			},
		)
		if err != nil {
			t.Fatalf("bootstrap tenant: %v", err)
		}

		return tenantFixture{
			ID:      storeID,
			OwnerID: ownerID,
			Slug:    slug,
			Email:   email,
		}
	}

	storeA := bootstrap("a")
	storeB := bootstrap("b")

	createStaff := func(role string) string {
		t.Helper()

		email := role + "." + suffix + "@example.test"

		result, err := migratorDB.ExecContext(ctx, `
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
				$4,
				$5,
				pin_hash,
				TRUE,
				NOW()
			FROM users
			WHERE store_id = $1
			  AND id = $2
		`,
			storeA.ID,
			storeA.OwnerID,
			email,
			"Synthetic "+role,
			role,
		)
		if err != nil {
			t.Fatalf("create staff fixture %s: %v", role, err)
		}

		affected, err := result.RowsAffected()
		if err != nil || affected != 1 {
			t.Fatalf("invalid staff fixture: %s", role)
		}

		return email
	}

	cashierEmail := createStaff("cashier")
	baristaEmail := createStaff("barista")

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

	orderRepo := postgres.NewOrderRepository()
	paymentRepo := postgres.NewPaymentRepository()

	pos := handler.NewPOSHandler(
		service.NewOrderService(db, orderRepo),
		service.NewPaymentService(db, paymentRepo, orderRepo, nil),
		service.NewSettingsService(db),
	)

	ch := handler.NewCatalogHandler(service.NewCatalogService(db))
	ih := handler.NewInventoryHandler(service.NewInventoryService(db))
	sh := handler.NewShiftHandler(service.NewShiftService(db))
	rh := handler.NewReportHandler(service.NewReportService(db))

	router := gin.New()

	router.POST("/login", ah.Login)

	router.POST(
		"/pos/drawers",
		ah.RequirePermission(rbac.CashDrawerManage),
		sh.CreateDrawer,
	)

	router.POST("/pos/shifts", ah.RequireStaff(), sh.OpenShift)
	router.POST("/pos/shifts/:id/force-close", ah.RequireStaff(), sh.ForceCloseShift)

	router.POST("/pos/orders", ah.RequireStaff(), pos.CreateOrder)
	router.POST("/pos/orders/:id/payments", ah.RequireStaff(), pos.InitiatePayment)

	catalog := router.Group(
		"/catalog",
		ah.RequirePermission(rbac.CatalogManage),
	)

	catalog.POST("/products", ch.CreateProduct)
	catalog.DELETE("/products/:id", ch.ArchiveProduct)
	catalog.POST("/modifier-groups", ch.CreateModifierGroup)
	catalog.POST("/modifier-groups/:id/options", ch.CreateModifierOption)
	catalog.POST("/products/:id/modifier-groups", ch.AttachModifierGroupToProduct)

	inventory := router.Group(
		"/inventory",
		ah.RequirePermission(rbac.InventoryManage),
	)

	inventory.GET("/ingredients", ih.ListIngredients)
	inventory.POST("/ingredients", ih.CreateIngredient)
	inventory.PATCH("/ingredients/:id", ih.UpdateIngredient)
	inventory.PUT("/recipes/:kind/:id", ih.SetRecipe)
	inventory.GET("/stock-sessions", ih.ListStockSessions)
	inventory.POST("/stock-sessions/:id/approve", ih.DecideStockSession(true))
	inventory.POST("/stock-sessions/:id/reject", ih.DecideStockSession(false))

	counting := router.Group(
		"/inventory",
		ah.RequirePermission(rbac.InventoryCount),
	)

	counting.GET("/stock-items", ih.ListStockItems)
	counting.POST("/stock-sessions", ih.SubmitStockSession)

	router.GET(
		"/reports/gross-profit",
		ah.RequirePermission(rbac.ReportFinanceRead),
		rh.GrossProfit,
	)

	request := func(
		requestCtx context.Context,
		method, path, auth string,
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
			req.Header.Set("Content-Type", "application/json")
		}

		if auth != "" {
			req.Header.Set("Authorization", auth)
		}

		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)

		return res, nil
	}

	call := func(
		method, path, auth string,
		body any,
	) *httptest.ResponseRecorder {
		t.Helper()

		res, err := request(ctx, method, path, auth, body)
		if err != nil {
			t.Fatalf("encode request: %v", err)
		}

		return res
	}

	expect := func(
		res *httptest.ResponseRecorder,
		want int,
	) *httptest.ResponseRecorder {
		t.Helper()

		if res.Code != want {
			t.Fatalf("HTTP status = %d, want %d", res.Code, want)
		}

		return res
	}

	decode := func(res *httptest.ResponseRecorder, target any) {
		t.Helper()

		if err := json.Unmarshal(res.Body.Bytes(), target); err != nil {
			t.Fatalf("decode response: %v", err)
		}
	}

	login := func(store tenantFixture, email string) string {
		t.Helper()

		var session struct {
			AccessToken string `json:"access_token"`
		}

		decode(expect(call(
			http.MethodPost,
			"/login",
			"",
			map[string]string{
				"store_slug": store.Slug,
				"email":      email,
				"pin":        testPIN,
			},
		), http.StatusOK), &session)

		if session.AccessToken == "" {
			t.Fatal("login returned an empty token")
		}

		return "Bearer " + session.AccessToken
	}

	owner := login(storeA, storeA.Email)
	foreignOwner := login(storeB, storeB.Email)
	cashier := login(storeA, cashierEmail)
	barista := login(storeA, baristaEmail)

	inStore := func(storeID uuid.UUID, fn func(*sqlx.Tx) error) {
		t.Helper()

		if err := database.WithTenantTx(ctx, db, storeID, fn); err != nil {
			t.Fatalf("tenant transaction: %v", err)
		}
	}

	type identifier struct {
		ID uuid.UUID `json:"id"`
	}

	createIngredient := func(
		auth string,
		body map[string]any,
	) uuid.UUID {
		t.Helper()

		var ingredient identifier

		decode(expect(call(
			http.MethodPost,
			"/inventory/ingredients",
			auth,
			body,
		), http.StatusCreated), &ingredient)

		if ingredient.ID == uuid.Nil {
			t.Fatal("ingredient response contains an empty ID")
		}

		return ingredient.ID
	}

	balance := func(id uuid.UUID) int64 {
		t.Helper()

		var quantity int64

		inStore(storeA.ID, func(tx *sqlx.Tx) error {
			return tx.GetContext(ctx, &quantity, `
				SELECT stock_quantity
				FROM ingredients
				WHERE store_id = $1
				  AND id = $2
			`, storeA.ID, id)
		})

		return quantity
	}

	t.Log("Ingredient validation, authorization and tenant isolation")

	expect(call(
		http.MethodGet,
		"/inventory/ingredients",
		"",
		nil,
	), http.StatusUnauthorized)

	expect(call(
		http.MethodGet,
		"/inventory/ingredients",
		cashier,
		nil,
	), http.StatusForbidden)

	expect(call(
		http.MethodGet,
		"/inventory/ingredients",
		barista,
		nil,
	), http.StatusForbidden)

	expect(call(
		http.MethodPost,
		"/inventory/ingredients",
		cashier,
		map[string]any{"name": "Unauthorized ingredient", "unit": "g"},
	), http.StatusForbidden)

	expect(call(
		http.MethodPost,
		"/inventory/ingredients",
		owner,
		map[string]any{"name": "Invalid ingredient", "unit": "kg"},
	), http.StatusUnprocessableEntity)

	coffee := createIngredient(owner, map[string]any{
		"name":             "Coffee Beans",
		"unit":             "g",
		"min_stock":        980,
		"opening_quantity": 1000,
		"opening_cost":     300000,
	})

	milk := createIngredient(owner, map[string]any{
		"name":             "Cow Milk",
		"unit":             "ml",
		"opening_quantity": 2000,
		"opening_cost":     40000,
	})

	oat := createIngredient(owner, map[string]any{
		"name":             "Oat Milk",
		"unit":             "ml",
		"opening_quantity": 1000,
		"opening_cost":     60000,
	})

	foreignIngredient := createIngredient(foreignOwner, map[string]any{
		"name":             "Cow Milk",
		"unit":             "ml",
		"opening_quantity": 500,
		"opening_cost":     10000,
	})

	assertBalances := func(c, m, o int64) {
		t.Helper()

		if got := balance(coffee); got != c {
			t.Errorf("coffee balance = %d, want %d", got, c)
		}

		if got := balance(milk); got != m {
			t.Errorf("milk balance = %d, want %d", got, m)
		}

		if got := balance(oat); got != o {
			t.Errorf("oat balance = %d, want %d", got, o)
		}

		if t.Failed() {
			t.FailNow()
		}
	}

	assertBalances(1000, 2000, 1000)

	expect(call(
		http.MethodPost,
		"/inventory/ingredients",
		owner,
		map[string]any{"name": "Cow Milk", "unit": "ml"},
	), http.StatusConflict)

	foreignList := expect(call(
		http.MethodGet,
		"/inventory/ingredients",
		foreignOwner,
		nil,
	), http.StatusOK)

	if strings.Contains(foreignList.Body.String(), milk.String()) ||
		!strings.Contains(foreignList.Body.String(), foreignIngredient.String()) {
		t.Fatal("inventory list violates tenant isolation")
	}

	expect(call(
		http.MethodPatch,
		"/inventory/ingredients/"+milk.String(),
		foreignOwner,
		map[string]any{"is_active": false},
	), http.StatusNotFound)

	var foreignCount int

	inStore(storeB.ID, func(tx *sqlx.Tx) error {
		return tx.GetContext(ctx, &foreignCount, `
			SELECT COUNT(*)
			FROM ingredients
			WHERE store_id = $1
			  AND id = $2
		`, storeA.ID, milk)
	})

	if foreignCount != 0 {
		t.Fatal("RLS exposed another tenant's ingredient")
	}

	t.Log("Catalog and variant recipe configuration")

	var product struct {
		ID       uuid.UUID `json:"id"`
		Variants []struct {
			ID uuid.UUID `json:"id"`
		} `json:"variants"`
	}

	decode(expect(call(
		http.MethodPost,
		"/catalog/products",
		owner,
		map[string]any{
			"name":         productName,
			"product_type": "prepared",
			"prep_station": "bar",
			"variants": []map[string]any{
				{
					"name":       "Reguler",
					"price":      30000,
					"is_default": true,
				},
			},
		},
	), http.StatusCreated), &product)

	if product.ID == uuid.Nil ||
		len(product.Variants) != 1 ||
		product.Variants[0].ID == uuid.Nil {
		t.Fatal("invalid product or variant fixture")
	}

	var group, option identifier

	decode(expect(call(
		http.MethodPost,
		"/catalog/modifier-groups",
		owner,
		map[string]any{
			"name":       "Milk Selection",
			"min_select": 0,
			"max_select": 1,
		},
	), http.StatusCreated), &group)

	if group.ID == uuid.Nil {
		t.Fatal("empty modifier group ID")
	}

	decode(expect(call(
		http.MethodPost,
		"/catalog/modifier-groups/"+group.ID.String()+"/options",
		owner,
		map[string]any{
			"name":        "Oat Milk",
			"price_delta": 5000,
		},
	), http.StatusCreated), &option)

	if option.ID == uuid.Nil {
		t.Fatal("empty modifier option ID")
	}

	attach := call(
		http.MethodPost,
		"/catalog/products/"+product.ID.String()+"/modifier-groups",
		owner,
		map[string]any{
			"group_id": group.ID,
		},
	)

	if attach.Code < 200 || attach.Code >= 300 {
		t.Fatalf("attach modifier group returned %d", attach.Code)
	}

	variantPath := "/inventory/recipes/variant/" +
		product.Variants[0].ID.String()

	optionPath := "/inventory/recipes/option/" + option.ID.String()

	expect(call(
		http.MethodPut,
		variantPath,
		owner,
		map[string]any{
			"items": []map[string]any{
				{"ingredient_id": milk, "quantity": -150},
			},
		},
	), http.StatusUnprocessableEntity)

	expect(call(
		http.MethodPut,
		variantPath,
		cashier,
		map[string]any{
			"items": []map[string]any{
				{"ingredient_id": coffee, "quantity": 18},
			},
		},
	), http.StatusForbidden)

	recipe := map[string]any{
		"items": []map[string]any{
			{"ingredient_id": coffee, "quantity": 18},
			{"ingredient_id": milk, "quantity": 150},
		},
	}

	expect(call(
		http.MethodPut,
		variantPath,
		owner,
		recipe,
	), http.StatusOK)

	// Modifier substitution replaces cow milk with oat milk.
	expect(call(
		http.MethodPut,
		optionPath,
		owner,
		map[string]any{
			"items": []map[string]any{
				{"ingredient_id": milk, "quantity": -150},
				{"ingredient_id": oat, "quantity": 150},
			},
		},
	), http.StatusOK)

	assertBalances(1000, 2000, 1000)

	t.Log("Cash drawer and shift fixtures")

	var drawer domain.CashDrawer

	decode(expect(call(
		http.MethodPost,
		"/pos/drawers",
		owner,
		map[string]string{"name": "Inventory Drawer"},
	), http.StatusCreated), &drawer)

	if drawer.ID == uuid.Nil {
		t.Fatal("empty cash drawer ID")
	}

	var opened struct {
		Shift domain.Shift `json:"shift"`
	}

	decode(expect(call(
		http.MethodPost,
		"/pos/shifts",
		cashier,
		map[string]any{
			"drawer_id":     drawer.ID,
			"opening_float": 0,
		},
	), http.StatusCreated), &opened)

	if opened.Shift.ID == uuid.Nil {
		t.Fatal("empty shift ID")
	}

	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(
			context.Background(),
			cleanupLimit,
		)
		defer cleanupCancel()

		res, err := request(
			cleanupCtx,
			http.MethodPost,
			fmt.Sprintf("/pos/shifts/%s/force-close", opened.Shift.ID),
			owner,
			map[string]string{"reason": "Inventory fixture cleanup"},
		)

		if err != nil {
			t.Errorf("close inventory fixture shift: %v", err)
			return
		}

		if res.Code < 200 || res.Code >= 300 {
			t.Errorf("shift cleanup returned %d", res.Code)
		}
	})

	t.Log("Payment-driven inventory deduction and COGS")

	var created struct {
		Order domain.Order `json:"order"`
	}

	decode(expect(call(
		http.MethodPost,
		"/pos/orders",
		cashier,
		map[string]any{
			"idempotency_key": "recipe-" + uuid.NewString(),
			"order_type":      "takeaway",
			"customer_name":   "Synthetic Customer",
			"items": []map[string]any{
				{
					"product_id": product.ID,
					"quantity":   1,
				},
				{
					"product_id": product.ID,
					"quantity":   1,
					"modifiers": []map[string]any{
						{
							"option_id": option.ID,
							"quantity":  1,
						},
					},
				},
			},
		},
	), http.StatusCreated), &created)

	if created.Order.ID == uuid.Nil ||
		created.Order.SubtotalAmount != 65000 {
		t.Fatal("invalid server-calculated product and modifier subtotal")
	}

	// Ingredients are consumed after payment, not order creation.
	assertBalances(1000, 2000, 1000)

	movementCount := func() int {
		t.Helper()

		var count int

		inStore(storeA.ID, func(tx *sqlx.Tx) error {
			return tx.GetContext(ctx, &count, `
				SELECT COUNT(*)
				FROM ingredient_movements
				WHERE store_id = $1
				  AND ingredient_id IN ($2, $3, $4)
			`, storeA.ID, coffee, milk, oat)
		})

		return count
	}

	beforePaymentMovements := movementCount()

	paymentPath := fmt.Sprintf(
		"/pos/orders/%s/payments",
		created.Order.ID,
	)

	paymentBody := map[string]any{
		"idempotency_key":      "payment-" + uuid.NewString(),
		"method":               "cash",
		"cash_tendered_amount": 1000000,
	}

	expect(call(
		http.MethodPost,
		paymentPath,
		cashier,
		paymentBody,
	), http.StatusOK)

	assertBalances(964, 1850, 850)

	afterPaymentMovements := movementCount()

	if afterPaymentMovements <= beforePaymentMovements {
		t.Fatal("payment did not record ingredient movements")
	}

	orderCosts := func() []int64 {
		t.Helper()

		var costs []int64

		inStore(storeA.ID, func(tx *sqlx.Tx) error {
			return tx.SelectContext(ctx, &costs, `
				SELECT cogs_amount
				FROM order_items
				WHERE store_id = $1
				  AND order_id = $2
				ORDER BY cogs_amount
			`, storeA.ID, created.Order.ID)
		})

		return costs
	}

	// Regular: 18*300 + 150*20 = Rp8.400.
	// Oat:     18*300 + 150*60 = Rp14.400.
	expectedCosts := []int64{8400, 14400}

	if costs := orderCosts(); !slices.Equal(costs, expectedCosts) {
		t.Fatalf("COGS = %v, want %v", costs, expectedCosts)
	}

	alertCount := func() int {
		t.Helper()

		var count int

		inStore(storeA.ID, func(tx *sqlx.Tx) error {
			return tx.GetContext(ctx, &count, `
				SELECT COUNT(*)
				FROM outbox_events
				WHERE store_id = $1
				  AND event_type = 'inventory.low_stock'
				  AND aggregate_id = $2
			`, storeA.ID, coffee.String())
		})

		return count
	}

	if count := alertCount(); count != 1 {
		t.Fatalf("low-stock alerts = %d, want 1", count)
	}

	// A network retry must not repeat inventory or accounting effects.
	expect(call(
		http.MethodPost,
		paymentPath,
		cashier,
		paymentBody,
	), http.StatusOK)

	assertBalances(964, 1850, 850)

	if movementCount() != afterPaymentMovements {
		t.Fatal("idempotent payment duplicated ingredient movements")
	}

	if !slices.Equal(orderCosts(), expectedCosts) {
		t.Fatal("idempotent payment changed COGS snapshots")
	}

	if alertCount() != 1 {
		t.Fatal("idempotent payment duplicated low-stock alerts")
	}

	var paidStatus string

	inStore(storeA.ID, func(tx *sqlx.Tx) error {
		return tx.GetContext(ctx, &paidStatus, `
			SELECT payment_status
			FROM orders
			WHERE store_id = $1
			  AND id = $2
		`, storeA.ID, created.Order.ID)
	})

	if paidStatus != "paid" {
		t.Fatal("cash payment did not settle the order")
	}

	low := expect(call(
		http.MethodGet,
		"/inventory/ingredients?low=true",
		owner,
		nil,
	), http.StatusOK)

	if !strings.Contains(low.Body.String(), coffee.String()) ||
		strings.Contains(low.Body.String(), milk.String()) ||
		strings.Contains(low.Body.String(), oat.String()) {
		t.Fatal("incorrect low-stock ingredient list")
	}

	t.Log("Blind stock count and validation")

	type stockSession struct {
		ID          uuid.UUID `json:"id"`
		Status      string    `json:"status"`
		ValueAmount int64     `json:"value_amount"`
		Lines       []struct {
			Expected int64 `json:"expected_quantity"`
			Delta    int64 `json:"delta"`
		} `json:"lines"`
	}

	submit := func(auth string, body map[string]any) stockSession {
		t.Helper()

		var out stockSession

		decode(expect(call(
			http.MethodPost,
			"/inventory/stock-sessions",
			auth,
			body,
		), http.StatusCreated), &out)

		if out.ID == uuid.Nil {
			t.Fatal("empty stock session ID")
		}

		return out
	}

	items := expect(call(
		http.MethodGet,
		"/inventory/stock-items",
		barista,
		nil,
	), http.StatusOK)

	if !strings.Contains(items.Body.String(), coffee.String()) {
		t.Fatal("blind count list omitted an active ingredient")
	}

	for _, field := range []string{
		`"stock_quantity"`,
		`"expected_quantity"`,
		`"opening_cost"`,
		`"average_unit_cost"`,
		`"unit_cost"`,
		`"cogs_amount"`,
	} {
		if strings.Contains(items.Body.String(), field) {
			t.Errorf("blind count exposes restricted field %s", field)
		}
	}

	if t.Failed() {
		t.FailNow()
	}

	beforeInvalid := movementCount()

	invalidSessions := []map[string]any{
		{
			"kind": "count",
			"lines": []map[string]any{
				{"ingredient_id": coffee, "quantity": 1},
				{"ingredient_id": coffee, "quantity": 2},
			},
		},
		{
			"kind": "count",
			"lines": []map[string]any{
				{"ingredient_id": coffee, "quantity": -1},
			},
		},
		{
			"kind": "waste",
			"lines": []map[string]any{
				{"ingredient_id": coffee, "quantity": 0},
			},
		},
		{
			"kind": "audit",
			"lines": []map[string]any{
				{"ingredient_id": coffee, "quantity": 1},
			},
		},
	}

	for _, body := range invalidSessions {
		expect(call(
			http.MethodPost,
			"/inventory/stock-sessions",
			barista,
			body,
		), http.StatusUnprocessableEntity)
	}

	assertBalances(964, 1850, 850)

	if movementCount() != beforeInvalid {
		t.Fatal("invalid stock sessions changed inventory")
	}

	// Four grams missing at Rp300 per gram = Rp1.200.
	small := submit(barista, map[string]any{
		"kind": "count",
		"lines": []map[string]any{
			{"ingredient_id": coffee, "quantity": 960},
		},
	})

	if small.Status != "posted" ||
		small.ValueAmount != 1200 ||
		len(small.Lines) != 1 {
		t.Fatal("small count variance did not post immediately")
	}

	if small.Lines[0].Expected != 964 ||
		small.Lines[0].Delta != -4 {
		t.Fatal("incorrect stock count variance")
	}

	assertBalances(960, 1850, 850)

	t.Log("Large waste approval and rejection")

	// Rp20.000 cow milk + Rp51.000 oat milk = Rp71.000.
	large := submit(barista, map[string]any{
		"kind": "waste",
		"note": "Spoiled ingredients",
		"lines": []map[string]any{
			{
				"ingredient_id": milk,
				"quantity":      1000,
				"reason":        "Spoiled",
			},
			{
				"ingredient_id": oat,
				"quantity":      850,
			},
		},
	})

	if large.Status != "pending" || large.ValueAmount != 71000 {
		t.Fatal("large waste did not enter owner approval queue")
	}

	assertBalances(960, 1850, 850)

	decisionPath := "/inventory/stock-sessions/" + large.ID.String()

	expect(call(
		http.MethodPost,
		decisionPath+"/approve",
		barista,
		nil,
	), http.StatusForbidden)

	expect(call(
		http.MethodPost,
		decisionPath+"/reject",
		barista,
		nil,
	), http.StatusForbidden)

	expect(call(
		http.MethodPost,
		decisionPath+"/approve",
		foreignOwner,
		nil,
	), http.StatusNotFound)

	assertBalances(960, 1850, 850)

	pending := expect(call(
		http.MethodGet,
		"/inventory/stock-sessions?status=pending",
		owner,
		nil,
	), http.StatusOK)

	if !strings.Contains(pending.Body.String(), large.ID.String()) {
		t.Fatal("pending waste session missing from owner queue")
	}

	expect(call(
		http.MethodPost,
		decisionPath+"/approve",
		owner,
		map[string]string{"note": "Approved fixture waste"},
	), http.StatusOK)

	assertBalances(960, 850, 0)

	afterApprovalMovements := movementCount()

	for _, action := range []string{"approve", "reject"} {
		expect(call(
			http.MethodPost,
			decisionPath+"/"+action,
			owner,
			nil,
		), http.StatusConflict)
	}

	if movementCount() != afterApprovalMovements {
		t.Fatal("repeated approval duplicated ingredient movements")
	}

	assertBalances(960, 850, 0)

	rejected := submit(barista, map[string]any{
		"kind": "waste",
		"lines": []map[string]any{
			{"ingredient_id": coffee, "quantity": 200},
		},
	})

	if rejected.Status != "pending" ||
		rejected.ValueAmount != 60000 {
		t.Fatal("large coffee waste did not require approval")
	}

	rejectedPath := "/inventory/stock-sessions/" + rejected.ID.String()

	beforeRejection := movementCount()

	expect(call(
		http.MethodPost,
		rejectedPath+"/reject",
		owner,
		map[string]string{"note": "Recount required"},
	), http.StatusOK)

	assertBalances(960, 850, 0)

	if movementCount() != beforeRejection {
		t.Fatal("rejected waste generated inventory movements")
	}

	expect(call(
		http.MethodPost,
		rejectedPath+"/approve",
		owner,
		nil,
	), http.StatusConflict)

	expect(call(
		http.MethodPost,
		rejectedPath+"/reject",
		owner,
		nil,
	), http.StatusConflict)

	// Owner-submitted counts do not require a separate approval.
	ownerCount := submit(owner, map[string]any{
		"kind": "count",
		"lines": []map[string]any{
			{"ingredient_id": coffee, "quantity": 500},
		},
	})

	if ownerCount.Status != "posted" ||
		ownerCount.ValueAmount != 138000 {
		t.Fatal("owner stock count did not post correctly")
	}

	assertBalances(500, 850, 0)

	var movements int

	var audit struct {
		Submitted int `db:"submitted"`
		Approved  int `db:"approved"`
		Rejected  int `db:"rejected"`
	}

	inStore(storeA.ID, func(tx *sqlx.Tx) error {
		if err := tx.GetContext(ctx, &movements, `
			SELECT COUNT(*)
			FROM ingredient_movements
			WHERE store_id = $1
			  AND ingredient_id IN ($2, $3, $4)
			  AND kind IN ('count', 'waste')
		`, storeA.ID, coffee, milk, oat); err != nil {
			return err
		}

		return tx.GetContext(ctx, &audit, `
			SELECT
				COUNT(*) FILTER (
					WHERE action = 'STOCK_SESSION_SUBMITTED'
				) AS submitted,
				COUNT(*) FILTER (
					WHERE action = 'STOCK_SESSION_APPROVED'
				) AS approved,
				COUNT(*) FILTER (
					WHERE action = 'STOCK_SESSION_REJECTED'
				) AS rejected
			FROM audit_logs
			WHERE store_id = $1
			  AND reference_id IN ($2, $3)
		`, storeA.ID, large.ID.String(), rejected.ID.String())
	})

	if movements != 4 {
		t.Fatalf("count/waste movements = %d, want 4", movements)
	}

	if audit.Submitted != 2 ||
		audit.Approved != 1 ||
		audit.Rejected != 1 {
		t.Fatalf("unexpected stock session audit counts: %+v", audit)
	}

	t.Log("Historical COGS and financial report")

	// Subsequent inventory counts and waste must not rewrite
	// historical transaction costs.
	if !slices.Equal(orderCosts(), expectedCosts) {
		t.Fatal("subsequent inventory adjustments changed historical COGS")
	}

	expect(call(
		http.MethodGet,
		"/reports/gross-profit",
		cashier,
		nil,
	), http.StatusForbidden)

	expect(call(
		http.MethodGet,
		"/reports/gross-profit",
		barista,
		nil,
	), http.StatusForbidden)

	type profitRow struct {
		Key         string `json:"key"`
		Quantity    int64  `json:"quantity"`
		Revenue     int64  `json:"revenue"`
		COGS        int64  `json:"cogs"`
		GrossProfit int64  `json:"gross_profit"`
		MarginBPS   int64  `json:"margin_bps"`
		NoCOGS      int64  `json:"lines_without_cogs"`
	}

	var report struct {
		Rows []profitRow `json:"rows"`
	}

	decode(expect(call(
		http.MethodGet,
		"/reports/gross-profit",
		owner,
		nil,
	), http.StatusOK), &report)

	expectedKey := productName + " (Reguler)"
	found := false

	for _, row := range report.Rows {
		if row.Key != expectedKey {
			continue
		}

		if found {
			t.Fatal("gross-profit report contains duplicate product rows")
		}

		found = true

		// Revenue:      Rp65.000
		// COGS:         Rp22.800
		// Gross profit: Rp42.200
		// Margin:       64.92% / 6492 BPS
		if row.Quantity != 2 ||
			row.Revenue != 65000 ||
			row.COGS != 22800 ||
			row.GrossProfit != 42200 ||
			row.MarginBPS != 6492 ||
			row.NoCOGS != 0 {
			t.Fatalf("incorrect gross-profit row: %+v", row)
		}

		if row.GrossProfit != row.Revenue-row.COGS {
			t.Fatal("gross-profit arithmetic is inconsistent")
		}
	}

	if !found {
		t.Fatal("gross-profit report omitted the fixture product")
	}

	var foreignReport struct {
		Rows []profitRow `json:"rows"`
	}

	decode(expect(call(
		http.MethodGet,
		"/reports/gross-profit",
		foreignOwner,
		nil,
	), http.StatusOK), &foreignReport)

	for _, row := range foreignReport.Rows {
		if row.Key == expectedKey {
			t.Fatal("financial report exposes another tenant's sales")
		}
	}

	csvResponse := expect(call(
		http.MethodGet,
		"/reports/gross-profit?format=csv",
		owner,
		nil,
	), http.StatusOK)

	records, err := csv.NewReader(
		bytes.NewReader(csvResponse.Body.Bytes()),
	).ReadAll()
	if err != nil {
		t.Fatalf("invalid gross-profit CSV: %v", err)
	}

	if len(records) < 2 {
		t.Fatal("gross-profit CSV contains no report rows")
	}

	if !slices.Contains(records[0], "laba_kotor") {
		t.Fatal("gross-profit CSV is missing laba_kotor header")
	}
}
