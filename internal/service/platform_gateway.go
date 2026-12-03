package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/domain"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/database"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/midtrans"
)

type platformCredentials struct {
	ServerKey          string
	SignatureSecretKey string
	IsProduction       bool
}

func platformInvoiceAAD(storeID, invoiceID uuid.UUID) string {
	return fmt.Sprintf("store:%s:platform_invoice:%s:gateway", storeID, invoiceID)
}

func (s *GovernanceService) sealPlatformCredentials(inv *domain.PlatformInvoice) ([]byte, error) {
	if s.box == nil || s.platformCredentials.ServerKey == "" {
		return nil, ErrBYOKEncryptionUnavailable
	}
	raw, err := json.Marshal(s.platformCredentials)
	if err != nil {
		return nil, err
	}
	return s.box.Seal(string(raw), platformInvoiceAAD(inv.StoreID, inv.ID))
}

func (s *GovernanceService) openPlatformCredentials(inv *domain.PlatformInvoice) (platformCredentials, error) {
	var credentials platformCredentials
	if s.box == nil || len(inv.GatewayCredentialsCiphertext) == 0 {
		return credentials, ErrPaymentReconciliation
	}
	raw, err := s.box.Open(inv.GatewayCredentialsCiphertext, platformInvoiceAAD(inv.StoreID, inv.ID))
	if err != nil {
		return credentials, ErrPaymentReconciliation
	}
	if err := json.Unmarshal([]byte(raw), &credentials); err != nil || credentials.ServerKey == "" {
		return platformCredentials{}, ErrPaymentReconciliation
	}
	return credentials, nil
}

func (s *GovernanceService) platformGatewayForInvoice(inv *domain.PlatformInvoice) (GatewayClient, error) {
	credentials, err := s.openPlatformCredentials(inv)
	if err != nil {
		return nil, err
	}
	gateway := normalizeGatewayClient(s.gatewayBuilder(credentials.ServerKey, credentials.IsProduction))
	if gateway == nil {
		return nil, ErrNoStoreGateway
	}
	if client, ok := gateway.(*midtrans.Client); ok && strings.HasPrefix(strings.ToLower(s.appPublicURL), "https://") {
		gateway = client.WithDefaultNotificationURL(s.appPublicURL + "/api/v1/payments/midtrans/webhook")
	}
	return gateway, nil
}

// VerifyPlatformWebhookSignature classifies an invoice through the narrow resolver, then verifies
// its original signing secret inside its tenant boundary. Missing history never falls back to today's key.
func (s *GovernanceService) VerifyPlatformWebhookSignature(ctx context.Context, input MidtransWebhookInput, signature string) (bool, bool, error) {
	if s == nil || s.db == nil {
		return false, false, ErrGovernanceNotFound
	}
	var inv domain.PlatformInvoice
	err := s.db.GetContext(ctx, &inv, `SELECT invoice_id AS id, store_id
		FROM resolve_platform_invoice_webhook_context($1)`, strings.TrimSpace(input.OrderID))
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	err = database.WithTenantTx(ctx, s.db, inv.StoreID, func(tx *sqlx.Tx) error {
		return tx.GetContext(ctx, &inv.GatewayCredentialsCiphertext, `SELECT gateway_credentials_ciphertext
			FROM platform_invoices WHERE store_id = $1 AND id = $2`, inv.StoreID, inv.ID)
	})
	if err != nil {
		return true, false, err
	}
	credentials, err := s.openPlatformCredentials(&inv)
	if err != nil {
		return true, false, err
	}
	valid := midtrans.NewClientWithKey(credentials.ServerKey, credentials.IsProduction).
		WithSignatureSecretKey(credentials.SignatureSecretKey).
		VerifySignature(input.OrderID, input.StatusCode, input.GrossAmount, signature)
	return true, valid, nil
}
