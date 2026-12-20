package handler_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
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
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/mailer"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/midtrans"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/rbac"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/secretbox"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/repository/postgres"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/service"
)

// captureMailSender records messages without contacting an SMTP server.
// This fixture is intended for sequential tests.
type captureMailSender struct {
	sent []mailer.Message
}

func (m *captureMailSender) Send(
	ctx context.Context,
	msg mailer.Message,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	m.sent = append(m.sent, msg)

	return nil
}

// stubGatewayClient simulates Midtrans without making external requests.
// Keep each gateway instance isolated by merchant credential.
//
// Existing fields are retained for compatibility with other integration tests.
type stubGatewayClient struct {
	label          string
	merchantID     string
	chargeCalls    int
	lastChargeID   string
	lastChargeAmt  int64
	qrStringToGive string
	failCharges    int

	transactions map[string]int64
}

func (g *stubGatewayClient) MerchantIdentity() (string, string, string) {
	if g.merchantID == "" {
		return "", "", ""
	}

	return "byok", g.merchantID, "sandbox"
}

func (g *stubGatewayClient) ChargeCoreAPI(
	ctx context.Context,
	input midtrans.ChargeRequest,
) (*coreapi.ChargeResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if input.OrderID == "" || input.Amount <= 0 {
		return nil, fmt.Errorf("invalid charge request")
	}

	g.chargeCalls++
	g.lastChargeID = input.OrderID
	g.lastChargeAmt = input.Amount

	if g.failCharges > 0 {
		g.failCharges--
		return nil, fmt.Errorf("fixture gateway unavailable")
	}

	if g.transactions == nil {
		g.transactions = make(map[string]int64)
	}

	if previousAmount, exists := g.transactions[input.OrderID]; exists {
		if previousAmount != input.Amount {
			return nil, fmt.Errorf("provider order amount mismatch")
		}
	}

	g.transactions[input.OrderID] = input.Amount

	qr := g.qrStringToGive
	if qr == "" {
		qr = "000201010212-FIXTURE-" + g.label
	}

	return &coreapi.ChargeResponse{
		StatusCode:        "201",
		StatusMessage:     "Fixture charge created",
		TransactionID:     "tx-" + g.label + "-" + input.OrderID,
		OrderID:           input.OrderID,
		GrossAmount:       fmt.Sprintf("%d.00", input.Amount),
		PaymentType:       "qris",
		TransactionStatus: "pending",
		QRString:          qr,
	}, nil
}

func (g *stubGatewayClient) CheckTransaction(
	ctx context.Context,
	providerOrderID string,
) (*coreapi.TransactionStatusResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	amount, exists := g.transactions[providerOrderID]
	if !exists {
		return &coreapi.TransactionStatusResponse{
			StatusCode: "404",
			OrderID:    providerOrderID,
		}, nil
	}

	return &coreapi.TransactionStatusResponse{
		StatusCode:        "200",
		TransactionID:     "tx-" + g.label + "-" + providerOrderID,
		OrderID:           providerOrderID,
		GrossAmount:       fmt.Sprintf("%d.00", amount),
		Currency:          "IDR",
		PaymentType:       "qris",
		TransactionStatus: "settlement",
		FraudStatus:       "accept",
	}, nil
}

func (g *stubGatewayClient) DirectRefund(
	ctx context.Context,
	providerOrderID string,
	_ string,
	amount int64,
	_ string,
) (*coreapi.RefundResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	original, exists := g.transactions[providerOrderID]
	if !exists || amount <= 0 || amount > original {
		return nil, fmt.Errorf("invalid fixture refund")
	}

	return &coreapi.RefundResponse{
		StatusCode:   "200",
		RefundAmount: fmt.Sprintf("%d.00", amount),
		OrderID:      providerOrderID,
	}, nil
}

// signMidtransWebhook generates a synthetic notification signature.
// The signature secret is independent from the Core API Server Key.
func signMidtransWebhook(
	orderID string,
	statusCode string,
	grossAmount string,
	signatureSecret string,
) string {
	sum := sha512.Sum512([]byte(
		orderID + statusCode + grossAmount + signatureSecret,
	))

	return hex.EncodeToString(sum[:])
}

