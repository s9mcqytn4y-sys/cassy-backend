package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/database"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/secretbox"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/repository/postgres"
)

var ErrInvalidKlikitSignature = errors.New("invalid klikit webhook signature")

// StoreKlikitConfig exposes masked opt-in Klikit Partner Webhook settings to the store owner.
type StoreKlikitConfig struct {
	StoreID             uuid.UUID `json:"store_id" db:"store_id"`
	IsEnabled           bool      `json:"is_enabled" db:"is_enabled"`
	WebhookSecretMasked string    `json:"webhook_secret_masked" db:"webhook_secret_masked"`
	WebhookURL          string    `json:"webhook_url" db:"-"`
	UpdatedAt           time.Time `json:"updated_at" db:"updated_at"`
}

// KlikitConfigInput updates opt-in Klikit Partner Webhook settings. Leave WebhookSecret empty to keep an existing secret.
type KlikitConfigInput struct {
	IsEnabled     bool   `json:"is_enabled"`
	WebhookSecret string `json:"webhook_secret"`
}

// KlikitWebhookResult summarizes how an incoming Klikit event was recorded.
type KlikitWebhookResult struct {
	Duplicate       bool   `json:"duplicate"`
	EventType       string `json:"event_type"`
	ExternalOrderID string `json:"external_order_id"`
	ProviderID      string `json:"provider_id"`
}

func klikitWebhookSecretAAD(storeID uuid.UUID) string {
	return fmt.Sprintf("store:%s:klikit_webhook_secret", storeID.String())
}

// VerifyKlikitHMAC performs constant-time HMAC-SHA256 verification over rawBody using secret.
// Accepts either a bare hex digest or a "sha256=<hex>" header value.
func VerifyKlikitHMAC(secret string, rawBody []byte, headerSignature string) bool {
	trimmedSecret := strings.TrimSpace(secret)
	sig := strings.TrimSpace(headerSignature)
	sig = strings.TrimPrefix(sig, "sha256=")
	sig = strings.TrimPrefix(sig, "SHA256=")
	if trimmedSecret == "" || len(sig) != 64 {
		return false
	}
	providedBytes, err := hex.DecodeString(sig)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(trimmedSecret))
	_, _ = mac.Write(rawBody)
	expectedBytes := mac.Sum(nil)
	return hmac.Equal(expectedBytes, providedBytes)
}

func extractKlikitEnvelope(rawBody []byte) (eventType, externalOrderID, providerID string, err error) {
	var raw map[string]any
	if err := json.Unmarshal(rawBody, &raw); err != nil {
		return "", "", "", fmt.Errorf("invalid klikit json payload: %w", err)
	}
	firstStr := func(m map[string]any, keys ...string) string {
		for _, k := range keys {
			if v, ok := m[k]; ok {
				if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
					return strings.TrimSpace(s)
				}
			}
		}
		return ""
	}
	eventType = firstStr(raw, "event", "event_type", "type")
	externalOrderID = firstStr(raw, "order_id", "external_order_id", "id")
	providerID = firstStr(raw, "provider_id", "channel", "platform")

	if data, ok := raw["data"].(map[string]any); ok {
		if externalOrderID == "" {
			externalOrderID = firstStr(data, "order_id", "external_order_id", "id")
		}
		if providerID == "" {
			providerID = firstStr(data, "provider_id", "channel", "platform")
		}
	}
	if eventType == "" || len(eventType) > 64 {
		return "", "", "", errors.New("missing or invalid klikit event type")
	}
	if externalOrderID == "" || len(externalOrderID) > 100 {
		return "", "", "", errors.New("missing or invalid klikit order_id")
	}
	if len(providerID) > 50 {
		providerID = providerID[:50]
	}
	return eventType, externalOrderID, strings.ToLower(providerID), nil
}

func (s *GovernanceService) buildKlikitWebhookURL(storeSlug string) string {
	base := strings.TrimRight(strings.TrimSpace(s.appPublicURL), "/")
	if base == "" || storeSlug == "" {
		return "/api/v1/integrations/klikit/webhook/" + storeSlug
	}
	return base + "/api/v1/integrations/klikit/webhook/" + storeSlug
}

