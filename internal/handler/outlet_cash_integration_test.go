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

// TestIntegrationOutletCash verifies V13 petty cash governance,
// atomic expense limits, single-use approvals, ledger integrity,
// drawer transfers, role authorization, and configurable blind count.
//
// Run against a disposable integration database.
func TestIntegrationOutletCash(t *testing.T) {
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
		pin          = "482913"
		dailyLimit   = 50000
		openingFloat = 150000

		movementPath = "/pos/outlet-cash/movements"
		summaryPath  = "/pos/outlet-cash"
	)

	suffix := uuid.NewString()[:8]
	slug := "outlet-" + suffix

	email := func(name string) string {
		return name + ".outlet." + suffix + "@example.test"
	}

	storeID, ownerID, err := service.BootstrapStore(
		ctx,
		migratorDB,
		service.BootstrapStoreInput{
			Slug:       slug,
			StoreName:  "Kafe Outlet",
			OwnerName:  "Pemilik Outlet",
			OwnerEmail: email("owner"),
			PIN:        pin,
		},
	)
	if err != nil {
		t.Fatalf("bootstrap store: %v", err)
	}

	inStore := func(fn func(tx *sqlx.Tx) error) {
		t.Helper()

		if err := database.WithTenantTx(ctx, db, storeID, fn); err != nil {
			t.Fatalf("tenant transaction: %v", err)
		}
	}

	inStore(func(tx *sqlx.Tx) error {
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

	authSvc := service.NewAuthService(
		db,
		postgres.NewAuthRepository(),
		uuid.NewString()+uuid.NewString(),
		policy,
	)

	ah := handler.NewAuthHandler(authSvc)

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

	sh := handler.NewShiftHandler(
		service.NewShiftService(db),
	)

	aph := handler.NewApprovalHandler(
		service.NewApprovalService(db, ops),
	)

	oh := handler.NewOutletCashHandler(
		service.NewOutletCashService(db),
	)

	r := gin.New()

	r.PATCH("/store/settings", ah.RequirePermission(rbac.StoreSettingsManage), pos.UpdateSettings)

	r.POST("/login", ah.Login)
	r.POST("/pos/drawers", ah.RequirePermission(rbac.CashDrawerManage), sh.CreateDrawer)
	r.POST("/pos/shifts", ah.RequireStaff(), sh.OpenShift)
	r.POST("/pos/shifts/:id/force-close", ah.RequirePermission(rbac.ShiftForceClose), sh.ForceCloseShift)
	r.GET("/pos/shifts/:id/x-report", ah.RequireStaff(), sh.GetXReport)

	r.POST("/pos/approvals", ah.RequireStaff(), aph.Create)
	r.POST("/approvals/:id/approve", ah.RequirePermission(rbac.ApprovalDecide), aph.Approve)

	r.GET(summaryPath, ah.RequirePermission(rbac.CashMovementCreate), oh.Summary)
	r.POST(movementPath, ah.RequirePermission(rbac.CashMovementCreate), oh.Record)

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

	login := func(who string) string {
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

		var session struct {
			AccessToken string `json:"access_token"`
		}
		decode(res, &session)

		if session.AccessToken == "" {
			t.Fatal("login returned an empty access token")
		}

		return session.AccessToken
	}

	owner := login("owner")
	cashier := login("cashier")
	barista := login("barista")

	record := func(
		token string,
		body map[string]any,
	) *httptest.ResponseRecorder {
		t.Helper()

		return call(
			http.MethodPost,
			movementPath,
			token,
			body,
		)
	}

	summary := func() service.OutletCashSummary {
		t.Helper()

		res := call(http.MethodGet, summaryPath, owner, nil)
		requireStatus(res, http.StatusOK)

		var out service.OutletCashSummary
		decode(res, &out)

		return out
	}

	ledgerCount := func() int {
		t.Helper()

		var n int

		inStore(func(tx *sqlx.Tx) error {
			return tx.GetContext(ctx, &n, `
				SELECT COUNT(*)
				FROM outlet_cash_movements
				WHERE store_id = $1`,
				storeID,
			)
		})

		return n
	}

	requireBalance := func(balance, expenses int64) {
		t.Helper()

		got := summary()

		if got.Balance != balance || got.ExpensesToday != expenses {
			t.Fatalf(
				"balance=%d expenses=%d; want=%d/%d",
				got.Balance,
				got.ExpensesToday,
				balance,
				expenses,
			)
		}
	}

	// A rejected operation must not alter the financial ledger.

	requireUnchanged := func(
		before service.OutletCashSummary,
		beforeCount int,
	) {
		t.Helper()

		after := summary()

		if after.Balance != before.Balance ||
			after.ExpensesToday != before.ExpensesToday ||
			after.RemainingToday != before.RemainingToday ||
			ledgerCount() != beforeCount {
			t.Fatal("rejected operation mutated outlet cash state")
		}
	}

	expense := func(
		amount int64,
		category, note string,
	) map[string]any {
		return map[string]any{
			"movement_type": "expense",
			"amount":        amount,
			"category":      category,
			"note":          note,
		}
	}

	// Concurrent requests use pre-encoded immutable request bodies.
	// Assertions remain in the main test goroutine.

	concurrentRecord := func(
		token string,
		bodies ...map[string]any,
	) []*httptest.ResponseRecorder {
		t.Helper()

		encoded := make([][]byte, len(bodies))

		for i, body := range bodies {
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("encode concurrent request: %v", err)
			}
			encoded[i] = raw
		}

		start := make(chan struct{})
		done := make(
			chan *httptest.ResponseRecorder,
			len(encoded),
		)

		for _, raw := range encoded {
			go func(data []byte) {
				<-start

				req := httptest.NewRequestWithContext(
					ctx,
					http.MethodPost,
					movementPath,
					bytes.NewReader(data),
				)

				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer "+token)

				rec := httptest.NewRecorder()
				r.ServeHTTP(rec, req)

				done <- rec
			}(raw)
		}

		close(start)

		results := make(
			[]*httptest.ResponseRecorder,
			0,
			len(encoded),
		)

		for range encoded {
			select {
			case rec := <-done:
				results = append(results, rec)
			case <-ctx.Done():
				t.Fatalf(
					"concurrent requests timed out: %v",
					ctx.Err(),
				)
			}
		}

		return results
	}

	// 1. Store settings and default opening float.

	requireClientError(
		call(
			http.MethodPatch,
			"/store/settings",
			owner,
			map[string]any{
				"outlet_daily_expense_limit": -1,
			},
		),
	)

	requireStatus(
		call(
			http.MethodPatch,
			"/store/settings",
			cashier,
			map[string]any{
				"outlet_daily_expense_limit": 999999,
			},
		),
		http.StatusForbidden,
	)

	requireStatus(
		call(
			http.MethodPatch,
			"/store/settings",
			owner,
			map[string]any{
				"outlet_daily_expense_limit": dailyLimit,
				"default_opening_float":      openingFloat,
				"cashier_sees_expected_cash": false,
			},
		),
		http.StatusOK,
	)

	res := call(
		http.MethodPost,
		"/pos/drawers",
		owner,
		map[string]any{
			"name": "Laci Outlet " + suffix,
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
			"drawer_id": drawer.ID,
		},
	)
	requireStatus(res, http.StatusCreated)

	var opened struct {
		Shift domain.Shift `json:"shift"`
	}
	decode(res, &opened)

	if opened.Shift.ID == uuid.Nil ||
		opened.Shift.OpeningFloat != openingFloat {
		t.Fatal("shift must use the configured default opening float")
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
				"reason": "Outlet integration cleanup",
			},
		)

		if rec.Code < 200 || rec.Code >= 300 {
			t.Errorf("close test shift: HTTP %d", rec.Code)
		}
	})

	requireBalance(0, 0)

	// 2. RBAC and owner-only top-ups.

	before := summary()
	beforeCount := ledgerCount()

	requireStatus(
		record(cashier, map[string]any{
			"movement_type": "top_up",
			"amount":        100000,
			"note":          "Unauthorized top-up",
		}),
		http.StatusForbidden,
	)

	requireStatus(
		record(barista, expense(1000, "other", "Unauthorized")),
		http.StatusForbidden,
	)

	requireStatus(
		record("", expense(1000, "other", "Unauthenticated")),
		http.StatusUnauthorized,
	)

	requireStatus(
		call(http.MethodGet, summaryPath, barista, nil),
		http.StatusForbidden,
	)

	requireStatus(
		call(http.MethodGet, summaryPath, "", nil),
		http.StatusUnauthorized,
	)

	requireUnchanged(before, beforeCount)

	requireStatus(
		record(owner, map[string]any{
			"movement_type": "top_up",
			"amount":        200000,
			"note":          "Modal kas kecil",
		}),
		http.StatusCreated,
	)

	requireBalance(200000, 0)

	// 3. Valid expense and field validation.

	res = record(
		cashier,
		expense(30000, "ingredients", "Susu 2 liter"),
	)
	requireStatus(res, http.StatusCreated)

	var recorded service.OutletCashSummary
	decode(res, &recorded)

	if recorded.RecordedMovement == nil ||
		recorded.Balance != 170000 ||
		recorded.ExpensesToday != 30000 ||
		recorded.RemainingToday != 20000 {
		t.Fatal("incorrect outlet expense summary")
	}

	invalidExpenses := []struct {
		field string
		body  map[string]any
	}{
		{
			"category",
			expense(1000, "hiburan", "Invalid category"),
		},
		{
			"note",
			expense(1000, "other", " "),
		},
		{
			"amount",
			expense(0, "other", "Zero amount"),
		},
		{
			"amount",
			expense(-1000, "other", "Negative amount"),
		},
	}

	for _, tc := range invalidExpenses {
		before := summary()
		beforeCount := ledgerCount()

		res := record(cashier, tc.body)

		requireStatus(
			res,
			http.StatusUnprocessableEntity,
		)

		if !strings.Contains(res.Body.String(), `"`+tc.field+`"`) {
			t.Fatalf("validation response omitted field %q", tc.field)
		}

		requireUnchanged(before, beforeCount)
	}

	// 4. Atomic daily-limit enforcement.
	//
	// Remaining allowance = Rp20.000.
	// Two concurrent Rp20.000 expenses must not both succeed.

	beforeCount = ledgerCount()

	results := concurrentRecord(
		cashier,
		expense(20000, "ingredients", "Concurrent expense A"),
		expense(20000, "ingredients", "Concurrent expense B"),
	)

	var accepted, rejected int

	for _, rec := range results {
		if rec.Code == http.StatusCreated {
			accepted++
			continue
		}

		requireError(
			rec,
			"OUTLET_EXPENSE_APPROVAL_REQUIRED",
		)

		rejected++
	}

	if accepted != 1 || rejected != 1 {
		t.Fatalf(
			"daily limit race: accepted=%d rejected=%d",
			accepted, rejected,
		)
	}

	requireBalance(150000, 50000)

	if ledgerCount() != beforeCount+1 {
		t.Fatal("concurrent expenses produced incorrect ledger entries")
	}

	if summary().RemainingToday != 0 {
		t.Fatal("daily allowance must be exhausted")
	}

	// 5. Approval must match both amount and category.

	over := expense(
		30000,
		"ingredients",
		"Kopi 1 kg",
	)

	before = summary()
	beforeCount = ledgerCount()

	requireError(
		record(cashier, over),
		"OUTLET_EXPENSE_APPROVAL_REQUIRED",
	)

	requireUnchanged(before, beforeCount)

	res = call(
		http.MethodPost,
		"/pos/approvals",
		cashier,
		map[string]any{
			"action": "outlet_expense",
			"reason": "Kopi habis",
			"params": map[string]any{
				"amount":   30000,
				"category": "ingredients",
			},
		},
	)
	requireStatus(res, http.StatusCreated)

	var approval service.Approval
	decode(res, &approval)

	if approval.ID == uuid.Nil ||
		approval.Amount != 30000 ||
		approval.ReferenceLabel != "Kas outlet" {
		t.Fatal("incorrect outlet expense approval")
	}

	approvePath := fmt.Sprintf(
		"/approvals/%s/approve",
		approval.ID,
	)

	requireStatus(
		call(
			http.MethodPost,
			approvePath,
			barista,
			map[string]any{"pin": pin},
		),
		http.StatusForbidden,
	)

	requireStatus(
		call(
			http.MethodPost,
			approvePath,
			owner,
			map[string]any{"pin": pin},
		),
		http.StatusOK,
	)

	// Approving a request alone must not spend cash.
	requireUnchanged(before, beforeCount)

	wrongCategory := expense(
		30000,
		"other",
		"Incorrect approval category",
	)
	wrongCategory["approval_id"] = approval.ID

	requireError(
		record(cashier, wrongCategory),
		"APPROVAL_INVALID",
	)

	requireUnchanged(before, beforeCount)

	wrongAmount := expense(
		30001,
		"ingredients",
		"Incorrect approval amount",
	)
	wrongAmount["approval_id"] = approval.ID

	requireError(
		record(cashier, wrongAmount),
		"APPROVAL_INVALID",
	)

	requireUnchanged(before, beforeCount)

	// 6. Concurrent consumption of a single-use approval.

	approvedExpense := expense(
		30000,
		"ingredients",
		"Kopi 1 kg",
	)
	approvedExpense["approval_id"] = approval.ID

	results = concurrentRecord(
		cashier,
		approvedExpense,
		approvedExpense,
	)

	accepted, rejected = 0, 0

	for _, rec := range results {
		if rec.Code == http.StatusCreated {
			accepted++
			continue
		}

		requireClientError(rec)
		rejected++
	}

	if accepted != 1 || rejected != 1 {
		t.Fatalf(
			"approval race: accepted=%d rejected=%d",
			accepted, rejected,
		)
	}

	requireBalance(120000, 80000)

	if ledgerCount() != beforeCount+1 {
		t.Fatal("single approval generated multiple ledger entries")
	}

	var approvedBy uuid.UUID
	var approvalMovements int

	inStore(func(tx *sqlx.Tx) error {
		if err := tx.GetContext(ctx, &approvedBy, `
			SELECT approved_by
			FROM outlet_cash_movements
			WHERE store_id = $1
			  AND approval_id = $2`,
			storeID,
			approval.ID,
		); err != nil {
			return err
		}

		return tx.GetContext(ctx, &approvalMovements, `
			SELECT COUNT(*)
			FROM outlet_cash_movements
			WHERE store_id = $1
			  AND approval_id = $2`,
			storeID,
			approval.ID,
		)
	})

	if approvedBy != ownerID || approvalMovements != 1 {
		t.Fatal("ledger must identify exactly one owner-approved expense")
	}

	before = summary()
	beforeCount = ledgerCount()

	requireClientError(
		record(cashier, approvedExpense),
	)

	requireUnchanged(before, beforeCount)

	// 7. Even the owner cannot overspend available outlet funds.

	before = summary()
	beforeCount = ledgerCount()

	requireError(
		record(owner, expense(
			1_000_000,
			"other",
			"Insufficient outlet balance",
		)),
		"OUTLET_INSUFFICIENT_FUNDS",
	)

	requireUnchanged(before, beforeCount)

	// 8. Drawer transfers must produce matching ledger movements.

	drawerCash := func() (cashIn, paidOut int64) {
		t.Helper()

		inStore(func(tx *sqlx.Tx) error {
			return tx.QueryRowxContext(ctx, `
				SELECT
					COALESCE(
						SUM(amount) FILTER (
							WHERE movement_type = 'cash_in'
						), 0
					),
					COALESCE(
						SUM(amount) FILTER (
							WHERE movement_type = 'paid_out'
						), 0
					)
				FROM cash_movements
				WHERE store_id = $1 AND shift_id = $2`,
				storeID,
				opened.Shift.ID,
			).Scan(&cashIn, &paidOut)
		})

		return cashIn, paidOut
	}

	initialIn, initialOut := drawerCash()

	res = record(cashier, map[string]any{
		"movement_type": "from_drawer",
		"amount":        50000,
		"note":          "Setor kelebihan kas",
		"drawer_id":     drawer.ID,
	})
	requireStatus(res, http.StatusCreated)

	decode(res, &recorded)

	if !recorded.OpenDrawer {
		t.Fatal("outlet summary must recognize the open drawer")
	}

	requireBalance(170000, 80000)

	requireStatus(
		record(cashier, map[string]any{
			"movement_type": "to_drawer",
			"amount":        10000,
			"note":          "Uang kembalian",
			"drawer_id":     drawer.ID,
		}),
		http.StatusCreated,
	)

	requireBalance(160000, 80000)

	cashIn, paidOut := drawerCash()

	if cashIn-initialIn != 10000 ||
		paidOut-initialOut != 50000 {
		t.Fatalf(
			"incorrect transfer ledger: cash_in=%d paid_out=%d",
			cashIn-initialIn,
			paidOut-initialOut,
		)
	}

	// Rejected drawer transfer must not mutate either ledger.

	before = summary()
	beforeCount = ledgerCount()

	requireError(
		record(cashier, map[string]any{
			"movement_type": "from_drawer",
			"amount":        10_000_000,
			"note":          "Insufficient drawer balance",
			"drawer_id":     drawer.ID,
		}),
		"INSUFFICIENT_DRAWER_CASH",
	)

	requireUnchanged(before, beforeCount)

	afterIn, afterOut := drawerCash()

	if afterIn != cashIn || afterOut != paidOut {
		t.Fatal("rejected transfer modified drawer ledger")
	}

	// 9. Configurable blind count.
	//
	// Expected cash:
	// Rp150.000 + Rp10.000 - Rp50.000 = Rp110.000.

	type xReport struct {
		ExpectedRedacted *bool  `json:"expected_redacted"`
		ExpectedCash     *int64 `json:"expected_cash"`
	}

	readXReport := func(token string) xReport {
		t.Helper()

		res := call(
			http.MethodGet,
			fmt.Sprintf(
				"/pos/shifts/%s/x-report",
				opened.Shift.ID,
			),
			token,
			nil,
		)
		requireStatus(res, http.StatusOK)

		var report xReport
		decode(res, &report)

		if report.ExpectedRedacted == nil {
			t.Fatal("X-report omitted expected_redacted")
		}

		return report
	}

	const expectedCash = 110000

	report := readXReport(cashier)

	if !*report.ExpectedRedacted {
		t.Fatal("cashier must have blind count by default")
	}

	if report.ExpectedCash != nil && *report.ExpectedCash != 0 {
		t.Fatal("blind count leaked expected cash")
	}

	requireStatus(
		call(
			http.MethodPatch,
			"/store/settings",
			owner,
			map[string]any{
				"cashier_sees_expected_cash": true,
			},
		),
		http.StatusOK,
	)

	report = readXReport(cashier)

	if *report.ExpectedRedacted ||
		report.ExpectedCash == nil ||
		*report.ExpectedCash != expectedCash {
		t.Fatal("visible X-report contains incorrect expected cash")
	}

	requireStatus(
		call(
			http.MethodPatch,
			"/store/settings",
			owner,
			map[string]any{
				"cashier_sees_expected_cash": false,
			},
		),
		http.StatusOK,
	)

	report = readXReport(cashier)

	if !*report.ExpectedRedacted ||
		(report.ExpectedCash != nil && *report.ExpectedCash != 0) {
		t.Fatal("restored blind count did not hide expected cash")
	}
}
