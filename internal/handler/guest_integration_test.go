package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/midtrans/midtrans-go/coreapi"

	"github.com/s9mcqytn4y-sys/cassy-backend/internal/config"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/domain"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/handler"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/database"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/midtrans"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/rbac"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/repository/postgres"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/service"
)

// guestChargeRecorder records gateway requests safely across goroutines.
type guestChargeRecorder struct {
	mu      sync.Mutex
	charges []midtrans.ChargeRequest
}

func (r *guestChargeRecorder) record(in midtrans.ChargeRequest) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.charges = append(r.charges, in)
}

func (r *guestChargeRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()

	return len(r.charges)
}

func (r *guestChargeRecorder) last() midtrans.ChargeRequest {
	r.mu.Lock()
	defer r.mu.Unlock()

	if len(r.charges) == 0 {
		return midtrans.ChargeRequest{}
	}

	return r.charges[len(r.charges)-1]
}

// Preserve compatibility with tests that still instantiate qrisGateway{}.
var defaultGuestCharges guestChargeRecorder

func lastGuestCharge() midtrans.ChargeRequest {
	return defaultGuestCharges.last()
}

// qrisGateway simulates pending provider payments without external HTTP calls.
// New tests should supply their own recorder.
type qrisGateway struct {
	recorder *guestChargeRecorder
}

func (g qrisGateway) ChargeCoreAPI(
	ctx context.Context,
	in midtrans.ChargeRequest,
) (*coreapi.ChargeResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if in.OrderID == "" || in.Amount <= 0 {
		return nil, errors.New("invalid fixture charge")
	}

	recorder := g.recorder
	if recorder == nil {
		recorder = &defaultGuestCharges
	}

	recorder.record(in)

	res := &coreapi.ChargeResponse{
		StatusCode:        "201",
		TransactionID:     "tx-" + in.OrderID,
		OrderID:           in.OrderID,
		GrossAmount:       fmt.Sprintf("%d.00", in.Amount),
		PaymentType:       string(in.Method),
		TransactionStatus: "pending",
		FraudStatus:       "accept",
	}

	switch in.Method {
	case domain.PaymentMethodQRIS:
		res.QRString = "000201010212-FIXTURE-" + in.OrderID

	case domain.PaymentMethodGoPay, domain.PaymentMethodShopeePay:
		res.Actions = []coreapi.Action{
			{
				Name:   "deeplink-redirect",
				Method: http.MethodGet,
				URL:    "https://payment.example.test/pay/" + in.OrderID,
			},
		}

	case domain.PaymentMethodBankTransfer:
		res.VaNumbers = []coreapi.VANumber{
			{
				Bank:     in.Bank,
				VANumber: "880012345678",
			},
		}

	default:
		return nil, errors.New("unsupported fixture payment method")
	}

	return res, nil
}

func (qrisGateway) DirectRefund(
	context.Context,
	string,
	string,
	int64,
	string,
) (*coreapi.RefundResponse, error) {
	return nil, errors.New("refund not implemented by fixture")
}

func (qrisGateway) CheckTransaction(
	context.Context,
	string,
) (*coreapi.TransactionStatusResponse, error) {
	return nil, errors.New("transaction not found")
}