// GetStoreKlikitConfig returns the store's opt-in Klikit Partner Webhook settings.
func (s *GovernanceService) GetStoreKlikitConfig(ctx context.Context, actor *AuthenticatedStaff) (*StoreKlikitConfig, error) {
	if err := requireGovernanceOwner(actor); err != nil {
		return nil, err
	}
	storeID := actor.Staff.Store.ID
	storeSlug := actor.Staff.Store.Slug
	var out StoreKlikitConfig
	err := database.WithTenantTx(ctx, s.db, storeID, func(tx *sqlx.Tx) error {
		qErr := tx.GetContext(ctx, &out, `
			SELECT store_id, is_enabled, webhook_secret_masked, updated_at
			FROM store_klikit_credentials
			WHERE store_id = $1
		`, storeID)
		if errors.Is(qErr, sql.ErrNoRows) {
			out = StoreKlikitConfig{
				StoreID:   storeID,
				IsEnabled: false,
				UpdatedAt: s.nowFunc().UTC(),
			}
			return nil
		}
		return qErr
	})
	if err != nil {
		return nil, err
	}
	out.WebhookURL = s.buildKlikitWebhookURL(storeSlug)
	return &out, nil
}

// UpsertStoreKlikitConfig saves or updates the store's Klikit Partner Webhook secret and enabled state.
func (s *GovernanceService) UpsertStoreKlikitConfig(ctx context.Context, actor *AuthenticatedStaff, in KlikitConfigInput) (*StoreKlikitConfig, error) {
	if err := requireGovernanceOwner(actor); err != nil {
		return nil, err
	}
	if s.box == nil {
		return nil, ErrBYOKEncryptionUnavailable
	}
	storeID := actor.Staff.Store.ID
	userID := actor.Staff.UserID
	secret := strings.TrimSpace(in.WebhookSecret)

	var ciphertext []byte
	var masked string
	if secret == "" {
		err := database.WithTenantTx(ctx, s.db, storeID, func(tx *sqlx.Tx) error {
			var row struct {
				Ciphertext []byte `db:"webhook_secret_ciphertext"`
				Masked     string `db:"webhook_secret_masked"`
			}
			qErr := tx.GetContext(ctx, &row, `
				SELECT webhook_secret_ciphertext, webhook_secret_masked
				FROM store_klikit_credentials
				WHERE store_id = $1
			`, storeID)
			if errors.Is(qErr, sql.ErrNoRows) {
				return nil
			}
			if qErr != nil {
				return qErr
			}
			ciphertext = row.Ciphertext
			masked = row.Masked
			return nil
		})
		if err != nil {
			return nil, err
		}
		if len(ciphertext) == 0 {
			f := fieldErrors{}
			f.add("webhook_secret", "wajib 16-256 karakter untuk mengaktifkan webhook Klikit")
			return nil, f.err()
		}
	} else {
		if len(secret) < 16 || len(secret) > 256 {
			f := fieldErrors{}
			f.add("webhook_secret", "wajib 16-256 karakter")
			return nil, f.err()
		}
		var err error
		ciphertext, err = s.box.Seal(secret, klikitWebhookSecretAAD(storeID))
		if err != nil {
			return nil, err
		}
		masked = secretbox.MaskSecret(secret)
	}

	now := s.nowFunc().UTC()
	var out StoreKlikitConfig
	err := database.WithTenantTx(ctx, s.db, storeID, func(tx *sqlx.Tx) error {
		if err := tx.GetContext(ctx, &out, `
			INSERT INTO store_klikit_credentials (
				store_id, is_enabled, webhook_secret_ciphertext, webhook_secret_masked, updated_by_user_id, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (store_id) DO UPDATE SET
				is_enabled = EXCLUDED.is_enabled,
				webhook_secret_ciphertext = EXCLUDED.webhook_secret_ciphertext,
				webhook_secret_masked = EXCLUDED.webhook_secret_masked,
				updated_by_user_id = EXCLUDED.updated_by_user_id,
				updated_at = EXCLUDED.updated_at
			RETURNING store_id, is_enabled, webhook_secret_masked, updated_at
		`, storeID, in.IsEnabled, ciphertext, masked, userID, now); err != nil {
			return err
		}
		return s.writeGovernanceAuditTx(ctx, tx, storeID, &userID, "tenant_owner", "KLIKIT_WEBHOOK_UPDATED",
			"Konfigurasi webhook agregator Klikit diperbarui",
			map[string]any{"is_enabled": out.IsEnabled, "webhook_secret_masked": out.WebhookSecretMasked})
	})
	if err != nil {
		return nil, err
	}
	out.WebhookURL = s.buildKlikitWebhookURL(actor.Staff.Store.Slug)
	return &out, nil
}

