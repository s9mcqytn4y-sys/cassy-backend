package service

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

func TestVerifyKlikitHMAC_ValidAndTampered(t *testing.T) {
	secret := "klikit-demo-webhook-secret-2026"
	body := []byte(`{"event":"klikit.order.created.v2","data":{"order_id":"GF-9912","provider_id":"gofood"}}`)

	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	sig := hex.EncodeToString(mac.Sum(nil))

	if !VerifyKlikitHMAC(secret, body, sig) {
		t.Fatalf("expected raw hex HMAC signature to verify")
	}
	if !VerifyKlikitHMAC(secret, body, "sha256="+sig) {
		t.Fatalf("expected sha256= prefixed HMAC signature to verify")
	}
	if VerifyKlikitHMAC(secret, append(body, ' '), sig) {
		t.Fatalf("expected tampered body to fail HMAC verification")
	}
	if VerifyKlikitHMAC("wrong-secret-value-1234", body, sig) {
		t.Fatalf("expected wrong secret to fail HMAC verification")
	}
}

func TestExtractKlikitEnvelope_ParsesNestedAndFlatPayloads(t *testing.T) {
	nested := []byte(`{"event":"klikit.order.created.v2","data":{"order_id":"GRAB-8821","provider_id":"GrabFood"}}`)
	ev, orderID, provider, err := extractKlikitEnvelope(nested)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ev != "klikit.order.created.v2" || orderID != "GRAB-8821" || provider != "grabfood" {
		t.Fatalf("unexpected parsed envelope: ev=%q orderID=%q provider=%q", ev, orderID, provider)
	}

	flat := []byte(`{"event_type":"klikit.order.status.updated","order_id":"SHP-4410","channel":"shopeefood"}`)
	ev2, orderID2, provider2, err := extractKlikitEnvelope(flat)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ev2 != "klikit.order.status.updated" || orderID2 != "SHP-4410" || provider2 != "shopeefood" {
		t.Fatalf("unexpected flat envelope: ev=%q orderID=%q provider=%q", ev2, orderID2, provider2)
	}
}
