package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/domain"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/database"
)

// ErrNoStoreGateway means the store has no Midtrans key and may not use the platform account.
var ErrNoStoreGateway = errors.New("store has no Midtrans credentials")

// chooseGateway returns the Midtrans account that owns a store's transactions (ADR-009).
func chooseGateway(tenant, platform GatewayClient, tenantRequired bool) (GatewayClient, error) {
	if client := normalizeGatewayClient(tenant); client != nil {
		return client, nil
	}
	if client := normalizeGatewayClient(platform); client != nil && !tenantRequired {
		return client, nil
	}
	return nil, ErrNoStoreGateway
}

func resolveStoreGateway(ctx context.Context, db *sqlx.DB, storeID uuid.UUID, resolver StoreGatewayResolver,
	platform GatewayClient, tenantRequired bool) (GatewayClient, error) {
	var tenant GatewayClient
	if resolver != nil {
		err := database.WithTenantTx(ctx, db, storeID, func(tx *sqlx.Tx) error {
			var resolveErr error
			tenant, resolveErr = resolver(ctx, tx, storeID)
			return resolveErr
		})
		if err != nil {
			return nil, err
		}
	}
	return chooseGateway(tenant, platform, tenantRequired)
}

// SetGatewayResolver sends refunds through each store's own Midtrans account.
func (s *OperationalService) SetGatewayResolver(resolver StoreGatewayResolver) {
	s.gatewayResolver = resolver
}

type identifiedGateway interface {
	MerchantIdentity() (string, string, string)
}

// gatewayForPayment resolves only credentials that agree with the immutable payment snapshot.
func gatewayForPayment(ctx context.Context, db *sqlx.DB, storeID uuid.UUID, resolver StoreGatewayResolver, fallback GatewayClient, payment domain.Payment) (GatewayClient, error) {
	var gateway GatewayClient
	switch payment.GatewayCredentialKind {
	case "default":
		gateway = normalizeGatewayClient(fallback)
	case "byok":
		var err error
		gateway, err = resolveStoreGateway(ctx, db, storeID, resolver, nil, true)
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("%w: payment has no verified gateway identity", ErrPaymentReconciliation)
	}
	client, ok := gateway.(identifiedGateway)
	if !ok {
		return nil, ErrNoStoreGateway
	}
	kind, merchant, environment := client.MerchantIdentity()
	if kind != payment.GatewayCredentialKind || merchant != payment.GatewayMerchantID || environment != payment.GatewayEnvironment {
		return nil, fmt.Errorf("%w: original payment gateway is unavailable", ErrPaymentReconciliation)
	}
	return gateway, nil
}