// ProcessKlikitWebhook verifies the HMAC-SHA256 signature for the target store, persists the event idempotently,
// and emits a realtime outbox notification for POS/KDS tablets.
func (s *GovernanceService) ProcessKlikitWebhook(
	ctx context.Context,
	storeSlug string,
	signatureHeader string,
	rawBody []byte,
) (*KlikitWebhookResult, error) {
	if s == nil || s.box == nil {
		return nil, ErrBYOKEncryptionUnavailable
	}
	storeID, isActive, err := s.authRepo.ResolveStoreForLogin(ctx, s.db, strings.ToLower(strings.TrimSpace(storeSlug)))
	if err != nil {
		if errors.Is(err, postgres.ErrStoreNotFound) {
			return nil, ErrGovernanceNotFound
		}
		return nil, err
	}
	if !isActive {
		return nil, ErrGovernanceNotFound
	}

	var res KlikitWebhookResult
	err = database.WithTenantTx(ctx, s.db, storeID, func(tx *sqlx.Tx) error {
		var secretCipher []byte
		if qErr := tx.GetContext(ctx, &secretCipher, `
			SELECT webhook_secret_ciphertext
			FROM store_klikit_credentials
			WHERE store_id = $1 AND is_enabled = true
		`, storeID); qErr != nil {
			if errors.Is(qErr, sql.ErrNoRows) {
				return ErrGovernanceNotFound
			}
			return qErr
		}
		plainSecret, decErr := s.box.Open(secretCipher, klikitWebhookSecretAAD(storeID))
		if decErr != nil {
			return fmt.Errorf("failed to decrypt store klikit secret: %w", decErr)
		}
		if !VerifyKlikitHMAC(plainSecret, rawBody, signatureHeader) {
			return ErrInvalidKlikitSignature
		}
		eventType, externalOrderID, providerID, parseErr := extractKlikitEnvelope(rawBody)
		if parseErr != nil {
			return &ValidationError{Fields: map[string]string{"payload": parseErr.Error()}}
		}

		execRes, insErr := tx.ExecContext(ctx, `
			INSERT INTO klikit_webhook_inbox (id, store_id, event_type, external_order_id, provider_id, payload)
			VALUES ($1, $2, $3, $4, $5, $6::jsonb)
			ON CONFLICT (store_id, external_order_id, event_type) DO NOTHING
		`, uuid.New(), storeID, eventType, externalOrderID, providerID, string(rawBody))
		if insErr != nil {
			return insErr
		}
		affected, _ := execRes.RowsAffected()
		res = KlikitWebhookResult{
			Duplicate:       affected == 0,
			EventType:       eventType,
			ExternalOrderID: externalOrderID,
			ProviderID:      providerID,
		}
		if affected > 0 {
			evPayload, _ := json.Marshal(map[string]any{
				"event_type":        eventType,
				"external_order_id": externalOrderID,
				"provider_id":       providerID,
			})
			if _, outErr := tx.ExecContext(ctx, `
				INSERT INTO outbox_events (id, store_id, aggregate_type, aggregate_id, event_type, payload)
				VALUES ($1, $2, 'omnichannel', $3, 'omnichannel.klikit_event', $4::jsonb)
			`, uuid.New(), storeID, uuid.NewSHA1(uuid.NameSpaceOID, []byte(storeID.String()+":"+externalOrderID)), string(evPayload)); outErr != nil {
				return fmt.Errorf("failed to enqueue klikit outbox event: %w", outErr)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &res, nil
}
