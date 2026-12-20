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
	_ "time/tzdata"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/config"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/handler"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/database"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/rbac"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/repository/postgres"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/service"
)

// TestPayablesIntegration verifies supplier payment terms,
// installment payments, overpayment protection, concurrent settlement,
// outlet cash integrity, audit attribution, RBAC, tenant isolation,
// and immediately paid direct purchases.
//
// Run against a disposable, fully migrated integration database.
func TestPayablesIntegration(t *testing.T) {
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
		pin         = "482913"
		paymentDays = 14
	)

	suffix := uuid.NewString()[:8]
	slug := "payables-" + suffix
	foreignSlug := "foreign-ap-" + suffix

	email := func(name string) string {
		return name + ".ap." + suffix + "@example.test"
	}

	storeID, ownerID, err := service.BootstrapStore(
		ctx,
		migratorDB,
		service.BootstrapStoreInput{
			Slug:       slug,
			StoreName:  "Payables Integration Cafe",
			OwnerName:  "Test Owner",
			OwnerEmail: email("owner"),
			PIN:        pin,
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
			StoreName:  "Foreign Payables Store",
			OwnerName:  "Foreign Owner",
			OwnerEmail: email("foreign-owner"),
			PIN:        pin,
		},
	)
	if err != nil {
		t.Fatalf("bootstrap foreign store: %v", err)
	}

	if storeID == foreignStoreID {
		t.Fatal("tenant fixtures must have distinct IDs")
	}

	inStore := func(fn func(tx *sqlx.Tx) error) {
		t.Helper()

		if err := database.WithTenantTx(ctx, db, storeID, fn); err != nil {
			t.Fatalf("tenant transaction: %v", err)
		}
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
			SELECT
				store_id,
				$3,
				'Test Cashier',
				'cashier',
				pin_hash,
				true,
				NOW()
			FROM users
			WHERE store_id = $1 AND id = $2`,
			storeID,
			ownerID,
			email("cashier"),
		)

		return err
	})

	var timezone string

	if err := migratorDB.GetContext(ctx, &timezone, `
		SELECT timezone
		FROM stores
		WHERE id = $1`,
		storeID,
	); err != nil {
		t.Fatalf("read store timezone: %v", err)
	}

	location, err := time.LoadLocation(timezone)
	if err != nil {
		t.Fatalf("load store timezone: %v", err)
	}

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

	ih := handler.NewInventoryHandler(
		service.NewInventoryService(db),
	)

	oh := handler.NewOutletCashHandler(
		service.NewOutletCashService(db),
	)

	r := gin.New()

	r.POST("/login", ah.Login)

	inv := r.Group(
		"/inventory",
		ah.RequirePermission(rbac.InventoryManage),
	)

	inv.POST("/ingredients", ih.CreateIngredient)
	inv.POST("/suppliers", ih.CreateSupplier)
	inv.POST("/purchase-orders", ih.CreatePurchaseOrder)

	inv.POST(
		"/purchase-orders/:id/send",
		ih.TransitionPurchaseOrder("send"),
	)

	inv.POST(
		"/purchase-orders/:id/receipts",
		ih.ReceivePurchaseOrder,
	)

	inv.POST("/purchases", ih.DirectPurchase)
	inv.GET("/payables", ih.ListPayables)
	inv.POST("/payables/:id/payments", ih.PayPayable)

	r.POST(
		"/pos/outlet-cash/movements",
		ah.RequirePermission(rbac.CashMovementCreate),
		oh.Record,
	)

	// HTTP helpers.

	call := func(
		method, path, authz string,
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
			ctx,
			method,
			path,
			&buf,
		)

		req.Header.Set("Content-Type", "application/json")

		if authz != "" {
			req.Header.Set("Authorization", authz)
		}

		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		return rec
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

	login := func(storeSlug, name string) string {
		t.Helper()

		res := call(
			http.MethodPost,
			"/login",
			"",
			map[string]string{
				"store_slug": storeSlug,
				"email":      email(name),
				"pin":        pin,
			},
		)
		requireStatus(res, http.StatusOK)

		var session struct {
			AccessToken string `json:"access_token"`
		}
		decode(res, &session)

		if session.AccessToken == "" {
			t.Fatal("login returned an empty access token")
		}

		return "Bearer " + session.AccessToken
	}

	owner := login(slug, "owner")
	cashier := login(slug, "cashier")
	foreignOwner := login(foreignSlug, "foreign-owner")

	created := func(
		res *httptest.ResponseRecorder,
		name string,
	) uuid.UUID {
		t.Helper()

		requireStatus(res, http.StatusCreated)

		var body struct {
			ID uuid.UUID `json:"id"`
		}
		decode(res, &body)

		if body.ID == uuid.Nil {
			t.Fatalf("%s returned an empty ID", name)
		}

		return body.ID
	}

	type payable struct {
		ID         uuid.UUID `json:"id"`
		Receipt    uuid.UUID `json:"goods_receipt_id"`
		Amount     int64     `json:"amount"`
		PaidAmount int64     `json:"paid_amount"`
		Remaining  int64     `json:"remaining"`
		DueDate    string    `json:"due_date"`
		Overdue    bool      `json:"overdue"`
	}

	listPayables := func(token, query string) []payable {
		t.Helper()

		path := "/inventory/payables"

		if query != "" {
			path += "?" + query
		}

		res := call(http.MethodGet, path, token, nil)
		requireStatus(res, http.StatusOK)

		var body struct {
			Payables []payable `json:"payables"`
		}
		decode(res, &body)

		return body.Payables
	}

	payableOf := func(receipt uuid.UUID) payable {
		t.Helper()

		var matches []payable

		for _, item := range listPayables(owner, "") {
			if item.Receipt == receipt {
				matches = append(matches, item)
			}
		}

		if len(matches) != 1 || matches[0].ID == uuid.Nil {
			t.Fatalf(
				"receipt payable count=%d, want=1",
				len(matches),
			)
		}

		return matches[0]
	}

	requirePayable := func(
		receipt uuid.UUID,
		amount, paid, remaining int64,
	) {
		t.Helper()

		p := payableOf(receipt)

		if p.Amount != amount ||
			p.PaidAmount != paid ||
			p.Remaining != remaining ||
			p.PaidAmount+p.Remaining != p.Amount {
			t.Fatalf("invalid payable state: %+v", p)
		}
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

	paymentTotals := func(payableID uuid.UUID) (count int, total int64) {
		t.Helper()

		inStore(func(tx *sqlx.Tx) error {
			return tx.QueryRowxContext(ctx, `
				SELECT COUNT(*), COALESCE(SUM(amount), 0)
				FROM payable_payments
				WHERE store_id = $1 AND payable_id = $2`,
				storeID,
				payableID,
			).Scan(&count, &total)
		})

		return
	}

	requirePayments := func(
		payableID uuid.UUID,
		wantCount int,
		wantTotal int64,
	) {
		t.Helper()

		count, total := paymentTotals(payableID)

		if count != wantCount || total != wantTotal {
			t.Fatalf(
				"payments=%d total=%d, want=%d/%d",
				count,
				total,
				wantCount,
				wantTotal,
			)
		}
	}

	// 1. Ingredient, supplier, purchase order and goods receipt.

	milk := created(
		call(
			http.MethodPost,
			"/inventory/ingredients",
			owner,
			map[string]any{
				"name": "Susu AP " + suffix,
				"unit": "ml",
			},
		),
		"ingredient",
	)

	supplier := created(
		call(
			http.MethodPost,
			"/inventory/suppliers",
			owner,
			map[string]any{
				"name":         "Dairy AP " + suffix,
				"payment_days": paymentDays,
			},
		),
		"supplier",
	)

	res := call(
		http.MethodPost,
		"/inventory/purchase-orders",
		owner,
		map[string]any{
			"supplier_id": supplier,
			"lines": []map[string]any{
				{
					"ingredient_id": milk,
					"purchase_unit": "karton",
					"conversion":    12000,
					"quantity":      2,
					"unit_price":    50000,
				},
			},
		},
	)
	requireStatus(res, http.StatusCreated)

	var po struct {
		ID    uuid.UUID `json:"id"`
		Lines []struct {
			ID uuid.UUID `json:"id"`
		} `json:"lines"`
	}
	decode(res, &po)

	if po.ID == uuid.Nil ||
		len(po.Lines) != 1 ||
		po.Lines[0].ID == uuid.Nil {
		t.Fatal("invalid purchase order response")
	}

	requireStatus(
		call(
			http.MethodPost,
			"/inventory/purchase-orders/"+po.ID.String()+"/send",
			owner,
			nil,
		),
		http.StatusOK,
	)

	receiptBefore := time.Now().In(location)

	receipt := created(
		call(
			http.MethodPost,
			"/inventory/purchase-orders/"+po.ID.String()+"/receipts",
			owner,
			map[string]any{
				"lines": []map[string]any{
					{
						"purchase_order_line_id": po.Lines[0].ID,
						"quantity":               2,
					},
				},
			},
		),
		"goods receipt",
	)

	receiptAfter := time.Now().In(location)

	// 2. Supplier payment terms and outstanding balance.

	p := payableOf(receipt)

	requirePayable(receipt, 100000, 0, 100000)
	requirePayments(p.ID, 0, 0)

	dueBefore := receiptBefore.
		AddDate(0, 0, paymentDays).
		Format("2006-01-02")

	dueAfter := receiptAfter.
		AddDate(0, 0, paymentDays).
		Format("2006-01-02")

	if p.Overdue ||
		(p.DueDate != dueBefore && p.DueDate != dueAfter) {
		t.Fatalf(
			"incorrect payable due date: %q",
			p.DueDate,
		)
	}

	if outletBalance() != 0 {
		t.Fatal("outlet cash balance must initially be zero")
	}

	// 3. RBAC and cross-tenant isolation.

	paymentPath := "/inventory/payables/" +
		p.ID.String() +
		"/payments"

	pay := func(
		token string,
		amount int64,
		method, reference string,
	) *httptest.ResponseRecorder {
		t.Helper()

		body := map[string]any{
			"amount": amount,
			"method": method,
		}

		if reference != "" {
			body["reference"] = reference
		}

		return call(
			http.MethodPost,
			paymentPath,
			token,
			body,
		)
	}

	requireStatus(
		call(http.MethodGet, "/inventory/payables", cashier, nil),
		http.StatusForbidden,
	)

	requireStatus(
		call(http.MethodGet, "/inventory/payables", "", nil),
		http.StatusUnauthorized,
	)

	requireStatus(
		pay(cashier, 1000, "transfer", "UNAUTHORIZED"),
		http.StatusForbidden,
	)

	requireStatus(
		pay("", 1000, "transfer", "UNAUTHENTICATED"),
		http.StatusUnauthorized,
	)

	if got := listPayables(foreignOwner, ""); len(got) != 0 {
		t.Fatal("foreign tenant received unexpected payable records")
	}

	res = pay(
		foreignOwner,
		1000,
		"transfer",
		"FOREIGN-TRANSFER",
	)

	if res.Code != http.StatusNotFound &&
		res.Code != http.StatusForbidden {
		t.Fatalf(
			"cross-tenant payment returned HTTP %d",
			res.Code,
		)
	}

	requirePayable(receipt, 100000, 0, 100000)
	requirePayments(p.ID, 0, 0)

	// 4. First installment by external bank transfer.

	requireStatus(
		pay(owner, 60000, "transfer", "TRF-"+suffix),
		http.StatusCreated,
	)

	requirePayable(receipt, 100000, 60000, 40000)
	requirePayments(p.ID, 1, 60000)

	if outletBalance() != 0 {
		t.Fatal("external transfer incorrectly debited outlet cash")
	}

	// 5. Invalid amounts and unsupported methods.

	for _, amount := range []int64{
		0,
		-1000,
		50000,
	} {
		requireStatus(
			pay(owner, amount, "transfer", "INVALID-"+suffix),
			http.StatusUnprocessableEntity,
		)
	}

	requireStatus(
		pay(owner, 10000, "gopay", "INVALID-METHOD"),
		http.StatusUnprocessableEntity,
	)

	requirePayable(receipt, 100000, 60000, 40000)
	requirePayments(p.ID, 1, 60000)

	// 6. Insufficient outlet cash must not create a partial write.

	requireClientError(
		pay(owner, 40000, "outlet_cash", ""),
	)

	requirePayable(receipt, 100000, 60000, 40000)
	requirePayments(p.ID, 1, 60000)

	if outletBalance() != 0 {
		t.Fatal("rejected payment modified outlet cash")
	}

	requireStatus(
		call(
			http.MethodPost,
			"/pos/outlet-cash/movements",
			owner,
			map[string]any{
				"movement_type": "top_up",
				"amount":        40000,
				"note":          "Integration payable funding",
			},
		),
		http.StatusCreated,
	)

	if outletBalance() != 40000 {
		t.Fatal("incorrect outlet balance after funding")
	}

	// 7. Concurrent settlement.
	//
	// Two requests compete to pay the same Rp40.000 balance.
	// Only one may create a payable payment and debit outlet cash.

	raw, err := json.Marshal(map[string]any{
		"amount": 40000,
		"method": "outlet_cash",
	})
	if err != nil {
		t.Fatalf("encode concurrent payment: %v", err)
	}

	start := make(chan struct{})
	done := make(chan *httptest.ResponseRecorder, 2)

	for i := 0; i < 2; i++ {
		go func() {
			<-start

			req := httptest.NewRequestWithContext(
				ctx,
				http.MethodPost,
				paymentPath,
				bytes.NewReader(raw),
			)

			req.Header.Set(
				"Content-Type",
				"application/json",
			)

			req.Header.Set("Authorization", owner)

			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)

			done <- rec
		}()
	}

	close(start)

	var accepted, rejected int

	for i := 0; i < 2; i++ {
		select {
		case rec := <-done:
			if rec.Code == http.StatusCreated {
				accepted++
			} else {
				requireClientError(rec)
				rejected++
			}

		case <-ctx.Done():
			t.Fatalf(
				"concurrent payable settlement timed out: %v",
				ctx.Err(),
			)
		}
	}

	if accepted != 1 || rejected != 1 {
		t.Fatalf(
			"settlement race: accepted=%d rejected=%d",
			accepted,
			rejected,
		)
	}

	requirePayable(receipt, 100000, 100000, 0)
	requirePayments(p.ID, 2, 100000)

	if outletBalance() != 0 {
		t.Fatal("outlet cash was not debited exactly once")
	}

	// 8. Verify ledger linkage and audit cardinality.

	var expenses, audits int

	inStore(func(tx *sqlx.Tx) error {
		if err := tx.GetContext(ctx, &expenses, `
			SELECT COUNT(*)
			FROM outlet_cash_movements m
			JOIN payable_payments pp
			  ON pp.store_id = m.store_id
			 AND pp.outlet_cash_movement_id = m.id
			WHERE m.store_id = $1
			  AND pp.payable_id = $2
			  AND m.movement_type = 'expense'
			  AND m.category = 'ingredients'
			  AND m.amount = 40000`,
			storeID,
			p.ID,
		); err != nil {
			return err
		}

		return tx.GetContext(ctx, &audits, `
			SELECT COUNT(*)
			FROM audit_logs
			WHERE store_id = $1
			  AND action = 'PAYABLE_PAID'
			  AND reference_id = $2`,
			storeID,
			p.ID.String(),
		)
	})

	if expenses != 1 || audits != 2 {
		t.Fatalf(
			"linked expenses=%d audits=%d, want=1/2",
			expenses,
			audits,
		)
	}

	// A settled payable must not accept another payment.

	requireClientError(
		pay(owner, 1000, "transfer", "OVERPAY-"+suffix),
	)

	requirePayable(receipt, 100000, 100000, 0)
	requirePayments(p.ID, 2, 100000)

	if outletBalance() != 0 {
		t.Fatal("settled payable rejection modified outlet cash")
	}

	// 9. Direct purchase paid immediately.

	directBody := func(method string) map[string]any {
		return map[string]any{
			"supplier_name": "Pasar",
			"pay_with":      method,
			"lines": []map[string]any{
				{
					"ingredient_id": milk,
					"purchase_unit": "liter",
					"conversion":    1000,
					"quantity":      1,
					"unit_price":    25000,
				},
			},
		}
	}

	beforeDirect := len(listPayables(owner, ""))

	requireStatus(
		call(
			http.MethodPost,
			"/inventory/purchases",
			owner,
			directBody("gopay"),
		),
		http.StatusUnprocessableEntity,
	)

	if len(listPayables(owner, "")) != beforeDirect {
		t.Fatal("invalid direct purchase generated a payable")
	}

	direct := created(
		call(
			http.MethodPost,
			"/inventory/purchases",
			owner,
			directBody("cash"),
		),
		"direct purchase",
	)

	directPayable := payableOf(direct)

	if directPayable.Amount != 25000 ||
		directPayable.PaidAmount != 25000 ||
		directPayable.Remaining != 0 {
		t.Fatal("immediately paid purchase left an outstanding payable")
	}

	if outletBalance() != 0 {
		t.Fatal("direct cash purchase unexpectedly modified outlet funds")
	}

	// 10. Fully settled payables must be excluded from the open queue.

	for _, open := range listPayables(owner, "status=open") {
		if open.ID == p.ID || open.ID == directPayable.ID {
			t.Fatal("settled payable appeared in the open queue")
		}

		if open.Remaining <= 0 {
			t.Fatal("open payable contains a non-positive remaining balance")
		}
	}
}
