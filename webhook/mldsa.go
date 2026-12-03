package webhook

import (
	"crypto/mldsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lestrrat-go/jwx/v4/jwk"
)

// signatureVersionMLDSA identifies provino's ML-DSA extension to Standard Webhooks
const signatureVersionMLDSA = "v1m"

// SignMLDSA returns the `v1m` signature of a message using pure ML-DSA with an empty context
func SignMLDSA(key *mldsa.PrivateKey, id string, timestamp time.Time, body []byte) (string, error) {
	if key == nil {
		return "", errors.New("the ML-DSA private key is nil")
	}

	signature, err := key.Sign(nil, signedContent(id, timestamp, body), nil)
	if err != nil {
		return "", fmt.Errorf("failed to sign with ML-DSA: %w", err)
	}

	return signatureVersionMLDSA + "," + base64.StdEncoding.EncodeToString(signature), nil
}

// ParseMLDSAPublicKey parses a PEM-encoded PKIX public key or an RFC 9964 public JWK
func ParseMLDSAPublicKey(value string) (*mldsa.PublicKey, error) {
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, "{") {
		key, err := jwk.ParseKey([]byte(value))
		if err != nil {
			return nil, fmt.Errorf("failed to parse the JWK: %w", err)
		}

		return exportMLDSAPublicKey(key)
	}

	block, _ := pem.Decode([]byte(value))
	if block == nil || block.Type != "PUBLIC KEY" {
		return nil, errors.New("expected a PEM-encoded public key or an ML-DSA public JWK")
	}

	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("failed to parse the PKIX public key: %w", err)
	}

	key, ok := parsed.(*mldsa.PublicKey)
	if !ok {
		return nil, errors.New("the PEM block does not hold an ML-DSA public key")
	}

	return key, nil
}

// ParseMLDSAPrivateKey parses a PEM-encoded seed-only PKCS #8 private key or an RFC 9964 private JWK
func ParseMLDSAPrivateKey(value string) (*mldsa.PrivateKey, error) {
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, "{") {
		key, err := jwk.ParseKey([]byte(value))
		if err != nil {
			return nil, fmt.Errorf("failed to parse the JWK: %w", err)
		}

		// Export checks that the JWK's public key matches the key derived from its private seed
		private, err := jwk.Export[*mldsa.PrivateKey](key)
		if err != nil {
			return nil, fmt.Errorf("the JWK does not hold a valid ML-DSA private key: %w", err)
		}

		return private, nil
	}

	block, _ := pem.Decode([]byte(value))
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, errors.New("expected a PEM-encoded private key or an ML-DSA private JWK")
	}

	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("failed to parse the PKCS #8 private key: %w", err)
	}

	key, ok := parsed.(*mldsa.PrivateKey)
	if !ok {
		return nil, errors.New("the PEM block does not hold an ML-DSA private key")
	}

	return key, nil
}

// Refuse private JWKs where only public key material is expected
func exportMLDSAPublicKey(key jwk.Key) (*mldsa.PublicKey, error) {
	_, private := key.(jwk.AKPPrivateKey)
	if private {
		return nil, errors.New("the JWK holds a private key, where a public key is expected")
	}

	public, err := jwk.Export[*mldsa.PublicKey](key)
	if err != nil {
		return nil, fmt.Errorf("the JWK does not hold a valid ML-DSA public key: %w", err)
	}

	return public, nil
}

// NewMLDSAJWK describes an ML-DSA public key as an RFC 9964 JWK
func NewMLDSAJWK(kid string, key *mldsa.PublicKey) JWK {
	return JWK{
		Kty: "AKP",
		Kid: kid,
		Use: "sig",
		Alg: key.Parameters().String(),
		Pub: base64.RawURLEncoding.EncodeToString(key.Bytes()),
	}
}
