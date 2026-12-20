package handler_test

import (
	"bytes"
	"context"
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
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/config"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/domain"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/handler"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/database"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/rbac"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/repository/postgres"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/service"
)

// TestIntegrationPlanLimitsW4 verifies public subscription pricing,
// atomic device quotas, feature entitlements, expired trials,
// and subscription reactivation on an isolated tenant.
func TestIntegrationPlanLimitsW4(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TEST_APP_DATABASE_URL"))
	migratorDSN := strings.TrimSpace(os.Getenv("TEST_MIGRATOR_DATABASE_URL"))

	if dsn == "" || migratorDSN == "" {
		t.Skip("TEST_APP_DATABASE_URL and TEST_MIGRATOR_DATABASE_URL required")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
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

	const pin = "739164"

	suffix := uuid.NewString()[:8]
	slug := "w4-" + suffix
	ownerEmail := "owner.w4." + suffix + "@example.test"

	storeID, _, err := service.BootstrapStore(
		ctx,
		migratorDB,
		service.BootstrapStoreInput{
			Slug:       slug,
			StoreName:  "Kafe Batas",
			OwnerName:  "Pemilik Batas",
			OwnerEmail: ownerEmail,
			PIN:        pin,
		},
	)
	if err != nil {
		t.Fatalf("bootstrap store: %v", err)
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

	dh := handler.NewDeviceHandler(
		service.NewDeviceService(
			db,
			service.NewCatalogService(db),
		),
	)

	fh := handler.NewFeatureHandler(
		service.NewFeatureService(db),
	)

	gh := handler.NewGovernanceHandler(
		service.NewGovernanceService(db, &config.Config{
			AppEnv: "test",
		}),
		"",
	)

	const (
		loginPath    = "/api/v1/auth/staff/login"
		plansPath    = "/api/v1/public/plans"
		devicesPath  = "/api/v1/store/devices"
		featuresPath = "/api/v1/store/features"
	)

	r := gin.New()

	r.POST(loginPath, ah.Login)
	r.GET(plansPath, gh.ListPublicSubscriptionPlans)

	r.GET(
		devicesPath,
		ah.RequirePermission(rbac.DeviceManage),
		dh.ListDevices,
	)

	r.POST(
		devicesPath,
		ah.RequirePermission(rbac.DeviceManage),
		dh.RegisterDevice,
	)

	r.PATCH(
		devicesPath+"/:id",
		ah.RequirePermission(rbac.DeviceManage),
		dh.UpdateDevice,
	)

	r.GET(
		featuresPath,
		ah.RequireStaff(),
		fh.ListFeatures,
	)

	r.PUT(
		featuresPath+"/:key",
		ah.RequirePermission(rbac.StoreSettingsManage),
		fh.SetFeature,
	)

	newRequest := func(method, path, authz string, body any) *http.Request {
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

		if authz != "" {
			req.Header.Set("Authorization", authz)
		}

		return req
	}

	serve := func(req *http.Request) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	call := func(method, path, authz string, body any) *httptest.ResponseRecorder {
		t.Helper()
		return serve(newRequest(method, path, authz, body))
	}

	decode := func(res *httptest.ResponseRecorder, dst any) {
		t.Helper()

		if err := json.Unmarshal(res.Body.Bytes(), dst); err != nil {
			t.Fatalf("decode response: %v", err)
		}
	}

	expect := func(res *httptest.ResponseRecorder, status int, code string) {
		t.Helper()

		if res.Code != status {
			t.Fatalf(
				"status = %d, want %d",
				res.Code,
				status,
			)
		}

		if code != "" {
			var body struct {
				Code string `json:"code"`
			}

			decode(res, &body)

			if body.Code != code {
				t.Fatalf("code = %q, want %q", body.Code, code)
			}
		}
	}

	expectLimit := func(res *httptest.ResponseRecorder, resource string) {
		t.Helper()

		expect(
			res,
			http.StatusPaymentRequired,
			"PLAN_LIMIT_REACHED",
		)

		var body struct {
			Resource string `json:"resource"`
		}

		decode(res, &body)

		if body.Resource != resource {
			t.Fatalf("resource = %q, want %q", body.Resource, resource)
		}
	}

	execOne := func(query string, args ...any) {
		t.Helper()

		result, err := migratorDB.ExecContext(ctx, query, args...)
		if err != nil {
			t.Fatal(err)
		}

		n, err := result.RowsAffected()
		if err != nil {
			t.Fatal(err)
		}

		if n != 1 {
			t.Fatalf("affected rows = %d, want 1", n)
		}
	}

	login := func() string {
		t.Helper()

		res := call(http.MethodPost, loginPath, "", map[string]string{
			"store_slug": slug,
			"email":      ownerEmail,
			"pin":        pin,
		})

		expect(res, http.StatusOK, "")

		var session struct {
			AccessToken string `json:"access_token"`
		}

		decode(res, &session)

		if session.AccessToken == "" {
			t.Fatal("login returned empty access token")
		}

		return "Bearer " + session.AccessToken
	}

	owner := login()

	deviceBody := func(prefix, role string) map[string]any {
		return map[string]any{
			"name":   "Perangkat " + prefix,
			"prefix": prefix,
			"role":   role,
		}
	}

	register := func(prefix, role string) *httptest.ResponseRecorder {
		t.Helper()

		return call(
			http.MethodPost,
			devicesPath,
			owner,
			deviceBody(prefix, role),
		)
	}

	deviceCount := func(role string) int {
		t.Helper()

		var n int

		err := migratorDB.GetContext(ctx, &n, `
			SELECT COUNT(*)
			FROM devices
			WHERE store_id = $1
			  AND revoked_at IS NULL
			  AND ($2 = '' OR role = $2)
		`, storeID, role)

		if err != nil {
			t.Fatal(err)
		}

		return n
	}

	expectDeviceCount := func(role string, want int) {
		t.Helper()

		if got := deviceCount(role); got != want {
			t.Fatalf("device count for %q = %d, want %d", role, got, want)
		}
	}

	setFeature := func(key string, enabled bool) *httptest.ResponseRecorder {
		t.Helper()

		return call(
			http.MethodPut,
			featuresPath+"/"+key,
			owner,
			map[string]bool{"enabled": enabled},
		)
	}

	expectFeature := func(key string, want bool) {
		t.Helper()

		res := call(http.MethodGet, featuresPath, owner, nil)
		expect(res, http.StatusOK, "")

		var body struct {
			Features map[string]bool `json:"features"`
		}

		decode(res, &body)

		got, exists := body.Features[key]

		if !exists || got != want {
			t.Fatalf("feature %q = %v, want %v", key, got, want)
		}
	}

	publicPlans := func() map[string]domain.SubscriptionPlan {
		t.Helper()

		res := call(http.MethodGet, plansPath, "", nil)
		expect(res, http.StatusOK, "")

		resp := res.Result()
		defer resp.Body.Close()

		cacheControl := resp.Header.Get("Cache-Control")

		if !strings.Contains(cacheControl, "public") ||
			strings.Contains(cacheControl, "private") ||
			strings.Contains(cacheControl, "no-store") {
			t.Fatalf("unexpected Cache-Control: %q", cacheControl)
		}

		var body struct {
			Plans []domain.SubscriptionPlan `json:"plans"`
		}

		decode(res, &body)

		if len(body.Plans) == 0 {
			t.Fatal("public subscription plans are empty")
		}

		byCode := make(map[string]domain.SubscriptionPlan)

		for _, p := range body.Plans {
			if strings.TrimSpace(p.Code) == "" {
				t.Fatal("plan has empty code")
			}

			if _, exists := byCode[p.Code]; exists {
				t.Fatalf("duplicate plan code: %s", p.Code)
			}

			if p.MonthlyPriceIDR < 0 || p.AnnualPriceIDR < 0 {
				t.Fatalf("negative subscription price: %s", p.Code)
			}

			if p.AnnualPriceIDR != p.MonthlyPriceIDR*10 {
				t.Fatalf(
					"%s: annual price %d does not equal 10 x %d",
					p.Code,
					p.AnnualPriceIDR,
					p.MonthlyPriceIDR,
				)
			}

			byCode[p.Code] = p
		}

		return byCode
	}

	// 1. Public subscription pricing and quota contracts.
	plans := publicPlans()

	starter, exists := plans["starter_umkm"]
	if !exists {
		t.Fatal("Starter plan missing")
	}

	if starter.MonthlyPriceIDR != 149000 ||
		starter.AnnualPriceIDR != 1490000 ||
		!starter.SupportsKDSQueueTV ||
		starter.MaxKDSStations != 1 ||
		starter.MaxTables != 15 ||
		starter.MaxProducts != 100 ||
		starter.MaxStaff != 5 ||
		starter.MaxDevices != 2 {
		t.Fatalf("unexpected Starter plan: %+v", starter)
	}

	pro, exists := plans["pro_cafe"]
	if !exists {
		t.Fatal("Pro plan missing")
	}

	if pro.MonthlyPriceIDR != 299000 ||
		pro.AnnualPriceIDR != 2990000 ||
		pro.MaxKDSStations != 0 {
		t.Fatalf("unexpected Pro plan: %+v", pro)
	}

	// 2. Anonymous requests cannot manage devices.
	expect(
		call(http.MethodGet, devicesPath, "", nil),
		http.StatusUnauthorized,
		"",
	)

	expect(
		call(
			http.MethodPost,
			devicesPath,
			"",
			deviceBody("U1", service.DeviceRolePOS),
		),
		http.StatusUnauthorized,
		"",
	)

	expectDeviceCount("", 0)

	// 3. Concurrent KDS registrations must respect the single-station quota.
	requests := []*http.Request{
		newRequest(
			http.MethodPost,
			devicesPath,
			owner,
			deviceBody("K1", service.DeviceRoleKDS),
		),
		newRequest(
			http.MethodPost,
			devicesPath,
			owner,
			deviceBody("K2", service.DeviceRoleKDS),
		),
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

	created, limited := 0, 0

	for _, res := range results {
		switch res.Code {
		case http.StatusCreated:
			created++

		case http.StatusPaymentRequired:
			expectLimit(res, "kds_stations")
			limited++

		default:
			t.Fatalf("unexpected concurrent registration status: %d", res.Code)
		}
	}

	if created != 1 || limited != 1 {
		t.Fatalf(
			"created=%d limited=%d, want one of each",
			created,
			limited,
		)
	}

	expectDeviceCount("", 1)
	expectDeviceCount(service.DeviceRoleKDS, 1)

	// 4. A POS device still fits the total device quota.
	res := register("P1", service.DeviceRolePOS)
	expect(res, http.StatusCreated, "")

	var posDevice service.Device
	decode(res, &posDevice)

	if posDevice.ID == uuid.Nil {
		t.Fatal("registered POS device has empty ID")
	}

	expectDeviceCount("", 2)
	expectDeviceCount(service.DeviceRolePOS, 1)

	// A third device exceeds the total quota.
	expectLimit(
		register("P2", service.DeviceRolePOS),
		"devices",
	)

	expectDeviceCount("", 2)

	// Changing an existing POS to KDS must not bypass the quota.
	res = call(
		http.MethodPatch,
		devicesPath+"/"+posDevice.ID.String(),
		owner,
		map[string]any{"role": service.DeviceRoleKDS},
	)

	expectLimit(res, "kds_stations")

	var persistedRole string

	if err := migratorDB.GetContext(ctx, &persistedRole, `
		SELECT role
		FROM devices
		WHERE store_id = $1 AND id = $2
	`, storeID, posDevice.ID); err != nil {
		t.Fatal(err)
	}

	if persistedRole != service.DeviceRolePOS {
		t.Fatal("rejected role update changed the POS device")
	}

	expectDeviceCount(service.DeviceRoleKDS, 1)
	expectDeviceCount("", 2)

	// 5. Create a private plan without KDS or queue TV entitlement.
	planCode := "it_nokds_" + suffix

	execOne(`
		INSERT INTO subscription_plans (
			code,
			name_id,
			name_en,
			monthly_price_idr,
			annual_price_idr,
			supports_kds_queue_tv,
			is_active
		)
		VALUES ($1, 'Uji', 'Test', 0, 0, false, false)
	`, planCode)

	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(
			context.Background(),
			10*time.Second,
		)
		defer cleanupCancel()

		if _, err := migratorDB.ExecContext(cleanupCtx, `
			UPDATE platform_tenant_registry
			SET plan_code = 'trial_14d'
			WHERE store_id = $1 AND plan_code = $2
		`, storeID, planCode); err != nil {
			t.Errorf("restore subscription fixture: %v", err)
		}

		if _, err := migratorDB.ExecContext(cleanupCtx, `
			DELETE FROM subscription_plans
			WHERE code = $1
		`, planCode); err != nil {
			t.Errorf("delete subscription fixture: %v", err)
		}
	})

	if _, exists := publicPlans()[planCode]; exists {
		t.Fatal("inactive subscription plan leaked into public pricing")
	}

	execOne(`
		UPDATE platform_tenant_registry
		SET plan_code = $2
		WHERE store_id = $1
	`, storeID, planCode)

	// 6. Entitlement enforcement must not delete existing devices.
	expect(setFeature("kds", false), http.StatusOK, "")
	expectFeature("kds", false)

	expect(
		setFeature("kds", true),
		http.StatusPaymentRequired,
		"PLAN_FEATURE_UNAVAILABLE",
	)

	expectFeature("kds", false)

	expect(
		register("Q1", service.DeviceRoleQueueDisplay),
		http.StatusPaymentRequired,
		"PLAN_FEATURE_UNAVAILABLE",
	)

	expect(
		register("K3", service.DeviceRoleKDS),
		http.StatusPaymentRequired,
		"PLAN_FEATURE_UNAVAILABLE",
	)

	expectDeviceCount("", 2)
	expectDeviceCount(service.DeviceRoleKDS, 1)
	expectDeviceCount(service.DeviceRoleQueueDisplay, 0)

	// Unrestricted features remain available.
	expect(setFeature("call_waiter", true), http.StatusOK, "")
	expectFeature("call_waiter", true)

	// 7. Restore the trial plan before testing expiration.
	execOne(`
		UPDATE platform_tenant_registry
		SET plan_code = 'trial_14d'
		WHERE store_id = $1
	`, storeID)

	execOne(`
		UPDATE stores
		SET created_at = NOW() - INTERVAL '15 days'
		WHERE id = $1
	`, storeID)

	execOne(`
		INSERT INTO store_kyb_profiles (store_id, legal_business_name, current_period_ends_at)
		SELECT id, name, NOW() - INTERVAL '1 day' FROM stores WHERE id = $1
		ON CONFLICT (store_id) DO UPDATE SET current_period_ends_at = EXCLUDED.current_period_ends_at
	`, storeID)

	expect(
		setFeature("call_waiter", false),
		http.StatusPaymentRequired,
		"SUBSCRIPTION_READ_ONLY",
	)

	expectFeature("call_waiter", true)

	expect(
		register("P3", service.DeviceRolePOS),
		http.StatusPaymentRequired,
		"SUBSCRIPTION_READ_ONLY",
	)

	expectDeviceCount("", 2)

	// Reads and authentication remain available after trial expiration.
	expect(
		call(http.MethodGet, devicesPath, owner, nil),
		http.StatusOK,
		"",
	)

	owner = login()

	expectFeature("call_waiter", true)

	// 8. Simulate subscription reactivation through persisted state.
	execOne(`
		UPDATE platform_tenant_registry
		SET plan_code = 'starter_umkm',
		    subscription_status = 'active'
		WHERE store_id = $1
	`, storeID)

	execOne(`
		UPDATE store_kyb_profiles
		SET current_period_ends_at = NOW() + INTERVAL '30 days'
		WHERE store_id = $1
	`, storeID)

	expect(setFeature("call_waiter", false), http.StatusOK, "")
	expectFeature("call_waiter", false)

	expect(setFeature("kds", true), http.StatusOK, "")
	expectFeature("kds", true)

	// Reactivation restores permitted writes, not unlimited quotas.
	expectLimit(
		register("P4", service.DeviceRolePOS),
		"devices",
	)

	expectDeviceCount("", 2)
	expectDeviceCount(service.DeviceRoleKDS, 1)
	expectDeviceCount(service.DeviceRolePOS, 1)
}
