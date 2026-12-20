package domain_test

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/domain"
)

const (
	testOrderTotal = int64(92000)
	migrationsDir  = "../../db/migrations"
)

// splitAllocationFixture returns independent order items and payment splits
// whose monetary allocations reconcile exactly with the order total.
func splitAllocationFixture() ([]domain.OrderItem, []domain.PaymentSplit) {
	item1ID := uuid.New()
	item2ID := uuid.New()

	items := []domain.OrderItem{
		{
			ID:             item1ID,
			Quantity:       2,
			SubtotalAmount: 50000,
		},
		{
			ID:             item2ID,
			Quantity:       1,
			SubtotalAmount: 30000,
		},
	}

	splits := []domain.PaymentSplit{
		{
			SplitNumber:         1,
			SplitMode:           domain.SplitModeByItem,
			SubtotalAmount:      50000,
			TaxAmount:           5000,
			ServiceChargeAmount: 2500,
			TotalAmount:         57500,
			PaidAmount:          57500,
			Status:              domain.SplitBillStatusPaid,
			Items: []domain.PaymentSplitItem{
				{
					OrderItemID:     item1ID,
					Quantity:        2,
					AllocatedAmount: 50000,
				},
			},
		},
		{
			SplitNumber:         2,
			SplitMode:           domain.SplitModeByItem,
			SubtotalAmount:      30000,
			TaxAmount:           3000,
			ServiceChargeAmount: 1500,
			TotalAmount:         34500,
			Status:              domain.SplitBillStatusUnpaid,
			Items: []domain.PaymentSplitItem{
				{
					OrderItemID:     item2ID,
					Quantity:        1,
					AllocatedAmount: 30000,
				},
			},
		},
	}

	return items, splits
}

