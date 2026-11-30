package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/domain"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/auth"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/database"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/repository/postgres"
)

// Operator-only staff administration used by cmd/migrate (owner decisions I5/I6). These run
// with the migrator connection on the server; there is no HTTP route for them.

const operatorActorName = "operator (CLI)"

var (
	storeSlugPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{1,98})[a-z0-9]$`)

	ErrInvalidStoreSlug = errors.New("store slug harus 3-100 karakter huruf kecil, angka, atau tanda hubung")
	ErrInvalidEmail     = errors.New("email tidak valid")
	ErrInvalidName      = errors.New("nama wajib diisi (maksimal 255 karakter)")
	ErrNotOwner         = errors.New("user bukan owner toko ini")
)

type BootstrapStoreInput struct {
	Slug       string
	StoreName  string
	OwnerName  string
	OwnerEmail string
	PIN        string
}

// BootstrapStore creates a tenant and its first owner in one transaction and audits it.
func BootstrapStore(ctx context.Context, db *sqlx.DB, in BootstrapStoreInput) (uuid.UUID, uuid.UUID, error) {
	slug := strings.ToLower(strings.TrimSpace(in.Slug))
	email := strings.TrimSpace(in.OwnerEmail)
	storeName, ownerName := strings.TrimSpace(in.StoreName), strings.TrimSpace(in.OwnerName)
	switch {
	case !storeSlugPattern.MatchString(slug):
		return uuid.Nil, uuid.Nil, ErrInvalidStoreSlug
	case !isPlausibleEmail(email):
		return uuid.Nil, uuid.Nil, ErrInvalidEmail
	case storeName == "" || len(storeName) > 255 || ownerName == "" || len(ownerName) > 255:
		return uuid.Nil, uuid.Nil, ErrInvalidName
	}
	if err := auth.ValidatePINPolicy(in.PIN); err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	pinHash, err := auth.HashPIN(in.PIN)
	if err != nil {
		return uuid.Nil, uuid.Nil, err
	}

	storeID, ownerID := uuid.New(), uuid.New()
	err = database.WithTenantTx(ctx, db, storeID, func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO stores (id, slug, name) VALUES ($1, $2, $3)`, storeID, slug, storeName); err != nil {
			return fmt.Errorf("failed to create store (slug may already exist): %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO users (id, store_id, email, full_name, role, pin_hash, is_active, pin_set_at)
			VALUES ($1, $2, $3, $4, 'owner', $5, true, NOW())
		`, ownerID, storeID, email, ownerName, pinHash); err != nil {
			return fmt.Errorf("failed to create owner: %w", err)
		}
		meta, _ := json.Marshal(map[string]any{"slug": slug, "owner_id": ownerID, "owner_email": email})
		return postgres.InsertAuditLog(ctx, tx, &domain.AuditLog{
			StoreID:     storeID,
			ActorName:   operatorActorName,
			Action:      "STORE_BOOTSTRAP",
			Reason:      "Toko dan owner pertama dibuat oleh operator",
			ReferenceID: slug,
			Metadata:    string(meta),
		})
	})
	if err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	return storeID, ownerID, nil
}

// ResetOwnerPIN is the break-glass path when no other owner can reset the PIN. It clears the
// lockout, revokes every session of that owner, and writes STAFF_PIN_RESET.
func ResetOwnerPIN(ctx context.Context, db *sqlx.DB, slug, email, pin string) error {
	if err := auth.ValidatePINPolicy(pin); err != nil {
		return err
	}
	pinHash, err := auth.HashPIN(pin)
	if err != nil {
		return err
	}
	repo := postgres.NewAuthRepository()
	storeID, _, err := repo.ResolveStoreForLogin(ctx, db, slug)
	if err != nil {
		return err
	}
	return database.WithTenantTx(ctx, db, storeID, func(tx *sqlx.Tx) error {
		user, err := repo.GetUserByEmailForUpdate(ctx, tx, storeID, strings.TrimSpace(email))
		if err != nil {
			return err
		}
		if user.Role != domain.RoleOwner {
			return ErrNotOwner
		}
		if err := repo.UpdateUserPIN(ctx, tx, storeID, user.ID, pinHash); err != nil {
			return err
		}
		revoked, err := repo.RevokeAllUserSessions(ctx, tx, storeID, user.ID, "pin_reset", time.Now().UTC())
		if err != nil {
			return err
		}
		meta, _ := json.Marshal(map[string]any{"revoked_sessions": revoked})
		return postgres.InsertAuditLog(ctx, tx, &domain.AuditLog{
			StoreID:     storeID,
			ActorName:   operatorActorName,
			Action:      "STAFF_PIN_RESET",
			Reason:      "PIN owner direset lewat jalur darurat operator",
			ReferenceID: user.ID.String(),
			Metadata:    string(meta),
		})
	})
}

// seedDevPIN is the PIN db/seeds/development.sql gives every seeded user.
const seedDevPIN = "482913"

var ErrDemoPINs = errors.New("demo PINs must be two different, policy-compliant PINs other than the seed PIN")

// ApplyDemoPINs replaces the published seed PIN of every user in the given stores before the
// demo is reachable through a public tunnel (L-1): owners get ownerPIN, other staff staffPIN.
// It runs after each `seed` (which resets the seed PIN), so no sessions are revoked or audited:
// the effective demo PIN does not change between runs.
func ApplyDemoPINs(ctx context.Context, db *sqlx.DB, storeSlugs []string, ownerPIN, staffPIN string) (int64, error) {
	if ownerPIN == staffPIN || ownerPIN == seedDevPIN || staffPIN == seedDevPIN ||
		auth.ValidatePINPolicy(ownerPIN) != nil || auth.ValidatePINPolicy(staffPIN) != nil {
		return 0, ErrDemoPINs
	}
	ownerHash, err := auth.HashPIN(ownerPIN)
	if err != nil {
		return 0, err
	}
	staffHash, err := auth.HashPIN(staffPIN)
	if err != nil {
		return 0, err
	}
	res, err := db.ExecContext(ctx, `
		UPDATE users u SET pin_hash = CASE WHEN u.role = 'owner' THEN $2 ELSE $3 END
		FROM stores s WHERE s.id = u.store_id AND s.slug = ANY($1)`, storeSlugs, ownerHash, staffHash)
	if err != nil {
		return 0, fmt.Errorf("failed to apply demo PINs: %w", err)
	}
	return res.RowsAffected()
}

// purgeRules deletes technical rows past their retention (P0-08). Money, audit and webhook evidence
// (payments, payment_notification_logs, audit_logs, ledgers, approvals) is never purged.
const purgeBatchSize = 5000

var purgeRules = []struct{ table, query string }{
	{"outbox_events", `DELETE FROM outbox_events WHERE ctid IN (SELECT ctid FROM outbox_events WHERE processed_at < $1::timestamptz - interval '7 days' LIMIT 5000)`},
	{"ws_tickets", `DELETE FROM ws_tickets WHERE ctid IN (SELECT ctid FROM ws_tickets WHERE expires_at < $1::timestamptz - interval '1 day' LIMIT 5000)`},
	{"guest_sessions", `DELETE FROM guest_sessions WHERE ctid IN (SELECT g.ctid FROM guest_sessions g WHERE g.expires_at < $1::timestamptz - interval '30 days'
		AND NOT EXISTS (SELECT 1 FROM orders o WHERE o.store_id = g.store_id AND o.guest_session_id = g.id)
		AND NOT EXISTS (SELECT 1 FROM ws_tickets w WHERE w.store_id = g.store_id AND w.guest_session_id = g.id)
		AND NOT EXISTS (SELECT 1 FROM service_requests sr WHERE sr.store_id = g.store_id AND sr.guest_session_id = g.id) LIMIT 5000)`},
	{"receipt_tokens", `DELETE FROM receipt_tokens WHERE ctid IN (SELECT ctid FROM receipt_tokens WHERE expires_at < $1::timestamptz - interval '30 days' LIMIT 5000)`},
	{"account_tokens", `DELETE FROM account_tokens WHERE ctid IN (SELECT ctid FROM account_tokens WHERE expires_at < $1::timestamptz - interval '30 days' LIMIT 5000)`},
	{"auth_sessions", `DELETE FROM auth_sessions WHERE ctid IN (SELECT ctid FROM auth_sessions WHERE expires_at < $1::timestamptz - interval '30 days' LIMIT 5000)`},
	{"email_outbox", `DELETE FROM email_outbox WHERE ctid IN (SELECT ctid FROM email_outbox WHERE status IN ('sent', 'failed') AND created_at < $1::timestamptz - interval '90 days' LIMIT 5000)`},
	{"media_uploads", `DELETE FROM media_uploads WHERE ctid IN (SELECT ctid FROM media_uploads WHERE status = 'pending' AND expires_at < $1::timestamptz - interval '1 day' LIMIT 5000)`},
	{"otp_challenges", `DELETE FROM otp_challenges WHERE ctid IN (SELECT ctid FROM otp_challenges WHERE expires_at < $1::timestamptz - interval '1 day' LIMIT 5000)`},
	{"message_outbox", `DELETE FROM message_outbox WHERE ctid IN (SELECT ctid FROM message_outbox WHERE status IN ('sent', 'failed') AND created_at < $1::timestamptz - interval '90 days' LIMIT 5000)`},
	{"print_jobs", `DELETE FROM print_jobs WHERE ctid IN (SELECT ctid FROM print_jobs WHERE status IN ('printed', 'dead') AND created_at < $1::timestamptz - interval '30 days' LIMIT 5000)`},
}

// PurgeTechnicalRows runs every purge rule with the migrator connection (cron: migrate -action=purge)
// in bounded 5,000-row ctid batches to prevent table lock contention and returns the deleted row count per table.
func PurgeTechnicalRows(ctx context.Context, db *sqlx.DB, now time.Time) (map[string]int64, error) {
	out := make(map[string]int64, len(purgeRules))
	for _, r := range purgeRules {
		var total int64
		for {
			res, err := db.ExecContext(ctx, r.query, now)
			if err != nil {
				return out, fmt.Errorf("purge %s: %w", r.table, err)
			}
			n, _ := res.RowsAffected()
			total += n
			if n < purgeBatchSize {
				break
			}
		}
		out[r.table] = total
	}
	return out, nil
}
