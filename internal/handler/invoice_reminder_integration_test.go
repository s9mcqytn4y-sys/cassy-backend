package handler_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/s9mcqytn4y-sys/cassy-backend/internal/config"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/database"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/sms"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/service"
)

// nopWhatsApp enables WhatsApp reminders without contacting
// an external messaging provider.
type nopWhatsApp struct{}

func (nopWhatsApp) Send(ctx context.Context, _ sms.Message) error {
	return ctx.Err()
}

// TestInvoiceRemindersIntegration verifies X18 reminder scheduling,
// business-hour restrictions, stage deduplication, concurrent scheduler
// execution, outstanding balances, and paid invoice exclusion.
//
// This suite verifies durable outbox enqueueing, not actual delivery
// by SMTP or WhatsApp workers.
//
// Requires a disposable PostgreSQL integration database.
func TestInvoiceRemindersIntegration(t *testing.T) {
	const (
		testPIN      = "482913"
		timezone     = "Asia/Jakarta"
		invoiceTotal = int64(100000)
		testTimeout  = 90 * time.Second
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
		t.Fatal("expected cassy_app without superuser or BYPASSRLS")
	}

	location, err := time.LoadLocation(timezone)
	if err != nil {
		t.Fatalf("load store timezone: %v", err)
	}

	type tenantFixture struct {
		StoreID    uuid.UUID
		OwnerID    uuid.UUID
		CustomerID uuid.UUID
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

	bootstrap := func(label string) tenantFixture {
		t.Helper()

		suffix := uuid.NewString()[:8]
		slug := "reminder-" + label + "-" + suffix

		storeID, ownerID, err := service.BootstrapStore(
			ctx,
			migratorDB,
			service.BootstrapStoreInput{
				Slug:       slug,
				StoreName:  "Reminder Fixture " + label,
				OwnerName:  "Synthetic Owner",
				OwnerEmail: "owner." + slug + "@example.test",
				PIN:        testPIN,
			},
		)
		if err != nil {
			t.Fatalf("bootstrap reminder tenant: %v", err)
		}

		result, err := migratorDB.ExecContext(ctx, `
			UPDATE stores
			SET timezone = $2
			WHERE id = $1
		`, storeID, timezone)
		if err != nil {
			t.Fatalf("configure fixture timezone: %v", err)
		}

		affected, err := result.RowsAffected()
		if err != nil || affected != 1 {
			t.Fatal("fixture timezone update failed")
		}

		customerID := uuid.New()

		inStore(storeID, func(tx *sqlx.Tx) error {
			_, err := tx.ExecContext(ctx, `
				INSERT INTO business_customers (
					id,
					store_id,
					name,
					email,
					phone
				)
				VALUES ($1, $2, $3, $4, $5)
			`,
				customerID,
				storeID,
				"Synthetic Business Customer",
				"billing."+suffix+"@example.test",
				"+6281234567890",
			)

			return err
		})

		return tenantFixture{
			StoreID:    storeID,
			OwnerID:    ownerID,
			CustomerID: customerID,
		}
	}

	storeA := bootstrap("a")
	storeB := bootstrap("b")

	createInvoice := func(
		store tenantFixture,
		number int,
		dueDate string,
		paidAmount int64,
	) uuid.UUID {
		t.Helper()

		if paidAmount < 0 || paidAmount > invoiceTotal {
			t.Fatal("invalid invoice fixture amount")
		}

		id := uuid.New()

		inStore(store.StoreID, func(tx *sqlx.Tx) error {
			_, err := tx.ExecContext(ctx, `
				INSERT INTO invoices (
					id,
					store_id,
					number,
					business_customer_id,
					customer_name,
					total_amount,
					paid_amount,
					due_date,
					created_by,
					issued_at
				)
				VALUES (
					$1, $2, $3, $4, $5,
					$6, $7, $8::date, $9, $10
				)
			`,
				id,
				store.StoreID,
				number,
				store.CustomerID,
				"Synthetic Business Customer",
				invoiceTotal,
				paidAmount,
				dueDate,
				store.OwnerID,
				time.Date(2030, 1, 1, 10, 0, 0, 0, location),
			)

			return err
		})

		return id
	}

	dMinus3 := createInvoice(storeA, 1, "2030-01-13", 40000)
	dueToday := createInvoice(storeA, 2, "2030-01-10", 0)
	dPlus7 := createInvoice(storeA, 3, "2030-01-03", 0)

	otherDay := createInvoice(storeA, 4, "2030-01-11", 0)
	paid := createInvoice(storeA, 5, "2030-01-10", invoiceTotal)

	// Identical invoice number in a different tenant must not
	// interfere with reminder deduplication.
	foreignInvoice := createInvoice(storeB, 2, "2030-01-10", 0)

	messages := service.NewMessageService(db, nil)
	messages.SetWhatsApp(nopWhatsApp{})

	svc := service.NewInvoiceReminderService(
		db,
		service.NewEmailService(db, nil),
		messages,
	)

	type reminderCounts struct {
		Email    int `db:"email_count"`
		WhatsApp int `db:"whatsapp_count"`
		Stages   int `db:"stage_count"`
	}

	counts := func(
		storeID uuid.UUID,
		invoiceID uuid.UUID,
	) reminderCounts {
		t.Helper()

		var out reminderCounts

		inStore(storeID, func(tx *sqlx.Tx) error {
			return tx.GetContext(ctx, &out, `
				SELECT
					(
						SELECT COUNT(*)
						FROM email_outbox
						WHERE store_id = $1
						  AND reference_id = $2
					) AS email_count,
					(
						SELECT COUNT(*)
						FROM message_outbox
						WHERE store_id = $1
						  AND reference_id = $2
						  AND channel = 'whatsapp'
					) AS whatsapp_count,
					(
						SELECT COUNT(*)
						FROM invoice_reminders
						WHERE store_id = $1
						  AND invoice_id = $3
					) AS stage_count
			`, storeID, invoiceID.String(), invoiceID)
		})

		return out
	}

	assertCounts := func(
		storeID uuid.UUID,
		invoiceID uuid.UUID,
		want int,
	) {
		t.Helper()

		got := counts(storeID, invoiceID)

		if got.Email != want ||
			got.WhatsApp != want ||
			got.Stages != want {
			t.Fatalf(
				"invoice %s reminder counts = %+v, want %d per channel and stage",
				invoiceID,
				got,
				want,
			)
		}
	}

	runScheduler := func(at time.Time) {
		t.Helper()

		if _, err := svc.SendDue(ctx, at.UTC()); err != nil {
			t.Fatalf("run invoice reminder scheduler: %v", err)
		}
	}

	assertNoReminders := func() {
		t.Helper()

		for _, id := range []uuid.UUID{
			dMinus3,
			dueToday,
			dPlus7,
			otherDay,
			paid,
		} {
			assertCounts(storeA.StoreID, id, 0)
		}

		assertCounts(storeB.StoreID, foreignInvoice, 0)
	}

	t.Log("Business-hour restrictions")

	runScheduler(time.Date(2030, 1, 10, 7, 59, 0, 0, location))
	assertNoReminders()

	t.Log("Concurrent reminder scheduling and stage deduplication")

	at := time.Date(2030, 1, 10, 8, 0, 0, 0, location)

	const workers = 4

	start := make(chan struct{})
	results := make(chan error, workers)

	var wg sync.WaitGroup

	for range workers {
		wg.Add(1)

		go func() {
			defer wg.Done()

			<-start

			_, err := svc.SendDue(ctx, at.UTC())

			results <- err
		}()
	}

	close(start)
	wg.Wait()
	close(results)

	for err := range results {
		if err != nil {
			t.Errorf("concurrent scheduler execution: %v", err)
		}
	}

	if t.Failed() {
		t.FailNow()
	}

	for _, id := range []uuid.UUID{
		dMinus3,
		dueToday,
		dPlus7,
	} {
		assertCounts(storeA.StoreID, id, 1)
	}

	assertCounts(storeA.StoreID, otherDay, 0)
	assertCounts(storeA.StoreID, paid, 0)
	assertCounts(storeB.StoreID, foreignInvoice, 1)

	// Sequential retry must also preserve deduplication.
	runScheduler(at.Add(30 * time.Minute))

	for _, id := range []uuid.UUID{
		dMinus3,
		dueToday,
		dPlus7,
	} {
		assertCounts(storeA.StoreID, id, 1)
	}

	assertCounts(storeB.StoreID, foreignInvoice, 1)

	t.Log("WhatsApp template and remaining invoice balance")

	var reminder struct {
		Template string `db:"template"`
		Body     string `db:"body"`
	}

	var stage string

	inStore(storeA.StoreID, func(tx *sqlx.Tx) error {
		if err := tx.GetContext(ctx, &reminder, `
			SELECT template, body
			FROM message_outbox
			WHERE store_id = $1
			  AND reference_id = $2
			  AND channel = 'whatsapp'
		`, storeA.StoreID, dMinus3.String()); err != nil {
			return err
		}

		return tx.GetContext(ctx, &stage, `
			SELECT stage
			FROM invoice_reminders
			WHERE store_id = $1
			  AND invoice_id = $2
		`, storeA.StoreID, dMinus3)
	})

	if reminder.Template != service.WhatsAppInvoiceTemplate {
		t.Fatal("unexpected invoice reminder template")
	}

	if stage != "d_minus_3" {
		t.Fatalf("reminder stage = %q, want d_minus_3", stage)
	}

	if len(strings.Split(strings.TrimSpace(reminder.Body), "\n")) != 5 {
		t.Fatal("invalid WhatsApp template parameter count")
	}

	// Reminder must request the outstanding Rp60.000,
	// not the original Rp100.000 invoice amount.
	if !strings.Contains(reminder.Body, "60.000") ||
		!strings.Contains(reminder.Body, "13/01/2030") {
		t.Fatal("incorrect invoice balance or due date in reminder")
	}

	t.Log("Tenant isolation")

	var foreignCount int

	inStore(storeA.StoreID, func(tx *sqlx.Tx) error {
		return tx.GetContext(ctx, &foreignCount, `
			SELECT COUNT(*)
			FROM invoice_reminders
			WHERE store_id = $1
			  AND invoice_id = $2
		`, storeB.StoreID, foreignInvoice)
	})

	if foreignCount != 0 {
		t.Fatal("RLS exposed a foreign tenant's reminder")
	}

	t.Log("Due-date reminder is independent from D-3")

	runScheduler(time.Date(2030, 1, 13, 10, 0, 0, 0, location))

	assertCounts(storeA.StoreID, dMinus3, 2)

	runScheduler(time.Date(2030, 1, 13, 11, 0, 0, 0, location))

	assertCounts(storeA.StoreID, dMinus3, 2)

	t.Log("Paid invoices do not receive subsequent reminders")

	// Synthetic settlement of the fixture, not a real payment.
	inStore(storeA.StoreID, func(tx *sqlx.Tx) error {
		result, err := tx.ExecContext(ctx, `
			UPDATE invoices
			SET paid_amount = total_amount
			WHERE store_id = $1
			  AND id = $2
		`, storeA.StoreID, dueToday)
		if err != nil {
			return err
		}

		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}

		if affected != 1 {
			return fmt.Errorf("expected to settle one invoice fixture")
		}

		return nil
	})

	// January 17 is D+7 for the January 10 invoices.
	runScheduler(time.Date(2030, 1, 17, 10, 0, 0, 0, location))

	assertCounts(storeA.StoreID, dueToday, 1)
	assertCounts(storeA.StoreID, paid, 0)

	// The equivalent unpaid invoice in tenant B remains eligible.
	assertCounts(storeB.StoreID, foreignInvoice, 2)

	t.Log("D+7 reminder and complete stage lifecycle")

	runScheduler(time.Date(2030, 1, 20, 10, 0, 0, 0, location))

	// The invoice due January 13 has now received D-3, D0 and D+7.
	assertCounts(storeA.StoreID, dMinus3, 3)

	runScheduler(time.Date(2030, 1, 20, 11, 0, 0, 0, location))

	assertCounts(storeA.StoreID, dMinus3, 3)

	var distinctStages int

	inStore(storeA.StoreID, func(tx *sqlx.Tx) error {
		return tx.GetContext(ctx, &distinctStages, `
			SELECT COUNT(DISTINCT stage)
			FROM invoice_reminders
			WHERE store_id = $1
			  AND invoice_id = $2
		`, storeA.StoreID, dMinus3)
	})

	if distinctStages != 3 {
		t.Fatalf("distinct stages = %d, want 3", distinctStages)
	}

	t.Log("No additional reminders outside configured stages")

	runScheduler(time.Date(2030, 1, 21, 10, 0, 0, 0, location))

	assertCounts(storeA.StoreID, dMinus3, 3)
	assertCounts(storeA.StoreID, paid, 0)
	assertCounts(storeA.StoreID, dueToday, 1)
}
