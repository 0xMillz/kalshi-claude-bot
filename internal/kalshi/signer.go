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
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	HeaderAccessKey       = "KALSHI-ACCESS-KEY"
	HeaderAccessTimestamp = "KALSHI-ACCESS-TIMESTAMP"
	HeaderAccessSignature = "KALSHI-ACCESS-SIGNATURE"
)

// Signer produces Kalshi request signatures for one API key.
type Signer struct {
	keyID string
	key   crypto.Signer
}

func NewSigner(keyID string, key crypto.Signer) (*Signer, error) {
	if keyID == "" {
		return nil, errors.New("kalshi: empty API key ID")
	}
	switch key.(type) {
	case *rsa.PrivateKey, ed25519.PrivateKey:
	default:
		return nil, fmt.Errorf("kalshi: unsupported private key type %T", key)
	}
	return &Signer{keyID: keyID, key: key}, nil
}

func LoadSigner(keyID, pemPath string) (*Signer, error) {
	data, err := os.ReadFile(pemPath)
	if err != nil {
		return nil, fmt.Errorf("kalshi: read private key: %w", err)
	}
	key, err := ParsePrivateKey(data)
	if err != nil {
		return nil, err
	}
	return NewSigner(keyID, key)
}

// ParsePrivateKey accepts PKCS#1 ("RSA PRIVATE KEY") and PKCS#8 ("PRIVATE
// KEY") PEM blocks. The PEM header does not identify the algorithm for
// PKCS#8, so the key type is taken from the parsed key.
func ParsePrivateKey(pemBytes []byte) (crypto.Signer, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("kalshi: private key is not PEM encoded")
	}
	if block.Type == "ENCRYPTED PRIVATE KEY" || block.Headers["Proc-Type"] != "" {
		return nil, errors.New("kalshi: encrypted private keys are not supported; decrypt the key first")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("kalshi: parse private key (tried PKCS#1 and PKCS#8): %w", err)
	}
	switch key := parsed.(type) {
	case *rsa.PrivateKey:
		return key, nil
	case ed25519.PrivateKey:
		return key, nil
	default:
		return nil, fmt.Errorf("kalshi: unsupported private key type %T", parsed)
	}
}

// signingPayload is timestamp_ms + UPPER(method) + path, where path is the
// full URL path from the API root (including /trade-api/v2) without the query.
func signingPayload(timestampMs int64, method, path string) []byte {
	path, _, _ = strings.Cut(path, "?")
	return []byte(strconv.FormatInt(timestampMs, 10) + strings.ToUpper(method) + path)
}

func (s *Signer) Sign(timestampMs int64, method, path string) (string, error) {
	msg := signingPayload(timestampMs, method, path)
	var (
		sig []byte
		err error
	)
	switch key := s.key.(type) {
	case *rsa.PrivateKey:
		digest := sha256.Sum256(msg)
		sig, err = rsa.SignPSS(rand.Reader, key, crypto.SHA256, digest[:], &rsa.PSSOptions{
			SaltLength: rsa.PSSSaltLengthEqualsHash,
			Hash:       crypto.SHA256,
		})
	case ed25519.PrivateKey:
		sig = ed25519.Sign(key, msg)
	}
	if err != nil {
		return "", fmt.Errorf("kalshi: sign request: %w", err)
	}
	return base64.StdEncoding.EncodeToString(sig), nil
}

// Apply sets the three auth headers. Kalshi rejects timestamps more than 30s
// from its clock, so this must be called immediately before each attempt.
func (s *Signer) Apply(req *http.Request, now time.Time) error {
	ts := now.UnixMilli()
	sig, err := s.Sign(ts, req.Method, req.URL.Path)
	if err != nil {
		return err
	}
	req.Header.Set(HeaderAccessKey, s.keyID)
	req.Header.Set(HeaderAccessTimestamp, strconv.FormatInt(ts, 10))
	req.Header.Set(HeaderAccessSignature, sig)
	return nil
}