func TestValidateSplitAllocations(t *testing.T) {
	t.Parallel()

	t.Run("accepts valid by-item allocation", func(t *testing.T) {
		t.Parallel()

		items, splits := splitAllocationFixture()

		if err := domain.ValidateSplitAllocations(
			testOrderTotal,
			items,
			splits,
		); err != nil {
			t.Fatalf("valid split allocations rejected: %v", err)
		}
	})

	t.Run("accepts valid equal allocation", func(t *testing.T) {
		t.Parallel()

		items, _ := splitAllocationFixture()

		splits := []domain.PaymentSplit{
			{
				SplitNumber:         1,
				SplitMode:           domain.SplitModeEqual,
				SubtotalAmount:      40000,
				TaxAmount:           4000,
				ServiceChargeAmount: 2000,
				TotalAmount:         46000,
				Status:              domain.SplitBillStatusUnpaid,
			},
			{
				SplitNumber:         2,
				SplitMode:           domain.SplitModeEqual,
				SubtotalAmount:      40000,
				TaxAmount:           4000,
				ServiceChargeAmount: 2000,
				TotalAmount:         46000,
				Status:              domain.SplitBillStatusUnpaid,
			},
		}

		if err := domain.ValidateSplitAllocations(
			testOrderTotal,
			items,
			splits,
		); err != nil {
			t.Fatalf("valid equal allocation rejected: %v", err)
		}
	})

	tests := []struct {
		name   string
		mutate func([]domain.OrderItem, []domain.PaymentSplit)
	}{
		{
			name: "rejects under-allocated order total",
			mutate: func(
				_ []domain.OrderItem,
				splits []domain.PaymentSplit,
			) {
				splits[1].ServiceChargeAmount--
				splits[1].TotalAmount--
			},
		},
		{
			name: "rejects over-allocated order total",
			mutate: func(
				_ []domain.OrderItem,
				splits []domain.PaymentSplit,
			) {
				splits[1].ServiceChargeAmount++
				splits[1].TotalAmount++
			},
		},
		{
			name: "rejects over-allocated item quantity",
			mutate: func(
				_ []domain.OrderItem,
				splits []domain.PaymentSplit,
			) {
				splits[0].Items[0].Quantity++
			},
		},
		{
			name: "rejects under-allocated item quantity",
			mutate: func(
				_ []domain.OrderItem,
				splits []domain.PaymentSplit,
			) {
				splits[0].Items[0].Quantity--
			},
		},
		{
			name: "rejects duplicate split number",
			mutate: func(
				_ []domain.OrderItem,
				splits []domain.PaymentSplit,
			) {
				splits[1].SplitNumber = splits[0].SplitNumber
			},
		},
		{
			name: "rejects unknown order item",
			mutate: func(
				_ []domain.OrderItem,
				splits []domain.PaymentSplit,
			) {
				splits[1].Items[0].OrderItemID = uuid.New()
			},
		},
		{
			name: "rejects nil order item identifier",
			mutate: func(
				_ []domain.OrderItem,
				splits []domain.PaymentSplit,
			) {
				splits[1].Items[0].OrderItemID = uuid.Nil
			},
		},
		{
			name: "rejects zero allocated quantity",
			mutate: func(
				_ []domain.OrderItem,
				splits []domain.PaymentSplit,
			) {
				splits[1].Items[0].Quantity = 0
			},
		},
		{
			name: "rejects negative allocated quantity",
			mutate: func(
				_ []domain.OrderItem,
				splits []domain.PaymentSplit,
			) {
				splits[1].Items[0].Quantity = -1
			},
		},
		{
			name: "rejects negative allocated amount",
			mutate: func(
				_ []domain.OrderItem,
				splits []domain.PaymentSplit,
			) {
				splits[1].Items[0].AllocatedAmount = -1
			},
		},
		{
			name: "rejects negative paid amount",
			mutate: func(
				_ []domain.OrderItem,
				splits []domain.PaymentSplit,
			) {
				splits[1].PaidAmount = -1
			},
		},
		{
			name: "rejects paid amount exceeding split total",
			mutate: func(
				_ []domain.OrderItem,
				splits []domain.PaymentSplit,
			) {
				splits[0].PaidAmount = splits[0].TotalAmount + 1
			},
		},
		{
			name: "rejects inconsistent split components",
			mutate: func(
				_ []domain.OrderItem,
				splits []domain.PaymentSplit,
			) {
				splits[1].TaxAmount++
			},
		},
		{
			name: "rejects unsupported split mode",
			mutate: func(
				_ []domain.OrderItem,
				splits []domain.PaymentSplit,
			) {
				splits[1].SplitMode = "unsupported"
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			items, splits := splitAllocationFixture()

			tt.mutate(items, splits)

			if err := domain.ValidateSplitAllocations(
				testOrderTotal,
				items,
				splits,
			); err == nil {
				t.Fatal("invalid split allocation accepted")
			}
		})
	}

	t.Run("rejects duplicate custom split number", func(t *testing.T) {
		t.Parallel()

		items, _ := splitAllocationFixture()

		splits := []domain.PaymentSplit{
			{
				SplitNumber:    1,
				SplitMode:      domain.SplitModeCustomAmount,
				SubtotalAmount: 46000,
				TotalAmount:    46000,
				Status:         domain.SplitBillStatusUnpaid,
			},
			{
				SplitNumber:    2,
				SplitMode:      domain.SplitModeCustomAmount,
				SubtotalAmount: 46000,
				TotalAmount:    46000,
				Status:         domain.SplitBillStatusUnpaid,
			},
		}

		if err := domain.ValidateSplitAllocations(
			testOrderTotal,
			items,
			splits,
		); err != nil {
			t.Fatalf("custom allocation baseline rejected: %v", err)
		}

		splits[1].SplitNumber = splits[0].SplitNumber

		if err := domain.ValidateSplitAllocations(
			testOrderTotal,
			items,
			splits,
		); err == nil {
			t.Fatal("duplicate custom split number accepted")
		}
	})

	t.Run("rejects missing allocations for positive total", func(t *testing.T) {
		t.Parallel()

		items, _ := splitAllocationFixture()

		if err := domain.ValidateSplitAllocations(
			testOrderTotal,
			items,
			nil,
		); err == nil {
			t.Fatal("positive order total accepted without allocations")
		}
	})
}

func TestCanTransitionOrderStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		from domain.OrderStatus
		to   domain.OrderStatus
		want bool
	}{
		{
			name: "pending payment to queued",
			from: domain.OrderStatusPendingPayment,
			to:   domain.OrderStatusQueued,
			want: true,
		},
		{
			name: "queued to preparing",
			from: domain.OrderStatusQueued,
			to:   domain.OrderStatusPreparing,
			want: true,
		},
		{
			name: "preparing to ready",
			from: domain.OrderStatusPreparing,
			to:   domain.OrderStatusReady,
			want: true,
		},
		{
			name: "ready to served",
			from: domain.OrderStatusReady,
			to:   domain.OrderStatusServed,
			want: true,
		},
		{
			name: "served to completed",
			from: domain.OrderStatusServed,
			to:   domain.OrderStatusCompleted,
			want: true,
		},
		{
			name: "completed cannot regress to preparing",
			from: domain.OrderStatusCompleted,
			to:   domain.OrderStatusPreparing,
		},
		{
			name: "preparing cannot be cancelled without override",
			from: domain.OrderStatusPreparing,
			to:   domain.OrderStatusCancelled,
		},
		{
			name: "cancelled cannot return to queued",
			from: domain.OrderStatusCancelled,
			to:   domain.OrderStatusQueued,
		},
		{
			name: "completed cannot return to pending payment",
			from: domain.OrderStatusCompleted,
			to:   domain.OrderStatusPendingPayment,
		},
		{
			name: "unknown source status",
			from: "unsupported",
			to:   domain.OrderStatusQueued,
		},
		{
			name: "unknown destination status",
			from: domain.OrderStatusQueued,
			to:   "unsupported",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := domain.CanTransitionOrderStatus(tt.from, tt.to)

			if got != tt.want {
				t.Errorf(
					"CanTransitionOrderStatus(%q, %q) = %v, want %v",
					tt.from,
					tt.to,
					got,
					tt.want,
				)
			}
		})
	}
}

// TestDomainDBTagsMatchMigrationChainSQL provides a lightweight static
// consistency check between domain models and migration definitions.
//
// This test is not a substitute for inspecting the actual PostgreSQL
// schema after applying the complete migration chain.
func TestDomainDBTagsMatchMigrationChainSQL(t *testing.T) {
	t.Parallel()

	sqlText := loadFullMigrationChainSQL(t)

	tests := []struct {
		tableName string
		model     any
	}{
		{"stores", domain.Store{}},
		{"users", domain.User{}},
		{"categories", domain.Category{}},
		{"products", domain.Product{}},
		{"product_modifier_groups", domain.ProductModifierGroup{}},
		{"option_modifier_groups", domain.OptionModifierGroup{}},
		{"store_daily_sequences", domain.StoreDailySequence{}},
		{"orders", domain.Order{}},
		{"order_items", domain.OrderItem{}},
		{"order_item_options", domain.OrderItemOption{}},
		{"modifier_groups", domain.ModifierGroup{}},
		{"modifier_options", domain.ModifierOption{}},
		{"payment_splits", domain.PaymentSplit{}},
		{"payment_split_items", domain.PaymentSplitItem{}},
		{"payments", domain.Payment{}},
		{"payment_notification_logs", domain.PaymentNotificationLog{}},
		{"outbox_events", domain.OutboxEvent{}},
	}

	for _, tt := range tests {
		t.Run(tt.tableName, func(t *testing.T) {
			t.Parallel()

			columns := extractTableColumnsAcrossMigrations(
				t,
				sqlText,
				tt.tableName,
			)

			modelType := reflect.TypeOf(tt.model)

			if modelType == nil || modelType.Kind() != reflect.Struct {
				t.Fatal("domain model must be a struct")
			}

			checked := 0

			for i := 0; i < modelType.NumField(); i++ {
				field := modelType.Field(i)

				if !field.IsExported() {
					continue
				}

				tag, exists := field.Tag.Lookup("db")
				if !exists || tag == "-" {
					continue
				}

				column, _, _ := strings.Cut(tag, ",")

				if column == "" {
					t.Errorf(
						"%s.%s has an empty db column tag",
						modelType.Name(),
						field.Name,
					)
					continue
				}

				if column == "-" {
					continue
				}

				checked++

				if !columns[column] {
					t.Errorf(
						"%s.%s references missing column %q in table %q",
						modelType.Name(),
						field.Name,
						column,
						tt.tableName,
					)
				}
			}

			if checked == 0 {
				t.Errorf(
					"no database fields checked for model %s",
					modelType.Name(),
				)
			}
		})
	}
}

