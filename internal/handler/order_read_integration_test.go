package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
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

// TestIntegrationOrderRead verifies POS order listing, filtering,
// deterministic keyset pagination, RBAC, tenant isolation, response
// privacy, allowed actions, and refund history.
//
// Run against a disposable, fully migrated integration database.
func TestIntegrationOrderRead(t *testing.T) {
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

	const pin = "482913"

	suffix := uuid.NewString()[:8]
	slug := "orders-" + suffix
	foreignSlug := "foreign-orders-" + suffix

	email := func(name string) string {
		return name + ".orders." + suffix + "@example.test"
	}

	storeID, ownerID, err := service.BootstrapStore(
		ctx,
		migratorDB,
		service.BootstrapStoreInput{
			Slug:       slug,
			StoreName:  "Kafe Daftar",
			OwnerName:  "Pemilik Daftar",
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
			StoreName:  "Foreign Order Store",
			OwnerName:  "Foreign Owner",
			OwnerEmail: email("foreign-owner"),
			PIN:        pin,
		},
	)
	if err != nil {
		t.Fatalf("bootstrap foreign store: %v", err)
	}

	for _, id := range []uuid.UUID{storeID, foreignStoreID} {
		_, err := migratorDB.ExecContext(ctx, `
			UPDATE stores
			SET enabled_payment_methods = '["cash"]'::jsonb
			WHERE id = $1`,
			id,
		)
		if err != nil {
			t.Fatalf("configure payment methods: %v", err)
		}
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

	sh := handler.NewShiftHandler(service.NewShiftService(db))

	th := handler.NewTabHandler(
		service.NewTabService(
			db,
			postgres.NewTabRepository(),
			orderRepo,
		),
	)

	oh := handler.NewOrderReadHandler(
		service.NewOrderReadService(db),
	)

	r := gin.New()

	r.POST("/login", ah.Login)
	r.POST("/pos/drawers", ah.RequirePermission(rbac.CashDrawerManage), sh.CreateDrawer)
	r.POST("/pos/shifts", ah.RequireStaff(), sh.OpenShift)
	r.POST("/pos/shifts/:id/force-close", ah.RequirePermission(rbac.ShiftForceClose), sh.ForceCloseShift)

	r.POST("/pos/orders", ah.RequireStaff(), pos.CreateOrder)
	r.POST("/pos/orders/:id/payments", ah.RequireStaff(), pos.InitiatePayment)
	r.POST("/pos/orders/:id/void", ah.RequirePermission(rbac.OrderVoid), pos.VoidOrder)
	r.POST("/pos/orders/:id/payments/:payment_id/refund", ah.RequirePermission(rbac.PaymentRefund), pos.RefundPayment)

	r.POST("/pos/tabs", ah.RequirePermission(rbac.TabManage), th.OpenTab)
	r.GET("/pos/orders", ah.RequirePermission(rbac.OrderReadStore), oh.List)
	r.GET("/pos/orders/:id", ah.RequirePermission(rbac.OrderReadStore), oh.Get)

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

	login := func(storeSlug, who string) string {
		t.Helper()

		res := call(http.MethodPost, "/login", "", map[string]string{
			"store_slug": storeSlug,
			"email":      email(who),
			"pin":        pin,
		})

		requireStatus(res, http.StatusOK)

		var session struct {
			AccessToken string `json:"access_token"`
		}
		decode(res, &session)

		if session.AccessToken == "" {
			t.Fatal("login returned an empty access token")
		}

		return session.AccessToken
	}

	inStore := func(
		tenantID uuid.UUID,
		fn func(tx *sqlx.Tx) error,
	) {
		t.Helper()

		if err := database.WithTenantTx(ctx, db, tenantID, fn); err != nil {
			t.Fatalf("tenant transaction: %v", err)
		}
	}

	// Isolated staff and product fixtures.

	inStore(storeID, func(tx *sqlx.Tx) error {
		for _, role := range []string{"cashier", "barista"} {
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
					$2,
					$3,
					$3,
					pin_hash,
					true,
					NOW()
				FROM users
				WHERE store_id = $1 AND id = $4`,
				storeID,
				email(role),
				role,
				ownerID,
			)
			if err != nil {
				return err
			}
		}

		return nil
	})

	newProduct := func(tenantID uuid.UUID) uuid.UUID {
		t.Helper()

		id := uuid.New()

		inStore(tenantID, func(tx *sqlx.Tx) error {
			_, err := tx.ExecContext(ctx, `
				WITH p AS (
					INSERT INTO products (
						id,
						store_id,
						name,
						base_price,
						is_available
					)
					VALUES ($1, $2, $3, 0, true)
					RETURNING store_id, id
				)
				INSERT INTO product_variants (
					store_id,
					product_id,
					name,
					price,
					is_default
				)
				SELECT store_id, id, 'Reguler', 18000, true
				FROM p`,
				id,
				tenantID,
				"Kopi Daftar "+suffix,
			)

			return err
		})

		return id
	}

	productID := newProduct(storeID)
	foreignProductID := newProduct(foreignStoreID)

	owner := login(slug, "owner")
	cashier := login(slug, "cashier")
	barista := login(slug, "barista")
	foreignOwner := login(foreignSlug, "foreign-owner")

	openShift := func(
		ownerToken, staffToken, name string,
	) domain.Shift {
		t.Helper()

		res := call(
			http.MethodPost,
			"/pos/drawers",
			ownerToken,
			map[string]any{"name": name},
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
			staffToken,
			map[string]any{
				"drawer_id":     drawer.ID,
				"opening_float": 100000,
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
				ownerToken,
				map[string]any{
					"reason": "Order read integration cleanup",
				},
			)

			if rec.Code < 200 || rec.Code >= 300 {
				t.Errorf("close test shift: HTTP %d", rec.Code)
			}
		})

		return opened.Shift
	}

	openShift(owner, cashier, "Laci Daftar "+suffix)
	openShift(foreignOwner, foreignOwner, "Foreign Drawer "+suffix)

	items := func(id uuid.UUID) []map[string]any {
		return []map[string]any{
			{
				"product_id": id,
				"quantity":   2,
			},
		}
	}

	create := func(token string, id uuid.UUID) domain.Order {
		t.Helper()

		res := call(
			http.MethodPost,
			"/pos/orders",
			token,
			map[string]any{
				"idempotency_key": "list-" + uuid.NewString(),
				"order_type":      "takeaway",
				"items":           items(id),
			},
		)

		requireStatus(res, http.StatusCreated)

		var body struct {
			Order domain.Order `json:"order"`
		}
		decode(res, &body)

		if body.Order.ID == uuid.Nil ||
			body.Order.OrderNumber == "" ||
			body.Order.SubtotalAmount != 36000 ||
			body.Order.TotalAmount <= 0 {
			t.Fatal("invalid created order")
		}

		return body.Order
	}

	paidOrder := create(cashier, productID)
	voided := create(cashier, productID)
	unpaid := create(cashier, productID)

	foreignOrder := create(foreignOwner, foreignProductID)

	payRes := call(
		http.MethodPost,
		fmt.Sprintf("/pos/orders/%s/payments", paidOrder.ID),
		cashier,
		map[string]any{
			"idempotency_key":      "list-pay-" + uuid.NewString(),
			"method":               "cash",
			"cash_tendered_amount": paidOrder.TotalAmount,
		},
	)
	requireStatus(payRes, http.StatusOK)

	var paidBody struct {
		Payment struct {
			ID uuid.UUID `json:"id"`
		} `json:"payment"`
	}
	decode(payRes, &paidBody)

	if paidBody.Payment.ID == uuid.Nil {
		t.Fatal("empty payment ID")
	}

	requireStatus(
		call(
			http.MethodPost,
			fmt.Sprintf("/pos/orders/%s/void", voided.ID),
			owner,
			map[string]any{
				"reason": "Test void",
				"pin":    pin,
			},
		),
		http.StatusOK,
	)

	tabRes := call(
		http.MethodPost,
		"/pos/tabs",
		cashier,
		map[string]any{
			"idempotency_key": "list-tab-" + uuid.NewString(),
			"table_number":    "Meja-7",
			"initial_items":   items(productID),
		},
	)
	requireStatus(tabRes, http.StatusCreated)

	var tabBody struct {
		Order domain.Order `json:"order"`
	}
	decode(tabRes, &tabBody)

	tab := tabBody.Order

	if tab.ID == uuid.Nil {
		t.Fatal("empty tab order ID")
	}

	// Inspect raw JSON keys, including nested objects and arrays.

	assertForbiddenFieldsAbsent := func(
		raw []byte,
		forbidden ...string,
	) {
		t.Helper()

		var payload any

		if err := json.Unmarshal(raw, &payload); err != nil {
			t.Fatalf("decode privacy assertion payload: %v", err)
		}

		var inspect func(any)

		inspect = func(value any) {
			switch v := value.(type) {
			case map[string]any:
				for key, child := range v {
					if slices.Contains(forbidden, key) {
						t.Errorf("forbidden response field: %s", key)
					}

					inspect(child)
				}

			case []any:
				for _, child := range v {
					inspect(child)
				}
			}
		}

		inspect(payload)
	}

	list := func(token, query string) service.OrderList {
		t.Helper()

		path := "/pos/orders"

		if query != "" {
			path += "?" + query
		}

		res := call(http.MethodGet, path, token, nil)
		requireStatus(res, http.StatusOK)

		assertForbiddenFieldsAbsent(
			res.Body.Bytes(),
			"customer_phone",
			"idempotency_key",
			"request_hash",
			"pin_hash",
			"credential_hash",
		)

		var result service.OrderList
		decode(res, &result)

		return result
	}

	ids := func(result service.OrderList) []uuid.UUID {
		out := make([]uuid.UUID, 0, len(result.Items))

		for _, order := range result.Items {
			out = append(out, order.ID)
		}

		return out
	}

	requireIDs := func(got, want []uuid.UUID) {
		t.Helper()

		if !slices.Equal(got, want) {
			t.Fatalf("order IDs=%v, want=%v", got, want)
		}
	}

	// 1. Newest-first listing and keyset pagination.

	expectedIDs := []uuid.UUID{
		tab.ID,
		unpaid.ID,
		voided.ID,
		paidOrder.ID,
	}

	// Make the pagination order independent of Windows/WSL clock adjustments.
	for index, id := range expectedIDs {
		if _, err := migratorDB.ExecContext(ctx, `UPDATE orders
			SET created_at = NOW() - ($3 * INTERVAL '1 minute')
			WHERE store_id = $1 AND id = $2`, storeID, id, index+1); err != nil {
			t.Fatalf("set order fixture timestamp: %v", err)
		}
	}
	all := list(cashier, "")

	requireIDs(ids(all), expectedIDs)

	if all.NextCursor != nil {
		t.Fatal("complete list must not return a next cursor")
	}

	summary := all.Items[3]

	if summary.ItemCount != 2 ||
		summary.PaymentStatus != "paid" ||
		summary.TotalAmount != paidOrder.TotalAmount {
		t.Fatal("incorrect paid order summary")
	}

	p1 := list(cashier, "limit=3")

	if len(p1.Items) != 3 ||
		p1.NextCursor == nil ||
		*p1.NextCursor == "" {
		t.Fatal("first page must have three orders and a cursor")
	}

	p2 := list(
		cashier,
		"limit=3&after="+url.QueryEscape(*p1.NextCursor),
	)

	requireIDs(
		append(ids(p1), ids(p2)...),
		expectedIDs,
	)

	if p2.NextCursor != nil {
		t.Fatal("last page must not return another cursor")
	}

	// 2. Query filters.

	requireIDs(
		ids(list(cashier, "billing_mode=open_tab&status=open")),
		[]uuid.UUID{tab.ID},
	)

	requireIDs(
		ids(list(cashier, "payment_status=paid")),
		[]uuid.UUID{paidOrder.ID},
	)

	requireIDs(
		ids(list(cashier, "status=cancelled,completed")),
		[]uuid.UUID{voided.ID},
	)

	requireIDs(
		ids(list(cashier, "q="+url.QueryEscape(unpaid.OrderNumber))),
		[]uuid.UUID{unpaid.ID},
	)

	if got := list(cashier, "from=2020-01-01&to=2020-01-02"); len(got.Items) != 0 {
		t.Fatal("historical date range must return no records")
	}

	// 3. Query validation.

	invalidQueries := []struct {
		query string
		field string
	}{
		{"status=bogus", "status"},
		{"payment_status=lunas", "payment_status"},
		{"billing_mode=x", "billing_mode"},
		{"limit=0", "limit"},
		{"limit=-1", "limit"},
		{"limit=101", "limit"},
		{"after=invalid-cursor", "after"},
		{"from=2026-13-01", "from"},
		{"from=2026-01-01&to=2026-12-31", "to"},
		{"q=a%25", "q"},
		{"shift_id=1", "shift_id"},
	}

	for _, tc := range invalidQueries {
		res := call(
			http.MethodGet,
			"/pos/orders?"+tc.query,
			cashier,
			nil,
		)

		requireStatus(res, http.StatusUnprocessableEntity)

		if !strings.Contains(
			res.Body.String(),
			`"`+tc.field+`"`,
		) {
			t.Fatalf(
				"validation response omitted field %q",
				tc.field,
			)
		}
	}

	// 4. RBAC for both list and detail routes.

	for _, path := range []string{
		"/pos/orders",
		"/pos/orders/" + paidOrder.ID.String(),
	} {
		requireStatus(
			call(http.MethodGet, path, barista, nil),
			http.StatusForbidden,
		)

		requireStatus(
			call(http.MethodGet, path, "", nil),
			http.StatusUnauthorized,
		)
	}

	detail := func(token string, id uuid.UUID) service.OrderDetail {
		t.Helper()

		res := call(
			http.MethodGet,
			"/pos/orders/"+id.String(),
			token,
			nil,
		)
		requireStatus(res, http.StatusOK)

		assertForbiddenFieldsAbsent(
			res.Body.Bytes(),
			"idempotency_key",
			"request_hash",
			"pin_hash",
			"credential_hash",
		)

		var out service.OrderDetail
		decode(res, &out)

		return out
	}

	requireActions := func(got, want []string) {
		t.Helper()

		actual := slices.Clone(got)
		expected := slices.Clone(want)

		slices.Sort(actual)
		slices.Sort(expected)

		if !slices.Equal(actual, expected) {
			t.Fatalf(
				"allowed actions=%v, want=%v",
				actual, expected,
			)
		}
	}

	// 5. State-dependent order actions.

	d := detail(cashier, unpaid.ID)

	requireActions(
		d.AllowedActions,
		[]string{"pay", "void"},
	)

	if len(d.Order.Items) != 1 || len(d.Payments) != 0 {
		t.Fatal("unpaid order detail contains unexpected items or payments")
	}

	d = detail(cashier, paidOrder.ID)

	requireActions(
		d.AllowedActions,
		[]string{"refund", "print_receipt"},
	)

	if len(d.Payments) != 1 || d.Payments[0].Method != "cash" {
		t.Fatal("paid order detail contains incorrect payment information")
	}

	d = detail(cashier, voided.ID)

	requireActions(
		d.AllowedActions,
		[]string{"print_receipt"},
	)

	if d.Order.Status != domain.OrderStatusCancelled {
		t.Fatal("voided order must have cancelled status")
	}

	d = detail(cashier, tab.ID)

	requireActions(
		d.AllowedActions,
		[]string{"add_round", "close_tab", "void"},
	)

	if len(d.Rounds) != 1 {
		t.Fatal("open tab must contain its initial round")
	}

	// 6. Full cash refund and updated order read model.

	refundRes := call(
		http.MethodPost,
		fmt.Sprintf(
			"/pos/orders/%s/payments/%s/refund",
			paidOrder.ID,
			paidBody.Payment.ID,
		),
		owner,
		map[string]any{
			"reason":        "Integration refund",
			"pin":           pin,
			"restore_stock": true,
		},
	)

	requireStatus(refundRes, http.StatusOK)

	d = detail(owner, paidOrder.ID)

	if len(d.Refunds) != 1 {
		t.Fatalf("refund count=%d, want=1", len(d.Refunds))
	}

	refund := d.Refunds[0]

	if refund.Amount != paidOrder.TotalAmount ||
		refund.Method != "cash" ||
		refund.ActorName != "Pemilik Daftar" ||
		slices.Contains(d.AllowedActions, "refund") {
		t.Fatal("incorrect refunded order detail")
	}

	// 7. Deterministic cross-tenant isolation.

	requireIDs(
		ids(list(foreignOwner, "")),
		[]uuid.UUID{foreignOrder.ID},
	)

	requireStatus(
		call(
			http.MethodGet,
			"/pos/orders/"+foreignOrder.ID.String(),
			owner,
			nil,
		),
		http.StatusNotFound,
	)

	requireStatus(
		call(
			http.MethodGet,
			"/pos/orders/"+paidOrder.ID.String(),
			foreignOwner,
			nil,
		),
		http.StatusNotFound,
	)

	if got := list(
		foreignOwner,
		"q="+url.QueryEscape(unpaid.OrderNumber),
	); len(got.Items) != 0 {
		t.Fatal("cross-tenant search exposed a foreign order")
	}

	requireStatus(
		call(
			http.MethodGet,
			"/pos/orders/"+uuid.NewString(),
			owner,
			nil,
		),
		http.StatusNotFound,
	)

	requireStatus(
		call(
			http.MethodGet,
			"/pos/orders/invalid-uuid",
			owner,
			nil,
		),
		http.StatusNotFound,
	)

	// 8. Keyset pagination with identical creation timestamps.
	// Page traversal must remain deterministic even when timestamps tie.

	inStore(storeID, func(tx *sqlx.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE orders
			SET created_at = $2
			WHERE store_id = $1`,
			storeID,
			time.Now().UTC(),
		)

		return err
	})

	baseline := ids(list(cashier, ""))

	if len(baseline) != len(expectedIDs) {
		t.Fatal("timestamp fixture changed the total order count")
	}

	for _, id := range expectedIDs {
		if !slices.Contains(baseline, id) {
			t.Fatal("timestamp fixture lost an expected order")
		}
	}

	requireIDs(
		ids(list(cashier, "")),
		baseline,
	)

	seen := make(map[uuid.UUID]struct{})
	collected := make([]uuid.UUID, 0, len(baseline))
	cursor := ""

	for pageNumber := 0; pageNumber < len(baseline); pageNumber++ {
		query := "limit=1"

		if cursor != "" {
			query += "&after=" + url.QueryEscape(cursor)
		}

		page := list(cashier, query)

		if len(page.Items) != 1 {
			t.Fatalf(
				"page %d has %d orders, want=1",
				pageNumber+1,
				len(page.Items),
			)
		}

		id := page.Items[0].ID

		if _, exists := seen[id]; exists {
			t.Fatalf("duplicate order across pages: %s", id)
		}

		seen[id] = struct{}{}
		collected = append(collected, id)

		if page.NextCursor == nil {
			break
		}

		if *page.NextCursor == "" || *page.NextCursor == cursor {
			t.Fatal("pagination cursor did not advance")
		}

		cursor = *page.NextCursor

		if pageNumber == len(baseline)-1 {
			t.Fatal("pagination returned a cursor after the final order")
		}
	}

	requireIDs(collected, baseline)
}
