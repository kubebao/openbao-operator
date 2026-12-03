package auth

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestJWKMinimumKeySize(t *testing.T) {
	for _, bits := range []int{1024, 2048, 4096} {
		t.Run(strconv.Itoa(bits), func(t *testing.T) {
			key, err := rsa.GenerateKey(rand.Reader, bits)
			require.NoError(t, err)
			raw := jwkKey{Kty: "RSA", N: base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
				E: base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes())}
			template := &x509.Certificate{SerialNumber: big.NewInt(1),
				NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
			der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
			require.NoError(t, err)
			for _, input := range []jwkKey{raw, {Kty: "RSA", X5c: []string{base64.StdEncoding.EncodeToString(der)}}} {
				_, err := pemPublicKeyFromJWK(input)
				if bits == 1024 {
					require.ErrorContains(t, err, "at least 2048 bits")
				} else {
					require.NoError(t, err)
				}
			}
		})
	}
}

func TestJWKConversionPreservesLargeRSAPublicKey(t *testing.T) {
	// Kubernetes JWKS conversion does not use go-jose's 4096-bit JWK limit.
	// Only public-key conversion is under test; no private key is needed.
	key := &rsa.PublicKey{N: new(big.Int).SetBit(big.NewInt(1), 8191, 1), E: 65537}
	raw := jwkKey{Kty: "RSA", N: base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
		E: base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes())}
	encoded, err := pemPublicKeyFromJWK(raw)
	require.NoError(t, err)
	block, rest := pem.Decode([]byte(encoded))
	require.NotNil(t, block)
	require.Empty(t, rest)
	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	require.NoError(t, err)
	require.Equal(t, key, parsed)
}

func TestMixedJWKSKeyPolicy(t *testing.T) {
	rawRSA := jwkKey{Kty: "RSA", N: validRSAN, E: validRSAE}
	rawEC := jwkKey{Kty: "EC", Crv: "P-256", X: validECX, Y: validECY}
	rsaPEM, err := pemPublicKeyFromJWK(rawRSA)
	require.NoError(t, err)
	ecPEM, err := pemPublicKeyFromJWK(rawEC)
	require.NoError(t, err)
	unknown := jwkKey{Kty: "AKP", X5c: []string{"unused-certificate"}}

	for _, tt := range []struct {
		name string
		keys []jwkKey
		want []string
		err  string
	}{
		{
			name: "supported keys alongside unknown keys",
			keys: []jwkKey{unknown, rawRSA, {Kty: "OKP", Crv: "Ed25519"}, rawEC, rawRSA},
			want: []string{rsaPEM, ecPEM},
		},
		{
			name: "no supported keys",
			keys: []jwkKey{unknown, {Kty: "OKP", Crv: "Ed25519"}},
			err:  "no supported public keys",
		},
		{
			name: "missing key type",
			keys: []jwkKey{rawRSA, {}},
			err:  "missing required kty",
		},
		{
			name: "weak supported key",
			keys: []jwkKey{unknown, rawRSA, {Kty: "RSA", N: "AQ", E: validRSAE}},
			err:  "at least 2048 bits",
		},
		{
			name: "malformed supported certificate",
			keys: []jwkKey{rawRSA, {Kty: "OKP", X5c: []string{"invalid-base64"}}},
			err:  "failed to decode jwk x5c certificate",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			keys, err := pemPublicKeysFromJWKS(jwksDocument{Keys: tt.keys})
			if tt.err != "" {
				require.ErrorContains(t, err, tt.err)
				require.Empty(t, keys)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, keys)
		})
	}
}

func TestMixedJWKSPreservesCertificateBackedEd25519(t *testing.T) {
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, publicKey, privateKey)
	require.NoError(t, err)
	keys, err := pemPublicKeysFromJWKS(jwksDocument{Keys: []jwkKey{
		{Kty: "AKP"},
		{Kty: "OKP", Crv: "Ed25519", X5c: []string{base64.StdEncoding.EncodeToString(der)}},
	}})
	require.NoError(t, err)
	require.Len(t, keys, 1)
	block, _ := pem.Decode([]byte(keys[0]))
	require.NotNil(t, block)
	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	require.NoError(t, err)
	require.Equal(t, publicKey, parsed)
}