// TestDomainStatusesMatchSQLCheckConstraints checks that domain enum
// values agree with the latest matching CHECK definition in migrations.
//
// PostgreSQL catalog integration tests remain authoritative for the
// effective constraints installed in the database.
func TestDomainStatusesMatchSQLCheckConstraints(t *testing.T) {
	t.Parallel()

	sqlText := loadFullMigrationChainSQL(t)

	tests := []struct {
		constraintName string
		goValues       []string
	}{
		{
			"chk_users_role",
			toStrings(domain.ValidUserRoles()),
		},
		{
			"chk_orders_order_type",
			toStrings(domain.ValidOrderTypes()),
		},
		{
			"chk_orders_billing_mode",
			toStrings(domain.ValidBillingModes()),
		},
		{
			"chk_orders_status",
			toStrings(domain.ValidOrderStatuses()),
		},
		{
			"chk_orders_payment_status",
			toStrings(domain.ValidOrderPaymentStatuses()),
		},
		{
			"chk_orders_stock_status",
			toStrings(domain.ValidOrderStockStatuses()),
		},
		{
			"chk_payment_splits_mode",
			toStrings(domain.ValidSplitModes()),
		},
		{
			"chk_payment_splits_status",
			toStrings(domain.ValidSplitBillStatuses()),
		},
		{
			"chk_payments_method",
			toStrings(domain.ValidPaymentMethods()),
		},
		{
			"chk_payments_status",
			toStrings(domain.ValidPaymentAttemptStatuses()),
		},
	}

	for _, tt := range tests {
		t.Run(tt.constraintName, func(t *testing.T) {
			t.Parallel()

			sqlValues := extractCheckInValues(
				t,
				sqlText,
				tt.constraintName,
			)

			assertUniqueValues(t, "SQL CHECK", sqlValues)
			assertUniqueValues(t, "Go domain", tt.goValues)

			goValues := slices.Clone(tt.goValues)

			slices.Sort(sqlValues)
			slices.Sort(goValues)

			if !slices.Equal(sqlValues, goValues) {
				t.Errorf(
					"constraint %s mismatch:\n"+
						"  SQL CHECK: %v\n"+
						"  Go domain: %v",
					tt.constraintName,
					sqlValues,
					goValues,
				)
			}
		})
	}
}

func toStrings[T ~string](items []T) []string {
	out := make([]string, len(items))

	for i, item := range items {
		out[i] = string(item)
	}

	return out
}

func assertUniqueValues(
	t *testing.T,
	source string,
	values []string,
) {
	t.Helper()

	if len(values) == 0 {
		t.Fatalf("%s contains no values", source)
	}

	seen := make(map[string]struct{}, len(values))

	for _, value := range values {
		if value == "" {
			t.Errorf("%s contains an empty value", source)
		}

		if _, exists := seen[value]; exists {
			t.Errorf(
				"%s contains duplicate value %q",
				source,
				value,
			)
		}

		seen[value] = struct{}{}
	}
}

// loadFullMigrationChainSQL reads forward migrations in lexical order.
//
// Migration filenames must use the repository's sortable version
// convention. Historical migrations are read without modification.
func loadFullMigrationChainSQL(t *testing.T) string {
	t.Helper()

	dir := filepath.FromSlash(migrationsDir)

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read migration directory %q: %v", dir, err)
	}

	var files []string

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}

		if strings.HasSuffix(entry.Name(), ".up.sql") {
			files = append(files, entry.Name())
		}
	}

	if len(files) == 0 {
		t.Fatalf("no forward migrations found in %q", dir)
	}

	slices.Sort(files)

	var sql strings.Builder

	for _, name := range files {
		path := filepath.Join(dir, name)

		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read migration %q: %v", name, err)
		}

		sql.Write(raw)
		sql.WriteString("\n")
	}

	return sql.String()
}

