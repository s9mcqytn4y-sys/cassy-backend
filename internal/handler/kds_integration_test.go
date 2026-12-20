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

// TestKDSIteration5dIntegration verifies pay-first ticket creation,
// station isolation, payment idempotency, optimistic transitions,
// derived order and round status, table settlement, and void compensation.
//
// Run against a disposable, fully migrated PostgreSQL database only.
func TestKDSIteration5dIntegration(t *testing.T) {
	appDSN := strings.TrimSpace(os.Getenv("TEST_APP_DATABASE_URL"))
	migratorDSN := strings.TrimSpace(os.Getenv("TEST_MIGRATOR_DATABASE_URL"))

	if appDSN == "" || migratorDSN == "" {
		t.Skip("integration database URLs not configured")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()

	db, err := database.NewPostgresDB(&config.Config{
		DatabaseURL: appDSN,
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

	// Isolate fixtures from shared development accounts and other tests.
	suffix := uuid.NewString()[:8]
	slug := "kds-" + suffix
	const pin = "482913"

	ownerEmail := "owner." + suffix + "@example.test"
	cashierEmail := "cashier." + suffix + "@example.test"
	baristaEmail := "barista." + suffix + "@example.test"
	kitchenEmail := "kitchen." + suffix + "@example.test"

	storeID, ownerID, err := service.BootstrapStore(
		ctx,
		migratorDB,
		service.BootstrapStoreInput{
			Slug:       slug,
			StoreName:  "KDS Integration Test",
			OwnerName:  "Test Owner",
			OwnerEmail: ownerEmail,
			PIN:        pin,
		},
	)
	if err != nil {
		t.Fatalf("bootstrap store: %v", err)
	}

	for _, staff := range []struct {
		email string
		role  string
		name  string
	}{
		{cashierEmail, "cashier", "Test Cashier"},
		{baristaEmail, "barista", "Test Barista"},
		{kitchenEmail, "kitchen", "Test Kitchen"},
	} {
		_, err := migratorDB.ExecContext(ctx, `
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
				true,
				NOW()
			FROM users
			WHERE store_id = $1
			  AND id = $2`,
			storeID,
			ownerID,
			staff.email,
			staff.name,
			staff.role,
		)
		if err != nil {
			t.Fatalf("create %s fixture: %v", staff.role, err)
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

	sh := handler.NewShiftHandler(
		service.NewShiftService(db),
	)

	th := handler.NewTabHandler(
		service.NewTabService(
			db,
			postgres.NewTabRepository(),
			orderRepo,
		),
	)

	kh := handler.NewKDSHandler(
		service.NewKDSService(db),
	)

	r := gin.New()

	r.POST("/login", ah.Login)
	r.POST("/pos/drawers", ah.RequirePermission(rbac.CashDrawerManage), sh.CreateDrawer)
	r.POST("/pos/shifts", ah.RequireStaff(), sh.OpenShift)
	r.POST("/pos/shifts/:id/force-close", ah.RequireStaff(), sh.ForceCloseShift)
	r.POST("/pos/orders", ah.RequireStaff(), pos.CreateOrder)
	r.POST("/pos/orders/:id/payments", ah.RequireStaff(), pos.InitiatePayment)
	r.POST("/pos/orders/:id/void", ah.RequirePermission(rbac.OrderVoid), pos.VoidOrder)
	r.POST("/pos/tabs", ah.RequirePermission(rbac.TabManage), th.OpenTab)
	r.GET("/kds/tickets", ah.RequireStaff(), kh.ListTickets)
	r.POST("/kds/tickets/:id/transition", ah.RequireStaff(), kh.Transition)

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
			t.Fatalf("HTTP status = %d, want %d", res.Code, want)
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

	login := func(email string) string {
		t.Helper()

		res := call(http.MethodPost, "/login", "", map[string]string{
			"store_slug": slug,
			"email":      email,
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

	inStore := func(fn func(tx *sqlx.Tx) error) {
		t.Helper()

		if err := database.WithTenantTx(ctx, db, storeID, fn); err != nil {
			t.Fatalf("tenant transaction: %v", err)
		}
	}

	owner := login(ownerEmail)
	cashier := login(cashierEmail)
	barista := login(baristaEmail)
	kitchen := login(kitchenEmail)

	// Catalog fixtures.

	coffee := uuid.New()
	toast := uuid.New()
	cookie := uuid.New()

	inStore(func(tx *sqlx.Tx) error {
		for _, product := range []struct {
			id      uuid.UUID
			station string
		}{
			{coffee, "bar"},
			{toast, "kitchen"},
			{cookie, "none"},
		} {
			_, err := tx.ExecContext(ctx, `
				WITH p AS (
					INSERT INTO products (
						id,
						store_id,
						name,
						base_price,
						is_available,
						track_stock,
						stock_quantity,
						prep_station
					)
					VALUES ($1, $2, $3, 0, true, true, 100, $4)
					RETURNING store_id, id
				)
				INSERT INTO product_variants (
					store_id,
					product_id,
					name,
					price,
					is_default
				)
				SELECT store_id, id, 'Reguler', 10000, true
				FROM p`,
				product.id,
				storeID,
				"KDS "+product.station+" "+product.id.String()[:8],
				product.station,
			)
			if err != nil {
				return err
			}
		}

		return nil
	})

	readInt := func(query string, args ...any) int {
		t.Helper()

		var value int

		inStore(func(tx *sqlx.Tx) error {
			return tx.GetContext(ctx, &value, query, args...)
		})

		return value
	}

	readString := func(query string, args ...any) string {
		t.Helper()

		var value string

		inStore(func(tx *sqlx.Tx) error {
			return tx.GetContext(ctx, &value, query, args...)
		})

		return value
	}

	stock := func(id uuid.UUID) int {
		t.Helper()

		return readInt(`
			SELECT stock_quantity
			FROM products
			WHERE store_id = $1 AND id = $2`,
			storeID, id,
		)
	}

	orderStatus := func(id uuid.UUID) string {
		t.Helper()

		return readString(`
			SELECT status
			FROM orders
			WHERE store_id = $1 AND id = $2`,
			storeID, id,
		)
	}

	ticketStatus := func(id uuid.UUID) string {
		t.Helper()

		return readString(`
			SELECT status
			FROM kds_tickets
			WHERE store_id = $1 AND id = $2`,
			storeID, id,
		)
	}

	ticketCount := func(id uuid.UUID) int {
		t.Helper()

		return readInt(`
			SELECT COUNT(*)
			FROM kds_tickets
			WHERE store_id = $1 AND order_id = $2`,
			storeID, id,
		)
	}

	createdEvents := func(id uuid.UUID) int {
		t.Helper()

		return readInt(`
			SELECT COUNT(*)
			FROM outbox_events
			WHERE store_id = $1
			  AND aggregate_id = $2
			  AND event_type = 'kds.ticket_created'`,
			storeID, id.String(),
		)
	}

	// Cash drawer and shift.

	drawerRes := call(
		http.MethodPost,
		"/pos/drawers",
		owner,
		map[string]any{"name": "Laci KDS " + suffix},
	)
	requireStatus(drawerRes, http.StatusCreated)

	var drawer domain.CashDrawer
	decode(drawerRes, &drawer)

	if drawer.ID == uuid.Nil {
		t.Fatal("drawer ID is empty")
	}

	shiftRes := call(
		http.MethodPost,
		"/pos/shifts",
		cashier,
		map[string]any{
			"drawer_id":     drawer.ID,
			"opening_float": 0,
		},
	)
	requireStatus(shiftRes, http.StatusCreated)

	var opened struct {
		Shift domain.Shift `json:"shift"`
	}
	decode(shiftRes, &opened)

	if opened.Shift.ID == uuid.Nil {
		t.Fatal("shift ID is empty")
	}

	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(
			context.Background(),
			10*time.Second,
		)
		defer cleanupCancel()

		res := request(
			cleanupCtx,
			http.MethodPost,
			fmt.Sprintf("/pos/shifts/%s/force-close", opened.Shift.ID),
			owner,
			map[string]any{
				"reason": "KDS integration test cleanup",
			},
		)

		if res.Code < 200 || res.Code >= 300 {
			t.Errorf("close test shift: HTTP %d", res.Code)
		}
	})

	createOrder := func(products ...uuid.UUID) domain.Order {
		t.Helper()

		items := make([]map[string]any, 0, len(products))

		for _, productID := range products {
			items = append(items, map[string]any{
				"product_id": productID,
				"quantity":   1,
			})
		}

		res := call(http.MethodPost, "/pos/orders", cashier, map[string]any{
			"idempotency_key": "kds-" + uuid.NewString(),
			"order_type":      "takeaway",
			"items":           items,
		})
		requireStatus(res, http.StatusCreated)

		var created struct {
			Order domain.Order `json:"order"`
		}
		decode(res, &created)

		if created.Order.ID == uuid.Nil || created.Order.TotalAmount <= 0 {
			t.Fatal("invalid created order")
		}

		return created.Order
	}

	payOrder := func(
		order domain.Order,
		key string,
	) *httptest.ResponseRecorder {
		t.Helper()

		return call(
			http.MethodPost,
			fmt.Sprintf("/pos/orders/%s/payments", order.ID),
			cashier,
			map[string]any{
				"idempotency_key":      key,
				"method":               "cash",
				"cash_tendered_amount": order.TotalAmount,
			},
		)
	}

	ticketFor := func(
		token, station string,
		orderID uuid.UUID,
	) service.KDSTicket {
		t.Helper()

		res := call(
			http.MethodGet,
			"/kds/tickets?station="+station,
			token,
			nil,
		)
		requireStatus(res, http.StatusOK)

		var body struct {
			Tickets []service.KDSTicket `json:"tickets"`
		}
		decode(res, &body)

		var matched []service.KDSTicket

		for _, ticket := range body.Tickets {
			if ticket.OrderID == orderID {
				matched = append(matched, ticket)
			}
		}

		if len(matched) != 1 {
			t.Fatalf(
				"station %s: got %d tickets, want exactly 1",
				station,
				len(matched),
			)
		}

		if matched[0].ID == uuid.Nil {
			t.Fatal("ticket ID is empty")
		}

		return matched[0]
	}

	move := func(
		token string,
		id uuid.UUID,
		from, to string,
	) *httptest.ResponseRecorder {
		t.Helper()

		return call(
			http.MethodPost,
			fmt.Sprintf("/kds/tickets/%s/transition", id),
			token,
			map[string]any{
				"to":              to,
				"expected_status": from,
			},
		)
	}

	mustMove := func(token string, id uuid.UUID, from, to string) {
		t.Helper()

		requireStatus(
			move(token, id, from, to),
			http.StatusOK,
		)

		if got := ticketStatus(id); got != to {
			t.Fatalf("ticket status = %q, want %q", got, to)
		}
	}

	requireConflict := func(
		res *httptest.ResponseRecorder,
		wantCode string,
	) {
		t.Helper()

		requireStatus(res, http.StatusConflict)

		var body struct {
			Code string `json:"code"`
		}
		decode(res, &body)

		if body.Code != wantCode {
			t.Fatalf("error code = %q, want %q", body.Code, wantCode)
		}
	}

	// 1. Authentication.

	requireStatus(
		call(http.MethodGet, "/kds/tickets?station=bar", "", nil),
		http.StatusUnauthorized,
	)

	// 2. Pay-first and payment idempotency.

	order := createOrder(coffee, toast, cookie)

	if ticketCount(order.ID) != 0 || createdEvents(order.ID) != 0 {
		t.Fatal("unpaid order must not generate KDS tickets or events")
	}

	paymentKey := "kds-pay-" + uuid.NewString()

	requireStatus(payOrder(order, paymentKey), http.StatusOK)

	if got := readString(`
		SELECT payment_status
		FROM orders
		WHERE store_id = $1 AND id = $2`,
		storeID, order.ID,
	); got != "paid" {
		t.Fatalf("payment status = %q, want paid", got)
	}

	if got := ticketCount(order.ID); got != 2 {
		t.Fatalf("ticket count = %d, want 2", got)
	}

	if got := createdEvents(order.ID); got != 2 {
		t.Fatalf("ticket creation events = %d, want 2", got)
	}

	if got := orderStatus(order.ID); got != "queued" {
		t.Fatalf("order status = %q, want queued", got)
	}

	bar := ticketFor(barista, "bar", order.ID)
	kit := ticketFor(kitchen, "kitchen", order.ID)

	if len(bar.Lines) != 1 ||
		len(kit.Lines) != 1 ||
		bar.Status != service.KDSQueued ||
		kit.Status != service.KDSQueued ||
		bar.LatePayment ||
		kit.LatePayment {
		t.Fatal("expected one normal queued line per station")
	}

	// Replay the identical payment request.
	requireStatus(payOrder(order, paymentKey), http.StatusOK)

	if ticketCount(order.ID) != 2 || createdEvents(order.ID) != 2 {
		t.Fatal("payment replay generated duplicate tickets or events")
	}

	if got := readInt(`
		SELECT COUNT(*)
		FROM payments
		WHERE store_id = $1 AND order_id = $2`,
		storeID, order.ID,
	); got != 1 {
		t.Fatalf("payment count after replay = %d, want 1", got)
	}

	// 3. Products that require no preparation.

	readyOrder := createOrder(cookie)

	requireStatus(
		payOrder(readyOrder, "kds-pay-"+uuid.NewString()),
		http.StatusOK,
	)

	if orderStatus(readyOrder.ID) != "ready" ||
		ticketCount(readyOrder.ID) != 0 ||
		createdEvents(readyOrder.ID) != 0 {
		t.Fatal("non-preparation order must become ready without KDS tickets")
	}

	// 4. Station authorization.

	requireStatus(
		call(http.MethodGet, "/kds/tickets?station=kitchen", barista, nil),
		http.StatusForbidden,
	)

	requireStatus(
		call(http.MethodGet, "/kds/tickets?station=bar", kitchen, nil),
		http.StatusForbidden,
	)

	requireStatus(
		move(kitchen, bar.ID, "queued", "preparing"),
		http.StatusForbidden,
	)

	requireStatus(
		move(barista, kit.ID, "queued", "preparing"),
		http.StatusForbidden,
	)

	if ticketStatus(bar.ID) != "queued" ||
		ticketStatus(kit.ID) != "queued" {
		t.Fatal("unauthorized requests changed ticket state")
	}

	// 5. Optimistic locking and invalid transitions.

	requireConflict(
		move(barista, bar.ID, "preparing", "ready"),
		"KDS_STALE_STATUS",
	)

	requireConflict(
		move(barista, bar.ID, "queued", "served"),
		"KDS_TRANSITION_NOT_ALLOWED",
	)

	if ticketStatus(bar.ID) != "queued" {
		t.Fatal("rejected transitions changed ticket state")
	}

	mustMove(barista, bar.ID, "queued", "preparing")

	requireConflict(
		move(barista, bar.ID, "queued", "preparing"),
		"KDS_STALE_STATUS",
	)

	if got := orderStatus(order.ID); got != "preparing" {
		t.Fatalf("order status = %q, want preparing", got)
	}

	mustMove(barista, bar.ID, "preparing", "ready")

	if got := orderStatus(order.ID); got == "ready" {
		t.Fatal("order became ready before all stations finished")
	}

	mustMove(kitchen, kit.ID, "queued", "preparing")
	mustMove(kitchen, kit.ID, "preparing", "ready")

	if got := orderStatus(order.ID); got != "ready" {
		t.Fatalf("order status = %q, want ready", got)
	}

	// 6. Recall a ready ticket.

	mustMove(barista, bar.ID, "ready", "preparing")

	if got := orderStatus(order.ID); got != "preparing" {
		t.Fatalf("recalled order status = %q, want preparing", got)
	}

	mustMove(barista, bar.ID, "preparing", "ready")

	if got := orderStatus(order.ID); got != "ready" {
		t.Fatalf("recompleted order status = %q, want ready", got)
	}

	// 7. Table settlement fixture.
	// Attach an existing order to isolate settlement behavior from
	// the separate dine-in order-creation contract.

	sessionID := uuid.New()

	inStore(func(tx *sqlx.Tx) error {
		var tableID uuid.UUID

		err := tx.GetContext(ctx, &tableID, `
			INSERT INTO tables (
				store_id,
				table_number,
				qr_token
			)
			VALUES ($1, $2, $3)
			RETURNING id`,
			storeID,
			"K-"+suffix,
			"kds"+strings.ReplaceAll(sessionID.String(), "-", ""),
		)
		if err != nil {
			return err
		}

		_, err = tx.ExecContext(ctx, `
			INSERT INTO table_sessions (
				id,
				store_id,
				table_id,
				opened_via
			)
			VALUES ($1, $2, $3, 'staff')`,
			sessionID,
			storeID,
			tableID,
		)
		if err != nil {
			return err
		}

		_, err = tx.ExecContext(ctx, `
			UPDATE orders
			SET table_id = $3,
			    table_session_id = $4
			WHERE store_id = $1 AND id = $2`,
			storeID,
			order.ID,
			tableID,
			sessionID,
		)

		return err
	})

	settledAt := func() *time.Time {
		t.Helper()

		var settled *time.Time

		inStore(func(tx *sqlx.Tx) error {
			return tx.GetContext(ctx, &settled, `
				SELECT settled_at
				FROM table_sessions
				WHERE store_id = $1 AND id = $2`,
				storeID, sessionID,
			)
		})

		return settled
	}

	if settledAt() != nil {
		t.Fatal("table session settled before service completion")
	}

	mustMove(barista, bar.ID, "ready", "served")

	if settledAt() != nil || orderStatus(order.ID) == "served" {
		t.Fatal("table settled before all stations served the order")
	}

	mustMove(kitchen, kit.ID, "ready", "served")

	if orderStatus(order.ID) != "served" || settledAt() == nil {
		t.Fatal("fully served order must settle the table session")
	}

	// 8. Open-tab round and station tickets.

	coffeeBefore := stock(coffee)
	toastBefore := stock(toast)

	tabRes := call(
		http.MethodPost,
		"/pos/tabs",
		cashier,
		map[string]any{
			"idempotency_key": "kds-tab-" + uuid.NewString(),
			"table_number":    "KDS-TAB",
			"initial_items": []map[string]any{
				{"product_id": coffee, "quantity": 1},
				{"product_id": toast, "quantity": 1},
			},
		},
	)
	requireStatus(tabRes, http.StatusCreated)

	var tab struct {
		Order domain.Order `json:"order"`
	}
	decode(tabRes, &tab)

	if tab.Order.ID == uuid.Nil {
		t.Fatal("tab order ID is empty")
	}

	if ticketCount(tab.Order.ID) != 2 {
		t.Fatal("first tab round must have two station tickets")
	}

	tabBar := ticketFor(barista, "bar", tab.Order.ID)
	tabKitchen := ticketFor(kitchen, "kitchen", tab.Order.ID)

	if tabBar.RoundID == nil ||
		tabKitchen.RoundID == nil ||
		tabBar.RoundNumber == nil ||
		tabKitchen.RoundNumber == nil ||
		*tabBar.RoundID != *tabKitchen.RoundID ||
		*tabBar.RoundNumber != 1 ||
		*tabKitchen.RoundNumber != 1 {
		t.Fatal("both station tickets must belong to the same first round")
	}

	if stock(coffee) != coffeeBefore-1 ||
		stock(toast) != toastBefore-1 {
		t.Fatal("tab must reserve both component stocks")
	}

	mustMove(kitchen, tabKitchen.ID, "queued", "preparing")

	roundStatus := readString(`
		SELECT status
		FROM order_rounds
		WHERE store_id = $1 AND id = $2`,
		storeID, *tabKitchen.RoundID,
	)

	if roundStatus != "preparing" ||
		orderStatus(tab.Order.ID) != "open" {
		t.Fatal("round must progress while its parent tab remains open")
	}

	// 9. Void compensation and waste audit.

	coffeeLineID := readString(`
		SELECT id::text
		FROM order_items
		WHERE store_id = $1
		  AND order_id = $2
		  AND product_id = $3`,
		storeID, tab.Order.ID, coffee,
	)

	toastLineID := readString(`
		SELECT id::text
		FROM order_items
		WHERE store_id = $1
		  AND order_id = $2
		  AND product_id = $3`,
		storeID, tab.Order.ID, toast,
	)

	voidRes := call(
		http.MethodPost,
		fmt.Sprintf("/pos/orders/%s/void", tab.Order.ID),
		cashier,
		map[string]any{
			"reason": "Test customer cancelled",
			"pin":    pin,
		},
	)
	requireStatus(voidRes, http.StatusOK)

	if got := stock(coffee); got != coffeeBefore {
		t.Fatalf(
			"unstarted coffee stock = %d, want %d",
			got, coffeeBefore,
		)
	}

	if got := stock(toast); got != toastBefore-1 {
		t.Fatalf(
			"started toast stock = %d, want %d",
			got, toastBefore-1,
		)
	}

	if ticketStatus(tabBar.ID) != "cancelled" ||
		ticketStatus(tabKitchen.ID) != "cancelled" {
		t.Fatal("void must cancel both station tickets")
	}

	if got := readInt(`
		SELECT COUNT(*)
		FROM kds_tickets
		WHERE store_id = $1
		  AND order_id = $2
		  AND status <> 'cancelled'`,
		storeID, tab.Order.ID,
	); got != 0 {
		t.Fatalf("non-cancelled tickets after void = %d, want 0", got)
	}

	// Exactly one successful void audit.
	if got := readInt(`
		SELECT COUNT(*)
		FROM audit_logs
		WHERE store_id = $1
		  AND action = 'VOID_ORDER'
		  AND metadata->>'order_id' = $2`,
		storeID, tab.Order.ID.String(),
	); got != 1 {
		t.Fatalf("void audit count = %d, want 1", got)
	}

	wasted := readString(`
		SELECT metadata->>'wasted_lines'
		FROM audit_logs
		WHERE store_id = $1
		  AND action = 'VOID_ORDER'
		  AND metadata->>'order_id' = $2`,
		storeID, tab.Order.ID.String(),
	)

	var wastedLines []json.RawMessage

	if err := json.Unmarshal([]byte(wasted), &wastedLines); err != nil {
		t.Fatalf("decode wasted lines: %v", err)
	}

	if len(wastedLines) != 1 ||
		!strings.Contains(string(wastedLines[0]), toastLineID) ||
		strings.Contains(string(wastedLines[0]), coffeeLineID) {
		t.Fatal("only the started kitchen line must be recorded as waste")
	}

	// Cancelled tickets cannot return to the preparation queue.

	res := move(barista, tabBar.ID, "cancelled", "preparing")

	if res.Code >= 200 && res.Code < 300 {
		t.Fatal("cancelled ticket must not be reopened")
	}

	if ticketStatus(tabBar.ID) != "cancelled" {
		t.Fatal("rejected transition changed cancelled ticket")
	}

	if stock(coffee) != coffeeBefore ||
		stock(toast) != toastBefore-1 {
		t.Fatal("rejected transition changed inventory")
	}
}