// TestGuestQROrderingIteration5bIntegration covers guest authentication,
// pay-first ordering, stock reservations, concurrent idempotency,
// payment ownership, tenant isolation, public tracking, split settlement,
// duplicate notifications, and session termination.
//
// This suite requires a disposable PostgreSQL integration database.
func TestGuestQROrderingIteration5bIntegration(t *testing.T) {
	const (
		testPIN      = "482913"
		publicURL    = "https://cassy.example.test/"
		initialStock = 100
		unitPrice    = 18000
		concurrency  = 20
		testTimeout  = 3 * time.Minute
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
		t.Fatal("integration test requires cassy_app without RLS bypass")
	}

	type tenantFixture struct {
		ID    uuid.UUID
		Slug  string
		Email string
	}

	suffix := uuid.NewString()[:8]

	bootstrap := func(label string) tenantFixture {
		t.Helper()

		slug := "guest-" + label + "-" + suffix
		email := "owner." + slug + "@example.test"

		storeID, _, err := service.BootstrapStore(
			ctx,
			migratorDB,
			service.BootstrapStoreInput{
				Slug:       slug,
				StoreName:  "Guest Fixture " + label,
				OwnerName:  "Synthetic Owner",
				OwnerEmail: email,
				PIN:        testPIN,
			},
		)
		if err != nil {
			t.Fatalf("bootstrap tenant %s: %v", label, err)
		}

		return tenantFixture{
			ID:    storeID,
			Slug:  slug,
			Email: email,
		}
	}

	storeA := bootstrap("a")
	storeB := bootstrap("b")

	inStore := func(
		storeID uuid.UUID,
		fn func(*sqlx.Tx) error,
	) {
		t.Helper()

		if err := database.WithTenantTx(ctx, db, storeID, fn); err != nil {
			t.Fatalf("tenant transaction: %v", err)
		}
	}

	productID := uuid.New()

	inStore(storeA.ID, func(tx *sqlx.Tx) error {
		_, err := tx.ExecContext(ctx, `
			WITH product AS (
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
				VALUES (
					$1, $2, 'Fixture Coffee',
					0, TRUE, TRUE, $3, 'bar'
				)
				RETURNING store_id, id
			)
			INSERT INTO product_variants (
				store_id,
				product_id,
				name,
				price,
				is_default
			)
			SELECT store_id, id, 'Regular', $4, TRUE
			FROM product
		`, productID, storeA.ID, initialStock, unitPrice)

		return err
	})

	createTable := func(storeID uuid.UUID) string {
		t.Helper()

		token := "gq" + strings.ReplaceAll(uuid.NewString(), "-", "")

		inStore(storeID, func(tx *sqlx.Tx) error {
			_, err := tx.ExecContext(ctx, `
				INSERT INTO tables (
					store_id,
					table_number,
					qr_token
				)
				VALUES ($1, $2, $3)
			`, storeID, "G-"+token[:10], token)

			return err
		})

		return token
	}

	qrA := createTable(storeA.ID)
	qrB := createTable(storeB.ID)

	gin.SetMode(gin.TestMode)

	authSvc := service.NewAuthService(
		db,
		postgres.NewAuthRepository(),
		"integration-test-jwt-secret-at-least-32-chars",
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

	recorder := &guestChargeRecorder{}
	gateway := qrisGateway{recorder: recorder}

	orderRepo := postgres.NewOrderRepository()
	orderSvc := service.NewOrderService(db, orderRepo)

	paymentSvc := service.NewPaymentService(
		db,
		postgres.NewPaymentRepository(),
		orderRepo,
		gateway,
	)

	guestSvc := service.NewGuestService(db, orderSvc, paymentSvc)
	guestSvc.SetPublicURL(publicURL)

	ah := handler.NewAuthHandler(authSvc)
	gh := handler.NewGuestHandler(guestSvc)
	sh := handler.NewShiftHandler(service.NewShiftService(db))

	router := gin.New()
	v1 := router.Group("/api/v1")

	v1.POST("/login", ah.Login)

	v1.POST(
		"/pos/drawers",
		ah.RequirePermission(rbac.CashDrawerManage),
		sh.CreateDrawer,
	)

	v1.POST(
		"/pos/shifts",
		ah.RequireStaff(),
		sh.OpenShift,
	)

	v1.POST(
		"/pos/shifts/:id/force-close",
		ah.RequireStaff(),
		sh.ForceCloseShift,
	)

	v1.POST("/public/qr/:token/session", gh.StartSession)
	v1.GET("/public/orders/track/:token", gh.Track)

	guest := v1.Group("/public/guest", gh.RequireGuest())

	guest.GET("/session", gh.Session)
	guest.GET("/orders", gh.ListOrders)
	guest.POST("/orders", gh.CreateOrder)
	guest.POST("/orders/:id/payments", gh.InitiatePayment)
	guest.POST("/orders/:id/splits", gh.CreateSplits)
	guest.GET("/orders/:id/splits", gh.ListSplits)

	v1.GET("/public/split-shares/:token", gh.SplitShare)
	v1.POST("/public/split-shares/:token/payments", gh.PaySplitShare)

	type requestAuth struct {
		cookie string
		bearer string
		csrf   bool
	}

	request := func(
		requestCtx context.Context,
		method string,
		path string,
		auth requestAuth,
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
			"/api/v1"+path,
			bytes.NewReader(payload),
		)

		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}

		if auth.csrf {
			req.Header.Set(handler.CSRFHeader, "1")
		}

		if auth.cookie != "" {
			req.AddCookie(&http.Cookie{
				Name:  handler.GuestCookieName,
				Value: auth.cookie,
			})
		}

		if auth.bearer != "" {
			req.Header.Set("Authorization", "Bearer "+auth.bearer)
		}

		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)

		return res, nil
	}

	call := func(
		method string,
		path string,
		auth requestAuth,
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

	decode := func(
		res *httptest.ResponseRecorder,
		target any,
	) {
		t.Helper()

		if err := json.Unmarshal(res.Body.Bytes(), target); err != nil {
			t.Fatalf("decode response: %v", err)
		}
	}

	expectCode := func(
		res *httptest.ResponseRecorder,
		status int,
		code string,
	) {
		t.Helper()

		expect(res, status)

		var body struct {
			Code string `json:"code"`
		}

		decode(res, &body)

		if body.Code != code {
			t.Fatalf("error code = %q, want %q", body.Code, code)
		}
	}

	guestAuth := func(cookie string) requestAuth {
		return requestAuth{
			cookie: cookie,
			csrf:   true,
		}
	}

	login := func(store tenantFixture) requestAuth {
		t.Helper()

		res := expect(call(
			http.MethodPost,
			"/login",
			requestAuth{},
			map[string]string{
				"store_slug": store.Slug,
				"email":      store.Email,
				"pin":        testPIN,
			},
		), http.StatusOK)

		var session struct {
			AccessToken string `json:"access_token"`
		}

		decode(res, &session)

		if session.AccessToken == "" {
			t.Fatal("login returned an empty token")
		}

		return requestAuth{bearer: session.AccessToken}
	}

	openShift := func(store tenantFixture) {
		t.Helper()

		owner := login(store)

		var drawer domain.CashDrawer

		decode(expect(call(
			http.MethodPost,
			"/pos/drawers",
			owner,
			map[string]string{
				"name": "Guest Drawer " + suffix,
			},
		), http.StatusCreated), &drawer)

		if drawer.ID == uuid.Nil {
			t.Fatal("drawer fixture has an empty ID")
		}

		var opened struct {
			Shift domain.Shift `json:"shift"`
		}

		decode(expect(call(
			http.MethodPost,
			"/pos/shifts",
			owner,
			map[string]any{
				"drawer_id":     drawer.ID,
				"opening_float": 0,
			},
		), http.StatusCreated), &opened)

		if opened.Shift.ID == uuid.Nil {
			t.Fatal("shift fixture has an empty ID")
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
				map[string]string{
					"reason": "Integration fixture cleanup",
				},
			)

			if err != nil {
				t.Errorf("close fixture shift: %v", err)
				return
			}

			if res.Code < 200 || res.Code >= 300 {
				t.Errorf("fixture shift cleanup returned %d", res.Code)
			}
		})
	}

	openShift(storeA)

	startSession := func(qr string) string {
		t.Helper()

		res := expect(call(
			http.MethodPost,
			"/public/qr/"+qr+"/session",
			requestAuth{csrf: true},
			nil,
		), http.StatusCreated)

		response := res.Result()
		defer response.Body.Close()

		for _, cookie := range response.Cookies() {
			if cookie.Name != handler.GuestCookieName {
				continue
			}

			if cookie.Value == "" ||
				!cookie.HttpOnly ||
				!cookie.Secure ||
				cookie.SameSite != http.SameSiteStrictMode ||
				cookie.Path != "/api/v1/public" ||
				cookie.Domain != "" {
				t.Fatal("invalid guest session cookie configuration")
			}

			return cookie.Value
		}

		t.Fatal("guest session cookie missing")

		return ""
	}

	sessionID := func(cookie string) uuid.UUID {
		t.Helper()

		parts := strings.Split(cookie, ".")
		if len(parts) != 3 {
			t.Fatal("invalid guest session token format")
		}

		id, err := uuid.Parse(parts[1])
		if err != nil {
			t.Fatal("invalid guest session identifier")
		}

		return id
	}

	stock := func() int {
		t.Helper()

		var quantity int

		inStore(storeA.ID, func(tx *sqlx.Tx) error {
			return tx.GetContext(ctx, &quantity, `
				SELECT stock_quantity
				FROM products
				WHERE store_id = $1
				  AND id = $2
			`, storeA.ID, productID)
		})

		return quantity
	}

	order := func(cookie, key string, quantity int) *httptest.ResponseRecorder {
		return call(
			http.MethodPost,
			"/public/guest/orders",
			guestAuth(cookie),
			map[string]any{
				"idempotency_key": key,
				"items": []map[string]any{
					{
						"product_id": productID,
						"quantity":   quantity,
					},
				},
			},
		)
	}

	createOrder := func(
		cookie string,
		key string,
		quantity int,
	) service.GuestOrderResult {
		t.Helper()

		var out service.GuestOrderResult

		decode(expect(
			order(cookie, key, quantity),
			http.StatusCreated,
		), &out)

		if out.Order.ID == uuid.Nil {
			t.Fatal("created order has an empty ID")
		}

		return out
	}

	t.Log("Guest session authorization and store availability")

	expect(call(
		http.MethodPost,
		"/public/qr/"+qrA+"/session",
		requestAuth{},
		nil,
	), http.StatusForbidden)

	expect(call(
		http.MethodPost,
		"/public/qr/"+strings.Repeat("x", 34)+"/session",
		requestAuth{csrf: true},
		nil,
	), http.StatusNotFound)

	expectCode(call(
		http.MethodPost,
		"/public/qr/"+qrB+"/session",
		requestAuth{csrf: true},
		nil,
	), http.StatusConflict, "STORE_CLOSED")

	setPaused := func(paused bool) {
		t.Helper()

		inStore(storeA.ID, func(tx *sqlx.Tx) error {
			_, err := tx.ExecContext(ctx, `
				INSERT INTO store_settings (
					store_id,
					qr_ordering_paused
				)
				VALUES ($1, $2)
				ON CONFLICT (store_id)
				DO UPDATE SET qr_ordering_paused = EXCLUDED.qr_ordering_paused
			`, storeA.ID, paused)

			return err
		})
	}

	setPaused(true)

	expectCode(call(
		http.MethodPost,
		"/public/qr/"+qrA+"/session",
		requestAuth{csrf: true},
		nil,
	), http.StatusConflict, "QR_ORDERING_PAUSED")

	setPaused(false)

	// Verify expired subscription access without modifying shared seed stores.
	if _, err := migratorDB.ExecContext(ctx, `INSERT INTO store_kyb_profiles (store_id, legal_business_name)
		SELECT id, name FROM stores WHERE id = $1 ON CONFLICT (store_id) DO NOTHING`, storeA.ID); err != nil {
		t.Fatalf("create trial billing fixture: %v", err)
	}
	var subscription struct {
		Status    string     `db:"subscription_status"`
		PeriodEnd *time.Time `db:"current_period_ends_at"`
	}

	if err := migratorDB.GetContext(ctx, &subscription, `
		SELECT
			r.subscription_status,
			k.current_period_ends_at
		FROM platform_tenant_registry r
		JOIN store_kyb_profiles k ON k.store_id = r.store_id
		WHERE r.store_id = $1
	`, storeA.ID); err != nil {
		t.Fatalf("load subscription fixture: %v", err)
	}

	if _, err := migratorDB.ExecContext(ctx, `
		UPDATE platform_tenant_registry
		SET subscription_status = 'trialing'
		WHERE store_id = $1
	`, storeA.ID); err != nil {
		t.Fatalf("set trial status: %v", err)
	}

	if _, err := migratorDB.ExecContext(ctx, `
		UPDATE store_kyb_profiles
		SET current_period_ends_at = NOW() - INTERVAL '1 day'
		WHERE store_id = $1
	`, storeA.ID); err != nil {
		t.Fatalf("expire trial fixture: %v", err)
	}

	expectCode(call(
		http.MethodPost,
		"/public/qr/"+qrA+"/session",
		requestAuth{csrf: true},
		nil,
	), http.StatusConflict, "STORE_CLOSED")

	if _, err := migratorDB.ExecContext(ctx, `
		UPDATE platform_tenant_registry
		SET subscription_status = $2
		WHERE store_id = $1
	`, storeA.ID, subscription.Status); err != nil {
		t.Fatalf("restore subscription status: %v", err)
	}

	if _, err := migratorDB.ExecContext(ctx, `
		UPDATE store_kyb_profiles
		SET current_period_ends_at = $2
		WHERE store_id = $1
	`, storeA.ID, subscription.PeriodEnd); err != nil {
		t.Fatalf("restore subscription period: %v", err)
	}

	deviceA := startSession(qrA)
	deviceB := startSession(qrA)

	if deviceA == deviceB ||
		sessionID(deviceA) == sessionID(deviceB) {
		t.Fatal("guest devices unexpectedly share the same identity")
	}

	var tableSessions int

	inStore(storeA.ID, func(tx *sqlx.Tx) error {
		return tx.GetContext(ctx, &tableSessions, `
			SELECT COUNT(DISTINCT g.table_session_id)
			FROM guest_sessions g
			JOIN table_sessions ts
			  ON ts.id = g.table_session_id
			 AND ts.store_id = g.store_id
			JOIN tables t
			  ON t.id = ts.table_id
			 AND t.store_id = ts.store_id
			WHERE g.store_id = $1
			  AND t.qr_token = $2
			  AND ts.status = 'open'
		`, storeA.ID, qrA)
	})

	if tableSessions != 1 {
		t.Fatalf("expected one shared table session, got %d", tableSessions)
	}

	t.Log("Guest cookie authentication")

	expect(call(
		http.MethodGet,
		"/public/guest/session",
		guestAuth(deviceA),
		nil,
	), http.StatusOK)

	expect(call(
		http.MethodGet,
		"/public/guest/session",
		requestAuth{},
		nil,
	), http.StatusUnauthorized)

	tokenParts := strings.Split(deviceA, ".")
	secret := tokenParts[2]

	if secret == "" {
		t.Fatal("empty guest session secret")
	}

	replacement := byte('A')
	if secret[0] == replacement {
		replacement = 'B'
	}

	tokenParts[2] = string(replacement) + secret[1:]

	expect(call(
		http.MethodGet,
		"/public/guest/session",
		guestAuth(strings.Join(tokenParts, ".")),
		nil,
	), http.StatusUnauthorized)

	t.Log("Input validation and concurrent checkout")

	expect(call(
		http.MethodPost,
		"/public/guest/orders",
		requestAuth{cookie: deviceA},
		map[string]any{},
	), http.StatusForbidden)

	beforeStock := stock()

	for _, quantity := range []int{-1, 0, 21} {
		res := order(deviceA, uuid.NewString(), quantity)

		if res.Code != http.StatusBadRequest &&
			res.Code != http.StatusUnprocessableEntity {
			t.Fatalf("invalid quantity %d accepted", quantity)
		}
	}

	if stock() != beforeStock {
		t.Fatal("invalid order changed stock")
	}

	authenticatedGuest, err := guestSvc.Authenticate(ctx, deviceA)
	if err != nil {
		t.Fatal("cannot authenticate concurrent checkout fixture")
	}

	type checkoutResult struct {
		result *service.GuestOrderResult
		err    error
	}

	start := make(chan struct{})
	results := make(chan checkoutResult, concurrency)

	for range concurrency {
		go func() {
			select {
			case <-start:
			case <-ctx.Done():
				results <- checkoutResult{err: ctx.Err()}
				return
			}

			result, err := guestSvc.CreateOrder(
				ctx,
				authenticatedGuest,
				service.GuestOrderInput{
					IdempotencyKey: "a-1",
					Items: []service.OrderItemInput{
						{
							ProductID: productID,
							Quantity:  2,
						},
					},
				},
			)

			results <- checkoutResult{
				result: result,
				err:    err,
			}
		}()
	}

	close(start)

	var firstOrder service.GuestOrderResult
	creations := 0
	orderIDs := make(map[uuid.UUID]struct{})

	for range concurrency {
		select {
		case response := <-results:
			if response.err != nil {
				t.Errorf("concurrent checkout failed: %v", response.err)
				continue
			}

			if response.result == nil {
				t.Error("concurrent checkout returned a nil result")
				continue
			}

			result := response.result

			orderIDs[result.Order.ID] = struct{}{}

			if !result.IsIdempotentReplay {
				creations++
				firstOrder = *result
			} else if result.TrackingToken != "" {
				t.Error("idempotent replay issued another tracking token")
			}

		case <-ctx.Done():
			t.Fatalf("concurrent checkout timed out: %v", ctx.Err())
		}
	}

	if creations != 1 || len(orderIDs) != 1 {
		t.Fatalf(
			"concurrent checkout created %d responses and %d identities",
			creations,
			len(orderIDs),
		)
	}

	orderID := firstOrder.Order.ID
	trackingToken := firstOrder.TrackingToken

	if orderID == uuid.Nil ||
		firstOrder.Order.Status != domain.OrderStatusPendingPayment ||
		firstOrder.Order.BillingMode != domain.BillingModePayFirst ||
		firstOrder.Order.TableID == nil ||
		firstOrder.Order.GuestSessionID == nil ||
		len(trackingToken) != 43 {
		t.Fatal("invalid pay-first order state")
	}

	if firstOrder.Order.SubtotalAmount != 2*unitPrice {
		t.Fatal("order subtotal does not match server-side variant pricing")
	}

	if stock() != beforeStock-2 {
		t.Fatal("concurrent idempotent checkout reserved stock more than once")
	}

	var replay service.GuestOrderResult

	decode(expect(
		order(deviceA, "a-1", 2),
		http.StatusOK,
	), &replay)

	if !replay.IsIdempotentReplay ||
		replay.Order.ID != orderID ||
		replay.TrackingToken != "" {
		t.Fatal("invalid idempotent checkout response")
	}

	expect(order(deviceA, "a-1", 3), http.StatusConflict)

	if stock() != beforeStock-2 {
		t.Fatal("idempotency conflict changed inventory")
	}

	// The same input key is scoped to a different guest identity.
	otherOrder := createOrder(deviceB, "a-1", 1)

	if otherOrder.Order.ID == orderID {
		t.Fatal("guest identities share an idempotency namespace")
	}

	t.Log("Unpaid order cap and own-order projection")

	secondOrder := createOrder(deviceA, "a-2", 1)

	beforeLimit := stock()

	expectCode(
		order(deviceA, "a-3", 1),
		http.StatusConflict,
		"UNPAID_ORDER_LIMIT",
	)

	if stock() != beforeLimit {
		t.Fatal("unpaid order limit rejection changed stock")
	}

	listOrders := func(cookie string) map[uuid.UUID]struct{} {
		t.Helper()

		var body struct {
			Orders []struct {
				ID uuid.UUID `json:"id"`
			} `json:"orders"`
		}

		decode(expect(call(
			http.MethodGet,
			"/public/guest/orders",
			guestAuth(cookie),
			nil,
		), http.StatusOK), &body)

		ids := make(map[uuid.UUID]struct{}, len(body.Orders))

		for _, entry := range body.Orders {
			if entry.ID == uuid.Nil {
				t.Fatal("guest order list contains empty order ID")
			}

			ids[entry.ID] = struct{}{}
		}

		return ids
	}

	ordersA := listOrders(deviceA)
	ordersB := listOrders(deviceB)

	if len(ordersA) != 2 || len(ordersB) != 1 {
		t.Fatal("unexpected guest order list size")
	}

	for _, id := range []uuid.UUID{orderID, secondOrder.Order.ID} {
		if _, exists := ordersA[id]; !exists {
			t.Fatal("guest A cannot see its own order")
		}
	}

	if _, exists := ordersA[otherOrder.Order.ID]; exists {
		t.Fatal("guest A can see guest B order")
	}

	if _, exists := ordersB[otherOrder.Order.ID]; !exists {
		t.Fatal("guest B cannot see its own order")
	}

	if _, exists := ordersB[orderID]; exists {
		t.Fatal("guest B can see guest A order")
	}

	t.Log("Cross-tenant order and payment isolation")

	openShift(storeB)

	foreignGuest := startSession(qrB)
	orderPath := "/public/guest/orders/" + orderID.String()
	paymentPath := orderPath + "/payments"

	expect(call(
		http.MethodPost,
		paymentPath,
		guestAuth(deviceB),
		map[string]string{"idempotency_key": "unauthorized-payment"},
	), http.StatusNotFound)

	expect(call(
		http.MethodPost,
		paymentPath,
		guestAuth(foreignGuest),
		map[string]string{"idempotency_key": "foreign-payment"},
	), http.StatusNotFound)

	if len(listOrders(foreignGuest)) != 0 {
		t.Fatal("foreign guest can see another tenant's orders")
	}

	if recorder.count() != 0 {
		t.Fatal("unauthorized guest request reached payment provider")
	}

	strictPayments := service.NewPaymentService(
		db,
		postgres.NewPaymentRepository(),
		orderRepo,
		gateway,
		service.WithStoreGatewayResolver(
			func(
				context.Context,
				*sqlx.Tx,
				uuid.UUID,
			) (service.GatewayClient, error) {
				return nil, nil
			},
		),
		service.WithTenantGatewayRequired(true),
	)

	if _, err := strictPayments.InitiatePayment(
		ctx,
		storeA.ID,
		service.InitiatePaymentInput{
			OrderID:        orderID,
			IdempotencyKey: "strict-payment",
			Method:         domain.PaymentMethodQRIS,
		},
	); !errors.Is(err, service.ErrPaymentMethodNotEnabled) {
		t.Fatalf("missing BYOK credential did not fail closed: %v", err)
	}

	if recorder.count() != 0 {
		t.Fatal("missing BYOK credential triggered a fallback charge")
	}

	t.Log("QRIS, idempotent payment and server-generated callbacks")

	expect(call(
		http.MethodPost,
		paymentPath,
		requestAuth{cookie: deviceA},
		map[string]string{"idempotency_key": "missing-csrf"},
	), http.StatusForbidden)

	type paymentResponse struct {
		Payment struct {
			Method      string `json:"method"`
			Status      string `json:"status"`
			DeeplinkURL string `json:"deeplink_url"`
			Bank        string `json:"bank"`
			VANumber    string `json:"va_number"`
		} `json:"payment"`
	}

	pay := func(body map[string]any) paymentResponse {
		t.Helper()

		var response paymentResponse

		decode(expect(call(
			http.MethodPost,
			paymentPath,
			guestAuth(deviceA),
			body,
		), http.StatusOK), &response)

		return response
	}

	qrisRequest := map[string]any{
		"idempotency_key": "pay-qris",
	}

	qris := pay(qrisRequest)

	if qris.Payment.Method != "qris" ||
		qris.Payment.Status != "pending" {
		t.Fatal("invalid pending QRIS response")
	}

	if recorder.last().Amount != firstOrder.Order.TotalAmount {
		t.Fatal("gateway amount differs from authoritative order total")
	}

	beforeReplay := recorder.count()

	pay(qrisRequest)

	if recorder.count() != beforeReplay {
		t.Fatal("idempotent payment retry created another gateway charge")
	}

	invalidPayment := func(body map[string]any) {
		t.Helper()

		before := recorder.count()

		res := call(
			http.MethodPost,
			paymentPath,
			guestAuth(deviceA),
			body,
		)

		if res.Code != http.StatusBadRequest &&
			res.Code != http.StatusUnprocessableEntity {
			t.Fatal("invalid payment request was accepted")
		}

		if recorder.count() != before {
			t.Fatal("invalid payment request reached the gateway")
		}
	}

	invalidPayment(map[string]any{
		"idempotency_key": "invalid-method",
		"method":          "ovo",
	})

	for _, method := range []string{"gopay", "shopeepay"} {
		response := pay(map[string]any{
			"idempotency_key": "pay-" + method,
			"method":          method,
			"callback_url":    "https://untrusted.example.test/",
		})

		if response.Payment.Method != method ||
			response.Payment.DeeplinkURL == "" {
			t.Fatalf("invalid %s payment response", method)
		}

		if recorder.last().CallbackURL != publicURL+"order/"+qrA {
			t.Fatal("gateway callback URL was not generated from table identity")
		}
	}

	invalidPayment(map[string]any{
		"idempotency_key": "unsupported-bank",
		"method":          "bank_transfer",
		"bank":            "cimb",
	})

	va := pay(map[string]any{
		"idempotency_key": "pay-va-bca",
		"method":          "bank_transfer",
		"bank":            "bca",
	})

	if va.Payment.Method != "bank_transfer" ||
		va.Payment.Bank != "bca" ||
		va.Payment.VANumber != "880012345678" {
		t.Fatal("invalid bank transfer payment response")
	}

	t.Log("Public order tracking")

	var tracked postgres.TrackedOrder

	trackerResponse := expect(call(
		http.MethodGet,
		"/public/orders/track/"+trackingToken,
		requestAuth{},
		nil,
	), http.StatusOK)

	decode(trackerResponse, &tracked)

	if tracked.Status != string(domain.OrderStatusPendingPayment) ||
		tracked.OrderNumber == "" {
		t.Fatal("invalid public order tracker")
	}

	for _, field := range []string{
		`"customer_name"`,
		`"customer_phone"`,
		`"customer_email"`,
		`"guest_session_id"`,
		`"pin_hash"`,
	} {
		if strings.Contains(trackerResponse.Body.String(), field) {
			t.Errorf("public tracker exposes private field %s", field)
		}
	}

	expect(call(
		http.MethodGet,
		"/public/orders/track/"+strings.Repeat("x", 43),
		requestAuth{},
		nil,
	), http.StatusNotFound)

	t.Log("Public split bill authorization and settlement")

	splitQR := createTable(storeA.ID)

	payer := startSession(splitQR)
	stranger := startSession(splitQR)

	placed := createOrder(payer, "split-1", 2)

	splitOrderPath := "/public/guest/orders/" + placed.Order.ID.String()
	splitPath := splitOrderPath + "/splits"

	equal := map[string]any{
		"strategy":    "equal",
		"split_count": 2,
	}

	expect(call(
		http.MethodPost,
		splitPath,
		requestAuth{cookie: payer},
		equal,
	), http.StatusForbidden)

	expect(call(
		http.MethodPost,
		splitPath,
		guestAuth(stranger),
		equal,
	), http.StatusNotFound)

	expect(call(
		http.MethodPost,
		splitPath,
		guestAuth(payer),
		map[string]string{"strategy": "full"},
	), http.StatusBadRequest)

	var divided struct {
		Links []service.GuestSplitLink `json:"links"`
	}

	decode(expect(call(
		http.MethodPost,
		splitPath,
		guestAuth(payer),
		equal,
	), http.StatusCreated), &divided)

	if len(divided.Links) != 2 {
		t.Fatal("expected exactly two split shares")
	}

	var total int64
	tokens := make(map[string]struct{})

	for _, link := range divided.Links {
		if len(link.Token) != 43 || link.Amount <= 0 {
			t.Fatal("invalid public split share")
		}

		if _, exists := tokens[link.Token]; exists {
			t.Fatal("duplicate split share token")
		}

		tokens[link.Token] = struct{}{}
		total += link.Amount
	}

	if total != placed.Order.TotalAmount {
		t.Fatal("split share amounts do not reconcile to order total")
	}

	difference := divided.Links[0].Amount - divided.Links[1].Amount

	if difference < -1 || difference > 1 {
		t.Fatal("equal split rounding differs by more than one rupiah")
	}

	expectCode(call(
		http.MethodPost,
		splitPath,
		guestAuth(payer),
		equal,
	), http.StatusConflict, "SPLIT_NOT_ALLOWED")

	beforeWholePayment := recorder.count()

	wholePayment := call(
		http.MethodPost,
		splitOrderPath+"/payments",
		guestAuth(payer),
		map[string]string{"idempotency_key": "whole-payment"},
	)

	if wholePayment.Code < 400 {
		t.Fatal("split order remains payable as a whole")
	}

	if recorder.count() != beforeWholePayment {
		t.Fatal("whole payment rejection reached the gateway")
	}

	expect(call(
		http.MethodGet,
		splitPath,
		guestAuth(stranger),
		nil,
	), http.StatusNotFound)

	const sharePath = "/public/split-shares/"

	for _, link := range divided.Links {
		view := expect(call(
			http.MethodGet,
			sharePath+link.Token,
			requestAuth{},
			nil,
		), http.StatusOK)

		for _, forbidden := range []string{
			`"order_id"`,
			`"order_items"`,
			`"customer_name"`,
			`"customer_phone"`,
			placed.Order.ID.String(),
		} {
			if strings.Contains(view.Body.String(), forbidden) {
				t.Fatal("split share view exposes unauthorized order data")
			}
		}
	}

	expect(call(
		http.MethodGet,
		sharePath+strings.Repeat("x", 43),
		requestAuth{},
		nil,
	), http.StatusNotFound)

	expect(call(
		http.MethodPost,
		sharePath+divided.Links[0].Token+"/payments",
		requestAuth{},
		map[string]string{"idempotency_key": "share-payment"},
	), http.StatusForbidden)

	type settlementState struct {
		Status        string     `db:"status"`
		PaymentStatus string     `db:"payment_status"`
		PaidAmount    int64      `db:"paid_amount"`
		ExpiresAt     *time.Time `db:"expires_at"`
		Tickets       int        `db:"tickets"`
		Cancelled     int        `db:"cancelled"`
	}

	loadState := func() settlementState {
		t.Helper()

		var state settlementState

		inStore(storeA.ID, func(tx *sqlx.Tx) error {
			return tx.GetContext(ctx, &state, `
				SELECT
					o.status,
					o.payment_status,
					o.paid_amount,
					o.expires_at,
					(
						SELECT COUNT(*)
						FROM kds_tickets k
						WHERE k.store_id = o.store_id
						  AND k.order_id = o.id
					) AS tickets,
					(
						SELECT COUNT(*)
						FROM payment_splits s
						WHERE s.store_id = o.store_id
						  AND s.order_id = o.id
						  AND s.status = 'cancelled'
					) AS cancelled
				FROM orders o
				WHERE o.store_id = $1
				  AND o.id = $2
			`, storeA.ID, placed.Order.ID)
		})

		return state
	}

	chargeShare := func(link service.GuestSplitLink) service.MidtransWebhookInput {
		t.Helper()

		var charge service.GuestSharePayment

		decode(expect(call(
			http.MethodPost,
			sharePath+link.Token+"/payments",
			requestAuth{csrf: true},
			map[string]string{
				"idempotency_key": "share-" + uuid.NewString(),
			},
		), http.StatusOK), &charge)

		if charge.ID == uuid.Nil ||
			charge.QRString == "" ||
			charge.Amount != link.Amount {
			t.Fatal("invalid split share charge")
		}

		if recorder.last().Amount != link.Amount {
			t.Fatal("gateway amount differs from share amount")
		}

		return service.MidtransWebhookInput{
			OrderID:           charge.ID.String(),
			TransactionID:     "tx-" + charge.ID.String(),
			StatusCode:        "200",
			TransactionStatus: "settlement",
			GrossAmount:       fmt.Sprintf("%d.00", charge.Amount),
			FraudStatus:       "accept",
			Currency:          "IDR",
		}
	}

	// Calls the payment service after the simulated verification boundary.
	// Webhook signature validation belongs to the Midtrans handler suite.
	settle := func(input service.MidtransWebhookInput) {
		t.Helper()

		raw, err := json.Marshal(map[string]string{
			"order_id":           input.OrderID,
			"transaction_id":     input.TransactionID,
			"status_code":        input.StatusCode,
			"transaction_status": input.TransactionStatus,
			"gross_amount":       input.GrossAmount,
			"fraud_status":       input.FraudStatus,
			"currency":           input.Currency,
		})
		if err != nil {
			t.Fatalf("encode settlement fixture: %v", err)
		}

		if _, err := paymentSvc.ProcessMidtransWebhook(
			ctx,
			input,
			string(raw),
		); err != nil {
			t.Fatalf("process settlement: %v", err)
		}
	}

	firstSettlement := chargeShare(divided.Links[0])

	settle(firstSettlement)

	partial := loadState()

	if partial.PaymentStatus != "partially_paid" ||
		partial.Status != string(domain.OrderStatusPendingPayment) ||
		partial.PaidAmount != divided.Links[0].Amount ||
		partial.ExpiresAt != nil ||
		partial.Tickets != 0 {
		t.Fatal("partial settlement violated pay-first preparation rules")
	}

	// Duplicate partial settlement must not count money twice.
	settle(firstSettlement)

	partialReplay := loadState()

	if partialReplay.PaidAmount != partial.PaidAmount ||
		partialReplay.PaymentStatus != partial.PaymentStatus ||
		partialReplay.Tickets != partial.Tickets {
		t.Fatal("duplicate partial settlement changed financial state")
	}

	finalSettlement := chargeShare(divided.Links[1])

	settle(finalSettlement)

	paid := loadState()

	if paid.PaymentStatus != "paid" ||
		paid.Status == string(domain.OrderStatusPendingPayment) ||
		paid.PaidAmount != placed.Order.TotalAmount ||
		paid.Tickets == 0 ||
		paid.Cancelled != 1 {
		t.Fatal("final split settlement did not release the paid order")
	}

	// Replaying the final notification must not duplicate KDS tickets.
	settle(finalSettlement)

	paidReplay := loadState()

	if paidReplay.PaidAmount != paid.PaidAmount ||
		paidReplay.PaymentStatus != paid.PaymentStatus ||
		paidReplay.Status != paid.Status ||
		paidReplay.Tickets != paid.Tickets ||
		paidReplay.Cancelled != paid.Cancelled {
		t.Fatal("duplicate final settlement changed order or KDS state")
	}

	listed := expect(call(
		http.MethodGet,
		splitPath,
		guestAuth(payer),
		nil,
	), http.StatusOK)

	if strings.Count(listed.Body.String(), `"status":"paid"`) != 2 {
		t.Fatal("split payment list does not show both paid shares")
	}

	for token := range tokens {
		if strings.Contains(listed.Body.String(), token) {
			t.Fatal("split payment list exposes raw share tokens")
		}
	}

	chargedOrder := createOrder(payer, "split-2", 1)
	chargedPath := "/public/guest/orders/" + chargedOrder.Order.ID.String()

	expect(call(
		http.MethodPost,
		chargedPath+"/payments",
		guestAuth(payer),
		map[string]string{
			"idempotency_key": "existing-payment",
		},
	), http.StatusOK)

	expect(call(
		http.MethodPost,
		chargedPath+"/splits",
		guestAuth(payer),
		equal,
	), http.StatusConflict)

	t.Log("Guest session expiration and closed table")

	inStore(storeA.ID, func(tx *sqlx.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE guest_sessions
			SET created_at = NOW() - INTERVAL '4 hours',
			    expires_at = NOW() - INTERVAL '1 hour'
			WHERE store_id = $1
			  AND id = $2
		`, storeA.ID, sessionID(deviceB))

		return err
	})

	expectCode(call(
		http.MethodGet,
		"/public/guest/session",
		guestAuth(deviceB),
		nil,
	), http.StatusUnauthorized, "GUEST_SESSION_EXPIRED")

	expect(call(
		http.MethodPost,
		"/public/guest/orders",
		guestAuth(deviceB),
		map[string]any{
			"idempotency_key": "expired-session-order",
			"items": []map[string]any{
				{
					"product_id": productID,
					"quantity":   1,
				},
			},
		},
	), http.StatusUnauthorized)

	inStore(storeA.ID, func(tx *sqlx.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE table_sessions
			SET status = 'closed',
			    closed_at = NOW(),
			    close_reason = 'cashier'
			WHERE store_id = $1
			  AND id = (
				SELECT table_session_id
				FROM guest_sessions
				WHERE store_id = $1
				  AND id = $2
			  )
		`, storeA.ID, sessionID(deviceA))

		return err
	})

	expect(call(
		http.MethodGet,
		"/public/guest/session",
		guestAuth(deviceA),
		nil,
	), http.StatusUnauthorized)
}
