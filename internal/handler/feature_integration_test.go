package handler_test

import (
	"context"
	"encoding/json"
	"maps"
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
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/handler"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/database"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/rbac"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/repository/postgres"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/service"
)

// TestFeatureFlagIntegration verifies W4.2 feature flag defaults,
// authentication, RBAC, validation, tenant isolation, persistence,
// idempotency, and audit logging.
//
// Fixtures require a disposable integration database.
func TestFeatureFlagIntegration(t *testing.T) {
	const (
		testPIN     = "482913"
		testSecret  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		featureKey  = "call_waiter"
		featurePath = "/store/features"
	)

	dsn := strings.TrimSpace(os.Getenv("TEST_APP_DATABASE_URL"))
	migratorDSN := strings.TrimSpace(os.Getenv("TEST_MIGRATOR_DATABASE_URL"))

	if dsn == "" {
		t.Skip("TEST_APP_DATABASE_URL not configured")
	}

	if migratorDSN == "" {
		t.Fatal("TEST_MIGRATOR_DATABASE_URL not configured")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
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

	// A privileged runtime connection would invalidate RLS assertions.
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

	// Provision isolated synthetic tenants.
	type fixture struct {
		StoreID uuid.UUID
		OwnerID uuid.UUID
		Slug    string
		Email   string
	}

	suffix := uuid.NewString()[:8]

	bootstrap := func(label string) fixture {
		t.Helper()

		slug := "feature-" + label + "-" + suffix
		email := "owner." + slug + "@example.test"

		storeID, ownerID, err := service.BootstrapStore(
			ctx,
			migratorDB,
			service.BootstrapStoreInput{
				Slug:       slug,
				StoreName:  "Feature Test " + label,
				OwnerName:  "Synthetic Owner",
				OwnerEmail: email,
				PIN:        testPIN,
			},
		)
		if err != nil {
			t.Fatalf("bootstrap tenant %s: %v", label, err)
		}

		return fixture{
			StoreID: storeID,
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
	`, storeA.StoreID, storeA.OwnerID, cashierEmail)
	if err != nil {
		t.Fatalf("create cashier fixture: %v", err)
	}

	affected, err := result.RowsAffected()
	if err != nil || affected != 1 {
		t.Fatalf("expected one cashier fixture: rows=%d err=%v", affected, err)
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
	fh := handler.NewFeatureHandler(service.NewFeatureService(db))

	router := gin.New()

	router.POST("/login", ah.Login)

	router.GET(
		featurePath,
		ah.RequireStaff(),
		fh.ListFeatures,
	)

	router.PUT(
		featurePath+"/:key",
		ah.RequirePermission(rbac.StoreSettingsManage),
		fh.SetFeature,
	)

	call := func(
		method string,
		path string,
		auth string,
		body string,
	) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(
			ctx,
			method,
			path,
			strings.NewReader(body),
		)

		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}

		if auth != "" {
			req.Header.Set("Authorization", auth)
		}

		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)

		return res
	}

	requireStatus := func(
		t *testing.T,
		res *httptest.ResponseRecorder,
		want int,
	) {
		t.Helper()

		if res.Code != want {
			t.Fatalf("HTTP status = %d, want %d", res.Code, want)
		}
	}

	decode := func(
		t *testing.T,
		res *httptest.ResponseRecorder,
		target any,
	) {
		t.Helper()

		if err := json.Unmarshal(res.Body.Bytes(), target); err != nil {
			t.Fatalf("decode response: %v", err)
		}
	}

	login := func(
		store fixture,
		email string,
	) string {
		t.Helper()

		body, err := json.Marshal(map[string]string{
			"store_slug": store.Slug,
			"email":      email,
			"pin":        testPIN,
		})
		if err != nil {
			t.Fatalf("encode login request: %v", err)
		}

		res := call(http.MethodPost, "/login", "", string(body))
		requireStatus(t, res, http.StatusOK)

		var session struct {
			AccessToken string `json:"access_token"`
		}

		decode(t, res, &session)

		if strings.TrimSpace(session.AccessToken) == "" {
			t.Fatal("login returned an empty access token")
		}

		return "Bearer " + session.AccessToken
	}

	decodeFlags := func(
		t *testing.T,
		res *httptest.ResponseRecorder,
	) map[string]bool {
		t.Helper()

		requireStatus(t, res, http.StatusOK)

		var body struct {
			Features map[string]bool `json:"features"`
		}

		decode(t, res, &body)

		if body.Features == nil {
			t.Fatal("response is missing features")
		}

		return body.Features
	}

	getFlags := func(t *testing.T, auth string) map[string]bool {
		t.Helper()

		return decodeFlags(
			t,
			call(http.MethodGet, featurePath, auth, ""),
		)
	}

	setFlag := func(
		t *testing.T,
		auth string,
		key string,
		enabled bool,
	) map[string]bool {
		t.Helper()

		body, err := json.Marshal(map[string]bool{
			"enabled": enabled,
		})
		if err != nil {
			t.Fatalf("encode feature update: %v", err)
		}

		return decodeFlags(
			t,
			call(
				http.MethodPut,
				featurePath+"/"+key,
				auth,
				string(body),
			),
		)
	}

	audits := func(t *testing.T, storeID uuid.UUID) int {
		t.Helper()

		var count int

		err := database.WithTenantTx(
			ctx,
			db,
			storeID,
			func(tx *sqlx.Tx) error {
				return tx.GetContext(ctx, &count, `
					SELECT COUNT(*)
					FROM audit_logs
					WHERE store_id = $1
					  AND action = 'FEATURE_FLAG_CHANGED'
				`, storeID)
			},
		)
		if err != nil {
			t.Fatalf("count feature audit logs: %v", err)
		}

		return count
	}

	assertFlag := func(
		t *testing.T,
		flags map[string]bool,
		key string,
		want bool,
	) {
		t.Helper()

		got, exists := flags[key]

		if !exists || got != want {
			t.Fatalf(
				"feature %q = %v, exists=%v, want %v",
				key,
				got,
				exists,
				want,
			)
		}
	}

	assertAuditDelta := func(
		t *testing.T,
		storeID uuid.UUID,
		before int,
		want int,
	) {
		t.Helper()

		if got := audits(t, storeID) - before; got != want {
			t.Fatalf("audit delta = %d, want %d", got, want)
		}
	}

	ownerA := login(storeA, storeA.Email)
	ownerB := login(storeB, storeB.Email)
	cashier := login(storeA, cashierEmail)

	t.Run("DefaultFlagsAndStaffReadAccess", func(t *testing.T) {
		before := audits(t, storeA.StoreID)

		ownerFlags := getFlags(t, ownerA)
		cashierFlags := getFlags(t, cashier)

		if len(ownerFlags) < 15 {
			t.Fatalf(
				"expected at least 15 feature flags, got %d",
				len(ownerFlags),
			)
		}

		assertFlag(t, ownerFlags, "kds", true)
		assertFlag(t, ownerFlags, "guest_self_cancel_enabled", true)

		if _, exists := ownerFlags[featureKey]; !exists {
			t.Fatalf("missing feature %q", featureKey)
		}

		if !maps.Equal(ownerFlags, cashierFlags) {
			t.Fatal("owner and cashier receive different feature flags")
		}

		assertAuditDelta(t, storeA.StoreID, before, 0)
	})

	t.Run("AuthenticationRequired", func(t *testing.T) {
		before := audits(t, storeA.StoreID)

		for _, auth := range []string{"", "Bearer invalid-token"} {
			requireStatus(t, call(
				http.MethodGet,
				featurePath,
				auth,
				"",
			), http.StatusUnauthorized)

			requireStatus(t, call(
				http.MethodPut,
				featurePath+"/"+featureKey,
				auth,
				`{"enabled":true}`,
			), http.StatusUnauthorized)
		}

		assertAuditDelta(t, storeA.StoreID, before, 0)
	})

	t.Run("CashierCannotModifyFlags", func(t *testing.T) {
		initial := getFlags(t, ownerA)
		before := audits(t, storeA.StoreID)

		for _, body := range []string{
			`{"enabled":true}`,
			`{"enabled":false}`,
		} {
			requireStatus(t, call(
				http.MethodPut,
				featurePath+"/"+featureKey,
				cashier,
				body,
			), http.StatusForbidden)
		}

		if !maps.Equal(initial, getFlags(t, ownerA)) {
			t.Fatal("unauthorized update changed feature flags")
		}

		assertAuditDelta(t, storeA.StoreID, before, 0)
	})

	t.Run("UnknownFeatureRejected", func(t *testing.T) {
		initial := getFlags(t, ownerA)
		before := audits(t, storeA.StoreID)

		requireStatus(t, call(
			http.MethodPut,
			featurePath+"/unknown_feature_"+suffix,
			ownerA,
			`{"enabled":true}`,
		), http.StatusUnprocessableEntity)

		if !maps.Equal(initial, getFlags(t, ownerA)) {
			t.Fatal("unknown feature update changed existing flags")
		}

		assertAuditDelta(t, storeA.StoreID, before, 0)
	})

	t.Run("InvalidRequestBodiesRejected", func(t *testing.T) {
		initial := getFlags(t, ownerA)
		before := audits(t, storeA.StoreID)

		tests := []struct {
			name string
			body string
		}{
			{"empty_body", ""},
			{"malformed_json", `{"enabled":`},
			{"missing_enabled", `{}`},
			{"null_enabled", `{"enabled":null}`},
			{"string_enabled", `{"enabled":"true"}`},
			{"number_enabled", `{"enabled":1}`},
			{"array_enabled", `{"enabled":[]}`},
			{"object_enabled", `{"enabled":{}}`},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				res := call(
					http.MethodPut,
					featurePath+"/"+featureKey,
					ownerA,
					tt.body,
				)

				if res.Code != http.StatusBadRequest &&
					res.Code != http.StatusUnprocessableEntity {
					t.Fatalf(
						"HTTP status = %d, want 400 or 422",
						res.Code,
					)
				}
			})
		}

		if !maps.Equal(initial, getFlags(t, ownerA)) {
			t.Fatal("invalid request changed feature flags")
		}

		assertAuditDelta(t, storeA.StoreID, before, 0)
	})

	t.Run("OwnerUpdatePersistenceAndIdempotency", func(t *testing.T) {
		initial := getFlags(t, ownerA)
		before := audits(t, storeA.StoreID)

		current, exists := initial[featureKey]
		if !exists {
			t.Fatalf("missing feature %q", featureKey)
		}

		updated := !current

		expected := maps.Clone(initial)
		expected[featureKey] = updated

		flags := setFlag(t, ownerA, featureKey, updated)

		assertFlag(t, flags, featureKey, updated)

		if !maps.Equal(expected, flags) {
			t.Fatal("updating one flag changed unrelated flags")
		}

		if !maps.Equal(expected, getFlags(t, ownerA)) {
			t.Fatal("feature update was not persisted")
		}

		if !maps.Equal(expected, getFlags(t, cashier)) {
			t.Fatal("cashier cannot observe persisted feature update")
		}

		assertAuditDelta(t, storeA.StoreID, before, 1)

		// The same value must not generate another audit log.
		flags = setFlag(t, ownerA, featureKey, updated)

		if !maps.Equal(expected, flags) {
			t.Fatal("idempotent update returned inconsistent flags")
		}

		assertAuditDelta(t, storeA.StoreID, before, 1)

		// Restore the original value through the authorized API.
		flags = setFlag(t, ownerA, featureKey, current)

		if !maps.Equal(initial, flags) {
			t.Fatal("reverse update did not restore original flags")
		}

		assertAuditDelta(t, storeA.StoreID, before, 2)

		flags = setFlag(t, ownerA, featureKey, current)

		if !maps.Equal(initial, flags) {
			t.Fatal("repeated reverse update changed flags")
		}

		assertAuditDelta(t, storeA.StoreID, before, 2)
	})

	t.Run("TenantIsolation", func(t *testing.T) {
		initialA := getFlags(t, ownerA)
		initialB := getFlags(t, ownerB)

		beforeA := audits(t, storeA.StoreID)
		beforeB := audits(t, storeB.StoreID)

		current, exists := initialA[featureKey]
		if !exists {
			t.Fatalf("missing tenant A feature %q", featureKey)
		}

		updated := !current

		assertFlag(
			t,
			setFlag(t, ownerA, featureKey, updated),
			featureKey,
			updated,
		)

		assertFlag(
			t,
			getFlags(t, cashier),
			featureKey,
			updated,
		)

		if !maps.Equal(initialB, getFlags(t, ownerB)) {
			t.Fatal("tenant A update modified tenant B feature flags")
		}

		assertAuditDelta(t, storeA.StoreID, beforeA, 1)
		assertAuditDelta(t, storeB.StoreID, beforeB, 0)

		// Verify that runtime RLS cannot expose tenant B audit rows
		// while operating under tenant A context.
		var foreignCount int

		err := database.WithTenantTx(
			ctx,
			db,
			storeA.StoreID,
			func(tx *sqlx.Tx) error {
				return tx.GetContext(ctx, &foreignCount, `
					SELECT COUNT(*)
					FROM audit_logs
					WHERE store_id = $1
					  AND action = 'FEATURE_FLAG_CHANGED'
				`, storeB.StoreID)
			},
		)
		if err != nil {
			t.Fatalf("verify audit RLS: %v", err)
		}

		if foreignCount != 0 {
			t.Fatal("runtime RLS exposed another tenant's audit logs")
		}

		assertFlag(
			t,
			setFlag(t, ownerA, featureKey, current),
			featureKey,
			current,
		)

		assertAuditDelta(t, storeA.StoreID, beforeA, 2)
		assertAuditDelta(t, storeB.StoreID, beforeB, 0)
	})
}
