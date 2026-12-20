package handler_test

import (
	"bytes"
	"context"
	"encoding/base64"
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

// TestPrintQueueIntegration verifies station routing, payment idempotency,
// concurrent claims, retries, leases, dead-letter handling, token security,
// direct LAN printers, open-tab rounds, and audited reprints.
func TestPrintQueueIntegration(t *testing.T) {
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

	suffix := uuid.NewString()[:6]
	slug := "print-" + suffix
	ownerEmail := "owner." + suffix + "@example.test"
	cashierEmail := "cashier." + suffix + "@example.test"

	storeID, _, err := service.BootstrapStore(
		ctx,
		migratorDB,
		service.BootstrapStoreInput{
			Slug:       slug,
			StoreName:  "Kafe Print Test",
			OwnerName:  "Owner Test",
			OwnerEmail: ownerEmail,
			PIN:        ownerPIN,
		},
	)
	if err != nil {
		t.Fatalf("bootstrap store: %v", err)
	}

	// The test requires six printer configurations.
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

	cashierID := uuid.New()
	americano := uuid.New()
	croissant := uuid.New()

	pinHash, err := auth.HashPIN(cashierPIN)
	if err != nil {
		t.Fatal(err)
	}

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

		products := []struct {
			id      uuid.UUID
			name    string
			station string
			price   int64
		}{
			{americano, "Americano", "bar", 20000},
			{croissant, "Croissant", "kitchen", 25000},
		}

		for _, p := range products {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO products (
					id, store_id, name, base_price,
					product_type, prep_station,
					is_available, track_stock
				)
				VALUES (
					$1, $2, $3, $4,
					'ready_to_serve', $5, true, false
				)
			`, p.id, storeID, p.name, p.price, p.station); err != nil {
				return err
			}

			if _, err := tx.ExecContext(ctx, `
				INSERT INTO product_variants (
					store_id, product_id, name, price, is_default
				)
				VALUES ($1, $2, 'Reguler', $3, true)
			`, storeID, p.id, p.price); err != nil {
				return err
			}
		}

		return nil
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

	sh := handler.NewShiftHandler(service.NewShiftService(db))
	ph := handler.NewPrintHandler(service.NewPrintService(db))

	tabs := handler.NewTabHandler(
		service.NewTabService(
			db,
			postgres.NewTabRepository(),
			orderRepo,
		),
	)

	const (
		loginPath      = "/api/v1/auth/staff/login"
		drawerPath     = "/api/v1/pos/drawers"
		shiftPath      = "/api/v1/pos/shifts"
		orderPath      = "/api/v1/pos/orders"
		tabPath        = "/api/v1/pos/tabs"
		posPrinterPath = "/api/v1/pos/printers"
		printerPath    = "/api/v1/store/printers"
		agentPath      = "/api/v1/print-agent/jobs"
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

	r.POST(
		orderPath+"/:id/reprint",
		ah.RequirePermission(rbac.OrderPOSCreate),
		ph.Reprint,
	)

	r.POST(
		tabPath,
		ah.RequirePermission(rbac.TabManage),
		tabs.OpenTab,
	)

	r.GET(
		posPrinterPath,
		ah.RequireStaff(),
		ph.ListPosPrinters,
	)

	printers := r.Group(
		printerPath,
		ah.RequirePermission(rbac.StoreSettingsManage),
	)

	printers.GET("", ph.ListPrinters)
	printers.POST("", ph.CreatePrinter)
	printers.PATCH("/:id", ph.UpdatePrinter)
	printers.POST("/:id/rotate-token", ph.RotateToken)

	r.POST(agentPath+"/claim", ph.Claim)
	r.POST(agentPath+"/:id/ack", ph.Ack)

	newRequest := func(method, path, authorization string, body any) *http.Request {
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

		if authorization != "" {
			req.Header.Set("Authorization", authorization)
		}

		return req
	}

	serve := func(req *http.Request) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	call := func(
		method, path, authorization string,
		body any,
	) *httptest.ResponseRecorder {
		t.Helper()

		return serve(newRequest(method, path, authorization, body))
	}

	expect := func(res *httptest.ResponseRecorder, want int) {
		t.Helper()

		if res.Code != want {
			t.Fatalf("status = %d, want %d", res.Code, want)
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

	execOne := func(query string, args ...any) {
		t.Helper()

		inStore(func(tx *sqlx.Tx) error {
			result, err := tx.ExecContext(ctx, query, args...)
			if err != nil {
				return err
			}

			n, err := result.RowsAffected()
			if err != nil {
				return err
			}

			if n != 1 {
				t.Errorf("affected rows = %d, want 1", n)
			}

			return nil
		})
	}

	owner := login(ownerEmail, ownerPIN)
	cashier := login(cashierEmail, cashierPIN)

	// 1. Printer authorization and input validation.
	expect(
		call(http.MethodGet, printerPath, "", nil),
		http.StatusUnauthorized,
	)

	expect(
		call(
			http.MethodPost,
			printerPath,
			cashier,
			map[string]any{"name": "Bar", "station": "bar"},
		),
		http.StatusForbidden,
	)

	invalidPrinters := []map[string]any{
		{"name": "X", "station": "bar", "paper_width_mm": 70},
		{"name": "X", "station": "receipt"},
		{"name": "X", "station": "label", "label_height_mm": 5},
		{"name": "X", "station": "bar", "copies": 6},
		{"name": "X", "station": "bar", "lan_address": "8.8.8.8"},
		{"name": "X", "station": "bar", "lan_address": "192.168.1.50:70000"},
		{"name": "X", "station": "label", "lan_address": "192.168.1.50"},
	}

	for _, body := range invalidPrinters {
		expect(
			call(http.MethodPost, printerPath, owner, body),
			http.StatusUnprocessableEntity,
		)
	}

	var agentTokens []string

	newPrinter := func(body map[string]any) service.Printer {
		t.Helper()

		res := call(http.MethodPost, printerPath, owner, body)
		expect(res, http.StatusCreated)

		var p service.Printer
		decode(res, &p)

		if p.ID == uuid.Nil {
			t.Fatal("printer ID is empty")
		}

		if p.AgentToken != "" {
			agentTokens = append(agentTokens, p.AgentToken)
		}

		t.Cleanup(func() {
			cleanupCtx, cleanupCancel := context.WithTimeout(
				context.Background(),
				10*time.Second,
			)
			defer cleanupCancel()

			req := newRequest(
				http.MethodPatch,
				printerPath+"/"+p.ID.String(),
				owner,
				map[string]bool{"is_active": false},
			).WithContext(cleanupCtx)

			if res := serve(req); res.Code != http.StatusOK {
				t.Errorf("printer cleanup: status=%d", res.Code)
			}
		})

		return p
	}

	bar := newPrinter(map[string]any{
		"name":    "Bar",
		"station": "bar",
		"copies":  2,
		"footer":  "Bar utama",
	})

	kitchen := newPrinter(map[string]any{
		"name":           "Dapur",
		"station":        "kitchen",
		"paper_width_mm": 80,
	})

	checker := newPrinter(map[string]any{
		"name":    "Checker",
		"station": "checker",
	})

	label := newPrinter(map[string]any{
		"name":    "Label",
		"station": "label",
	})

	tabletKitchen := newPrinter(map[string]any{
		"name":        "Dapur Tablet",
		"station":     "kitchen",
		"lan_address": " 192.168.1.60 ",
	})

	receipt := newPrinter(map[string]any{
		"name":        "Struk",
		"station":     "receipt",
		"lan_address": "10.0.0.7:9101",
	})

	if tabletKitchen.LanAddress == nil ||
		*tabletKitchen.LanAddress != "192.168.1.60:9100" ||
		receipt.LanAddress == nil ||
		*receipt.LanAddress != "10.0.0.7:9101" {
		t.Fatal("printer addresses were not normalized correctly")
	}

	if bar.Format != "escpos" ||
		bar.PaperWidthMM != 58 ||
		label.Format != "tspl" ||
		label.PaperWidthMM != 40 ||
		label.LabelHeightMM == nil ||
		*label.LabelHeightMM != 30 {
		t.Fatal("invalid station-specific printer defaults")
	}

	for _, p := range []service.Printer{bar, kitchen, checker, label} {
		if p.AgentToken == "" ||
			!strings.HasPrefix(p.AgentToken, storeID.String()+".") {
			t.Fatal("invalid agent token")
		}
	}

	assertNoTokens := func(res *httptest.ResponseRecorder) {
		t.Helper()

		if strings.Contains(res.Body.String(), `"agent_token"`) {
			t.Fatal("printer listing exposes agent_token")
		}

		for _, token := range agentTokens {
			if strings.Contains(res.Body.String(), token) {
				t.Fatal("printer listing exposes a credential")
			}
		}
	}

	res := call(http.MethodGet, printerPath, owner, nil)
	expect(res, http.StatusOK)
	assertNoTokens(res)

	// 2. Direct LAN printer discovery.
	listDirectPrinters := func() map[uuid.UUID]bool {
		t.Helper()

		res := call(http.MethodGet, posPrinterPath, cashier, nil)

		expect(res, http.StatusOK)
		assertNoTokens(res)

		var body struct {
			Printers []service.Printer `json:"printers"`
		}

		decode(res, &body)

		out := make(map[uuid.UUID]bool)

		for _, p := range body.Printers {
			if p.LanAddress == nil || out[p.ID] {
				t.Fatal("invalid direct printer listing")
			}

			out[p.ID] = true
		}

		return out
	}

	direct := listDirectPrinters()

	if len(direct) != 2 ||
		!direct[tabletKitchen.ID] ||
		!direct[receipt.ID] {
		t.Fatal("unexpected direct LAN printer set")
	}

	updatePrinter := func(id uuid.UUID, body map[string]any) {
		t.Helper()

		expect(
			call(
				http.MethodPatch,
				printerPath+"/"+id.String(),
				owner,
				body,
			),
			http.StatusOK,
		)
	}

	updatePrinter(tabletKitchen.ID, map[string]any{
		"lan_address": "",
	})

	if listDirectPrinters()[tabletKitchen.ID] {
		t.Fatal("cleared LAN printer is still listed for tablets")
	}

	updatePrinter(tabletKitchen.ID, map[string]any{
		"lan_address": "192.168.1.60",
	})

	if !listDirectPrinters()[tabletKitchen.ID] {
		t.Fatal("restored LAN printer is missing")
	}

	// 3. Open a cashier shift.
	res = call(http.MethodPost, drawerPath, owner, map[string]any{
		"name": "Laci Print",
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

	// 4. Create an unpaid order.
	res = call(http.MethodPost, orderPath, cashier, map[string]any{
		"idempotency_key": uuid.NewString(),
		"order_type":      "takeaway",
		"customer_name":   "Pelanggan Test",
		"items": []map[string]any{
			{"product_id": americano, "quantity": 2},
			{"product_id": croissant, "quantity": 1},
		},
	})

	expect(res, http.StatusCreated)

	var created struct {
		Order domain.Order `json:"order"`
	}

	decode(res, &created)

	order := created.Order

	if order.ID == uuid.Nil ||
		order.TotalAmount <= 0 ||
		order.QueueNumber == "" {
		t.Fatal("invalid order")
	}

	type jobRow struct {
		ID        uuid.UUID `db:"id"`
		PrinterID uuid.UUID `db:"printer_id"`
		Kind      string    `db:"kind"`
		Payload   []byte    `db:"payload"`
		Status    string    `db:"status"`
		Attempts  int       `db:"attempts"`
	}

	jobs := func(reprints bool) map[uuid.UUID]jobRow {
		t.Helper()

		var rows []jobRow

		inStore(func(tx *sqlx.Tx) error {
			return tx.SelectContext(ctx, &rows, `
				SELECT id, printer_id, kind, payload, status, attempts
				FROM print_jobs
				WHERE store_id = $1
				  AND order_id = $2
				  AND (reprinted_by_user_id IS NOT NULL) = $3
			`, storeID, order.ID, reprints)
		})

		out := make(map[uuid.UUID]jobRow)

		for _, job := range rows {
			if _, exists := out[job.PrinterID]; exists {
				t.Fatal("duplicate print job for one printer")
			}

			out[job.PrinterID] = job
		}

		return out
	}

	if len(jobs(false)) != 0 {
		t.Fatal("unpaid order produced print jobs")
	}

	// 5. Payment replay must not duplicate original print jobs.
	payKey := uuid.NewString()

	for i := 0; i < 2; i++ {
		expect(
			call(
				http.MethodPost,
				orderPath+"/"+order.ID.String()+"/payments",
				cashier,
				map[string]any{
					"idempotency_key":      payKey,
					"method":               "cash",
					"cash_tendered_amount": order.TotalAmount,
					"drawer_id":            drawer.ID,
				},
			),
			http.StatusOK,
		)
	}

	original := jobs(false)

	if len(original) != 4 {
		t.Fatalf("original print jobs=%d, want 4", len(original))
	}

	for _, p := range []service.Printer{bar, kitchen, checker, label} {
		job, exists := original[p.ID]

		if !exists ||
			job.ID == uuid.Nil ||
			job.Status != "pending" ||
			job.Attempts != 0 ||
			len(job.Payload) == 0 {
			t.Fatal("missing or invalid original print job")
		}
	}

	b := string(original[bar.ID].Payload)
	k := string(original[kitchen.ID].Payload)
	c := string(original[checker.ID].Payload)
	l := string(original[label.ID].Payload)

	if original[bar.ID].Kind != "ticket" ||
		!strings.Contains(b, "2x Americano") ||
		strings.Contains(b, "Croissant") ||
		strings.Count(b, "Bar utama") != 2 {
		t.Fatal("invalid bar ticket routing or copy count")
	}

	if !strings.Contains(k, "DAPUR") ||
		!strings.Contains(k, "Croissant") ||
		strings.Contains(k, "Americano") {
		t.Fatal("invalid kitchen ticket routing")
	}

	if original[checker.ID].Kind != "checker" ||
		!strings.Contains(c, "Americano") ||
		!strings.Contains(c, "Croissant") {
		t.Fatal("checker ticket must contain every order line")
	}

	if original[label.ID].Kind != "label" ||
		strings.Count(l, "PRINT 1,1") != 2 ||
		!strings.Contains(l, order.QueueNumber+"  2/2") {
		t.Fatal("invalid label quantity or numbering")
	}

	for _, payload := range []string{b, k, c, l} {
		if strings.Contains(payload, "Rp") {
			t.Fatal("operational print job exposes product prices")
		}
	}

	// 6. Agent authentication and concurrent claim.
	claim := func(token string) *httptest.ResponseRecorder {
		t.Helper()

		return call(
			http.MethodPost,
			agentPath+"/claim",
			"Printer "+token,
			nil,
		)
	}

	ack := func(
		token string,
		jobID uuid.UUID,
		status, message string,
	) *httptest.ResponseRecorder {
		t.Helper()

		body := map[string]string{"status": status}

		if message != "" {
			body["error"] = message
		}

		return call(
			http.MethodPost,
			agentPath+"/"+jobID.String()+"/ack",
			"Printer "+token,
			body,
		)
	}

	decodeJob := func(
		res *httptest.ResponseRecorder,
		want jobRow,
		format string,
		attempts int,
	) service.AgentJob {
		t.Helper()

		expect(res, http.StatusOK)

		var job service.AgentJob
		decode(res, &job)

		payload, err := base64.StdEncoding.DecodeString(job.Payload)
		if err != nil {
			t.Fatalf("invalid Base64 print payload: %v", err)
		}

		if job.ID != want.ID ||
			job.Format != format ||
			job.Kind != want.Kind ||
			job.Attempts != attempts ||
			!bytes.Equal(payload, want.Payload) {
			t.Fatal("claimed job does not match its persisted representation")
		}

		return job
	}

	events := func(event string, jobID uuid.UUID) int {
		t.Helper()

		var count int

		inStore(func(tx *sqlx.Tx) error {
			return tx.GetContext(ctx, &count, `
				SELECT COUNT(*)
				FROM outbox_events
				WHERE store_id = $1
				  AND event_type = $2
				  AND aggregate_id = $3
			`, storeID, event, jobID.String())
		})

		return count
	}

	expect(
		call(http.MethodPost, agentPath+"/claim", "", nil),
		http.StatusUnauthorized,
	)

	expect(
		claim(storeID.String()+"."+bar.ID.String()+".wrong"),
		http.StatusUnauthorized,
	)

	requests := make([]*http.Request, 8)

	for i := range requests {
		requests[i] = newRequest(
			http.MethodPost,
			agentPath+"/claim",
			"Printer "+bar.AgentToken,
			nil,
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

	claimed := 0

	for _, res := range results {
		switch res.Code {
		case http.StatusOK:
			decodeJob(res, original[bar.ID], "escpos", 1)
			claimed++

		case http.StatusNoContent:
			// Another agent owns the active lease.

		default:
			t.Fatalf("unexpected concurrent claim status=%d", res.Code)
		}
	}

	if claimed != 1 {
		t.Fatalf("successful concurrent claims=%d, want 1", claimed)
	}

	barJob := original[bar.ID]

	// Another printer must not acknowledge the claimed job.
	expect(
		ack(kitchen.AgentToken, barJob.ID, "printed", ""),
		http.StatusNotFound,
	)

	if events("print_job.printed", barJob.ID) != 0 {
		t.Fatal("unauthorized acknowledgement produced an event")
	}

	// Repeated successful acknowledgement must be a no-op.
	for i := 0; i < 2; i++ {
		expect(
			ack(bar.AgentToken, barJob.ID, "printed", ""),
			http.StatusNoContent,
		)
	}

	if job := jobs(false)[bar.ID]; job.Status != "printed" ||
		job.Attempts != 1 ||
		events("print_job.printed", job.ID) != 1 {
		t.Fatal("printed job acknowledgement is not idempotent")
	}

	expect(claim(bar.AgentToken), http.StatusNoContent)

	// 7. Exercise all five failed printing attempts.
	kitchenJob := original[kitchen.ID]

	for attempt := 1; attempt <= 5; attempt++ {
		decodeJob(
			claim(kitchen.AgentToken),
			kitchenJob,
			"escpos",
			attempt,
		)

		expect(
			ack(
				kitchen.AgentToken,
				kitchenJob.ID,
				"failed",
				"paper out",
			),
			http.StatusNoContent,
		)

		persisted := jobs(false)[kitchen.ID]

		if persisted.Attempts != attempt {
			t.Fatalf("persisted attempts=%d, want %d",
				persisted.Attempts, attempt)
		}

		if attempt == 5 {
			if persisted.Status != "dead" ||
				events("print_job.failed", kitchenJob.ID) != 1 {
				t.Fatal("fifth failure must dead-letter the job once")
			}

			break
		}

		if persisted.Status != "pending" {
			t.Fatal("recoverable print failure must return to pending")
		}

		if events("print_job.failed", kitchenJob.ID) != 0 {
			t.Fatal("recoverable retry emitted a terminal failure event")
		}

		// Retry must not be immediately available.
		expect(claim(kitchen.AgentToken), http.StatusNoContent)

		// Advance only the retry schedule, not the attempt counter.
		execOne(`
			UPDATE print_jobs
			SET next_attempt_at = NOW() - INTERVAL '1 second'
			WHERE store_id = $1 AND id = $2
		`, storeID, kitchenJob.ID)
	}

	expect(claim(kitchen.AgentToken), http.StatusNoContent)

	// 8. Verify lease expiration and reclaim.
	checkerJob := original[checker.ID]

	decodeJob(
		claim(checker.AgentToken),
		checkerJob,
		"escpos",
		1,
	)

	expect(claim(checker.AgentToken), http.StatusNoContent)

	execOne(`
		UPDATE print_jobs
		SET claimed_at = NOW() - INTERVAL '2 minutes'
		WHERE store_id = $1 AND id = $2
	`, storeID, checkerJob.ID)

	decodeJob(
		claim(checker.AgentToken),
		checkerJob,
		"escpos",
		2,
	)

	expect(
		ack(checker.AgentToken, checkerJob.ID, "printed", ""),
		http.StatusNoContent,
	)

	if events("print_job.printed", checkerJob.ID) != 1 {
		t.Fatal("lease recovery produced duplicate printed events")
	}

	// 9. Token rotation and printer deactivation.
	expect(
		call(
			http.MethodPost,
			printerPath+"/"+label.ID.String()+"/rotate-token",
			cashier,
			nil,
		),
		http.StatusForbidden,
	)

	res = call(
		http.MethodPost,
		printerPath+"/"+label.ID.String()+"/rotate-token",
		owner,
		nil,
	)

	expect(res, http.StatusOK)

	var rotated service.Printer
	decode(res, &rotated)

	if rotated.AgentToken == "" ||
		rotated.AgentToken == label.AgentToken {
		t.Fatal("printer token rotation failed")
	}

	agentTokens = append(agentTokens, rotated.AgentToken)

	expect(claim(label.AgentToken), http.StatusUnauthorized)

	decodeJob(
		claim(rotated.AgentToken),
		original[label.ID],
		"tspl",
		1,
	)

	updatePrinter(label.ID, map[string]any{
		"is_active": false,
	})

	expect(claim(rotated.AgentToken), http.StatusUnauthorized)

	// 10. Reprint routing and audit.
	reprintPath := orderPath + "/" + order.ID.String() + "/reprint"

	expect(
		call(
			http.MethodPost,
			reprintPath,
			cashier,
			map[string]string{"kind": "receipt"},
		),
		http.StatusUnprocessableEntity,
	)

	expect(
		call(
			http.MethodPost,
			reprintPath,
			"",
			map[string]string{"kind": "ticket"},
		),
		http.StatusUnauthorized,
	)

	res = call(
		http.MethodPost,
		reprintPath,
		cashier,
		map[string]string{"kind": "ticket"},
	)

	expect(res, http.StatusAccepted)

	var reprintResponse struct {
		Jobs int `json:"jobs"`
	}

	decode(res, &reprintResponse)

	if reprintResponse.Jobs != 2 {
		t.Fatalf("reprint jobs=%d, want 2", reprintResponse.Jobs)
	}

	reprints := jobs(true)

	if len(reprints) != 2 {
		t.Fatalf("persisted reprints=%d, want 2", len(reprints))
	}

	for _, p := range []service.Printer{bar, kitchen} {
		job, exists := reprints[p.ID]

		if !exists ||
			job.ID == original[p.ID].ID ||
			job.Kind != "ticket" ||
			job.Status != "pending" ||
			!strings.Contains(string(job.Payload), "CETAK ULANG") {
			t.Fatal("invalid reprint job")
		}
	}

	expect(
		call(
			http.MethodPost,
			reprintPath,
			cashier,
			map[string]string{"kind": "label"},
		),
		http.StatusConflict,
	)

	var auditCount int

	inStore(func(tx *sqlx.Tx) error {
		return tx.GetContext(ctx, &auditCount, `
			SELECT COUNT(*)
			FROM audit_logs
			WHERE store_id = $1
			  AND action = 'PRINT_REPRINT'
			  AND reference_id = $2
			  AND actor_id = $3
		`, storeID, order.ID.String(), cashierID)
	})

	if auditCount != 1 {
		t.Fatalf("reprint audit count=%d, want 1", auditCount)
	}

	// Reprints must not modify original job history.
	finalOriginal := jobs(false)

	for printerID, before := range original {
		after, exists := finalOriginal[printerID]

		if !exists ||
			before.ID != after.ID ||
			!bytes.Equal(before.Payload, after.Payload) {
			t.Fatal("reprint modified original print history")
		}
	}

	// 11. Open-tab initial round prints table and round information.
	tableNumber := "P" + suffix

	res = call(http.MethodPost, tabPath, cashier, map[string]any{
		"idempotency_key": uuid.NewString(),
		"table_number":    tableNumber,
		"initial_items": []map[string]any{
			{"product_id": americano, "quantity": 1},
		},
	})

	expect(res, http.StatusCreated)

	var tab struct {
		Order domain.Order `json:"order"`
	}

	decode(res, &tab)

	if tab.Order.ID == uuid.Nil {
		t.Fatal("open tab returned empty order ID")
	}

	var payloads [][]byte

	inStore(func(tx *sqlx.Tx) error {
		return tx.SelectContext(ctx, &payloads, `
			SELECT payload
			FROM print_jobs
			WHERE store_id = $1
			  AND order_id = $2
			  AND printer_id = $3
			  AND round_id IS NOT NULL
		`, storeID, tab.Order.ID, bar.ID)
	})

	if len(payloads) != 1 ||
		!strings.Contains(string(payloads[0]), "MEJA "+tableNumber) ||
		!strings.Contains(string(payloads[0]), "Ronde") {
		t.Fatal("invalid initial open-tab round ticket")
	}

	// 12. Printer credentials remain absent from listing responses.
	res = call(http.MethodGet, printerPath, owner, nil)
	expect(res, http.StatusOK)
	assertNoTokens(res)

	assertNoTokens(
		call(http.MethodGet, posPrinterPath, cashier, nil),
	)
}
