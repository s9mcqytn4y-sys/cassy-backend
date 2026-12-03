package service

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/domain"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/midtrans"
)

func TestGatewayForPaymentDefaultSnapshot(t *testing.T) {
	current := midtrans.NewClientWithKey("fixture-api-key", false).WithMerchantIdentity("default", "fixture-merchant")
	payment := domain.Payment{GatewayCredentialKind: "default", GatewayMerchantID: "fixture-merchant", GatewayEnvironment: "sandbox"}
	chosen, err := gatewayForPayment(context.Background(), nil, uuid.New(), nil, current, payment)
	if err != nil || chosen != current {
		t.Fatalf("original default gateway was not selected: %v", err)
	}
	for _, snapshot := range []domain.Payment{
		{},
		{GatewayCredentialKind: "default", GatewayMerchantID: "previous-merchant", GatewayEnvironment: "sandbox"},
		{GatewayCredentialKind: "default", GatewayMerchantID: "fixture-merchant", GatewayEnvironment: "production"},
	} {
		chosen, err := gatewayForPayment(context.Background(), nil, uuid.New(), nil, current, snapshot)
		if chosen != nil || !errors.Is(err, ErrPaymentReconciliation) {
			t.Fatalf("expected unmatched history to require reconciliation: %v", err)
		}
	}
}

type namedGateway struct {
	GatewayClient
	name string
}

func TestChooseGateway(t *testing.T) {
	tenant, platform := &namedGateway{name: "tenant"}, &namedGateway{name: "platform"}
	tests := []struct {
		name     string
		tenant   GatewayClient
		platform GatewayClient
		required bool
		want     GatewayClient
		wantErr  bool
	}{
		{name: "tenant key wins", tenant: tenant, platform: platform, want: tenant},
		{name: "tenant key wins when required", tenant: tenant, platform: platform, required: true, want: tenant},
		{name: "demo falls back to platform", platform: platform, want: platform},
		{name: "production refuses platform", platform: platform, required: true, wantErr: true},
		{name: "typed nil tenant is no tenant", tenant: (*namedGateway)(nil), platform: platform, required: true, wantErr: true},
		{name: "nothing configured", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := chooseGateway(tt.tenant, tt.platform, tt.required)
			if tt.wantErr {
				if !errors.Is(err, ErrNoStoreGateway) {
					t.Fatalf("err = %v, want ErrNoStoreGateway", err)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("got %v, err %v", got, err)
			}
		})
	}
}
