package kalshi

import (
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func newRSAKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func verifyPSS(t *testing.T, pub *rsa.PublicKey, message, signatureB64 string) {
	t.Helper()
	sig, err := base64.StdEncoding.DecodeString(signatureB64)
	if err != nil {
		t.Fatalf("signature is not base64: %v", err)
	}
	digest := sha256.Sum256([]byte(message))
	opts := &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash, Hash: crypto.SHA256}
	if err := rsa.VerifyPSS(pub, crypto.SHA256, digest[:], sig, opts); err != nil {
		t.Fatalf("signature does not verify over %q: %v", message, err)
	}
}

func TestSignRSAPSS(t *testing.T) {
	key := newRSAKey(t)
	signer, err := NewSigner("key-id", key)
	if err != nil {
		t.Fatal(err)
	}

	sig, err := signer.Sign(1703123456789, "get", "/trade-api/v2/portfolio/orders?limit=5")
	if err != nil {
		t.Fatal(err)
	}
	// The method is upper-cased and the query string is not signed.
	verifyPSS(t, &key.PublicKey, "1703123456789GET/trade-api/v2/portfolio/orders", sig)

	// PSS is randomised: two signatures over the same message differ but both verify.
	again, err := signer.Sign(1703123456789, "GET", "/trade-api/v2/portfolio/orders")
	if err != nil {
		t.Fatal(err)
	}
	if again == sig {
		t.Error("two PSS signatures were identical; salt is not being applied")
	}
	verifyPSS(t, &key.PublicKey, "1703123456789GET/trade-api/v2/portfolio/orders", again)
}

func TestSignRejectsTamperedMessage(t *testing.T) {
	key := newRSAKey(t)
	signer, _ := NewSigner("key-id", key)
	sig, err := signer.Sign(1000, "POST", "/trade-api/v2/portfolio/events/orders")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := base64.StdEncoding.DecodeString(sig)
	digest := sha256.Sum256([]byte("1001POST/trade-api/v2/portfolio/events/orders"))
	opts := &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash, Hash: crypto.SHA256}
	if rsa.VerifyPSS(&key.PublicKey, crypto.SHA256, digest[:], raw, opts) == nil {
		t.Error("signature verified against a different timestamp")
	}
}

func TestSignEd25519(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := NewSigner("key-id", priv)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := signer.Sign(42, "GET", "/trade-api/v2/portfolio/balance")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := base64.StdEncoding.DecodeString(sig)
	if !ed25519.Verify(pub, []byte("42GET/trade-api/v2/portfolio/balance"), raw) {
		t.Error("ed25519 signature does not verify")
	}
}

func TestParsePrivateKeyFormats(t *testing.T) {
	rsaKey := newRSAKey(t)
	pkcs8RSA, err := x509.MarshalPKCS8PrivateKey(rsaKey)
	if err != nil {
		t.Fatal(err)
	}
	_, edKey, _ := ed25519.GenerateKey(rand.Reader)
	pkcs8Ed, err := x509.MarshalPKCS8PrivateKey(edKey)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		block   *pem.Block
		wantRSA bool
	}{
		{"PKCS#1 RSA", &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(rsaKey)}, true},
		{"PKCS#8 RSA", &pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8RSA}, true},
		{"PKCS#8 Ed25519", &pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8Ed}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key, err := ParsePrivateKey(pem.EncodeToMemory(tc.block))
			if err != nil {
				t.Fatal(err)
			}
			if got, ok := key.(*rsa.PrivateKey); ok != tc.wantRSA {
				t.Fatalf("parsed key type %T", key)
			} else if ok && !got.Equal(rsaKey) {
				t.Error("parsed RSA key differs from the original")
			}
		})
	}
}

func TestParsePrivateKeyErrors(t *testing.T) {
	cases := map[string][]byte{
		"not PEM":   []byte("not a key"),
		"garbage":   pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("garbage")}),
		"encrypted": pem.EncodeToMemory(&pem.Block{Type: "ENCRYPTED PRIVATE KEY", Bytes: []byte("x")}),
	}
	for name, data := range cases {
		if _, err := ParsePrivateKey(data); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestLoadSignerAndApplyHeaders(t *testing.T) {
	key := newRSAKey(t)
	path := filepath.Join(t.TempDir(), "kalshi.key")
	data := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	signer, err := LoadSigner("my-key-id", path)
	if err != nil {
		t.Fatal(err)
	}

	req, _ := http.NewRequest(http.MethodGet, "https://example.test/trade-api/v2/markets?status=open", nil)
	now := time.UnixMilli(1703123456789)
	if err := signer.Apply(req, now); err != nil {
		t.Fatal(err)
	}
	if got := req.Header.Get(HeaderAccessKey); got != "my-key-id" {
		t.Errorf("%s = %q", HeaderAccessKey, got)
	}
	ts := req.Header.Get(HeaderAccessTimestamp)
	if ts != strconv.FormatInt(now.UnixMilli(), 10) {
		t.Errorf("%s = %q, want milliseconds", HeaderAccessTimestamp, ts)
	}
	verifyPSS(t, &key.PublicKey, ts+"GET/trade-api/v2/markets", req.Header.Get(HeaderAccessSignature))
}

func TestNewSignerValidation(t *testing.T) {
	if _, err := NewSigner("", newRSAKey(t)); err == nil {
		t.Error("expected an error for an empty key ID")
	}
}
