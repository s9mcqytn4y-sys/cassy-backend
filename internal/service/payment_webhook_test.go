package service

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/domain"
)

func TestWebhookGatewayOwnership(t *testing.T) {
	verified := VerifiedByokWebhook{
		StoreID: uuid.New(), MerchantID: "merchant-a",
		Environment: "sandbox", RequiresSnapshot: true,
	}
	legacy := verified
	legacy.RequiresSnapshot = false
	snapshot := domain.Payment{
		GatewayCredentialKind: "byok", GatewayMerchantID: "merchant-a",
		GatewayEnvironment: "sandbox",
	}
	wrongMerchant := snapshot
	wrongMerchant.GatewayMerchantID = "merchant-b"
	wrongEnvironment := snapshot
	wrongEnvironment.GatewayEnvironment = "production"
	defaultSnapshot := snapshot
	defaultSnapshot.GatewayCredentialKind = "default"

	for _, tc := range []struct {
		name    string
		input   MidtransWebhookInput
		payment domain.Payment
		invalid bool
	}{
		{"verified snapshot", MidtransWebhookInput{VerifiedByok: verified}, snapshot, false},
		{"different merchant", MidtransWebhookInput{VerifiedByok: verified}, wrongMerchant, true},
		{"different environment", MidtransWebhookInput{VerifiedByok: verified}, wrongEnvironment, true},
		{"default payment", MidtransWebhookInput{VerifiedByok: verified}, defaultSnapshot, true},
		{"unknown legacy snapshot with explicit secret", MidtransWebhookInput{VerifiedByok: verified}, domain.Payment{}, true},
		{"legacy compatibility", MidtransWebhookInput{VerifiedByok: legacy}, domain.Payment{}, false},
		{"shared endpoint for BYOK", MidtransWebhookInput{SharedCallback: true}, snapshot, true},
		{"shared endpoint for default", MidtransWebhookInput{SharedCallback: true, VerifiedDefaultMerchantID: "merchant-a", VerifiedDefaultEnvironment: "sandbox"}, defaultSnapshot, false},
		{"shared endpoint for different default merchant", MidtransWebhookInput{SharedCallback: true, VerifiedDefaultMerchantID: "merchant-b", VerifiedDefaultEnvironment: "sandbox"}, defaultSnapshot, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateWebhookGateway(tc.input, &tc.payment)
			if tc.invalid && !errors.Is(err, ErrInvalidMidtransWebhook) || !tc.invalid && err != nil {
				t.Fatalf("unexpected ownership validation result: %v", err)
			}
		})
	}
}
