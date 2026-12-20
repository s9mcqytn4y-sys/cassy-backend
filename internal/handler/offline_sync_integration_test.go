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

// TestOfflineSyncIntegration verifies ADR-005 offline synchronization:
// historical pricing, payment integrity, idempotency, owner review,
// inventory compensation, local printing, closed-shift amendments,
// promotion snapshots, PIN failure audit, and device authorization.
//
// Run against a disposable, fully migrated integration database.
func TestOfflineSyncIntegration(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TEST_APP_DATABASE_URL"))
	migratorDSN := strings.TrimSpace(
		os.Getenv("TEST_MIGRATOR_DATABASE_URL"),
	)

	if dsn == "" || migratorDSN == "" {
		t.Skip("integration database URLs not configured")
	}

	ctx, cancel := context.WithTimeout(
		t.Context(),
		120*time.Second,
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

	// Isolated tenant and staff fixtures.

	suffix := uuid.NewString()[:8]
	slug := "offline-" + suffix
	foreignSlug := "offline-foreign-" + suffix

	const pin = "482913"

	ownerEmail := "owner." + suffix + "@example.test"
	cashierEmail := "cashier." + suffix + "@example.test"
	foreignEmail := "foreign." + suffix + "@example.test"

	storeID, ownerID, err := service.BootstrapStore(
		ctx,
		migratorDB,
		service.BootstrapStoreInput{
			Slug:       slug,
			StoreName:  "Offline Integration Cafe",
			OwnerName:  "Test Owner",
			OwnerEmail: ownerEmail,
			PIN:        pin,
		},
	)
	if err != nil {
		t.Fatalf("bootstrap store: %v", err)
	}

	if _, err := migratorDB.ExecContext(ctx, `UPDATE stores SET enabled_payment_methods = '["cash", "static_qris"]'::jsonb
		WHERE id = $1`, storeID); err != nil {
		t.Fatalf("enable cash and static QRIS for the fixture: %v", err)
	}

	foreignID, _, err := service.BootstrapStore(
		ctx,
		migratorDB,
		service.BootstrapStoreInput{
			Slug:       foreignSlug,
			StoreName:  "Foreign Integration Cafe",
			OwnerName:  "Foreign Owner",
			OwnerEmail: foreignEmail,
			PIN:        pin,
		},
	)
	if err != nil {
		t.Fatalf("bootstrap foreign store: %v", err)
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
			cashierEmail,
		)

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

	orders := service.NewOrderService(db, orderRepo)
	payments := service.NewPaymentService(
		db, paymentRepo, orderRepo, nil,
	)

	dh := handler.NewDeviceHandler(
		service.NewDeviceService(
			db,
			service.NewCatalogService(db),
		),
	)

	oh := handler.NewOfflineHandler(
		service.NewOfflineSyncService(db, orders, payments),
	)

	sh := handler.NewShiftHandler(service.NewShiftService(db))
	ch := handler.NewCatalogHandler(service.NewCatalogService(db))
	ph := handler.NewPrintHandler(service.NewPrintService(db))

	pos := handler.NewPOSHandler(
		orders,
		payments,
		service.NewSettingsService(db),
	)

	r := gin.New()

	r.POST("/login", ah.Login)

	r.POST("/pos/drawers", ah.RequirePermission(rbac.CashDrawerManage), sh.CreateDrawer)
	r.POST("/pos/shifts", ah.RequireStaff(), sh.OpenShift)
	r.POST("/pos/shifts/:id/force-close", ah.RequirePermission(rbac.ShiftForceClose), sh.ForceCloseShift)
	r.POST("/pos/shifts/:id/close", ah.RequirePermission(rbac.ShiftClose), sh.CloseShift)
	r.GET("/pos/shifts/:id/z-report", ah.RequireStaff(), sh.GetZReport)

	r.POST("/store/devices", ah.RequirePermission(rbac.DeviceManage), dh.RegisterDevice)
	r.POST("/store/devices/:id/revoke", ah.RequirePermission(rbac.DeviceManage), dh.RevokeDevice)
	r.GET("/device/catalog", dh.Catalog)
	r.POST("/device/offline-orders/sync", oh.Sync)

	r.GET("/store/offline-submissions", ah.RequirePermission(rbac.DeviceManage), oh.ListSubmissions)
	r.POST("/store/offline-submissions/:id/resolve", ah.RequirePermission(rbac.DeviceManage), oh.ResolveSubmission)

	r.POST("/catalog/products", ah.RequirePermission(rbac.CatalogManage), ch.CreateProduct)
	r.POST("/catalog/promotions", ah.RequirePermission(rbac.CatalogManage), ch.CreatePromotion)
	r.PATCH("/catalog/promotions/:id", ah.RequirePermission(rbac.CatalogManage), ch.UpdatePromotion)

	r.POST("/pos/orders", ah.RequireStaff(), pos.CreateOrder)

	r.POST("/store/printers", ah.RequirePermission(rbac.StoreSettingsManage), ph.CreatePrinter)
	r.PATCH("/store/printers/:id", ah.RequirePermission(rbac.StoreSettingsManage), ph.UpdatePrinter)

	// HTTP and database helpers.

	request := func(
		requestCtx context.Context,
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
			requestCtx,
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

	call := func(
		method, path, authz string,
		body any,
	) *httptest.ResponseRecorder {
		t.Helper()

		return request(ctx, method, path, authz, body)
	}

	requireStatus := func(res *httptest.ResponseRecorder, want int) {
		t.Helper()

		if res.Code != want {
			t.Fatalf("HTTP status=%d, want=%d", res.Code, want)
		}
	}

	decode := func(res *httptest.ResponseRecorder, dst any) {
		t.Helper()

		if err := json.Unmarshal(res.Body.Bytes(), dst); err != nil {
			t.Fatalf("decode response: %v", err)
		}
	}

	get := func(dst any, query string, args ...any) {
		t.Helper()

		inStore(func(tx *sqlx.Tx) error {
			return tx.GetContext(ctx, dst, query, args...)
		})
	}

	count := func(query string, args ...any) int {
		t.Helper()

		var n int
		get(&n, query, args...)

		return n
	}

	login := func(
		storeSlug, email, credential string,
	) (string, uuid.UUID) {
		t.Helper()

		body := map[string]string{
			"store_slug": storeSlug,
			"email":      email,
			"pin":        pin,
		}

		if credential != "" {
			body["device_credential"] = credential
		}

		res := call(http.MethodPost, "/login", "", body)
		requireStatus(res, http.StatusOK)

		var session struct {
			AccessToken string `json:"access_token"`
			Staff       struct {
				ID uuid.UUID `json:"id"`
			} `json:"staff"`
		}

		decode(res, &session)

		if session.AccessToken == "" || session.Staff.ID == uuid.Nil {
			t.Fatal("incomplete staff session")
		}

		return "Bearer " + session.AccessToken, session.Staff.ID
	}

	owner, authenticatedOwnerID := login(slug, ownerEmail, "")

	if authenticatedOwnerID != ownerID {
		t.Fatal("authenticated owner differs from tenant fixture")
	}

	foreignOwner, _ := login(foreignSlug, foreignEmail, "")

	// Device registration.

	prefix := "O" + strings.ToUpper(suffix[:3])

	res := call(
		http.MethodPost,
		"/store/devices",
		owner,
		map[string]any{
			"name":   "Offline Integration Device",
			"prefix": prefix,
		},
	)
	requireStatus(res, http.StatusCreated)

	var device service.Device
	decode(res, &device)

	if device.ID == uuid.Nil || device.Credential == "" {
		t.Fatal("device registration returned incomplete credentials")
	}

	deviceAuth := "Device " + device.Credential

	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(
			context.Background(),
			10*time.Second,
		)
		defer cleanupCancel()

		rec := request(
			cleanupCtx,
			http.MethodPost,
			"/store/devices/"+device.ID.String()+"/revoke",
			owner,
			nil,
		)

		if rec.Code < 200 || rec.Code >= 300 {
			t.Errorf("revoke test device: HTTP %d", rec.Code)
		}
	})

	cashier, cashierID := login(
		slug,
		cashierEmail,
		device.Credential,
	)

	openShift := func(token, name string) domain.Shift {
		t.Helper()

		res := call(
			http.MethodPost,
			"/pos/drawers",
			owner,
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
			token,
			map[string]any{
				"drawer_id":     drawer.ID,
				"opening_float": 0,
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

		return opened.Shift
	}

	shift := openShift(cashier, "Laci Offline "+suffix)

	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(
			context.Background(),
			10*time.Second,
		)
		defer cleanupCancel()

		rec := request(
			cleanupCtx,
			http.MethodPost,
			fmt.Sprintf("/pos/shifts/%s/force-close", shift.ID),
			owner,
			map[string]any{
				"reason": "Offline integration cleanup",
			},
		)

		if rec.Code < 200 || rec.Code >= 300 {
			t.Errorf("close test shift: HTTP %d", rec.Code)
		}
	})

	// Catalog fixtures.

	newProduct := func(
		name, station string,
		price int64,
		tracked bool,
		stock int,
	) uuid.UUID {
		t.Helper()

		body := map[string]any{
			"name":         name + " " + suffix,
			"product_type": "ready_to_serve",
			"prep_station": station,
			"track_stock":  tracked,
			"variants": []map[string]any{
				{
					"name":       "Reguler",
					"price":      price,
					"is_default": true,
				},
			},
		}

		if tracked {
			body["stock_quantity"] = stock
		}

		res := call(
			http.MethodPost,
			"/catalog/products",
			owner,
			body,
		)
		requireStatus(res, http.StatusCreated)

		var product struct {
			ID uuid.UUID `json:"id"`
		}
		decode(res, &product)

		if product.ID == uuid.Nil {
			t.Fatal("empty product ID")
		}

		return product.ID
	}

	catalogVersion := func() string {
		t.Helper()

		res := call(
			http.MethodGet,
			"/device/catalog",
			deviceAuth,
			nil,
		)
		requireStatus(res, http.StatusOK)

		var catalog struct {
			Version string `json:"catalog_version"`
			Prefix  string `json:"device_prefix"`
		}
		decode(res, &catalog)

		if catalog.Version == "" || catalog.Prefix != prefix {
			t.Fatal("invalid device catalog response")
		}

		return catalog.Version
	}

	americano := newProduct(
		"Americano",
		"none",
		12345,
		false,
		0,
	)

	croissant := newProduct(
		"Croissant",
		"kitchen",
		20000,
		false,
		0,
	)

	// Obtain a genuine server-issued historical pricing snapshot.

	oldVersion := catalogVersion()

	inStore(func(tx *sqlx.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE product_variants
			SET price = 15000
			WHERE store_id = $1 AND product_id = $2`,
			storeID, americano,
		)
		if err != nil {
			return err
		}

		return nil
	})

	// The runtime role can only insert and read catalog snapshots.
	aged, err := migratorDB.ExecContext(ctx, `
		UPDATE catalog_versions
		SET first_served_at = NOW() - INTERVAL '30 hours'
		WHERE store_id = $1 AND version = $2`,
		storeID, oldVersion,
	)
	if err != nil {
		t.Fatalf("age offline pricing fixture: %v", err)
	}
	if count, err := aged.RowsAffected(); err != nil || count != 1 {
		t.Fatalf("aged %d pricing snapshots, want 1: %v", count, err)
	}

	currentVersion := catalogVersion()

	if currentVersion == oldVersion {
		t.Fatal("catalog version did not change after repricing")
	}

	seq := 0

	newOrder := func(
		mutate func(map[string]any),
	) map[string]any {
		seq++

		body := map[string]any{
			"client_order_id":      uuid.NewString(),
			"offline_queue_number": fmt.Sprintf("%s-%03d", prefix, seq),
			"offline_created_at":   time.Now(),
			"cashier_id":           cashierID,
			"shift_id":             shift.ID,
			"catalog_version":      currentVersion,
			"order_type":           "takeaway",
			"customer_name":        "Offline Test Customer",
			"items": []map[string]any{
				{"product_id": americano, "quantity": 2},
			},
			"payment": map[string]any{
				"method":               "cash",
				"cash_tendered_amount": 1_000_000,
			},
		}

		if mutate != nil {
			mutate(body)
		}

		return body
	}

	type result struct {
		ClientOrderID uuid.UUID  `json:"client_order_id"`
		Status        string     `json:"status"`
		Reason        string     `json:"reason"`
		OrderID       *uuid.UUID `json:"order_id"`
		OrderNumber   string     `json:"order_number"`
	}

	syncOrders := func(body map[string]any) []result {
		t.Helper()

		res := call(
			http.MethodPost,
			"/device/offline-orders/sync",
			deviceAuth,
			body,
		)
		requireStatus(res, http.StatusOK)

		var out struct {
			Results []result `json:"results"`
		}
		decode(res, &out)

		return out.Results
	}

	acceptedID := func(
		got result,
		submitted map[string]any,
	) uuid.UUID {
		t.Helper()

		if got.ClientOrderID.String() != submitted["client_order_id"] {
			t.Fatal("sync result refers to an incorrect client order")
		}

		if got.Status != "accepted" ||
			got.OrderID == nil ||
			*got.OrderID == uuid.Nil ||
			got.OrderNumber == "" {
			t.Fatalf("expected accepted offline order with identity: status=%q reason=%q", got.Status, got.Reason)
		}

		return *got.OrderID
	}

	// 1. Historical pricing and cash/static QRIS synchronization.

	snapOrder := newOrder(func(o map[string]any) {
		o["catalog_version"] = oldVersion
	})

	qrisOrder := newOrder(func(o map[string]any) {
		o["payment"] = map[string]any{
			"method":    "static_qris",
			"reference": "QR-REF-" + suffix,
		}

		o["offline_created_at"] = time.Now().Add(-time.Minute)
	})

	batch := map[string]any{
		"orders": []any{snapOrder, qrisOrder},
	}

	accepted := syncOrders(batch)

	if len(accepted) != 2 {
		t.Fatalf("sync results=%d, want=2", len(accepted))
	}

	cashOrderID := acceptedID(accepted[0], snapOrder)
	qrisOrderID := acceptedID(accepted[1], qrisOrder)

	if cashOrderID == qrisOrderID ||
		accepted[0].OrderNumber == accepted[1].OrderNumber {
		t.Fatal("distinct offline orders must have unique official identities")
	}

	var historical struct {
		Origin   string `db:"origin"`
		Subtotal int64  `db:"subtotal_amount"`
		Delta    int64  `db:"price_delta"`
		Stale    bool   `db:"stale_catalog"`
		Number   string `db:"offline_queue_number"`
		Paid     string `db:"payment_status"`
		ShiftID  string `db:"shift_id"`
	}

	get(&historical, `
		SELECT
			origin,
			subtotal_amount,
			price_delta,
			stale_catalog,
			offline_queue_number,
			payment_status,
			shift_id
		FROM orders
		WHERE store_id = $1 AND id = $2`,
		storeID, cashOrderID,
	)

	if historical.Origin != "offline" ||
		historical.Subtotal != 24690 ||
		historical.Delta == 0 ||
		!historical.Stale ||
		historical.Number != snapOrder["offline_queue_number"] ||
		historical.Paid != "paid" ||
		historical.ShiftID != shift.ID.String() {
		t.Fatalf("unexpected historical pricing result: %+v", historical)
	}

	var unreconciled bool

	get(&unreconciled, `
		SELECT offline_unreconciled
		FROM payments
		WHERE store_id = $1 AND order_id = $2`,
		storeID, qrisOrderID,
	)

	if !unreconciled {
		t.Fatal("offline static QRIS must remain unreconciled")
	}

	// 2. Replay the entire batch without duplicate financial writes.

	for i := 0; i < 2; i++ {
		replayed := syncOrders(batch)

		if len(replayed) != 2 {
			t.Fatal("replayed batch returned an incorrect result count")
		}

		if acceptedID(replayed[0], snapOrder) != cashOrderID ||
			acceptedID(replayed[1], qrisOrder) != qrisOrderID ||
			replayed[0].OrderNumber != accepted[0].OrderNumber ||
			replayed[1].OrderNumber != accepted[1].OrderNumber {
			t.Fatal("replay generated different official order identities")
		}
	}

	for _, tc := range []struct {
		submission map[string]any
		orderID    uuid.UUID
		cashRows   int
	}{
		{snapOrder, cashOrderID, 1},
		{qrisOrder, qrisOrderID, 0},
	} {
		orderCount := count(`
			SELECT COUNT(*)
			FROM orders
			WHERE store_id = $1 AND client_order_id = $2`,
			storeID, tc.submission["client_order_id"],
		)

		paymentCount := count(`
			SELECT COUNT(*)
			FROM payments
			WHERE store_id = $1 AND order_id = $2`,
			storeID, tc.orderID,
		)

		cashCount := count(`
			SELECT COUNT(*)
			FROM cash_movements
			WHERE store_id = $1 AND order_id = $2`,
			storeID, tc.orderID,
		)

		if orderCount != 1 ||
			paymentCount != 1 ||
			cashCount != tc.cashRows {
			t.Fatalf(
				"unexpected financial cardinality: orders=%d payments=%d cash=%d",
				orderCount, paymentCount, cashCount,
			)
		}
	}

	// 3. Rejected submissions remain available for owner review.

	discount := newOrder(func(o map[string]any) {
		o["discount_bps"] = 9000
	})

	unknown := newOrder(func(o map[string]any) {
		o["catalog_version"] = strings.Repeat("0", 64)
	})

	badPrefix := newOrder(func(o map[string]any) {
		o["offline_queue_number"] = "ZZ-001"
	})

	noReference := newOrder(func(o map[string]any) {
		o["payment"] = map[string]any{
			"method": "static_qris",
		}
	})

	noVerifier := newOrder(func(o map[string]any) {
		o["cashier_id"] = ownerID
	})

	rejectedOrders := []any{
		discount,
		unknown,
		badPrefix,
		noReference,
		noVerifier,
	}

	rejected := syncOrders(map[string]any{
		"orders": rejectedOrders,
	})

	if len(rejected) != len(rejectedOrders) {
		t.Fatal("incorrect rejected result count")
	}

	for i, got := range rejected {
		submission := rejectedOrders[i].(map[string]any)

		if got.ClientOrderID.String() != submission["client_order_id"] ||
			got.Status != "rejected" ||
			got.Reason == "" ||
			got.OrderID != nil {
			t.Fatalf("invalid rejection result at index %d", i)
		}

		if count(`
			SELECT COUNT(*)
			FROM orders
			WHERE store_id = $1 AND client_order_id = $2`,
			storeID, submission["client_order_id"],
		) != 0 {
			t.Fatal("rejected submission created an order")
		}
	}

	if !strings.Contains(rejected[0].Reason, "batas diskon") ||
		!strings.Contains(rejected[4].Reason, "verifier") {
		t.Fatal("rejection reasons do not identify their violated rules")
	}

	if got := count(`
		SELECT COUNT(*)
		FROM offline_order_submissions
		WHERE store_id = $1
		  AND device_id = $2
		  AND status = 'rejected'`,
		storeID, device.ID,
	); got != len(rejectedOrders) {
		t.Fatalf("persisted rejections=%d, want=%d", got, len(rejectedOrders))
	}

	var policyRejected, versionRejected uuid.UUID

	get(&policyRejected, `
		SELECT id
		FROM offline_order_submissions
		WHERE store_id = $1 AND client_order_id = $2`,
		storeID, noVerifier["client_order_id"],
	)

	get(&versionRejected, `
		SELECT id
		FROM offline_order_submissions
		WHERE store_id = $1 AND client_order_id = $2`,
		storeID, unknown["client_order_id"],
	)

	// 4. Owner resolution and authorization.

	requireStatus(
		call(http.MethodGet, "/store/offline-submissions", cashier, nil),
		http.StatusForbidden,
	)

	list := call(
		http.MethodGet,
		"/store/offline-submissions",
		owner,
		nil,
	)
	requireStatus(list, http.StatusOK)

	if !strings.Contains(list.Body.String(), policyRejected.String()) ||
		!strings.Contains(list.Body.String(), `"device_prefix":"`+prefix+`"`) {
		t.Fatal("owner review queue omitted the rejected device submission")
	}

	resolve := func(
		token string,
		id uuid.UUID,
		decision, note string,
	) *httptest.ResponseRecorder {
		t.Helper()

		body := map[string]any{
			"decision": decision,
		}

		if note != "" {
			body["note"] = note
		}

		return call(
			http.MethodPost,
			"/store/offline-submissions/"+id.String()+"/resolve",
			token,
			body,
		)
	}

	requireStatus(
		resolve(cashier, policyRejected, "accept", "Unauthorized"),
		http.StatusForbidden,
	)

	foreignReview := resolve(
		foreignOwner,
		policyRejected,
		"accept",
		"Foreign review",
	)

	if foreignReview.Code != http.StatusForbidden &&
		foreignReview.Code != http.StatusNotFound {
		t.Fatal("cross-tenant submission resolution was not rejected")
	}

	requireStatus(
		resolve(owner, versionRejected, "accept", ""),
		http.StatusUnprocessableEntity,
	)

	res = resolve(
		owner,
		policyRejected,
		"accept",
		"Owner verified offline transaction",
	)
	requireStatus(res, http.StatusOK)

	if !strings.Contains(res.Body.String(), "resolved_accepted") ||
		!strings.Contains(res.Body.String(), "order_number") {
		t.Fatal("owner acceptance did not create an official order")
	}

	requireStatus(
		resolve(owner, versionRejected, "reject", ""),
		http.StatusUnprocessableEntity,
	)

	requireStatus(
		resolve(owner, versionRejected, "reject", "Catalog snapshot unavailable"),
		http.StatusOK,
	)

	requireStatus(
		resolve(owner, versionRejected, "reject", "Repeated decision"),
		http.StatusConflict,
	)

	requireStatus(
		resolve(owner, policyRejected, "accept", "Repeated decision"),
		http.StatusConflict,
	)

	if got := count(`
		SELECT COUNT(*)
		FROM audit_logs
		WHERE store_id = $1
		  AND action = 'OFFLINE_ORDER_RESOLVED'
		  AND metadata::jsonb->>'submission_id' IN ($2, $3)`,
		storeID, policyRejected.String(), versionRejected.String(),
	); got != 2 {
		t.Fatalf("resolution audits=%d, want=2", got)
	}

	if got := count(`
		SELECT COUNT(*)
		FROM orders
		WHERE store_id = $1 AND client_order_id = $2`,
		storeID, noVerifier["client_order_id"],
	); got != 1 {
		t.Fatalf("resolved accepted orders=%d, want=1", got)
	}

	if got := count(`
		SELECT COUNT(*)
		FROM orders
		WHERE store_id = $1 AND client_order_id = $2`,
		storeID, unknown["client_order_id"],
	); got != 0 {
		t.Fatal("owner-rejected submission created an order")
	}

	// 5. Offline overselling and online stock protection.

	stockProduct := newProduct(
		"Tracked Stock",
		"none",
		10000,
		true,
		1,
	)

	onlineOrder := func(quantity int) *httptest.ResponseRecorder {
		return call(
			http.MethodPost,
			"/pos/orders",
			cashier,
			map[string]any{
				"idempotency_key": "stock-" + uuid.NewString(),
				"order_type":      "takeaway",
				"items": []map[string]any{
					{
						"product_id": stockProduct,
						"quantity":   quantity,
					},
				},
			},
		)
	}

	requireClientError := func(res *httptest.ResponseRecorder) {
		t.Helper()

		if res.Code < 400 || res.Code >= 500 {
			t.Fatalf("expected client rejection, got HTTP %d", res.Code)
		}
	}

	requireClientError(onlineOrder(2))

	stockVersion := catalogVersion()

	oversoldOrder := newOrder(func(o map[string]any) {
		o["catalog_version"] = stockVersion
		o["items"] = []map[string]any{
			{"product_id": stockProduct, "quantity": 3},
		}
	})

	results := syncOrders(map[string]any{
		"orders": []any{oversoldOrder},
	})

	if len(results) != 1 {
		t.Fatal("unexpected oversold order result count")
	}

	oversoldID := acceptedID(results[0], oversoldOrder)

	var balance int
	var audited string

	get(&balance, `
		SELECT stock_quantity
		FROM products
		WHERE store_id = $1 AND id = $2`,
		storeID, stockProduct,
	)

	oversoldLines := count(`
		SELECT COUNT(*)
		FROM order_items
		WHERE store_id = $1
		  AND order_id = $2
		  AND oversold`,
		storeID, oversoldID,
	)

	get(&audited, `
		SELECT metadata::jsonb->>'oversold_lines'
		FROM audit_logs
		WHERE store_id = $1
		  AND action = 'OFFLINE_ORDER_SYNCED'
		  AND reference_id = $2`,
		storeID, results[0].ClientOrderID.String(),
	)

	if balance != -2 || oversoldLines != 1 || audited != "1" {
		t.Fatalf(
			"stock=%d oversold=%d audited=%q",
			balance, oversoldLines, audited,
		)
	}

	var view struct {
		Catalog struct {
			Products []struct {
				ID        uuid.UUID `json:"id"`
				Available bool      `json:"available"`
				Stock     *int      `json:"stock_quantity"`
			} `json:"products"`
		} `json:"catalog"`
	}

	res = call(http.MethodGet, "/device/catalog", deviceAuth, nil)
	requireStatus(res, http.StatusOK)
	decode(res, &view)

	found := false

	for _, product := range view.Catalog.Products {
		if product.ID != stockProduct {
			continue
		}

		found = true

		if product.Available || product.Stock == nil || *product.Stock != -2 {
			t.Fatal("negative stock must appear unavailable with its actual balance")
		}
	}

	if !found {
		t.Fatal("tracked product missing from device catalog")
	}

	requireClientError(onlineOrder(1))

	// 6. Local printing must not create duplicate server print jobs.

	res = call(
		http.MethodPost,
		"/store/printers",
		owner,
		map[string]any{
			"name":    "Dapur " + suffix,
			"station": "kitchen",
		},
	)
	requireStatus(res, http.StatusCreated)

	var printer struct {
		ID uuid.UUID `json:"id"`
	}
	decode(res, &printer)

	if printer.ID == uuid.Nil {
		t.Fatal("empty printer ID")
	}

	kitchenVersion := catalogVersion()

	kitchenOrder := func(local bool) map[string]any {
		return newOrder(func(o map[string]any) {
			o["catalog_version"] = kitchenVersion
			o["printed_locally"] = local
			o["items"] = []map[string]any{
				{"product_id": croissant, "quantity": 1},
			}
		})
	}

	localOrder := kitchenOrder(true)
	serverOrder := kitchenOrder(false)

	printBatch := map[string]any{
		"orders": []any{localOrder, serverOrder},
	}

	results = syncOrders(printBatch)

	if len(results) != 2 {
		t.Fatal("unexpected print batch result count")
	}

	localID := acceptedID(results[0], localOrder)
	serverID := acceptedID(results[1], serverOrder)

	// Replaying the batch must not enqueue another print job.
	replayedPrint := syncOrders(printBatch)

	if len(replayedPrint) != 2 ||
		acceptedID(replayedPrint[0], localOrder) != localID ||
		acceptedID(replayedPrint[1], serverOrder) != serverID {
		t.Fatal("print batch replay changed order identities")
	}

	printCount := func(orderID uuid.UUID) int {
		return count(`
			SELECT COUNT(*)
			FROM print_jobs
			WHERE store_id = $1
			  AND order_id = $2
			  AND printer_id = $3`,
			storeID, orderID, printer.ID,
		)
	}

	if printCount(localID) != 0 || printCount(serverID) != 1 {
		t.Fatal("incorrect local/server print job cardinality")
	}

	// 7. Historical promotion pricing.

	promoProduct := newProduct(
		"Promo Offline",
		"none",
		20000,
		false,
		0,
	)

	res = call(
		http.MethodPost,
		"/catalog/promotions",
		owner,
		map[string]any{
			"name":        "Offline 50% " + suffix,
			"kind":        "percent",
			"value":       5000,
			"product_ids": []uuid.UUID{promoProduct},
		},
	)
	requireStatus(res, http.StatusCreated)

	var promo struct {
		ID uuid.UUID `json:"id"`
	}
	decode(res, &promo)

	if promo.ID == uuid.Nil {
		t.Fatal("empty promotion ID")
	}

	promoVersion := catalogVersion()

	requireStatus(
		call(
			http.MethodPatch,
			"/catalog/promotions/"+promo.ID.String(),
			owner,
			map[string]any{"is_active": false},
		),
		http.StatusOK,
	)

	currentVersion = catalogVersion()

	if currentVersion == promoVersion {
		t.Fatal("promotion deactivation did not change catalog version")
	}

	promoOrder := newOrder(func(o map[string]any) {
		o["catalog_version"] = promoVersion
		o["items"] = []map[string]any{
			{"product_id": promoProduct, "quantity": 1},
		}
	})

	results = syncOrders(map[string]any{
		"orders": []any{promoOrder},
	})

	if len(results) != 1 {
		t.Fatal("unexpected promotion sync result count")
	}

	promoOrderID := acceptedID(results[0], promoOrder)

	var subtotal int64

	get(&subtotal, `
		SELECT subtotal_amount
		FROM orders
		WHERE store_id = $1 AND id = $2`,
		storeID, promoOrderID,
	)

	if subtotal != 10000 {
		t.Fatalf("snapshot promotion subtotal=%d, want=10000", subtotal)
	}

	// 8. Late orders amend their original closed shift.

	ownerDeviceSession, lateCashierID := login(
		slug,
		ownerEmail,
		device.Credential,
	)

	lateShift := openShift(
		ownerDeviceSession,
		"Laci Telat "+suffix,
	)

	takenAt := time.Now()

	closeShift := func() *httptest.ResponseRecorder {
		return call(
			http.MethodPost,
			fmt.Sprintf("/pos/shifts/%s/close", lateShift.ID),
			ownerDeviceSession,
			map[string]any{"counted_cash": 0},
		)
	}

	syncOrders(map[string]any{
		"orders":            []any{},
		"pending_shift_ids": []uuid.UUID{lateShift.ID},
	})

	res = closeShift()
	requireStatus(res, http.StatusConflict)

	if !strings.Contains(res.Body.String(), "SHIFT_PENDING_OFFLINE_ORDERS") {
		t.Fatal("shift closure must reject pending offline transactions")
	}

	syncOrders(map[string]any{
		"orders":            []any{},
		"pending_shift_ids": []uuid.UUID{},
	})

	requireStatus(closeShift(), http.StatusOK)

	lateOrder := newOrder(func(o map[string]any) {
		o["shift_id"] = lateShift.ID
		o["cashier_id"] = lateCashierID
		o["offline_created_at"] = takenAt
	})

	lateBatch := map[string]any{
		"orders": []any{lateOrder},
	}

	results = syncOrders(lateBatch)

	if len(results) != 1 {
		t.Fatal("unexpected late order result count")
	}

	lateOrderID := acceptedID(results[0], lateOrder)

	replayedLate := syncOrders(lateBatch)

	if len(replayedLate) != 1 ||
		acceptedID(replayedLate[0], lateOrder) != lateOrderID {
		t.Fatal("late order replay changed its official identity")
	}

	var paymentShift string
	var totalAmount int64

	get(&paymentShift, `
		SELECT shift_id
		FROM payments
		WHERE store_id = $1 AND order_id = $2`,
		storeID, lateOrderID,
	)

	get(&totalAmount, `
		SELECT total_amount
		FROM orders
		WHERE store_id = $1 AND id = $2`,
		storeID, lateOrderID,
	)

	if paymentShift != lateShift.ID.String() {
		t.Fatal("late payment was assigned to the wrong shift")
	}

	var z struct {
		Amended           bool   `json:"amended"`
		LateOfflineOrders int    `json:"late_offline_orders"`
		LateOfflineAmount int64  `json:"late_offline_amount"`
		ExpectedCash      *int64 `json:"expected_cash"`
		CountedCash       *int64 `json:"counted_cash"`
	}

	res = call(
		http.MethodGet,
		fmt.Sprintf("/pos/shifts/%s/z-report", lateShift.ID),
		owner,
		nil,
	)
	requireStatus(res, http.StatusOK)
	decode(res, &z)

	if !z.Amended ||
		z.LateOfflineOrders != 1 ||
		z.LateOfflineAmount != totalAmount ||
		z.ExpectedCash == nil ||
		z.CountedCash == nil ||
		*z.ExpectedCash != 0 ||
		*z.CountedCash != 0 {
		t.Fatal("Z-report amendment must preserve original closure figures")
	}

	// 9. Offline PIN failure audit.

	syncOrders(map[string]any{
		"orders": []any{},
		"pin_failures": []any{
			map[string]any{
				"user_id":  cashierID,
				"at":       time.Now(),
				"attempts": 5,
				"locked":   true,
			},
		},
	})

	if got := count(`
		SELECT COUNT(*)
		FROM audit_logs
		WHERE store_id = $1
		  AND action = 'DEVICE_PIN_FAILED'
		  AND reference_id = $2`,
		storeID, device.ID.String(),
	); got != 1 {
		t.Fatalf("offline PIN failure audits=%d, want=1", got)
	}

	// 10. Device authorization and tenant isolation.

	forged := strings.Replace(
		device.Credential,
		storeID.String(),
		foreignID.String(),
		1,
	)

	// Credentials may not contain a plain-text tenant identifier.
	if forged == device.Credential {
		forged += "-tampered"
	}

	unauthorizedOrder := newOrder(nil)

	for _, authz := range []string{
		"",
		"Device " + forged,
		cashier,
	} {
		requireStatus(
			call(
				http.MethodPost,
				"/device/offline-orders/sync",
				authz,
				map[string]any{
					"orders": []any{unauthorizedOrder},
				},
			),
			http.StatusUnauthorized,
		)
	}

	if got := count(`
		SELECT COUNT(*)
		FROM orders
		WHERE store_id = $1 AND client_order_id = $2`,
		storeID, unauthorizedOrder["client_order_id"],
	); got != 0 {
		t.Fatal("unauthorized synchronization created an order")
	}

	if got := count(`
		SELECT COUNT(*)
		FROM offline_order_submissions
		WHERE store_id = $1 AND client_order_id = $2`,
		storeID, unauthorizedOrder["client_order_id"],
	); got != 0 {
		t.Fatal("unauthorized synchronization persisted a submission")
	}
}
