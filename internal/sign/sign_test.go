package sign

import "testing"

func TestSignature(t *testing.T) {
	secret := []byte("0123456789abcdef")
	payload := "us\nhttps://example.com/a.m3u8"

	sig := Signature(secret, payload)
	if sig == "" {
		t.Fatal("empty signature")
	}
	if sig != Signature(secret, payload) {
		t.Fatal("signature is not deterministic")
	}
	if !Verify(secret, payload, sig) {
		t.Fatal("valid signature did not verify")
	}
	if Verify(secret, payload+"x", sig) {
		t.Fatal("signature verified for different payload")
	}
	if Verify([]byte("another-secret!!"), payload, sig) {
		t.Fatal("signature verified with a different secret")
	}
}
