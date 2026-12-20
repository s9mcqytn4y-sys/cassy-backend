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
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/config"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/handler"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/database"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/rbac"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/repository/postgres"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/service"
)

// TestIntegrationPlanQuotaAndDevicePairing verifies PM-E1 and PM-E2:
// subscription quotas, single-use pairing tokens, credential revocation,
// audit integrity, concurrent admission, and Pro plan upgrades.
func TestIntegrationPlanQuotaAndDevicePairing(t *testing.T) {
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

	const pin = "739164"

	suffix := uuid.NewString()[:8]
	slug := "quota-" + suffix

	email := func(name string) string {
		return name + ".quota." + suffix + "@example.test"
	}

	storeID, _, err := service.BootstrapStore(
		ctx,
		migratorDB,
		service.BootstrapStoreInput{
			Slug:       slug,
			StoreName:  "Kafe Kuota",
			OwnerName:  "Pemilik Kuota",
			OwnerEmail: email("owner"),
			PIN:        pin,
		},
	)
	if err != nil {
		t.Fatalf("bootstrap store: %v", err)
	}

	var plan string

	if err := migratorDB.GetContext(ctx, &plan, `
		SELECT plan_code
		FROM platform_tenant_registry
		WHERE store_id = $1
	`, storeID); err != nil {
		t.Fatal(err)
	}

	if plan != "trial_14d" {
		t.Fatalf("initial plan = %q, want trial_14d", plan)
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
		service.WithAuthEmail(
			service.NewEmailService(db, nil),
			"https://pos.example.test",
			"owner@example.test",
		),
	)

	ah := handler.NewAuthHandler(authSvc)

	dh := handler.NewDeviceHandler(
		service.NewDeviceService(
			db,
			service.NewCatalogService(db),
		),
	)

	const (
		loginPath   = "/api/v1/auth/staff/login"
		staffPath   = "/api/v1/staff"
		devicesPath = "/api/v1/store/devices"
		issuePath   = "/api/v1/pos/devices/pairing-token"
		pairPath    = "/api/v1/pos/devices/pair"
		catalogPath = "/device/catalog"
	)

	r := gin.New()

	r.POST(loginPath, ah.Login)

	r.POST(
		staffPath,
		ah.RequirePermission(rbac.StaffManage),
		ah.InviteStaff,
	)

	r.POST(
		devicesPath,
		ah.RequirePermission(rbac.DeviceManage),
		dh.RegisterDevice,
	)

	r.POST(
		devicesPath+"/:id/revoke",
		ah.RequirePermission(rbac.DeviceManage),
		dh.RevokeDevice,
	)

	r.POST(
		issuePath,
		ah.RequirePermission(rbac.DeviceManage),
		dh.IssuePairingToken,
	)

	r.POST(pairPath, dh.PairDevice)
	r.GET(catalogPath, dh.Catalog)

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
			t.Fatalf("status = %d, want %d", res.Code, status)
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

	expectNoStore := func(res *httptest.ResponseRecorder) {
		t.Helper()

		resp := res.Result()
		defer resp.Body.Close()

		if got := resp.Header.Get("Cache-Control"); got != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", got)
		}
	}

	expectLimit := func(
		res *httptest.ResponseRecorder,
		resource string,
		limit int,
	) {
		t.Helper()

		expect(
			res,
			http.StatusPaymentRequired,
			"PLAN_LIMIT_REACHED",
		)

		var body struct {
			Resource string `json:"resource"`
			Limit    int    `json:"limit"`
			PlanCode string `json:"plan_code"`
		}

		decode(res, &body)

		if body.Resource != resource ||
			body.Limit != limit ||
			body.PlanCode != "trial_14d" {
			t.Fatalf("unexpected quota response: %+v", body)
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

	expectCount := func(want int, query string, args ...any) {
		t.Helper()

		var got int

		if err := migratorDB.GetContext(ctx, &got, query, args...); err != nil {
			t.Fatal(err)
		}

		if got != want {
			t.Fatalf("persisted count = %d, want %d", got, want)
		}
	}

	expectDevices := func(want int) {
		t.Helper()

		expectCount(want, `
			SELECT COUNT(*)
			FROM devices
			WHERE store_id = $1
			  AND revoked_at IS NULL
		`, storeID)
	}

	expectStaff := func(want int) {
		t.Helper()

		expectCount(want, `
			SELECT COUNT(*)
			FROM users
			WHERE store_id = $1
		`, storeID)
	}

	expectAudit := func(action string, want int) {
		t.Helper()

		expectCount(want, `
			SELECT COUNT(*)
			FROM audit_logs
			WHERE store_id = $1
			  AND action = $2
		`, storeID, action)
	}

	concurrent := func(
		requests []*http.Request,
	) []*httptest.ResponseRecorder {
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

		return results
	}

	// 1. Authenticate the isolated tenant owner.
	res := call(http.MethodPost, loginPath, "", map[string]string{
		"store_slug": slug,
		"email":      email("owner"),
		"pin":        pin,
	})

	expect(res, http.StatusOK, "")

	var session struct {
		AccessToken string `json:"access_token"`
	}

	decode(res, &session)

	if session.AccessToken == "" {
		t.Fatal("missing access token")
	}

	owner := "Bearer " + session.AccessToken

	type pairingToken struct {
		Token     string    `json:"pairing_token"`
		StoreSlug string    `json:"store_slug"`
		ExpiresAt time.Time `json:"expires_at"`
	}

	var secrets []string

	issueBody := func(prefix string) map[string]any {
		return map[string]any{
			"name":   "Tablet " + prefix,
			"prefix": prefix,
		}
	}

	issue := func(prefix string) pairingToken {
		t.Helper()

		started := time.Now()

		res := call(
			http.MethodPost,
			issuePath,
			owner,
			issueBody(prefix),
		)

		expect(res, http.StatusCreated, "")
		expectNoStore(res)

		var tok pairingToken
		decode(res, &tok)

		parts := strings.Split(tok.Token, ".")

		if len(parts) != 3 ||
			parts[0] != storeID.String() ||
			parts[2] == "" ||
			tok.StoreSlug != slug {
			t.Fatal("invalid pairing token structure")
		}

		if _, err := uuid.Parse(parts[1]); err != nil {
			t.Fatal("invalid pairing token identifier")
		}

		if ttl := tok.ExpiresAt.Sub(started); ttl < 4*time.Minute ||
			ttl > 5*time.Minute+2*time.Second {
			t.Fatalf("unexpected pairing token TTL: %s", ttl)
		}

		var storedHash string

		if err := migratorDB.GetContext(ctx, &storedHash, `
			SELECT token_hash
			FROM device_pairing_tokens
			WHERE store_id = $1
			  AND device_prefix = $2
		`, storeID, strings.ToUpper(prefix)); err != nil {
			t.Fatal(err)
		}

		if storedHash == "" ||
			storedHash == parts[2] ||
			storedHash == tok.Token {
			t.Fatal("pairing token secret must not be stored in plaintext")
		}

		secrets = append(secrets, parts[2])

		return tok
	}

	pairBody := func(token string) map[string]string {
		return map[string]string{
			"pairing_token": token,
		}
	}

	pair := func(token string) *httptest.ResponseRecorder {
		t.Helper()

		return call(
			http.MethodPost,
			pairPath,
			"",
			pairBody(token),
		)
	}

	expectPairedDevice := func(
		res *httptest.ResponseRecorder,
		prefix string,
	) service.Device {
		t.Helper()

		expect(res, http.StatusCreated, "")
		expectNoStore(res)

		var device service.Device
		decode(res, &device)

		parts := strings.Split(device.Credential, ".")

		if device.ID == uuid.Nil ||
			device.Prefix != prefix ||
			len(parts) != 3 ||
			parts[0] != storeID.String() ||
			parts[1] != device.ID.String() ||
			parts[2] == "" {
			t.Fatal("invalid paired device or credential")
		}

		secrets = append(secrets, parts[2])

		return device
	}

	// 2. Unauthorized issuance and invalid prefixes.
	expectDevices(0)

	expect(
		call(http.MethodPost, issuePath, "", issueBody("A1")),
		http.StatusUnauthorized,
		"",
	)

	expect(
		call(http.MethodPost, issuePath, owner, issueBody("1A")),
		http.StatusUnprocessableEntity,
		"",
	)

	expectAudit("DEVICE_PAIRING_TOKEN_ISSUED", 0)

	// 3. Reject malformed and tampered pairing tokens.
	tok := issue("a1")
	parts := strings.Split(tok.Token, ".")

	invalidTokens := []string{
		"",
		"not-a-token",
		parts[0] + "." + parts[1] + ".wrong-secret",
		uuid.NewString() + "." + parts[1] + "." + parts[2],
		parts[0] + "." + uuid.NewString() + "." + parts[2],
	}

	for i, invalid := range invalidTokens {
		res := pair(invalid)

		if res.Code != http.StatusUnauthorized &&
			res.Code != http.StatusBadRequest {
			t.Fatalf("invalid token case %d: status = %d", i, res.Code)
		}
	}

	expectDevices(0)
	expectAudit("DEVICE_PAIRED", 0)

	// Invalid attempts must not consume the valid token.
	paired := expectPairedDevice(pair(tok.Token), "A1")

	expectDevices(1)
	expectAudit("DEVICE_PAIRED", 1)

	expect(
		call(
			http.MethodGet,
			catalogPath,
			"Device "+paired.Credential,
			nil,
		),
		http.StatusOK,
		"",
	)

	// 4. Reject replay and duplicate device prefix.
	expect(
		pair(tok.Token),
		http.StatusUnauthorized,
		"PAIRING_TOKEN_INVALID",
	)

	expect(
		call(http.MethodPost, issuePath, owner, issueBody("A1")),
		http.StatusConflict,
		"",
	)

	expectDevices(1)

	// 5. Reject expired pairing tokens.
	expired := issue("e1")

	execOne(`
		UPDATE device_pairing_tokens
		SET created_at = NOW() - INTERVAL '10 minutes',
		    expires_at = NOW() - INTERVAL '6 minutes'
		WHERE store_id = $1
		  AND device_prefix = 'E1'
	`, storeID)

	expect(pair(expired.Token), http.StatusUnauthorized, "")
	expectDevices(1)

	expectAudit("DEVICE_PAIRING_TOKEN_ISSUED", 2)
	expectAudit("DEVICE_PAIRED", 1)

	// 6. Concurrent exchange of a single token.
	second := issue("b1")

	// Keep another pending token to verify quota enforcement
	// when a valid token is exchanged after the quota is exhausted.
	pending := issue("c1")

	requests := make([]*http.Request, 8)

	for i := range requests {
		requests[i] = newRequest(
			http.MethodPost,
			pairPath,
			"",
			pairBody(second.Token),
		)
	}

	created := 0

	for _, res := range concurrent(requests) {
		switch res.Code {
		case http.StatusCreated:
			_ = expectPairedDevice(res, "B1")
			created++

		case http.StatusUnauthorized:
			expect(
				res,
				http.StatusUnauthorized,
				"PAIRING_TOKEN_INVALID",
			)

		default:
			t.Fatalf("unexpected concurrent pairing status: %d", res.Code)
		}
	}

	if created != 1 {
		t.Fatalf("successful exchanges = %d, want 1", created)
	}

	expectDevices(2)
	expectAudit("DEVICE_PAIRED", 2)

	// 7. Quota must be enforced at issuance and exchange.
	expectLimit(
		call(
			http.MethodPost,
			devicesPath,
			owner,
			issueBody("D1"),
		),
		"devices",
		2,
	)

	expectLimit(
		call(
			http.MethodPost,
			issuePath,
			owner,
			issueBody("D2"),
		),
		"devices",
		2,
	)

	expectLimit(
		pair(pending.Token),
		"devices",
		2,
	)

	expectDevices(2)
	expectAudit("DEVICE_PAIRING_TOKEN_ISSUED", 4)
	expectAudit("DEVICE_PAIRED", 2)

	// 8. Revocation releases quota and invalidates credentials.
	expect(
		call(
			http.MethodPost,
			devicesPath+"/"+paired.ID.String()+"/revoke",
			owner,
			nil,
		),
		http.StatusOK,
		"",
	)

	expectDevices(1)

	expect(
		call(
			http.MethodGet,
			catalogPath,
			"Device "+paired.Credential,
			nil,
		),
		http.StatusUnauthorized,
		"",
	)

	expect(
		pair(tok.Token),
		http.StatusUnauthorized,
		"PAIRING_TOKEN_INVALID",
	)

	// 9. Concurrent device creation with exactly one free slot.
	requests = make([]*http.Request, 6)

	for i := range requests {
		requests[i] = newRequest(
			http.MethodPost,
			devicesPath,
			owner,
			issueBody(fmt.Sprintf("R%d", i)),
		)
	}

	created = 0

	for _, res := range concurrent(requests) {
		switch res.Code {
		case http.StatusCreated:
			created++

		case http.StatusPaymentRequired:
			expectLimit(res, "devices", 2)

		default:
			t.Fatalf("unexpected device registration status: %d", res.Code)
		}
	}

	if created != 1 {
		t.Fatalf("concurrent devices admitted = %d, want 1", created)
	}

	expectDevices(2)

	// 10. Staff quota includes the owner and pending invitations.
	staffBody := func(name string) map[string]string {
		return map[string]string{
			"full_name": "Staf " + name,
			"email":     email(name),
			"role":      "cashier",
		}
	}

	invite := func(name string) *httptest.ResponseRecorder {
		t.Helper()

		return call(
			http.MethodPost,
			staffPath,
			owner,
			staffBody(name),
		)
	}

	expectStaff(1)

	for i := 1; i <= 3; i++ {
		expect(
			invite(fmt.Sprintf("s%d", i)),
			http.StatusCreated,
			"",
		)
	}

	expectStaff(4)

	requests = make([]*http.Request, 6)

	for i := range requests {
		requests[i] = newRequest(
			http.MethodPost,
			staffPath,
			owner,
			staffBody(fmt.Sprintf("race%d", i)),
		)
	}

	created = 0

	for _, res := range concurrent(requests) {
		switch res.Code {
		case http.StatusCreated:
			created++

		case http.StatusPaymentRequired:
			expectLimit(res, "staff", 5)

		default:
			t.Fatalf("unexpected staff invitation status: %d", res.Code)
		}
	}

	if created != 1 {
		t.Fatalf("concurrent staff admitted = %d, want 1", created)
	}

	expectStaff(5)

	expectLimit(invite("overflow"), "staff", 5)
	expectStaff(5)

	// 11. Verify audit records contain no plaintext secrets.
	for _, secret := range secrets {
		var leaked bool

		if err := migratorDB.GetContext(ctx, &leaked, `
			SELECT EXISTS (
				SELECT 1
				FROM audit_logs
				WHERE store_id = $1
				  AND strpos(
					  COALESCE(metadata::text, ''),
					  $2
				  ) > 0
			)
		`, storeID, secret); err != nil {
			t.Fatal(err)
		}

		if leaked {
			t.Fatal("audit metadata contains a plaintext secret")
		}
	}

	expectAudit("DEVICE_PAIRING_TOKEN_ISSUED", 4)
	expectAudit("DEVICE_PAIRED", 2)

	// 12. Pro removes the former Trial device and staff limits.
	execOne(`
		UPDATE platform_tenant_registry
		SET plan_code = 'pro_cafe'
		WHERE store_id = $1
	`, storeID)

	for i := range 3 {
		expect(
			invite(fmt.Sprintf("pro%d", i)),
			http.StatusCreated,
			"",
		)

		expect(
			call(
				http.MethodPost,
				devicesPath,
				owner,
				issueBody(fmt.Sprintf("P%d", i)),
			),
			http.StatusCreated,
			"",
		)
	}

	expectStaff(8)
	expectDevices(5)

	// Pairing must also work beyond the former Trial quota.
	proToken := issue("Z1")
	_ = expectPairedDevice(pair(proToken.Token), "Z1")

	expectDevices(6)

	expect(
		pair(proToken.Token),
		http.StatusUnauthorized,
		"PAIRING_TOKEN_INVALID",
	)

	expectAudit("DEVICE_PAIRING_TOKEN_ISSUED", 5)
	expectAudit("DEVICE_PAIRED", 3)
}