func TestGovernanceIntegration(t *testing.T) {
	const (
		testPIN           = "482913"
		platformAPIKey    = "fixture-platform-api"
		platformSignature = "fixture-platform-signature"
		tenantASignature  = "fixture-tenant-a-signature"
		tenantBSignature  = "fixture-tenant-b-signature"
		platformQR        = "000201010212-LANE1-SAAS-INVOICE"
	)

	dsn := strings.TrimSpace(os.Getenv("TEST_APP_DATABASE_URL"))
	migratorDSN := strings.TrimSpace(os.Getenv("TEST_MIGRATOR_DATABASE_URL"))

	if dsn == "" {
		t.Skip("TEST_APP_DATABASE_URL not configured")
	}

	if migratorDSN == "" {
		t.Fatal("TEST_MIGRATOR_DATABASE_URL not configured")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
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

	// Verify the actual runtime role used by the integration suite.
	var validRuntimeRole bool

	if err := db.GetContext(ctx, &validRuntimeRole, `
		SELECT
			rolname = 'cassy_app'
			AND NOT rolsuper
			AND NOT rolbypassrls
		FROM pg_roles
		WHERE rolname = current_user
	`); err != nil {
		t.Fatalf("inspect runtime role: %v", err)
	}

	if !validRuntimeRole {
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

		slug := "governance-" + label + "-" + suffix
		email := "owner." + slug + "@example.test"

		id, ownerID, err := service.BootstrapStore(
			ctx,
			migratorDB,
			service.BootstrapStoreInput{
				Slug:       slug,
				StoreName:  "Governance Fixture " + label,
				OwnerName:  "Synthetic Owner",
				OwnerEmail: email,
				PIN:        testPIN,
			},
		)
		if err != nil {
			t.Fatalf("bootstrap tenant %s: %v", label, err)
		}

		return tenantFixture{
			ID:      id,
			OwnerID: ownerID,
			Slug:    slug,
			Email:   email,
		}
	}

	storeA := bootstrap("a")
	storeB := bootstrap("b")
	storeC := bootstrap("clearance")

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
		t.Fatal("cashier fixture was not created exactly once")
	}

	inStore := func(
		storeID uuid.UUID,
		fn func(*sqlx.Tx) error,
	) {
		t.Helper()

		if err := database.WithTenantTx(ctx, db, storeID, fn); err != nil {
			t.Fatalf("tenant transaction: %v", err)
		}
	}

	// Dedicated catalog fixture for the tenant payment lane.
	productID := uuid.New()
	variantID := uuid.New()

	inStore(storeA.ID, func(tx *sqlx.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO products (
				id,
				store_id,
				name,
				base_price,
				is_available,
				track_stock
			)
			VALUES ($1, $2, 'Fixture Coffee', 25000, TRUE, FALSE)
		`, productID, storeA.ID)
		if err != nil {
			return err
		}

		_, err = tx.ExecContext(ctx, `
			INSERT INTO product_variants (
				id,
				store_id,
				product_id,
				name,
				price,
				is_default,
				is_available
			)
			VALUES ($1, $2, $3, 'Regular', 25000, TRUE, TRUE)
		`, variantID, storeA.ID, productID)

		return err
	})

	// All credentials below are synthetic test values.
	encKey := strings.Repeat("a1", 32)
	adminKey := strings.Repeat("fixture-admin-", 4)

	tenantAKey := "SB-Mid-server-" + strings.Repeat("A", 24)
	tenantBKey := "SB-Mid-server-" + strings.Repeat("B", 24)
	tenantCKey := "SB-Mid-server-" + strings.Repeat("C", 24)
	fallbackKey := "SB-Mid-server-" + strings.Repeat("F", 24)

	defaultGateway := &stubGatewayClient{
		label: "fallback",
	}

	platformGateway := &stubGatewayClient{
		label:          "platform",
		qrStringToGive: platformQR,
	}

	gatewayA := &stubGatewayClient{
		label:      "tenant-a",
		merchantID: "G111111111",
	}

	gatewayB := &stubGatewayClient{
		label:      "tenant-b",
		merchantID: "G222222222",
	}

	gatewayC := &stubGatewayClient{
		label:      "tenant-c",
		merchantID: "G333333333",
	}

	gateways := map[string]*stubGatewayClient{
		platformAPIKey: platformGateway,
		tenantAKey:     gatewayA,
		tenantBKey:     gatewayB,
		tenantCKey:     gatewayC,
	}

	mailCapture := &captureMailSender{}

	cfg := &config.Config{
		AppEnv:                             "staging",
		AppPublicURL:                       "https://cassy.example.test",
		CredentialEncryptionKey:            encKey,
		PlatformAdminAPIKey:                adminKey,
		MidtransIsProduction:               false,
		MidtransServerKey:                  fallbackKey,
		PlatformMidtransServerKey:          platformAPIKey,
		PlatformMidtransSignatureSecretKey: platformSignature,
		PlatformMidtransIsProduction:       false,
	}

	buildGateway := func(key string, production bool) service.GatewayClient {
		if production {
			t.Error("unexpected production gateway initialization")
			return &stubGatewayClient{
				label:       "blocked-production",
				failCharges: 100,
			}
		}

		if gateway, exists := gateways[key]; exists {
			return gateway
		}

		t.Error("unexpected gateway credential")

		return &stubGatewayClient{
			label:       "blocked-unknown",
			failCharges: 100,
		}
	}

	newGovernance := func(c *config.Config) *service.GovernanceService {
		return service.NewGovernanceService(
			db,
			c,
			service.WithGovernanceMailer(
				mailCapture,
				c.AppPublicURL,
			),
			service.WithGovernanceGatewayBuilder(buildGateway),
		)
	}

	gov := newGovernance(cfg)

	orderRepo := postgres.NewOrderRepository()
	paymentRepo := postgres.NewPaymentRepository()

	orderSvc := service.NewOrderService(db, orderRepo)

	paymentSvc := service.NewPaymentService(
		db,
		paymentRepo,
		orderRepo,
		defaultGateway,
		service.WithStoreGatewayResolver(
			gov.ResolveStoreGatewayClientTx,
		),
	)

	authSvc := service.NewAuthService(
		db,
		postgres.NewAuthRepository(),
		"integration-test-jwt-secret-at-least-32-chars",
		service.AuthPolicy{
			AccessTokenTTL:      15 * time.Minute,
			RefreshTokenTTL:     12 * time.Hour,
			SessionIdleTimeout:  2 * time.Hour,
			MaxSessions:         5,
			PINMaxFailures:      5,
			PINLockout:          15 * time.Minute,
			MaxConcurrentHashes: 8,
		},
	)

	ah := handler.NewAuthHandler(authSvc)
	gh := handler.NewGovernanceHandler(gov, adminKey)

	mh := handler.NewMidtransHandler(
		midtrans.NewClientWithKey(fallbackKey, false),
		nil,
	)

	mh.SetPlatformClient(
		midtrans.NewClientWithKey(platformAPIKey, false).
			WithSignatureSecretKey(platformSignature),
	)

	mh.SetPaymentService(paymentSvc)
	mh.SetGovernanceService(gov)

	gin.SetMode(gin.TestMode)

	router := gin.New()
	v1 := router.Group("/api/v1")

	v1.POST("/auth/staff/login", ah.Login)

	v1.POST("/payments/midtrans/webhook", mh.HandleWebhook)
	v1.POST("/payments/midtrans/webhook/:store_slug", mh.HandleTenantWebhook)

	v1.GET("/public/legal", gh.ListPublicLegalDocuments)
	v1.GET("/public/plans", gh.ListPublicSubscriptionPlans)
	v1.POST("/public/onboarding/apply", gh.SubmitOnboardingApplication)
	v1.POST("/public/onboarding/:id/verify-otp", gh.VerifyOnboardingOTP)
	v1.POST("/public/onboarding/:id/resend-otp", gh.ResendOnboardingOTP)
	v1.GET("/public/stores/:slug/cms", gh.GetPublicStoreCMS)

	store := v1.Group(
		"/store",
		ah.RequirePermission(rbac.StoreSettingsManage),
	)

	store.GET("/legal/acceptances", gh.ListTenantLegalAcceptances)
	store.POST("/legal/:id/accept", gh.AcceptLegalDocument)
	store.GET("/kyb", gh.GetStoreKYB)
	store.PUT("/kyb", gh.UpsertStoreKYB)
	store.GET("/payment-credentials", gh.GetStorePaymentCredentials)
	store.PUT("/payment-credentials", gh.UpsertStorePaymentCredentials)
	store.GET("/cms", gh.GetStoreCMS)
	store.PUT("/cms", gh.UpsertStoreCMS)
	store.GET("/notifications", gh.GetStoreNotifications)
	store.PUT("/notifications", gh.UpsertStoreNotifications)
	store.GET("/network/nodes", gh.ListNetworkNodes)
	store.PUT("/network/nodes", gh.UpsertNetworkNode)
	store.POST("/network/simulate", gh.RunNetworkSimulation)
	store.GET("/network/mikrotik", gh.GetStoreMikrotikProfile)
	store.PUT("/network/mikrotik", gh.UpsertStoreMikrotikProfile)
	store.POST("/network/mikrotik/generate-rsc", gh.GenerateStoreMikrotikRsc)
	store.GET("/subscription/invoices", gh.ListStoreSubscriptionInvoices)
	store.POST("/subscription/invoices", gh.CreateStoreSubscriptionInvoice)
	store.POST("/subscription/invoices/:id/sync", gh.SyncStoreSubscriptionInvoice)
	store.POST("/clearance", gh.RequestAccountClearance)
	store.POST("/clearance/:id/cancel", gh.CancelAccountClearance)

	platform := v1.Group("/platform", gh.RequirePlatformAdmin())

	platform.GET("/overview", gh.PlatformOverview)
	platform.GET("/onboarding", gh.ListOnboardingApplications)
	platform.POST("/onboarding/:id/review", gh.ReviewOnboardingApplication)
	platform.POST("/onboarding/:id/provision", gh.ProvisionOnboardingApplication)
	platform.POST("/tenants/:store_id/kyb-review", gh.ReviewStoreKYB)
	platform.POST("/tenants/:store_id/clearance/:id/execute", gh.ExecuteTenantClearance)
	platform.GET("/midtrans-readiness", gh.MidtransBusinessReviewReadiness)

	call := func(
		method string,
		path string,
		headers map[string]string,
		body any,
	) *httptest.ResponseRecorder {
		t.Helper()

		var payload []byte

		if body != nil {
			encoded, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("encode request: %v", err)
			}

			payload = encoded
		}

		req := httptest.NewRequestWithContext(
			ctx,
			method,
			"/api/v1"+path,
			bytes.NewReader(payload),
		)

		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}

		for key, value := range headers {
			req.Header.Set(key, value)
		}

		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)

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

	noSecrets := func(res *httptest.ResponseRecorder, secrets ...string) {
		t.Helper()

		for _, secret := range secrets {
			if secret != "" && bytes.Contains(res.Body.Bytes(), []byte(secret)) {
				t.Fatal("response contains unmasked sensitive data")
			}
		}
	}

	login := func(slug, email, pin string) map[string]string {
		t.Helper()

		res := expect(call(
			http.MethodPost,
			"/auth/staff/login",
			nil,
			map[string]string{
				"store_slug": slug,
				"email":      email,
				"pin":        pin,
			},
		), http.StatusOK)

		var session struct {
			AccessToken string `json:"access_token"`
		}

		decode(res, &session)

		if session.AccessToken == "" {
			t.Fatal("empty access token")
		}

		return map[string]string{
			"Authorization": "Bearer " + session.AccessToken,
		}
	}

	ownerA := login(storeA.Slug, storeA.Email, testPIN)
	ownerB := login(storeB.Slug, storeB.Email, testPIN)
	ownerC := login(storeC.Slug, storeC.Email, testPIN)
	cashier := login(storeA.Slug, cashierEmail, testPIN)

	admin := map[string]string{
		handler.PlatformAdminHeader: adminKey,
	}

	// This suite intentionally follows a sequential business lifecycle.
	// Do not parallelize the fixtures or gateway stubs.

	t.Log("Public plans and legal document integrity")

	var planBody struct {
		Plans []domain.SubscriptionPlan `json:"plans"`
	}

	decode(expect(call(
		http.MethodGet,
		"/public/plans",
		nil,
		nil,
	), http.StatusOK), &planBody)

	if len(planBody.Plans) < 4 {
		t.Fatal("expected at least four subscription plans")
	}

	for _, plan := range planBody.Plans {
		if plan.CommissionBPS != 0 {
			t.Errorf("plan %s has unexpected commission", plan.Code)
		}
	}

	var legalBody struct {
		Documents []domain.LegalDocument `json:"documents"`
	}

	decode(expect(call(
		http.MethodGet,
		"/public/legal?locale=id-ID",
		nil,
		nil,
	), http.StatusOK), &legalBody)

	var tosID uuid.UUID
	var tosSHA, pdpSHA string

	guestCount := make(map[domain.LegalDocumentType]int)

	for _, doc := range legalBody.Documents {
		switch doc.DocType {
		case domain.LegalDocTermsOfService:
			tosID = doc.ID
			tosSHA = strings.TrimSpace(doc.ContentSHA256)

		case domain.LegalDocPrivacyPDP:
			pdpSHA = strings.TrimSpace(doc.ContentSHA256)

		case domain.LegalDocGuestPrivacy, domain.LegalDocGuestTerms:
			guestCount[doc.DocType]++

			hash := sha256.Sum256([]byte(doc.ContentMarkdown))

			if hex.EncodeToString(hash[:]) != strings.TrimSpace(doc.ContentSHA256) {
				t.Fatal("guest legal document content hash mismatch")
			}

			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(doc.ContentMarkdown)), "draf") {
				t.Fatal("draft legal document is publicly visible")
			}

			if !strings.Contains(doc.ContentMarkdown, "GoPay") ||
				!strings.Contains(doc.ContentMarkdown, "ShopeePay") {
				t.Fatal("guest legal document omits supported wallet disclosures")
			}
		}
	}

	if tosID == uuid.Nil || len(tosSHA) != 64 || len(pdpSHA) != 64 {
		t.Fatal("required legal documents are unavailable")
	}

	if guestCount[domain.LegalDocGuestPrivacy] != 1 ||
		guestCount[domain.LegalDocGuestTerms] != 1 {
		t.Fatal("expected one active document per guest legal type")
	}

	t.Log("Authentication and RBAC")

	for _, path := range []string{
		"/store/payment-credentials",
		"/store/kyb",
		"/store/cms",
		"/store/notifications",
		"/store/network/nodes",
		"/store/network/mikrotik",
	} {
		expect(call(http.MethodGet, path, nil, nil), http.StatusUnauthorized)
		expect(call(http.MethodGet, path, cashier, nil), http.StatusForbidden)
		expect(call(http.MethodPut, path, cashier, map[string]any{}), http.StatusForbidden)
	}

	expect(call(
		http.MethodPost,
		"/store/clearance",
		cashier,
		map[string]string{"reason": "Unauthorized fixture"},
	), http.StatusForbidden)

	expect(call(
		http.MethodPost,
		"/store/legal/"+tosID.String()+"/accept",
		ownerA,
		nil,
	), http.StatusCreated)

	expect(call(
		http.MethodGet,
		"/store/legal/acceptances",
		ownerA,
		nil,
	), http.StatusOK)

	updateKYB := func(owner map[string]string, name, plan string) {
		t.Helper()

		expect(call(
			http.MethodPut,
			"/store/kyb",
			owner,
			map[string]any{
				"entity_type":         "perorangan",
				"legal_business_name": name,
				"plan_code":           plan,
				"billing_cycle":       "monthly",
			},
		), http.StatusOK)
	}

	updateKYB(ownerA, "Fixture A", "pro_cafe")
	updateKYB(ownerB, "Fixture B", "pro_cafe")
	updateKYB(ownerC, "Fixture C", "starter_umkm")

	t.Log("BYOK credential isolation and encryption")

	saveKey := func(
		owner map[string]string,
		merchantID string,
		serverKey string,
		signature string,
		verify bool,
	) *httptest.ResponseRecorder {
		t.Helper()

		res := expect(call(
			http.MethodPut,
			"/store/payment-credentials",
			owner,
			map[string]any{
				"environment":                  "sandbox",
				"merchant_id":                  merchantID,
				"client_key":                   "SB-Mid-client-fixture-123456789",
				"server_key":                   serverKey,
				"signature_secret_key":         signature,
				"is_enabled":                   true,
				"fallback_static_qris_enabled": true,
				"verify_live":                  verify,
			},
		), http.StatusOK)

		noSecrets(res, serverKey, signature)

		return res
	}

	expect(call(
		http.MethodPut,
		"/store/payment-credentials",
		ownerA,
		map[string]any{
			"environment": "production",
			"merchant_id": "G999999999",
			"client_key":  "Mid-client-fixture-production",
			"server_key":  "Mid-server-fixture-production",
			"is_enabled":  true,
		},
	), http.StatusUnprocessableEntity)

	savedA := saveKey(
		ownerA,
		gatewayA.merchantID,
		tenantAKey,
		tenantASignature,
		false,
	)

	if strings.Contains(savedA.Body.String(), "connection_verified_at") ||
		strings.Contains(savedA.Body.String(), "webhook_verified_at") {
		t.Fatal("saving credentials created false verification evidence")
	}

	saveKey(
		ownerB,
		gatewayB.merchantID,
		tenantBKey,
		tenantBSignature,
		false,
	)

	verifiedA := expect(call(
		http.MethodPut,
		"/store/payment-credentials",
		ownerA,
		map[string]any{
			"environment": "sandbox",
			"merchant_id": gatewayA.merchantID,
			"client_key":  "SB-Mid-client-fixture-123456789",
			"is_enabled":  true,
			"verify_live": true,
		},
	), http.StatusOK)

	if !strings.Contains(verifiedA.Body.String(), "connection_verified_at") ||
		strings.Contains(verifiedA.Body.String(), "webhook_verified_at") {
		t.Fatal("connection verification produced unexpected evidence")
	}

	getB := expect(call(
		http.MethodGet,
		"/store/payment-credentials",
		ownerB,
		nil,
	), http.StatusOK)

	noSecrets(
		getB,
		tenantAKey,
		tenantASignature,
		tenantBKey,
		tenantBSignature,
		gatewayA.merchantID,
	)

	if !strings.Contains(getB.Body.String(), gatewayB.merchantID) {
		t.Fatal("tenant B cannot read its own merchant configuration")
	}

	box, err := secretbox.New(encKey)
	if err != nil {
		t.Fatalf("initialize credential encryption: %v", err)
	}

	var ciphertext []byte

	inStore(storeA.ID, func(tx *sqlx.Tx) error {
		return tx.GetContext(ctx, &ciphertext, `
			SELECT server_key_ciphertext
			FROM store_payment_credentials
			WHERE store_id = $1
		`, storeA.ID)
	})

	if len(ciphertext) == 0 || bytes.Contains(ciphertext, []byte(tenantAKey)) {
		t.Fatal("invalid encrypted credential storage")
	}

	plain, err := box.Open(
		ciphertext,
		fmt.Sprintf("store:%s:midtrans_server_key", storeA.ID),
	)
	if err != nil || string(plain) != tenantAKey {
		t.Fatal("cannot decrypt credential with its original AAD")
	}

	if _, err := box.Open(
		ciphertext,
		fmt.Sprintf("store:%s:midtrans_server_key", storeB.ID),
	); err == nil {
		t.Fatal("cross-tenant ciphertext transplant was accepted")
	}

	tampered := bytes.Clone(ciphertext)
	tampered[len(tampered)-1] ^= 0xff

	if _, err := box.Open(
		tampered,
		fmt.Sprintf("store:%s:midtrans_server_key", storeA.ID),
	); err == nil {
		t.Fatal("tampered ciphertext was accepted")
	}

	var foreignCredentials int

	inStore(storeB.ID, func(tx *sqlx.Tx) error {
		return tx.GetContext(ctx, &foreignCredentials, `
			SELECT COUNT(*)
			FROM store_payment_credentials
			WHERE store_id = $1
		`, storeA.ID)
	})

	if foreignCredentials != 0 {
		t.Fatal("RLS exposed another tenant's credentials")
	}

	t.Log("Tenant payment lane and webhook verification")

	createdOrder, err := orderSvc.CreateOrder(
		ctx,
		storeA.ID,
		service.OrderCreationInput{
			IdempotencyKey: "gov-order-" + uuid.NewString(),
			OrderType:      domain.OrderTypeTakeaway,
			CustomerName:   "Synthetic Guest",
			Items: []service.OrderItemInput{
				{
					ProductID: productID,
					VariantID: &variantID,
					Quantity:  1,
				},
			},
		},
	)
	if err != nil {
		t.Fatalf("create order fixture: %v", err)
	}

	payment, err := paymentSvc.InitiatePayment(
		ctx,
		storeA.ID,
		service.InitiatePaymentInput{
			OrderID:        createdOrder.Order.ID,
			IdempotencyKey: "gov-payment-" + uuid.NewString(),
			Method:         domain.PaymentMethodQRIS,
		},
	)
	if err != nil {
		t.Fatalf("initiate BYOK payment: %v", err)
	}

	if gatewayA.chargeCalls != 1 ||
		gatewayB.chargeCalls != 0 ||
		defaultGateway.chargeCalls != 0 ||
		platformGateway.chargeCalls != 0 {
		t.Fatal("payment routed to an unexpected gateway")
	}

	if gatewayA.lastChargeAmt != payment.Payment.Amount ||
		gatewayA.lastChargeID != payment.Payment.ProviderOrderID {
		t.Fatal("gateway charge amount or provider order ID mismatch")
	}

	paymentStatus := func() string {
		t.Helper()

		var status string

		inStore(storeA.ID, func(tx *sqlx.Tx) error {
			return tx.GetContext(ctx, &status, `
				SELECT status
				FROM payments
				WHERE store_id = $1
				  AND id = $2
			`, storeA.ID, payment.Payment.ID)
		})

		return status
	}

	webhookBody := func(
		orderID string,
		transactionID string,
		amount int64,
		signature string,
	) map[string]any {
		gross := fmt.Sprintf("%d.00", amount)

		return map[string]any{
			"order_id":           orderID,
			"transaction_id":     transactionID,
			"transaction_status": "settlement",
			"status_code":        "200",
			"gross_amount":       gross,
			"fraud_status":       "accept",
			"payment_type":       "qris",
			"currency":           "IDR",
			"signature_key": signMidtransWebhook(
				orderID,
				"200",
				gross,
				signature,
			),
		}
	}

	providerOrderID := payment.Payment.ProviderOrderID
	transactionID := "tx-tenant-a-" + providerOrderID
	tenantWebhook := "/payments/midtrans/webhook/" + storeA.Slug

	for _, wrongSignature := range []string{
		fallbackKey,
		tenantAKey,
		tenantBSignature,
		platformSignature,
	} {
		expect(call(
			http.MethodPost,
			tenantWebhook,
			nil,
			webhookBody(
				providerOrderID,
				transactionID,
				payment.Payment.Amount,
				wrongSignature,
			),
		), http.StatusUnauthorized)
	}

	if paymentStatus() == string(domain.PaymentStatusPaid) {
		t.Fatal("invalid signature settled a tenant payment")
	}

	// Use the correct signature on the wrong tenant endpoint.
	expect(call(
		http.MethodPost,
		"/payments/midtrans/webhook/"+storeB.Slug,
		nil,
		webhookBody(
			providerOrderID,
			transactionID,
			payment.Payment.Amount,
			tenantASignature,
		),
	), http.StatusUnauthorized)

	validWebhook := webhookBody(
		providerOrderID,
		transactionID,
		payment.Payment.Amount,
		tenantASignature,
	)

	expect(call(
		http.MethodPost,
		tenantWebhook,
		nil,
		validWebhook,
	), http.StatusOK)

	if paymentStatus() != string(domain.PaymentStatusPaid) {
		t.Fatal("valid webhook did not settle the payment")
	}

	var paidOrderStatus string

	inStore(storeA.ID, func(tx *sqlx.Tx) error {
		return tx.GetContext(ctx, &paidOrderStatus, `
			SELECT payment_status
			FROM orders
			WHERE store_id = $1
			  AND id = $2
		`, storeA.ID, createdOrder.Order.ID)
	})

	if paidOrderStatus != "paid" {
		t.Fatal("order payment status was not updated")
	}

	expect(call(
		http.MethodPost,
		tenantWebhook,
		nil,
		validWebhook,
	), http.StatusOK)

	if paymentStatus() != string(domain.PaymentStatusPaid) {
		t.Fatal("duplicate webhook changed settled payment state")
	}

	if gatewayA.chargeCalls != 1 {
		t.Fatal("webhook replay unexpectedly created another charge")
	}

	verifiedCallback := expect(call(
		http.MethodGet,
		"/store/payment-credentials",
		ownerA,
		nil,
	), http.StatusOK)

	if !strings.Contains(verifiedCallback.Body.String(), "webhook_verified_at") {
		t.Fatal("valid callback did not record verification evidence")
	}

	rotatedTenantSignature := "fixture-tenant-a-rotated-signature"

	rotatedTenant := expect(call(
		http.MethodPut,
		"/store/payment-credentials",
		ownerA,
		map[string]any{
			"environment":          "sandbox",
			"merchant_id":          gatewayA.merchantID,
			"client_key":           "SB-Mid-client-fixture-123456789",
			"is_enabled":           true,
			"signature_secret_key": rotatedTenantSignature,
		},
	), http.StatusOK)

	if strings.Contains(rotatedTenant.Body.String(), "webhook_verified_at") ||
		!strings.Contains(rotatedTenant.Body.String(), "connection_verified_at") {
		t.Fatal("signature rotation invalidated incorrect evidence")
	}

	// Historical notifications must not revalidate a rotated callback.
	call(http.MethodPost, tenantWebhook, nil, validWebhook)

	afterRotation := expect(call(
		http.MethodGet,
		"/store/payment-credentials",
		ownerA,
		nil,
	), http.StatusOK)

	if strings.Contains(afterRotation.Body.String(), "webhook_verified_at") {
		t.Fatal("historical replay revalidated rotated callback credentials")
	}

	t.Log("Storefront CMS validation and public projection")

	expect(call(
		http.MethodPut,
		"/store/cms",
		ownerA,
		map[string]any{
			"default_locale": "id-ID",
			"hero_title_id":  "Kopi \u2014 Segar",
		},
	), http.StatusUnprocessableEntity)

	expect(call(
		http.MethodPut,
		"/store/cms",
		ownerA,
		map[string]any{
			"default_locale": "id-ID",
			"primary_hex":    "#12345",
		},
	), http.StatusUnprocessableEntity)

	expect(call(
		http.MethodPut,
		"/store/cms",
		ownerA,
		map[string]any{
			"default_locale":         "id-ID",
			"supported_locales":      []string{"id-ID", "en-US"},
			"hero_title_id":          "Kopi Nusantara",
			"hero_title_en":          "Indonesian Specialty Coffee",
			"announcement_banner_id": "Pesan langsung dari meja.",
			"announcement_banner_en": "Order directly from your table.",
			"primary_hex":            "#1F5F52",
			"accent_hex":             "#E9A23B",
			"high_contrast_mode":     true,
		},
	), http.StatusOK)

	publicCMS := expect(call(
		http.MethodGet,
		"/public/stores/"+storeA.Slug+"/cms",
		nil,
		nil,
	), http.StatusOK)

	if !strings.Contains(publicCMS.Body.String(), "Indonesian Specialty Coffee") {
		t.Fatal("public CMS did not return configured bilingual content")
	}

	noSecrets(publicCMS, tenantAKey, tenantASignature, rotatedTenantSignature)

	expect(call(
		http.MethodPut,
		"/store/cms",
		ownerA,
		map[string]string{"default_locale": "id-ID"},
	), http.StatusOK)

	clearedCMS := expect(call(
		http.MethodGet,
		"/public/stores/"+storeA.Slug+"/cms",
		nil,
		nil,
	), http.StatusOK)

	var colors struct {
		Primary string `json:"primary_hex"`
		Accent  string `json:"accent_hex"`
	}

	decode(clearedCMS, &colors)

	if colors.Primary != "" || colors.Accent != "" {
		t.Fatal("cleared CMS retained overridden colors")
	}

	t.Log("Notification credentials and hardware topology")

	const smtpSecret = "fixture-smtp-password-123456789"
	const whatsappSecret = "fixture-whatsapp-token-123456789"

	notificationRes := expect(call(
		http.MethodPut,
		"/store/notifications",
		ownerA,
		map[string]any{
			"email_mode":               "custom_smtp",
			"smtp_host":                "smtp.example.test",
			"smtp_port":                465,
			"smtp_tls_mode":            "implicit",
			"smtp_username":            "receipt@example.test",
			"smtp_password":            smtpSecret,
			"smtp_from_email":          "receipt@example.test",
			"smtp_from_name":           "Cassy Fixture",
			"whatsapp_mode":            "custom_cloud_api",
			"whatsapp_phone_number_id": "1092837465",
			"whatsapp_token":           whatsappSecret,
		},
	), http.StatusOK)

	noSecrets(notificationRes, smtpSecret, whatsappSecret)

	noSecrets(expect(call(
		http.MethodGet,
		"/store/notifications",
		ownerA,
		nil,
	), http.StatusOK), smtpSecret, whatsappSecret)

	expect(call(
		http.MethodPut,
		"/store/network/nodes",
		ownerA,
		map[string]any{
			"node_name":           "Fixture Printer",
			"node_type":           "escpos_printer",
			"connection_protocol": "lan_tcp_9100",
			"local_ip":            "192.168.10.210",
			"local_port":          9100,
			"mac_address":         "AA:BB:CC:11:22:33",
			"paper_width_mm":      80,
			"drawer_kick_enabled": true,
			"health_status":       "online",
			"last_latency_ms":     4,
		},
	), http.StatusOK)

	for _, scenario := range []string{
		"healthy",
		"wan_offline",
		"printer_paper_out",
		"lan_ip_conflict",
		"midtrans_review",
	} {
		expect(call(
			http.MethodPost,
			"/store/network/simulate",
			ownerA,
			map[string]string{"scenario": scenario},
		), http.StatusOK)
	}

	expect(call(
		http.MethodPut,
		"/store/network/mikrotik",
		ownerA,
		map[string]any{
			"pos_vlan_cidr":   "192.168.10.0/24",
			"staff_vlan_cidr": "192.168.20.0/24",
			"guest_vlan_cidr": "192.168.30.0/24",
			"sftp_port":       21,
		},
	), http.StatusUnprocessableEntity)

	expect(call(
		http.MethodPut,
		"/store/network/mikrotik",
		ownerA,
		map[string]any{
			"pos_vlan_cidr":   "192.168.30.0/24",
			"staff_vlan_cidr": "192.168.20.0/24",
			"guest_vlan_cidr": "192.168.30.0/23",
			"sftp_port":       2222,
		},
	), http.StatusUnprocessableEntity)

	expect(call(
		http.MethodPut,
		"/store/network/mikrotik",
		ownerA,
		map[string]any{
			"router_model":          "hAP ax2 (RouterOS v7)",
			"wan_primary_interface": "ether1",
			"wan_backup_interface":  "ether2",
			"pos_vlan_cidr":         "192.168.10.0/24",
			"staff_vlan_cidr":       "192.168.20.0/24",
			"guest_vlan_cidr":       "192.168.30.0/24",
			"pos_wifi_ssid":         "Cassy-POS-Fixture",
			"guest_wifi_ssid":       "Cassy-Guest-Fixture",
			"guest_rate_limit_mbps": 25,
			"pos_reserved_mbps":     15,
			"sftp_port":             2222,
			"winbox_port":           8291,
			"winbox_allowed_cidr":   "192.168.10.0/24",
			"dns_servers":           "1.1.1.1,8.8.8.8",
		},
	), http.StatusOK)

	var bundle domain.MikrotikRscBundle

	decode(expect(call(
		http.MethodPost,
		"/store/network/mikrotik/generate-rsc",
		ownerA,
		nil,
	), http.StatusOK), &bundle)

	if !bundle.FileZillaSFTPPolicy.PlainFTPBlocked ||
		bundle.FileZillaSFTPPolicy.PlainFTPPortBlocked != 21 ||
		!strings.Contains(bundle.RscScript, "set ftp disabled=yes") ||
		!strings.Contains(bundle.RscScript, "AA:BB:CC:11:22:33") ||
		!strings.Contains(bundle.RscScript, "Block Guest WiFi -> POS") ||
		len(bundle.WinboxSteps) < 6 {
		t.Fatal("generated network configuration lacks required policies")
	}

	t.Log("Platform subscription billing lane")

	createInvoice := func() domain.PlatformInvoice {
		t.Helper()

		var invoice domain.PlatformInvoice

		decode(expect(call(
			http.MethodPost,
			"/store/subscription/invoices",
			ownerA,
			map[string]string{
				"plan_code":     "pro_cafe",
				"billing_cycle": "monthly",
			},
		), http.StatusCreated), &invoice)

		if invoice.ID == uuid.Nil || invoice.AmountIDR <= 0 {
			t.Fatal("invalid platform invoice")
		}

		return invoice
	}

	invoiceStatus := func(id uuid.UUID) string {
		t.Helper()

		var status string

		inStore(storeA.ID, func(tx *sqlx.Tx) error {
			return tx.GetContext(ctx, &status, `
				SELECT status
				FROM platform_invoices
				WHERE store_id = $1
				  AND id = $2
			`, storeA.ID, id)
		})

		return status
	}

	tenantCharges := gatewayA.chargeCalls
	platformCharges := platformGateway.chargeCalls

	invoice := createInvoice()

	if invoice.ProviderQRString != platformQR ||
		platformGateway.chargeCalls != platformCharges+1 ||
		gatewayA.chargeCalls != tenantCharges {
		t.Fatal("platform billing was not isolated from tenant billing")
	}

	if platformGateway.lastChargeAmt != invoice.AmountIDR {
		t.Fatal("platform invoice charge amount mismatch")
	}

	invoiceWebhook := func(signature string) map[string]any {
		return webhookBody(
			invoice.ID.String(),
			"tx-platform-"+invoice.ID.String(),
			invoice.AmountIDR,
			signature,
		)
	}

	wrongLane := call(
		http.MethodPost,
		tenantWebhook,
		nil,
		invoiceWebhook(rotatedTenantSignature),
	)

	if wrongLane.Code == http.StatusOK ||
		invoiceStatus(invoice.ID) == string(domain.PlatformInvoicePaid) {
		t.Fatal("tenant callback settled a platform invoice")
	}

	expect(call(
		http.MethodPost,
		"/payments/midtrans/webhook",
		nil,
		invoiceWebhook(fallbackKey),
	), http.StatusUnauthorized)

	// Historical platform invoices must retain their original
	// credential binding across platform merchant rotation.
	rotatedConfig := *cfg
	rotatedConfig.PlatformMidtransServerKey = "fixture-platform-rotated-api"
	rotatedConfig.PlatformMidtransSignatureSecretKey = "fixture-platform-rotated-signature"

	gateways[rotatedConfig.PlatformMidtransServerKey] = &stubGatewayClient{
		label: "rotated-platform",
	}

	func() {
		mh.SetGovernanceService(newGovernance(&rotatedConfig))

		mh.SetPlatformClient(
			midtrans.NewClientWithKey(
				rotatedConfig.PlatformMidtransServerKey,
				false,
			).WithSignatureSecretKey(
				rotatedConfig.PlatformMidtransSignatureSecretKey,
			),
		)

		defer mh.SetGovernanceService(gov)

		defer mh.SetPlatformClient(
			midtrans.NewClientWithKey(platformAPIKey, false).
				WithSignatureSecretKey(platformSignature),
		)

		expect(call(
			http.MethodPost,
			"/payments/midtrans/webhook",
			nil,
			invoiceWebhook(rotatedConfig.PlatformMidtransSignatureSecretKey),
		), http.StatusUnauthorized)

		if invoiceStatus(invoice.ID) == string(domain.PlatformInvoicePaid) {
			t.Fatal("new merchant credentials settled a historical invoice")
		}

		res := expect(call(
			http.MethodPost,
			"/payments/midtrans/webhook",
			nil,
			invoiceWebhook(platformSignature),
		), http.StatusOK)

		if !strings.Contains(res.Body.String(), `"lane":"platform_subscription"`) {
			t.Fatal("incorrect platform webhook lane")
		}

		replay := expect(call(
			http.MethodPost,
			"/payments/midtrans/webhook",
			nil,
			invoiceWebhook(platformSignature),
		), http.StatusOK)

		if !strings.Contains(replay.Body.String(), `"duplicate":true`) {
			t.Fatal("platform webhook replay was not identified")
		}
	}()

	if invoiceStatus(invoice.ID) != string(domain.PlatformInvoicePaid) {
		t.Fatal("valid platform webhook did not settle invoice")
	}

	t.Log("Platform charge recovery and reconciliation")

	platformGateway.failCharges = 1

	retryInvoice := createInvoice()

	if retryInvoice.ProviderQRString != "" ||
		retryInvoice.Status != domain.PlatformInvoicePending {
		t.Fatal("failed charge did not preserve a recoverable pending invoice")
	}

	syncInvoice := func(id uuid.UUID) domain.PlatformInvoice {
		t.Helper()

		var out domain.PlatformInvoice

		decode(expect(call(
			http.MethodPost,
			"/store/subscription/invoices/"+id.String()+"/sync",
			ownerA,
			nil,
		), http.StatusOK), &out)

		return out
	}

	retried := syncInvoice(retryInvoice.ID)

	if retried.ProviderQRString == "" ||
		retried.Status != domain.PlatformInvoicePending ||
		platformGateway.lastChargeID != retryInvoice.ID.String() {
		t.Fatal("invoice retry did not reuse its provider order identity")
	}

	if settled := syncInvoice(retryInvoice.ID); settled.Status != domain.PlatformInvoicePaid {
		t.Fatal("invoice reconciliation did not apply settlement")
	}

	expect(call(
		http.MethodPost,
		"/store/subscription/invoices/"+retryInvoice.ID.String()+"/sync",
		ownerB,
		nil,
	), http.StatusNotFound)

	expect(call(
		http.MethodPost,
		"/store/subscription/invoices/"+uuid.NewString()+"/sync",
		ownerA,
		nil,
	), http.StatusNotFound)

	t.Log("Onboarding idempotency, privacy and OTP gate")

	const rawNIB = "9120300988771"
	const rawNPWP = "092233445566000"

	onboardingEmail := "onboarding." + suffix + "@example.test"

	application := map[string]any{
		"idempotency_key":      "onboard-" + uuid.NewString(),
		"requested_slug":       "onboarding-" + suffix,
		"business_name":        "Synthetic Onboarding Cafe",
		"business_entity_type": "perorangan",
		"owner_name":           "Synthetic Applicant",
		"owner_email":          onboardingEmail,
		"owner_phone":          "+6281299887766",
		"city_region":          "Jakarta",
		"selected_plan_code":   "pro_cafe",
		"billing_cycle":        "monthly",
		"nib":                  rawNIB,
		"npwp":                 rawNPWP,
		"accepted_tos_sha256":  tosSHA,
		"accepted_pdp_sha256":  pdpSHA,
	}

	mailBefore := len(mailCapture.sent)

	applied := expect(call(
		http.MethodPost,
		"/public/onboarding/apply",
		nil,
		application,
	), http.StatusCreated)

	noSecrets(applied, rawNIB, rawNPWP)

	var submitted struct {
		Application domain.TenantOnboardingApplication `json:"application"`
		Replay      bool                               `json:"is_idempotent_replay"`
	}

	decode(applied, &submitted)

	appID := submitted.Application.ID

	if appID == uuid.Nil {
		t.Fatal("onboarding application has an empty ID")
	}

	replayed := expect(call(
		http.MethodPost,
		"/public/onboarding/apply",
		nil,
		application,
	), http.StatusOK)

	var replayApplication struct {
		Application domain.TenantOnboardingApplication `json:"application"`
		Replay      bool                               `json:"is_idempotent_replay"`
	}

	decode(replayed, &replayApplication)

	if replayApplication.Application.ID != appID || !replayApplication.Replay {
		t.Fatal("onboarding replay produced an inconsistent application")
	}

	application["requested_slug"] = "conflict-" + suffix

	expect(call(
		http.MethodPost,
		"/public/onboarding/apply",
		nil,
		application,
	), http.StatusConflict)

	if len(mailCapture.sent)-mailBefore != 1 {
		t.Fatal("onboarding replay generated an unexpected number of OTP emails")
	}

	onboardingPath := "/public/onboarding/" + appID.String()
	adminOnboardingPath := "/platform/onboarding/" + appID.String()

	provisionPayload := map[string]any{
		"initial_owner_pin": "583924",
		"table_count":       3,
	}

	premature := expect(call(
		http.MethodPost,
		adminOnboardingPath+"/provision",
		admin,
		provisionPayload,
	), http.StatusUnprocessableEntity)

	if !strings.Contains(premature.Body.String(), "EMAIL_OTP_UNVERIFIED") {
		t.Fatal("expected unverified OTP provisioning guard")
	}

	expect(call(
		http.MethodPost,
		onboardingPath+"/resend-otp",
		nil,
		map[string]any{},
	), http.StatusTooManyRequests)

	otpPattern := regexp.MustCompile(`^[0-9]{6}$`)

	var otp string

	for _, message := range mailCapture.sent[mailBefore:] {
		if message.To != onboardingEmail {
			continue
		}

		for _, line := range strings.Split(message.Text, "\n") {
			line = strings.TrimSpace(line)

			if otpPattern.MatchString(line) {
				otp = line
				break
			}
		}
	}

	if otp == "" {
		t.Fatal("onboarding OTP was not captured")
	}

	wrongOTP := "000000"
	if otp == wrongOTP {
		wrongOTP = "999999"
	}

	expect(call(
		http.MethodPost,
		onboardingPath+"/verify-otp",
		nil,
		map[string]string{"otp_code": wrongOTP},
	), http.StatusUnprocessableEntity)

	verified := expect(call(
		http.MethodPost,
		onboardingPath+"/verify-otp",
		nil,
		map[string]string{"otp_code": otp},
	), http.StatusOK)

	noSecrets(verified, otp, rawNIB, rawNPWP)

	if !strings.Contains(verified.Body.String(), `"status":"submitted"`) {
		t.Fatal("OTP verification did not submit onboarding application")
	}

	var provisioned domain.ProvisionedStoreResult

	decode(expect(call(
		http.MethodPost,
		adminOnboardingPath+"/provision",
		admin,
		provisionPayload,
	), http.StatusCreated), &provisioned)

	if provisioned.KYBStatus != domain.KYBUnverified ||
		len(provisioned.Tables) != 3 {
		t.Fatal("unexpected provisioned tenant state")
	}

	reprovision := expect(call(
		http.MethodPost,
		adminOnboardingPath+"/provision",
		admin,
		provisionPayload,
	), http.StatusOK)

	if !strings.Contains(reprovision.Body.String(), `"already_existed":true`) {
		t.Fatal("tenant provisioning is not idempotent")
	}

	newOwner := login(
		provisioned.StoreSlug,
		provisioned.OwnerEmail,
		"583924",
	)

	const newTenantKey = "SB-Mid-server-fixture-new-tenant"
	const newTenantSignature = "fixture-new-tenant-signature"

	gateways[newTenantKey] = &stubGatewayClient{
		label:      "new-tenant",
		merchantID: "G357841497",
	}

	saveKey(
		newOwner,
		"G357841497",
		newTenantKey,
		newTenantSignature,
		true,
	)

	expect(call(
		http.MethodPut,
		"/store/payment-credentials",
		newOwner,
		map[string]any{
			"environment": "production",
			"merchant_id": "G357841497",
			"client_key":  "Mid-client-fixture-production",
			"server_key":  "Mid-server-fixture-production",
			"is_enabled":  false,
		},
	), http.StatusUnprocessableEntity)

	t.Log("Platform authorization and readiness")

	unconfigured := handler.NewGovernanceHandler(gov, "")
	unconfiguredRouter := gin.New()

	unconfiguredRouter.GET(
		"/overview",
		unconfigured.RequirePlatformAdmin(),
		unconfigured.PlatformOverview,
	)

	unconfiguredResponse := httptest.NewRecorder()

	unconfiguredRouter.ServeHTTP(
		unconfiguredResponse,
		httptest.NewRequestWithContext(
			ctx,
			http.MethodGet,
			"/overview",
			nil,
		),
	)

	expect(unconfiguredResponse, http.StatusServiceUnavailable)

	expect(call(
		http.MethodGet,
		"/platform/overview",
		nil,
		nil,
	), http.StatusUnauthorized)

	expect(call(
		http.MethodGet,
		"/platform/overview",
		map[string]string{
			handler.PlatformAdminHeader: "invalid-admin-key",
		},
		nil,
	), http.StatusUnauthorized)

	expect(call(
		http.MethodGet,
		"/platform/overview",
		admin,
		nil,
	), http.StatusOK)

	var readiness domain.MidtransBusinessReviewReadiness

	decode(expect(call(
		http.MethodGet,
		"/platform/midtrans-readiness",
		admin,
		nil,
	), http.StatusOK), &readiness)

	if readiness.ScorePercent < 0 ||
		readiness.ScorePercent > 100 ||
		len(readiness.Checks) == 0 {
		t.Fatal("invalid readiness report")
	}

	expect(call(
		http.MethodPost,
		adminOnboardingPath+"/review",
		admin,
		map[string]string{
			"status":       "approved",
			"review_notes": "Synthetic review",
		},
	), http.StatusOK)

	expect(call(
		http.MethodPost,
		"/platform/tenants/"+storeA.ID.String()+"/kyb-review",
		admin,
		map[string]string{
			"kyb_status":          "verified",
			"subscription_status": "active",
			"review_notes":        "Synthetic KYB review",
		},
	), http.StatusOK)

	t.Log("Account clearance guard and destructive lifecycle")

	expect(call(
		http.MethodPost,
		"/store/clearance",
		ownerA,
		map[string]string{
			"reason": "Fixture active order guard",
		},
	), http.StatusConflict)

	saveKey(
		ownerC,
		gatewayC.merchantID,
		tenantCKey,
		"fixture-tenant-c-signature",
		false,
	)

	var clearance domain.TenantClearanceRequest

	decode(expect(call(
		http.MethodPost,
		"/store/clearance",
		ownerC,
		map[string]string{
			"reason": "Synthetic account closure",
		},
	), http.StatusCreated), &clearance)

	if clearance.ID == uuid.Nil ||
		clearance.Channel != "pos" ||
		time.Until(clearance.CoolingOffEndsAt) < 29*24*time.Hour {
		t.Fatal("unexpected account clearance cooling-off state")
	}

	// Advance only the isolated fixture deadline.
	// Never shorten a real tenant's clearance period.
	result, err = migratorDB.ExecContext(ctx, `
		UPDATE tenant_clearance_requests
		SET cooling_off_ends_at = NOW() - INTERVAL '1 minute'
		WHERE store_id = $1
		  AND id = $2
		  AND status = 'cooling_off'
	`, storeC.ID, clearance.ID)
	if err != nil {
		t.Fatalf("advance fixture cooling-off period: %v", err)
	}

	affected, err = result.RowsAffected()
	if err != nil || affected != 1 {
		t.Fatal("expected exactly one clearance fixture deadline update")
	}

	expect(call(
		http.MethodPost,
		fmt.Sprintf(
			"/platform/tenants/%s/clearance/%s/execute",
			storeC.ID,
			clearance.ID,
		),
		admin,
		nil,
	), http.StatusOK)

	var cleared struct {
		Masked      string `db:"server_key_masked"`
		Enabled     bool   `db:"is_enabled"`
		StoreActive bool   `db:"store_active"`
		ActiveUsers int    `db:"active_users"`
	}

	if err := migratorDB.GetContext(ctx, &cleared, `
		SELECT
			c.server_key_masked,
			c.is_enabled,
			s.is_active AS store_active,
			(
				SELECT COUNT(*)
				FROM users
				WHERE store_id = s.id
				  AND is_active
			) AS active_users
		FROM store_payment_credentials c
		JOIN stores s ON s.id = c.store_id
		WHERE s.id = $1
	`, storeC.ID); err != nil {
		t.Fatalf("inspect clearance result: %v", err)
	}

	if cleared.Masked != "REVOKED" ||
		cleared.Enabled ||
		cleared.StoreActive ||
		cleared.ActiveUsers != 0 {
		t.Fatal("account clearance did not revoke tenant credentials and access")
	}

	// Closing one tenant must not alter another tenant's financial state.
	if paymentStatus() != string(domain.PaymentStatusPaid) ||
		invoiceStatus(invoice.ID) != string(domain.PlatformInvoicePaid) {
		t.Fatal("account clearance affected another tenant's financial state")
	}
}