var createColumnPattern = regexp.MustCompile(
	`(?im)^\s*([a-z_][a-z0-9_]*)\s+`,
)

var columnActionPattern = regexp.MustCompile(
	`(?is)\b(?:` +
		`ADD\s+COLUMN(?:\s+IF\s+NOT\s+EXISTS)?\s+([a-z_][a-z0-9_]*)` +
		`|DROP\s+COLUMN(?:\s+IF\s+EXISTS)?\s+([a-z_][a-z0-9_]*)` +
		`|RENAME\s+COLUMN\s+([a-z_][a-z0-9_]*)\s+TO\s+([a-z_][a-z0-9_]*)` +
		`)\b`,
)

// extractTableColumnsAcrossMigrations performs a convention-based
// inspection of CREATE TABLE and common ALTER TABLE column operations.
//
// It is deliberately limited to the repository's SQL formatting
// conventions and is not a general PostgreSQL parser.
func extractTableColumnsAcrossMigrations(
	t *testing.T,
	sqlText string,
	tableName string,
) map[string]bool {
	t.Helper()

	columns := make(map[string]bool)

	tablePattern := `(?:public\.)?` + regexp.QuoteMeta(tableName)

	createPattern := regexp.MustCompile(
		`(?is)\bCREATE\s+TABLE\s+` +
			`(?:IF\s+NOT\s+EXISTS\s+)?` +
			tablePattern +
			`\s*\(`,
	)

	location := createPattern.FindStringIndex(sqlText)

	if location == nil {
		t.Fatalf(
			"CREATE TABLE for %q not found in migration chain",
			tableName,
		)
	}

	rest := sqlText[location[1]:]

	endPattern := regexp.MustCompile(`(?m)^\s*\)\s*;`)
	end := endPattern.FindStringIndex(rest)

	if end == nil {
		t.Fatalf(
			"closing CREATE TABLE statement for %q not found",
			tableName,
		)
	}

	createBlock := rest[:end[0]]

	for _, match := range createColumnPattern.FindAllStringSubmatch(
		createBlock,
		-1,
	) {
		name := strings.ToLower(match[1])

		switch name {
		case "constraint",
			"primary",
			"unique",
			"foreign",
			"check",
			"exclude",
			"references",
			"on",
			"deferrable",
			"initially":
			continue
		}

		columns[name] = true
	}

	if len(columns) == 0 {
		t.Fatalf(
			"no columns extracted from CREATE TABLE %q",
			tableName,
		)
	}

	alterPattern := regexp.MustCompile(
		`(?is)\bALTER\s+TABLE\s+` +
			`(?:IF\s+EXISTS\s+)?` +
			`(?:ONLY\s+)?` +
			tablePattern +
			`\s+([^;]+);`,
	)

	remainingSQL := rest[end[1]:]

	for _, statement := range alterPattern.FindAllStringSubmatch(
		remainingSQL,
		-1,
	) {
		actions := columnActionPattern.FindAllStringSubmatch(
			statement[1],
			-1,
		)

		for _, action := range actions {
			switch {
			case action[1] != "":
				name := strings.ToLower(action[1])
				columns[name] = true

			case action[2] != "":
				name := strings.ToLower(action[2])
				delete(columns, name)

			case action[3] != "" && action[4] != "":
				oldName := strings.ToLower(action[3])
				newName := strings.ToLower(action[4])

				if columns[oldName] {
					delete(columns, oldName)
					columns[newName] = true
				}
			}
		}
	}

	return columns
}

var quotedSQLValuePattern = regexp.MustCompile(
	`'((?:[^']|'')*)'`,
)

