package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime"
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
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/database"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/rbac"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/repository/postgres"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/service"
)

// TestInvoicesIntegration verifies X18 business customers, account charges,
// invoice issuance, instalments, concurrent payment protection, PDF export,
// tenant isolation, and audit logging.
//
// This suite requires a disposable PostgreSQL integration database.
func TestInvoicesIntegration(t *testing.T) {
	const (
		testPIN      = "482913"
		testSecret   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		productPrice = 30000
		paymentTerms = 30
		testTimeout  = 2 * time.Minute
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

		slug := "invoice-" + label + "-" + suffix
		email := "owner." + slug + "@example.test"

		storeID, ownerID, err := service.BootstrapStore(
			ctx,
			migratorDB,
			service.BootstrapStoreInput{
				Slug:       slug,
				StoreName:  "Invoice Fixture " + label,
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

	cashierEmail := "cashier." + suffix + "@example.test"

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
			'Synthetic Cashier',
			'cashier',
			pin_hash,
			TRUE,
			NOW()
		FROM users
		WHERE store_id = $1
		  AND id = $2
	`, storeA.ID, storeA.OwnerID, cashierEmail)
	if err != nil {
		t.Fatalf("create cashier fixture: %v", err)
	}

	affected, err := result.RowsAffected()
	if err != nil || affected != 1 {
		t.Fatal("expected exactly one cashier fixture")
	}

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

	pos.SetOperational(
		service.NewOperationalService(
			db,
			orderRepo,
			paymentRepo,
			nil,
			nil,
			nil,
		),
	)

	ch := handler.NewCatalogHandler(service.NewCatalogService(db))
	sh := handler.NewShiftHandler(service.NewShiftService(db))
	ih := handler.NewInvoiceHandler(service.NewInvoiceService(db))

	router := gin.New()

	router.POST("/login", ah.Login)

	router.POST(
		"/pos/drawers",
		ah.RequirePermission(rbac.CashDrawerManage),
		sh.CreateDrawer,
	)

	router.POST("/pos/shifts", ah.RequireStaff(), sh.OpenShift)
	router.POST("/pos/shifts/:id/force-close", ah.RequireStaff(), sh.ForceCloseShift)

	router.POST(
		"/pos/orders",
		ah.RequirePermission(rbac.OrderPOSCreate),
		pos.CreateOrder,
	)

	router.POST(
		"/pos/orders/:id/payments",
		ah.RequireStaff(),
		pos.InitiatePayment,
	)

	router.POST(
		"/pos/orders/:id/payments/:payment_id/refund",
		ah.RequirePermission(rbac.PaymentRefund),
		pos.RefundPayment,
	)

	router.GET(
		"/pos/business-customers",
		ah.RequirePermission(rbac.PaymentTenderDirect),
		ih.ListChargeableCustomers,
	)

	router.POST(
		"/catalog/products",
		ah.RequirePermission(rbac.CatalogManage),
		ch.CreateProduct,
	)

	invoices := router.Group(
		"/invoices",
		ah.RequirePermission(rbac.InvoiceManage),
	)

	invoices.GET("/customers", ih.ListBusinessCustomers)
	invoices.POST("/customers", ih.CreateBusinessCustomer)
	invoices.PATCH("/customers/:id", ih.UpdateBusinessCustomer)
	invoices.GET("/uninvoiced-orders", ih.ListUninvoicedOrders)
	invoices.GET("", ih.ListInvoices)
	invoices.POST("", ih.CreateInvoice)
	invoices.GET("/:id", ih.GetInvoice)
	invoices.GET("/:id/pdf", ih.InvoicePDF)
	invoices.POST("/:id/payments", ih.PayInvoice)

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

	expectClientError := func(res *httptest.ResponseRecorder) {
		t.Helper()

		if res.Code < 400 || res.Code >= 500 {
			t.Fatalf("expected client error, got %d", res.Code)
		}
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

	inStore := func(storeID uuid.UUID, fn func(*sqlx.Tx) error) {
		t.Helper()

		if err := database.WithTenantTx(ctx, db, storeID, fn); err != nil {
			t.Fatalf("tenant transaction: %v", err)
		}
	}

	owner := login(storeA, storeA.Email)
	cashier := login(storeA, cashierEmail)
	foreignOwner := login(storeB, storeB.Email)

	type identifier struct {
		ID uuid.UUID `json:"id"`
	}

	var product identifier

	decode(expect(call(
		http.MethodPost,
		"/catalog/products",
		owner,
		map[string]any{
			"name":         "Fixture Catering",
			"product_type": "prepared",
			"prep_station": "bar",
			"variants": []map[string]any{
				{
					"name":       "Reguler",
					"price":      productPrice,
					"is_default": true,
				},
			},
		},
	), http.StatusCreated), &product)

	if product.ID == uuid.Nil {
		t.Fatal("empty product ID")
	}

	t.Log("Business customer authorization and tenant isolation")

	expect(call(
		http.MethodGet,
		"/invoices/customers",
		"",
		nil,
	), http.StatusUnauthorized)

	expect(call(
		http.MethodGet,
		"/invoices/customers",
		cashier,
		nil,
	), http.StatusForbidden)

	expect(call(
		http.MethodPost,
		"/invoices/customers",
		cashier,
		map[string]string{"name": "Unauthorized Customer"},
	), http.StatusForbidden)

	const (
		customerEmail = "billing@example.test"
		customerPhone = "081234567890"
		customerTaxID = "01.234"
	)

	createCustomer := func(
		auth, name string,
		terms int,
	) uuid.UUID {
		t.Helper()

		var customer identifier

		decode(expect(call(
			http.MethodPost,
			"/invoices/customers",
			auth,
			map[string]any{
				"name":               name,
				"tax_id":             customerTaxID,
				"email":              customerEmail,
				"phone":              customerPhone,
				"payment_terms_days": terms,
			},
		), http.StatusCreated), &customer)

		if customer.ID == uuid.Nil {
			t.Fatal("empty business customer ID")
		}

		return customer.ID
	}

	acme := createCustomer(owner, "Fixture Acme", paymentTerms)
	other := createCustomer(owner, "Fixture Other", 7)
	foreignCustomer := createCustomer(foreignOwner, "Fixture Acme", 30)

	expect(call(
		http.MethodPost,
		"/invoices/customers",
		owner,
		map[string]string{"name": "Fixture Acme"},
	), http.StatusConflict)

	expect(call(
		http.MethodPost,
		"/invoices/customers",
		owner,
		map[string]string{
			"name":  "Invalid Customer",
			"email": "invalid-email",
		},
	), http.StatusUnprocessableEntity)

	expect(call(
		http.MethodPatch,
		"/invoices/customers/"+acme.String(),
		foreignOwner,
		map[string]int{"payment_terms_days": 90},
	), http.StatusNotFound)

	picker := expect(call(
		http.MethodGet,
		"/pos/business-customers",
		cashier,
		nil,
	), http.StatusOK)

	if !strings.Contains(picker.Body.String(), acme.String()) ||
		!strings.Contains(picker.Body.String(), other.String()) ||
		strings.Contains(picker.Body.String(), foreignCustomer.String()) {
		t.Fatal("invalid business customer picker projection")
	}

	for _, privateValue := range []string{
		customerEmail,
		customerPhone,
		customerTaxID,
	} {
		if strings.Contains(picker.Body.String(), privateValue) {
			t.Fatal("POS customer picker exposes private contact data")
		}
	}

	foreignCustomers := expect(call(
		http.MethodGet,
		"/invoices/customers",
		foreignOwner,
		nil,
	), http.StatusOK)

	if strings.Contains(foreignCustomers.Body.String(), acme.String()) {
		t.Fatal("business customer listing violates tenant isolation")
	}

	t.Log("Cash drawer and shift fixture")

	var drawer domain.CashDrawer

	decode(expect(call(
		http.MethodPost,
		"/pos/drawers",
		owner,
		map[string]string{"name": "Invoice Drawer"},
	), http.StatusCreated), &drawer)

	if drawer.ID == uuid.Nil {
		t.Fatal("empty drawer ID")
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
			10*time.Second,
		)
		defer cleanupCancel()

		res, err := request(
			cleanupCtx,
			http.MethodPost,
			fmt.Sprintf("/pos/shifts/%s/force-close", opened.Shift.ID),
			owner,
			map[string]string{"reason": "Invoice fixture cleanup"},
		)

		if err != nil {
			t.Errorf("close fixture shift: %v", err)
			return
		}

		if res.Code < 200 || res.Code >= 300 {
			t.Errorf("shift cleanup returned %d", res.Code)
		}
	})

	newOrder := func() domain.Order {
		t.Helper()

		var out struct {
			Order domain.Order `json:"order"`
		}

		decode(expect(call(
			http.MethodPost,
			"/pos/orders",
			cashier,
			map[string]any{
				"idempotency_key": "invoice-" + uuid.NewString(),
				"order_type":      "takeaway",
				"customer_name":   "Synthetic Business Customer",
				"items": []map[string]any{
					{
						"product_id": product.ID,
						"quantity":   1,
					},
				},
			},
		), http.StatusCreated), &out)

		if out.Order.ID == uuid.Nil ||
			out.Order.SubtotalAmount != productPrice {
			t.Fatal("invalid invoice order fixture")
		}

		return out.Order
	}

	first := newOrder()
	second := newOrder()

	paymentPath := func(orderID uuid.UUID) string {
		return "/pos/orders/" + orderID.String() + "/payments"
	}

	chargeBody := func(customerID uuid.UUID, key string) map[string]any {
		return map[string]any{
			"idempotency_key":      key,
			"method":               "invoice",
			"business_customer_id": customerID,
		}
	}

	t.Log("Account charging and payment idempotency")

	expectClientError(call(
		http.MethodPost,
		paymentPath(first.ID),
		cashier,
		map[string]string{
			"idempotency_key": "missing-customer",
			"method":          "invoice",
		},
	))

	expectClientError(call(
		http.MethodPost,
		paymentPath(first.ID),
		cashier,
		chargeBody(uuid.New(), "unknown-customer"),
	))

	expectClientError(call(
		http.MethodPost,
		paymentPath(first.ID),
		cashier,
		chargeBody(foreignCustomer, "foreign-customer"),
	))

	firstCharge := chargeBody(acme, "charge-first-"+suffix)

	type chargeResponse struct {
		Payment struct {
			ID uuid.UUID `json:"id"`
		} `json:"payment"`
	}

	var firstPayment chargeResponse

	decode(expect(call(
		http.MethodPost,
		paymentPath(first.ID),
		cashier,
		firstCharge,
	), http.StatusOK), &firstPayment)

	if firstPayment.Payment.ID == uuid.Nil {
		t.Fatal("empty account payment ID")
	}

	var replay chargeResponse

	decode(expect(call(
		http.MethodPost,
		paymentPath(first.ID),
		cashier,
		firstCharge,
	), http.StatusOK), &replay)

	if replay.Payment.ID != firstPayment.Payment.ID {
		t.Fatal("idempotent charge created a different payment")
	}

	expect(call(
		http.MethodPost,
		paymentPath(second.ID),
		cashier,
		chargeBody(acme, "charge-second-"+suffix),
	), http.StatusOK)

	assertChargedOrder := func(orderID uuid.UUID) {
		t.Helper()

		var state struct {
			Status    string `db:"payment_status"`
			Payments  int    `db:"payments"`
			CashMoves int    `db:"cash_moves"`
		}

		inStore(storeA.ID, func(tx *sqlx.Tx) error {
			return tx.GetContext(ctx, &state, `
				SELECT
					o.payment_status,
					(
						SELECT COUNT(*)
						FROM payments p
						WHERE p.store_id = o.store_id
						  AND p.order_id = o.id
					) AS payments,
					(
						SELECT COUNT(*)
						FROM cash_movements c
						WHERE c.store_id = o.store_id
						  AND c.order_id = o.id
					) AS cash_moves
				FROM orders o
				WHERE o.store_id = $1
				  AND o.id = $2
			`, storeA.ID, orderID)
		})

		if state.Status != "paid" ||
			state.Payments != 1 ||
			state.CashMoves != 0 {
			t.Fatalf("invalid account charge state: %+v", state)
		}
	}

	assertChargedOrder(first.ID)
	assertChargedOrder(second.ID)

	uninvoicedPath := "/invoices/uninvoiced-orders?business_customer_id=" +
		acme.String()

	pending := expect(call(
		http.MethodGet,
		uninvoicedPath,
		owner,
		nil,
	), http.StatusOK)

	if !strings.Contains(pending.Body.String(), first.ID.String()) ||
		!strings.Contains(pending.Body.String(), second.ID.String()) {
		t.Fatal("charged orders missing from uninvoiced queue")
	}

	t.Log("Invoice issuance and concurrent duplicate protection")

	type invoice struct {
		ID        uuid.UUID `json:"id"`
		Total     int64     `json:"total_amount"`
		Paid      int64     `json:"paid_amount"`
		Remaining int64     `json:"remaining"`
		DueDate   string    `json:"due_date"`
		Overdue   bool      `json:"overdue"`
		IssuedAt  time.Time `json:"issued_at"`
		Orders    []struct {
			ID uuid.UUID `json:"id"`
		} `json:"orders"`
	}

	expect(call(
		http.MethodPost,
		"/invoices",
		owner,
		map[string]any{
			"business_customer_id": other,
			"order_ids":            []uuid.UUID{first.ID},
		},
	), http.StatusUnprocessableEntity)

	// Execute identical requests simultaneously without calling
	// testing.T.Fatal from worker goroutines.
	concurrentRequests := func(
		method, path, auth string,
		body any,
	) []*httptest.ResponseRecorder {
		t.Helper()

		type outcome struct {
			response *httptest.ResponseRecorder
			err      error
		}

		const attempts = 2

		start := make(chan struct{})
		results := make(chan outcome, attempts)

		var wg sync.WaitGroup

		for range attempts {
			wg.Add(1)

			go func() {
				defer wg.Done()

				<-start

				res, err := request(ctx, method, path, auth, body)

				results <- outcome{
					response: res,
					err:      err,
				}
			}()
		}

		close(start)
		wg.Wait()
		close(results)

		responses := make(
			[]*httptest.ResponseRecorder,
			0,
			attempts,
		)

		for result := range results {
			if result.err != nil {
				t.Fatalf("concurrent request failed: %v", result.err)
			}

			if result.response == nil {
				t.Fatal("concurrent request returned nil response")
			}

			responses = append(responses, result.response)
		}

		return responses
	}

	invoiceBody := map[string]any{
		"business_customer_id": acme,
		"order_ids":            []uuid.UUID{first.ID, second.ID},
		"note":                 "Synthetic catering invoice",
	}

	var bill invoice

	issued := 0
	rejected := 0

	for _, res := range concurrentRequests(
		http.MethodPost,
		"/invoices",
		owner,
		invoiceBody,
	) {
		switch res.Code {
		case http.StatusCreated:
			issued++
			decode(res, &bill)

		case http.StatusConflict,
			http.StatusUnprocessableEntity:
			rejected++

		default:
			t.Errorf("unexpected invoice issuance status: %d", res.Code)
		}
	}

	if issued != 1 || rejected != 1 || bill.ID == uuid.Nil {
		t.Fatal("concurrent issuance did not enforce unique order billing")
	}

	if bill.Total != first.TotalAmount+second.TotalAmount ||
		bill.Paid != 0 ||
		bill.Remaining != bill.Total ||
		len(bill.Orders) != 2 ||
		bill.Overdue ||
		bill.IssuedAt.IsZero() {
		t.Fatal("invalid newly issued invoice")
	}

	orderIDs := make(map[uuid.UUID]struct{})

	for _, row := range bill.Orders {
		orderIDs[row.ID] = struct{}{}
	}

	if _, exists := orderIDs[first.ID]; !exists {
		t.Fatal("invoice omitted first order")
	}

	if _, exists := orderIDs[second.ID]; !exists {
		t.Fatal("invoice omitted second order")
	}

	// Calculate due dates using calendar days in the store timezone,
	// rather than truncating UTC timestamps into 24-hour intervals.
	var timezone string

	inStore(storeA.ID, func(tx *sqlx.Tx) error {
		return tx.GetContext(ctx, &timezone, `
			SELECT timezone
			FROM stores
			WHERE id = $1
		`, storeA.ID)
	})

	location, err := time.LoadLocation(timezone)
	if err != nil {
		t.Fatalf("invalid store timezone: %v", err)
	}

	expectedDue := bill.IssuedAt.
		In(location).
		AddDate(0, 0, paymentTerms).
		Format(time.DateOnly)

	if _, err := time.Parse(time.DateOnly, bill.DueDate); err != nil {
		t.Fatalf("invalid invoice due date: %v", err)
	}

	if bill.DueDate != expectedDue {
		t.Fatalf("due date = %s, want %s", bill.DueDate, expectedDue)
	}

	expect(call(
		http.MethodPost,
		"/invoices",
		owner,
		invoiceBody,
	), http.StatusUnprocessableEntity)

	billedQueue := expect(call(
		http.MethodGet,
		uninvoicedPath,
		owner,
		nil,
	), http.StatusOK)

	if strings.Contains(billedQueue.Body.String(), first.ID.String()) ||
		strings.Contains(billedQueue.Body.String(), second.ID.String()) {
		t.Fatal("issued orders remain eligible for invoicing")
	}

	path := "/invoices/" + bill.ID.String()

	loadInvoice := func() invoice {
		t.Helper()

		var current invoice

		decode(expect(call(
			http.MethodGet,
			path,
			owner,
			nil,
		), http.StatusOK), &current)

		if current.ID != bill.ID || current.Total != bill.Total {
			t.Fatal("invoice identity or original amount changed")
		}

		if current.Paid < 0 ||
			current.Remaining < 0 ||
			current.Paid+current.Remaining != current.Total {
			t.Fatal("invoice balance invariant violated")
		}

		return current
	}

	t.Log("Invoice authorization and IDOR protection")

	for _, endpoint := range []string{
		path,
		path + "/pdf",
	} {
		expect(call(
			http.MethodGet,
			endpoint,
			cashier,
			nil,
		), http.StatusForbidden)

		expect(call(
			http.MethodGet,
			endpoint,
			foreignOwner,
			nil,
		), http.StatusNotFound)
	}

	expect(call(
		http.MethodPost,
		path+"/payments",
		cashier,
		map[string]any{
			"amount": 1000,
			"method": "transfer",
		},
	), http.StatusForbidden)

	expect(call(
		http.MethodPost,
		path+"/payments",
		foreignOwner,
		map[string]any{
			"amount": 1000,
			"method": "transfer",
		},
	), http.StatusNotFound)

	foreignInvoices := expect(call(
		http.MethodGet,
		"/invoices",
		foreignOwner,
		nil,
	), http.StatusOK)

	if strings.Contains(foreignInvoices.Body.String(), bill.ID.String()) {
		t.Fatal("invoice listing exposes foreign tenant records")
	}

	current := loadInvoice()

	if current.Paid != 0 || current.Remaining != bill.Total {
		t.Fatal("unauthorized invoice payment changed its balance")
	}

	t.Log("Account charge refund guard")

	expect(call(
		http.MethodPost,
		fmt.Sprintf(
			"/pos/orders/%s/payments/%s/refund",
			first.ID,
			firstPayment.Payment.ID,
		),
		cashier,
		map[string]any{
			"reason":        "Synthetic refund attempt",
			"pin":           testPIN,
			"restore_stock": true,
		},
	), http.StatusConflict)

	assertChargedOrder(first.ID)

	current = loadInvoice()

	if current.Paid != 0 || current.Remaining != bill.Total {
		t.Fatal("rejected refund modified invoice balance")
	}

	t.Log("Invoice payment validation and instalments")

	for _, amount := range []int64{
		-1,
		0,
		bill.Total + 1,
	} {
		expectClientError(call(
			http.MethodPost,
			path+"/payments",
			owner,
			map[string]any{
				"amount": amount,
				"method": "transfer",
			},
		))
	}

	expect(call(
		http.MethodPost,
		path+"/payments",
		owner,
		map[string]any{
			"amount": 1000,
			"method": "cek",
		},
	), http.StatusUnprocessableEntity)

	current = loadInvoice()

	if current.Paid != 0 || current.Remaining != bill.Total {
		t.Fatal("invalid instalments modified the invoice")
	}

	const instalmentAmount int64 = 10000

	var partial invoice

	decode(expect(call(
		http.MethodPost,
		path+"/payments",
		owner,
		map[string]any{
			"amount":    instalmentAmount,
			"method":    "transfer",
			"reference": "TRF-" + suffix,
		},
	), http.StatusCreated), &partial)

	if partial.Paid != instalmentAmount ||
		partial.Remaining != bill.Total-instalmentAmount {
		t.Fatal("incorrect partial invoice payment")
	}

	current = loadInvoice()

	if current.Paid != partial.Paid ||
		current.Remaining != partial.Remaining {
		t.Fatal("partial payment was not persisted")
	}

	open := expect(call(
		http.MethodGet,
		"/invoices?status=open",
		owner,
		nil,
	), http.StatusOK)

	if !strings.Contains(open.Body.String(), bill.ID.String()) {
		t.Fatal("partially paid invoice missing from open list")
	}

	t.Log("Concurrent final payment and overpayment prevention")

	finalPayment := map[string]any{
		"amount":    partial.Remaining,
		"method":    "qris",
		"reference": "QRIS-" + suffix,
	}

	acceptedPayments := 0
	rejectedPayments := 0

	for _, res := range concurrentRequests(
		http.MethodPost,
		path+"/payments",
		owner,
		finalPayment,
	) {
		switch res.Code {
		case http.StatusCreated:
			acceptedPayments++

		case http.StatusConflict,
			http.StatusUnprocessableEntity:
			rejectedPayments++

		default:
			t.Errorf("unexpected final payment status: %d", res.Code)
		}
	}

	if acceptedPayments != 1 || rejectedPayments != 1 {
		t.Fatal("concurrent final payment violated invoice balance")
	}

	paid := loadInvoice()

	if paid.Paid != bill.Total || paid.Remaining != 0 {
		t.Fatal("invoice was not fully settled")
	}

	expectClientError(call(
		http.MethodPost,
		path+"/payments",
		owner,
		map[string]any{
			"amount": 1,
			"method": "transfer",
		},
	))

	afterExtraPayment := loadInvoice()

	if afterExtraPayment.Paid != bill.Total ||
		afterExtraPayment.Remaining != 0 {
		t.Fatal("payment against settled invoice changed balance")
	}

	open = expect(call(
		http.MethodGet,
		"/invoices?status=open",
		owner,
		nil,
	), http.StatusOK)

	if strings.Contains(open.Body.String(), bill.ID.String()) {
		t.Fatal("settled invoice remains in open list")
	}

	paidList := expect(call(
		http.MethodGet,
		"/invoices?status=paid",
		owner,
		nil,
	), http.StatusOK)

	if !strings.Contains(paidList.Body.String(), bill.ID.String()) {
		t.Fatal("settled invoice missing from paid list")
	}

	// The selected payment methods are non-cash accounting records.
	// They must not add physical cash movements to the original orders.
	assertChargedOrder(first.ID)
	assertChargedOrder(second.ID)

	t.Log("PDF output and audit integrity")

	pdf := expect(call(
		http.MethodGet,
		path+"/pdf",
		owner,
		nil,
	), http.StatusOK)

	contentType, _, err := mime.ParseMediaType(
		pdf.Header().Get("Content-Type"),
	)
	if err != nil || contentType != "application/pdf" {
		t.Fatal("invalid invoice PDF content type")
	}

	if !bytes.HasPrefix(pdf.Body.Bytes(), []byte("%PDF-")) {
		t.Fatal("invoice PDF has an invalid file signature")
	}

	var audit struct {
		Issued   int `db:"issued_count"`
		Payments int `db:"payment_count"`
	}

	inStore(storeA.ID, func(tx *sqlx.Tx) error {
		return tx.GetContext(ctx, &audit, `
			SELECT
				COUNT(*) FILTER (
					WHERE action = 'INVOICE_ISSUED'
				) AS issued_count,
				COUNT(*) FILTER (
					WHERE action = 'INVOICE_PAYMENT_RECORDED'
				) AS payment_count
			FROM audit_logs
			WHERE store_id = $1
			  AND reference_id = $2
		`, storeA.ID, bill.ID.String())
	})

	if audit.Issued != 1 || audit.Payments != 2 {
		t.Fatalf(
			"unexpected invoice audits: issued=%d payments=%d",
			audit.Issued,
			audit.Payments,
		)
	}
}
