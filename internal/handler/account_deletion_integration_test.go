package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/config"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/handler"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/database"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/service"
)

const (
	accountDeletionTestTimeout = 2 * time.Minute
	accountDeletionGracePeriod = 30 * 24 * time.Hour
	accountDeletionTimeMargin  = time.Minute
)

// TestIntegrationAccountDeletion covers FL-Q9:
//
//   - Account deletion requests do not expose OTP codes for unknown accounts.
//   - OTP resend cooldown and single-use semantics are enforced.
//   - Incorrect OTP codes are rejected.
//   - Confirmed requests enter a 30-day cooling-off period.
//   - Duplicate pending requests are rejected.
//   - Pending requests can be cancelled.
//   - The clearance worker respects the cooling-off period.
//   - Due clearances anonymize personal data and revoke device access.
//   - Repeated worker execution does not duplicate clearance audit records.
//
// This test requires a dedicated integration database with the complete
// migration chain applied. Never configure production database credentials.
//
// Financial ledger preservation requires additional financial fixtures
// and is not established by the clearance status alone.
func TestIntegrationAccountDeletion(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TEST_APP_DATABASE_URL"))
	migratorDSN := strings.TrimSpace(
		os.Getenv("TEST_MIGRATOR_DATABASE_URL"),
	)

	switch {
	case dsn == "" && migratorDSN == "":
		t.Skip("account deletion integration database is not configured")

	case dsn == "" || migratorDSN == "":
		t.Fatal(
			"both TEST_APP_DATABASE_URL and " +
				"TEST_MIGRATOR_DATABASE_URL must be configured",
		)

	case dsn == migratorDSN:
		t.Fatal("application and migrator DSNs must be distinct")
	}

	ctx, cancel := context.WithTimeout(
		t.Context(),
		accountDeletionTestTimeout,
	)
	defer cancel()

	db, err := database.NewPostgresDB(&config.Config{
		DatabaseURL: dsn,
	})
	if err != nil {
		t.Fatal("failed to initialize application database")
	}

	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error("failed to close application database")
		}
	})

	migratorDB, err := database.NewPostgresDB(&config.Config{
		DatabaseURL: migratorDSN,
	})
	if err != nil {
		t.Fatal("failed to initialize migration database")
	}

	t.Cleanup(func() {
		if err := migratorDB.Close(); err != nil {
			t.Error("failed to close migration database")
		}
	})

	// Distinct DSNs alone do not establish least privilege.
	// Verify the effective PostgreSQL roles before creating fixtures.
	var appRole string
	if err := db.GetContext(
		ctx,
		&appRole,
		`SELECT current_user`,
	); err != nil {
		t.Fatal("failed to inspect application database role")
	}

	if appRole != "cassy_app" {
		t.Fatalf(
			"unexpected application database role: %q",
			appRole,
		)
	}

	var migratorRole string
	if err := migratorDB.GetContext(
		ctx,
		&migratorRole,
		`SELECT current_user`,
	); err != nil {
		t.Fatal("failed to inspect migration database role")
	}

	if migratorRole != "cassy_migrator" {
		t.Fatalf(
			"unexpected migration database role: %q",
			migratorRole,
		)
	}

	var appRolePrivileges struct {
		Superuser bool `db:"rolsuper"`
		BypassRLS bool `db:"rolbypassrls"`
	}

	if err := db.GetContext(
		ctx,
		&appRolePrivileges,
		`SELECT rolsuper, rolbypassrls
		 FROM pg_roles
		 WHERE rolname = current_user`,
	); err != nil {
		t.Fatal("failed to inspect application role privileges")
	}

	if appRolePrivileges.Superuser || appRolePrivileges.BypassRLS {
		t.Fatal("application database role must not bypass RLS")
	}

	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")

	slug := "hapus-" + suffix
	ownerEmail := "owner.hapus." + suffix + "@cassy.example"
	cashierEmail := "cashier.hapus." + suffix + "@cassy.example"

	storeID, ownerID, err := service.BootstrapStore(
		ctx,
		migratorDB,
		service.BootstrapStoreInput{
			Slug:       slug,
			StoreName:  "Kafe Hapus",
			OwnerName:  "Pemilik Hapus",
			OwnerEmail: ownerEmail,
			PIN:        "482913",
		},
	)
	if err != nil {
		t.Fatal("failed to bootstrap account deletion fixture")
	}

	mustExec := func(query string, args ...any) {
		t.Helper()

		if _, err := migratorDB.ExecContext(
			ctx,
			query,
			args...,
		); err != nil {
			t.Fatalf("fixture SQL execution failed: %v", err)
		}
	}

	mustExec(
		`INSERT INTO users (
			store_id,
			email,
			full_name,
			role,
			pin_hash,
			is_active,
			pin_set_at,
			phone
		)
		SELECT
			store_id,
			$2,
			'Kasir Hapus',
			'cashier',
			pin_hash,
			true,
			NOW(),
			'+6281234500011'
		FROM users
		WHERE id = $1`,
		ownerID,
		cashierEmail,
	)

	mustExec(
		`INSERT INTO customers (
			store_id,
			phone,
			name,
			phone_verified_at
		)
		VALUES ($1, '+6281234500022', 'Pelanggan Setia', NOW())`,
		storeID,
	)

	mustExec(
		`INSERT INTO devices (
			store_id,
			name,
			prefix,
			credential_hash,
			registered_by
		)
		VALUES ($1, 'Kasir 1', 'K', $2, $3)`,
		storeID,
		strings.Repeat("a", 64),
		ownerID,
	)

	mail := &captureMailSender{}

	gov := service.NewGovernanceService(
		db,
		&config.Config{
			AppEnv: "test",
		},
		service.WithGovernanceMailer(mail, ""),
	)

	gh := handler.NewGovernanceHandler(gov, "")

	// Gin mode is process-wide. This integration test must not run
	// in parallel with tests that modify Gin's global configuration.
	previousGinMode := gin.Mode()
	gin.SetMode(gin.TestMode)

	t.Cleanup(func() {
		gin.SetMode(previousGinMode)
	})

	router := gin.New()

	router.POST("/otp", gh.RequestAccountDeletionOTP)
	router.POST("/delete", gh.ConfirmAccountDeletion)
	router.POST("/cancel", gh.CancelAccountDeletion)

	call := func(
		tb testing.TB,
		path string,
		body map[string]string,
	) (int, map[string]any) {
		tb.Helper()

		raw, err := json.Marshal(body)
		if err != nil {
			tb.Fatalf("encode request body: %v", err)
		}

		req := httptest.NewRequest(
			http.MethodPost,
			path,
			bytes.NewReader(raw),
		).WithContext(ctx)

		req.Header.Set("Content-Type", "application/json")

		recorder := httptest.NewRecorder()

		router.ServeHTTP(recorder, req)

		var out map[string]any

		if err := json.Unmarshal(
			recorder.Body.Bytes(),
			&out,
		); err != nil {
			tb.Fatalf(
				"%s returned invalid JSON with HTTP status %d",
				path,
				recorder.Code,
			)
		}

		if out == nil {
			tb.Fatalf("%s returned an empty JSON object", path)
		}

		return recorder.Code, out
	}

	ownerBody := func() map[string]string {
		return map[string]string{
			"store_slug": slug,
			"email":      ownerEmail,
		}
	}

	otpBody := func(otp string) map[string]string {
		body := ownerBody()
		body["otp_code"] = otp

		return body
	}

	requireRequest := func(
		tb testing.TB,
		out map[string]any,
	) map[string]any {
		tb.Helper()

		request, ok := out["request"].(map[string]any)
		if !ok || request == nil {
			tb.Fatal("response does not contain a valid request object")
		}

		return request
	}

	requireNoOTP := func(
		tb testing.TB,
		status int,
		out map[string]any,
	) {
		tb.Helper()

		if status != http.StatusAccepted {
			tb.Fatalf(
				"expected HTTP 202, got %d",
				status,
			)
		}

		if out["dev_otp_preview"] != nil {
			tb.Fatal("response unexpectedly exposes an OTP")
		}
	}

	requireGracePeriod := func(
		tb testing.TB,
		request map[string]any,
		startedAt time.Time,
		finishedAt time.Time,
	) {
		tb.Helper()

		if request["channel"] != "web" {
			tb.Error("expected account deletion channel web")
		}

		if request["status"] != "cooling_off" {
			tb.Error("expected account deletion status cooling_off")
		}

		rawEndsAt, ok := request["cooling_off_ends_at"].(string)
		if !ok {
			tb.Fatal("response is missing cooling_off_ends_at")
		}

		endsAt, err := time.Parse(
			time.RFC3339Nano,
			rawEndsAt,
		)
		if err != nil {
			tb.Fatal("invalid cooling_off_ends_at timestamp")
		}

		minimum := startedAt.
			Add(accountDeletionGracePeriod).
			Add(-accountDeletionTimeMargin)

		maximum := finishedAt.
			Add(accountDeletionGracePeriod).
			Add(accountDeletionTimeMargin)

		if endsAt.Before(minimum) || endsAt.After(maximum) {
			tb.Fatalf(
				"cooling-off deadline %s is outside expected range [%s, %s]",
				endsAt.UTC(),
				minimum.UTC(),
				maximum.UTC(),
			)
		}
	}

	// Age existing challenges instead of sleeping through the resend
	// cooldown. Both timestamps are shifted to preserve their duration.
	newCode := func(tb testing.TB) string {
		tb.Helper()

		if _, err := migratorDB.ExecContext(
			ctx,
			`UPDATE account_deletion_challenges
			 SET
				created_at = created_at - INTERVAL '2 minutes',
				expires_at = expires_at - INTERVAL '2 minutes'
			 WHERE store_id = $1`,
			storeID,
		); err != nil {
			tb.Fatal("failed to age existing OTP challenges")
		}

		mailCount := len(mail.sent)

		status, out := call(tb, "/otp", ownerBody())

		if status != http.StatusAccepted {
			tb.Fatalf("OTP request returned HTTP %d", status)
		}

		preview, ok := out["dev_otp_preview"].(string)
		if !ok || !isAccountDeletionOTP(preview) {
			tb.Fatal("test response does not contain a valid six-digit OTP")
		}

		if len(mail.sent) != mailCount+1 {
			tb.Fatalf(
				"expected one additional email, got %d",
				len(mail.sent)-mailCount,
			)
		}

		message := mail.sent[mailCount]

		if message.To != ownerEmail {
			tb.Fatal("OTP email was delivered to an unexpected recipient")
		}

		if !strings.Contains(message.Text, preview) {
			tb.Fatal("captured email does not contain the issued OTP")
		}

		return preview
	}

	// The following phases intentionally share one tenant lifecycle.
	// Abort the parent test when a prerequisite phase fails.
	if !t.Run("NoEnumeration", func(t *testing.T) {
		tests := []struct {
			name string
			body map[string]string
		}{
			{
				name: "unknown store",
				body: map[string]string{
					"store_slug": "tidak-ada-" + suffix,
					"email":      ownerEmail,
				},
			},
			{
				name: "non-owner account",
				body: map[string]string{
					"store_slug": slug,
					"email":      cashierEmail,
				},
			},
			{
				name: "unknown owner email",
				body: map[string]string{
					"store_slug": slug,
					"email":      "unknown." + suffix + "@cassy.example",
				},
			},
			{
				name: "malformed email",
				body: map[string]string{
					"store_slug": slug,
					"email":      "bukan-email",
				},
			},
		}

		initialMailCount := len(mail.sent)

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				status, out := call(t, "/otp", tt.body)

				requireNoOTP(t, status, out)
			})
		}

		if len(mail.sent) != initialMailCount {
			t.Fatal("unknown or unauthorized accounts received OTP emails")
		}
	}) {
		return
	}

	var firstOTP string

	if !t.Run("CooldownAndWrongCode", func(t *testing.T) {
		firstOTP = newCode(t)

		mailCount := len(mail.sent)

		status, out := call(t, "/otp", ownerBody())

		requireNoOTP(t, status, out)

		if len(mail.sent) != mailCount {
			t.Fatal("OTP cooldown allowed an additional email")
		}

		wrongOTP := "000000"
		if firstOTP == wrongOTP {
			wrongOTP = "111111"
		}

		status, _ = call(t, "/delete", otpBody(wrongOTP))

		if status != http.StatusUnprocessableEntity {
			t.Fatalf(
				"incorrect OTP returned HTTP %d, want 422",
				status,
			)
		}

		var pending int

		if err := migratorDB.GetContext(
			ctx,
			&pending,
			`SELECT COUNT(*)
			 FROM tenant_clearance_requests
			 WHERE store_id = $1
			   AND status = 'cooling_off'`,
			storeID,
		); err != nil {
			t.Fatal("failed to inspect pending clearance requests")
		}

		if pending != 0 {
			t.Fatal("incorrect OTP created a pending clearance request")
		}
	}) {
		return
	}

	if !t.Run("RequestDuplicateCancel", func(t *testing.T) {
		startedAt := time.Now()

		status, out := call(
			t,
			"/delete",
			otpBody(firstOTP),
		)

		finishedAt := time.Now()

		if status != http.StatusCreated {
			t.Fatalf(
				"account deletion confirmation returned HTTP %d, want 201",
				status,
			)
		}

		request := requireRequest(t, out)

		requireGracePeriod(
			t,
			request,
			startedAt,
			finishedAt,
		)

		status, _ = call(
			t,
			"/delete",
			otpBody(firstOTP),
		)

		if status != http.StatusUnprocessableEntity {
			t.Fatalf(
				"used OTP returned HTTP %d, want 422",
				status,
			)
		}

		status, out = call(
			t,
			"/delete",
			otpBody(newCode(t)),
		)

		if status != http.StatusConflict {
			t.Fatalf(
				"duplicate deletion request returned HTTP %d, want 409",
				status,
			)
		}

		if out["code"] != "ACCOUNT_DELETION_PENDING" {
			t.Fatal("unexpected duplicate account deletion error code")
		}

		var pending int

		if err := migratorDB.GetContext(
			ctx,
			&pending,
			`SELECT COUNT(*)
			 FROM tenant_clearance_requests
			 WHERE store_id = $1
			   AND status = 'cooling_off'`,
			storeID,
		); err != nil {
			t.Fatal("failed to inspect duplicate clearance requests")
		}

		if pending != 1 {
			t.Fatalf(
				"expected exactly one pending clearance request, got %d",
				pending,
			)
		}

		status, out = call(
			t,
			"/cancel",
			otpBody(newCode(t)),
		)

		if status != http.StatusOK {
			t.Fatalf(
				"account deletion cancellation returned HTTP %d, want 200",
				status,
			)
		}

		request = requireRequest(t, out)

		if request["status"] != "cancelled" {
			t.Fatal("clearance request was not cancelled")
		}

		status, _ = call(
			t,
			"/cancel",
			otpBody(newCode(t)),
		)

		if status != http.StatusNotFound {
			t.Fatalf(
				"cancellation without pending request returned HTTP %d, want 404",
				status,
			)
		}

		if err := migratorDB.GetContext(
			ctx,
			&pending,
			`SELECT COUNT(*)
			 FROM tenant_clearance_requests
			 WHERE store_id = $1
			   AND status = 'cooling_off'`,
			storeID,
		); err != nil {
			t.Fatal("failed to inspect cancelled clearance requests")
		}

		if pending != 0 {
			t.Fatal("cancelled clearance request remains pending")
		}
	}) {
		return
	}

	t.Run("WorkerAnonymizesAfterGrace", func(t *testing.T) {
		body := otpBody(newCode(t))
		body["reason"] = "Gerai tutup permanen"

		startedAt := time.Now()

		status, out := call(t, "/delete", body)

		finishedAt := time.Now()

		if status != http.StatusCreated {
			t.Fatalf(
				"new clearance request returned HTTP %d, want 201",
				status,
			)
		}

		requireGracePeriod(
			t,
			requireRequest(t, out),
			startedAt,
			finishedAt,
		)

		// Ensure the test cannot pass merely because fixture rows
		// were missing before the clearance worker executed.
		var before struct {
			Users     int  `db:"users"`
			Customers int  `db:"customers"`
			Devices   int  `db:"devices"`
			Active    bool `db:"active"`
		}

		if err := migratorDB.GetContext(
			ctx,
			&before,
			`SELECT
				(SELECT COUNT(*)
				 FROM users
				 WHERE store_id = $1 AND is_active) AS users,

				(SELECT COUNT(*)
				 FROM customers
				 WHERE store_id = $1) AS customers,

				(SELECT COUNT(*)
				 FROM devices
				 WHERE store_id = $1 AND revoked_at IS NULL) AS devices,

				(SELECT is_active
				 FROM stores
				 WHERE id = $1) AS active`,
			storeID,
		); err != nil {
			t.Fatal("failed to inspect pre-clearance fixtures")
		}

		if before.Users != 2 ||
			before.Customers != 1 ||
			before.Devices != 1 ||
			!before.Active {
			t.Fatalf(
				"unexpected pre-clearance fixture state: %+v",
				before,
			)
		}

		// The worker may process other due tenants. Assertions below
		// are scoped to the tenant created by this integration test.
		if _, err := gov.ExecuteDueClearances(ctx); err != nil {
			t.Fatal("clearance worker failed before the grace deadline")
		}

		var pending int

		if err := migratorDB.GetContext(
			ctx,
			&pending,
			`SELECT COUNT(*)
			 FROM tenant_clearance_requests
			 WHERE store_id = $1
			   AND status = 'cooling_off'`,
			storeID,
		); err != nil {
			t.Fatal("failed to inspect cooling-off state")
		}

		if pending != 1 {
			t.Fatal("clearance worker did not respect the cooling-off period")
		}

		var prematureAudits int

		if err := migratorDB.GetContext(
			ctx,
			&prematureAudits,
			`SELECT COUNT(*)
			 FROM governance_audit_logs
			 WHERE store_id = $1
			   AND action = 'CLEARANCE_PII_ANONYMIZED'`,
			storeID,
		); err != nil {
			t.Fatal("failed to inspect pre-clearance audit records")
		}

		if prematureAudits != 0 {
			t.Fatal("clearance worker anonymized personal data prematurely")
		}

		result, err := migratorDB.ExecContext(
			ctx,
			`UPDATE tenant_clearance_requests
			 SET cooling_off_ends_at = NOW() - INTERVAL '1 minute'
			 WHERE store_id = $1
			   AND status = 'cooling_off'`,
			storeID,
		)
		if err != nil {
			t.Fatal("failed to expire the fixture cooling-off period")
		}

		affected, err := result.RowsAffected()
		if err != nil {
			t.Fatal("failed to inspect updated clearance requests")
		}

		if affected != 1 {
			t.Fatalf(
				"expected one expired clearance request, got %d",
				affected,
			)
		}

		processed, err := gov.ExecuteDueClearances(ctx)
		if err != nil {
			t.Fatal("clearance worker failed after the grace deadline")
		}

		if processed < 1 {
			t.Fatal("clearance worker did not process a due request")
		}

		type clearanceState struct {
			TotalUsers       int  `db:"total_users"`
			ActiveUsers      int  `db:"active_users"`
			PlainEmails      int  `db:"plain_emails"`
			Phones           int  `db:"phones"`
			TotalCustomers   int  `db:"total_customers"`
			OriginalCustomer int  `db:"original_customer"`
			InvalidCustomer  int  `db:"invalid_customer"`
			TotalDevices     int  `db:"total_devices"`
			OpenDevices      int  `db:"open_devices"`
			StoreActive      bool `db:"store_active"`
			PendingRequests  int  `db:"pending_requests"`
			ClearedRequests  int  `db:"cleared_requests"`
			Cancelled        int  `db:"cancelled"`
			Audit            int  `db:"audit"`
		}

		readClearanceState := func(tb testing.TB) clearanceState {
			tb.Helper()

			var state clearanceState

			err := migratorDB.GetContext(
				ctx,
				&state,
				`SELECT
					(SELECT COUNT(*)
					 FROM users
					 WHERE store_id = $1) AS total_users,

					(SELECT COUNT(*)
					 FROM users
					 WHERE store_id = $1
					   AND is_active) AS active_users,

					(SELECT COUNT(*)
					 FROM users
					 WHERE store_id = $1
					   AND (
							email IS NULL
							OR email NOT LIKE 'deleted-%@cleared.invalid'
					   )) AS plain_emails,

					(SELECT COUNT(*)
					 FROM users
					 WHERE store_id = $1
					   AND phone IS NOT NULL) AS phones,

					(SELECT COUNT(*)
					 FROM customers
					 WHERE store_id = $1) AS total_customers,

					(SELECT COUNT(*)
					 FROM customers
					 WHERE store_id = $1
					   AND phone = '+6281234500022') AS original_customer,

					(SELECT COUNT(*)
					 FROM customers
					 WHERE store_id = $1
					   AND (
							phone IS NULL
							OR phone NOT LIKE '+999%'
					   )) AS invalid_customer,

					(SELECT COUNT(*)
					 FROM devices
					 WHERE store_id = $1) AS total_devices,

					(SELECT COUNT(*)
					 FROM devices
					 WHERE store_id = $1
					   AND revoked_at IS NULL) AS open_devices,

					(SELECT is_active
					 FROM stores
					 WHERE id = $1) AS store_active,

					(SELECT COUNT(*)
					 FROM tenant_clearance_requests
					 WHERE store_id = $1
					   AND status = 'cooling_off') AS pending_requests,

					(SELECT COUNT(*)
					 FROM tenant_clearance_requests
					 WHERE store_id = $1
					   AND status = 'pii_anonymized_ledger_retained')
					 AS cleared_requests,

					(SELECT COUNT(*)
					 FROM tenant_clearance_requests
					 WHERE store_id = $1
					   AND status = 'cancelled') AS cancelled,

					(SELECT COUNT(*)
					 FROM governance_audit_logs
					 WHERE store_id = $1
					   AND action = 'CLEARANCE_PII_ANONYMIZED') AS audit`,
				storeID,
			)
			if err != nil {
				tb.Fatal("failed to inspect post-clearance state")
			}

			return state
		}

		check := readClearanceState(t)

		if check.TotalUsers != before.Users ||
			check.ActiveUsers != 0 ||
			check.PlainEmails != 0 ||
			check.Phones != 0 ||
			check.TotalCustomers != before.Customers ||
			check.OriginalCustomer != 0 ||
			check.InvalidCustomer != 0 ||
			check.TotalDevices != before.Devices ||
			check.OpenDevices != 0 ||
			check.StoreActive ||
			check.PendingRequests != 0 ||
			check.ClearedRequests != 1 ||
			check.Cancelled != 1 ||
			check.Audit != 1 {
			t.Fatalf(
				"account clearance is incomplete: %+v",
				check,
			)
		}

		// Verify tenant-scoped idempotency rather than requiring the
		// global worker's processed count to be zero.
		if _, err := gov.ExecuteDueClearances(ctx); err != nil {
			t.Fatal("repeated clearance worker execution failed")
		}

		afterRetry := readClearanceState(t)

		if afterRetry != check {
			t.Fatalf(
				"repeated worker execution changed clearance state: "+
					"before=%+v after=%+v",
				check,
				afterRetry,
			)
		}

		mailCount := len(mail.sent)

		status, out = call(t, "/otp", ownerBody())

		requireNoOTP(t, status, out)

		if len(mail.sent) != mailCount {
			t.Fatal("cleared tenant received an additional OTP email")
		}
	})
}

// isAccountDeletionOTP validates the OTP representation without
// exposing its value in test diagnostics.
func isAccountDeletionOTP(value string) bool {
	if len(value) != 6 {
		return false
	}

	for i := range len(value) {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}

	return true
}