// extractCheckInValues reads the latest matching CHECK IN definition.
//
// This helper supports simple named CHECK constraints using an IN list.
// It does not evaluate arbitrary SQL expressions or constraint lifecycles.
func extractCheckInValues(
	t *testing.T,
	sqlText string,
	constraintName string,
) []string {
	t.Helper()

	pattern := `(?is)\bCONSTRAINT\s+` +
		regexp.QuoteMeta(constraintName) +
		`\s+CHECK\s*\(\s*[a-z_][a-z0-9_]*` +
		`\s+IN\s*\(([^)]+)\)\s*\)`

	re := regexp.MustCompile(pattern)

	matches := re.FindAllStringSubmatch(sqlText, -1)

	if len(matches) == 0 {
		t.Fatalf(
			"CHECK IN constraint %q not found in migration chain",
			constraintName,
		)
	}

	lastDefinition := matches[len(matches)-1][1]

	quotedValues := quotedSQLValuePattern.FindAllStringSubmatch(
		lastDefinition,
		-1,
	)

	if len(quotedValues) == 0 {
		t.Fatalf(
			"constraint %q contains no quoted values",
			constraintName,
		)
	}

	values := make([]string, 0, len(quotedValues))

	for _, match := range quotedValues {
		values = append(
			values,
			strings.ReplaceAll(match[1], "''", "'"),
		)
	}

	return values
}

func TestExtractTableColumnsAcrossMigrations(t *testing.T) {
	t.Parallel()

	const sql = `
CREATE TABLE IF NOT EXISTS orders (
	id UUID PRIMARY KEY,
	legacy_status VARCHAR(20),
	temporary_value TEXT,
	CONSTRAINT chk_orders_id CHECK (id IS NOT NULL)
);

ALTER TABLE orders
	ADD COLUMN IF NOT EXISTS stock_status VARCHAR(20),
	ADD COLUMN total_amount BIGINT;

ALTER TABLE orders
	RENAME COLUMN legacy_status TO status;

ALTER TABLE orders
	DROP COLUMN IF EXISTS temporary_value;

ALTER TABLE unrelated_orders
	ADD COLUMN unrelated_value TEXT;
`

	columns := extractTableColumnsAcrossMigrations(
		t,
		sql,
		"orders",
	)

	want := map[string]bool{
		"id":           true,
		"status":       true,
		"stock_status": true,
		"total_amount": true,
	}

	if !reflect.DeepEqual(columns, want) {
		t.Errorf(
			"extracted columns = %v, want %v",
			columns,
			want,
		)
	}
}

func TestExtractCheckInValuesUsesLatestDefinition(t *testing.T) {
	t.Parallel()

	const sql = `
CREATE TABLE orders (
	status VARCHAR(20),
	CONSTRAINT chk_orders_status
		CHECK (status IN ('queued', 'preparing'))
);

ALTER TABLE orders
	DROP CONSTRAINT chk_orders_status;

ALTER TABLE orders
	ADD CONSTRAINT chk_orders_status
	CHECK (status IN (
		'queued',
		'preparing',
		'ready',
		'completed'
	));
`

	got := extractCheckInValues(
		t,
		sql,
		"chk_orders_status",
	)

	want := []string{
		"queued",
		"preparing",
		"ready",
		"completed",
	}

	if !slices.Equal(got, want) {
		t.Errorf(
			"constraint values = %v, want %v",
			got,
			want,
		)
	}
}

// TestStockReservationMigrationUsesSafeLegacyDefault protects historical
// orders from being incorrectly classified as newly reserved stock.
func TestStockReservationMigrationUsesSafeLegacyDefault(t *testing.T) {
	t.Parallel()

	const migrationName = "20261030000003_add_orders_stock_reservation.up.sql"

	path := filepath.Join(
		filepath.FromSlash(migrationsDir),
		migrationName,
	)

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read stock reservation migration: %v", err)
	}

	pattern := regexp.MustCompile(
		`(?is)\bADD\s+COLUMN\s+` +
			`(?:IF\s+NOT\s+EXISTS\s+)?` +
			`stock_status\s+VARCHAR\s*\(\s*20\s*\)` +
			`\s+NOT\s+NULL\s+DEFAULT\s+'not_tracked'`,
	)

	if !pattern.Match(raw) {
		t.Fatal(
			"legacy orders must default to stock_status='not_tracked'; " +
				"new orders must explicitly establish their reservation state",
		)
	}
}
