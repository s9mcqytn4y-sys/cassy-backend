package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/midtrans/midtrans-go/coreapi"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/config"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/domain"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/midtrans"
)

type rotationGateway struct {
	GatewayClient
	charges, checks int
}

func (g *rotationGateway) ChargeCoreAPI(context.Context, midtrans.ChargeRequest) (*coreapi.ChargeResponse, error) {
	g.charges++
	return &coreapi.ChargeResponse{QRString: "fixture-qr"}, nil
}

func (g *rotationGateway) CheckTransaction(context.Context, string) (*coreapi.TransactionStatusResponse, error) {
	g.checks++
	return &coreapi.TransactionStatusResponse{StatusCode: "200"}, nil
}

func TestPlatformInvoiceRetainsOriginalCredentials(t *testing.T) {
	cfg := &config.Config{AppEnv: "test", CredentialEncryptionKey: strings.Repeat("fixture", 5),
		PlatformMidtransServerKey: "old-api", PlatformMidtransSignatureSecretKey: "old-signature"}
	original := NewGovernanceService(nil, cfg)
	inv := &domain.PlatformInvoice{ID: uuid.New(), StoreID: uuid.New()}
	snapshot, err := original.sealPlatformCredentials(inv)
	if err != nil {
		t.Fatal(err)
	}
	inv.GatewayCredentialsCiphertext = snapshot
	if bytes.Contains(snapshot, []byte(cfg.PlatformMidtransServerKey)) {
		t.Fatal("invoice contains plaintext credentials")
	}
	cfg.PlatformMidtransServerKey = "new-api"
	cfg.PlatformMidtransSignatureSecretKey = "new-signature"
	cfg.PlatformMidtransIsProduction = true
	oldGateway := &rotationGateway{}
	rotated := NewGovernanceService(nil, cfg, WithGovernanceGatewayBuilder(func(key string, production bool) GatewayClient {
		if key != "old-api" || production {
			t.Fatal("historical invoice routed to the new merchant or environment")
		}
		return oldGateway
	}))
	for i := 0; i < 2; i++ {
		gateway, err := rotated.platformGatewayForInvoice(inv)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := gateway.ChargeCoreAPI(context.Background(), midtrans.ChargeRequest{}); err != nil {
			t.Fatal(err)
		}
		if _, err := gateway.CheckTransaction(context.Background(), inv.ID.String()); err != nil {
			t.Fatal(err)
		}
	}
	if oldGateway.charges != 2 || oldGateway.checks != 2 {
		t.Fatal("retry and status lookup did not use the original gateway")
	}
	credentials, err := rotated.openPlatformCredentials(inv)
	if err != nil || credentials.SignatureSecretKey != "old-signature" {
		t.Fatal("historical callback signing secret was not retained")
	}
	raw, err := json.Marshal(inv)
	if err != nil || bytes.Contains(raw, []byte("gateway_credentials")) {
		t.Fatal("invoice API exposes its credential snapshot")
	}
	for _, bad := range []domain.PlatformInvoice{
		{ID: uuid.New(), StoreID: inv.StoreID, GatewayCredentialsCiphertext: snapshot},
		{ID: inv.ID, StoreID: uuid.New(), GatewayCredentialsCiphertext: snapshot},
		{ID: inv.ID, StoreID: inv.StoreID},
		{ID: inv.ID, StoreID: inv.StoreID, GatewayCredentialsCiphertext: []byte("corrupt")},
	} {
		if _, err := rotated.platformGatewayForInvoice(&bad); !errors.Is(err, ErrPaymentReconciliation) {
			t.Fatal("ambiguous or transplanted history must fail closed")
		}
	}
}
