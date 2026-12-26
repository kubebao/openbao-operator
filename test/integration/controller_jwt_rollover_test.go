//go:build integration

package integration

import (
	"crypto"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"

	"github.com/kubebao/openbao-operator/hack/tools/openbao_component/openbaotest"
	adapterauth "github.com/kubebao/openbao-operator/internal/adapter/auth"
	adapteropenbao "github.com/kubebao/openbao-operator/internal/adapter/openbao"
	portauth "github.com/kubebao/openbao-operator/internal/port/auth"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

func TestControllerJWT_OpenBaoStaticSigningKeyRollover(t *testing.T) {
	image := os.Getenv("OPENBAO_JWT_TEST_IMAGE")
	if image == "" {
		t.Skip("run make test-controller-jwt-openbao to enable the signing key rollover test")
	}

	var published atomic.Value
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(published.Load().([]byte))
	}))
	defer issuer.Close()

	target := jwtTarget(t, "key-rollover")
	audience, err := portauth.ControllerJWTAudience(target, "")
	require.NoError(t, err)
	subject := "system:serviceaccount:" + target.Namespace + ":controller"
	now := time.Now()
	claims := map[string]any{
		"iss": issuer.URL, "sub": subject, "aud": []string{audience},
		"iat": now.Add(-time.Minute).Unix(), "nbf": now.Add(-time.Minute).Unix(), "exp": now.Add(time.Hour).Unix(),
	}
	oldKey, oldToken := rolloverTestToken(t, "old", claims)
	newKey, newToken := rolloverTestToken(t, "new", claims)
	pqKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	require.NoError(t, err)
	nextAlgorithm := map[string]string{
		"kty": "AKP", "kid": "ml-dsa", "alg": "ML-DSA-65",
		"pub": base64.RawURLEncoding.EncodeToString(pqKey.PublicKey().Bytes()),
	}

	root := uuid.NewString()
	address := openbaotest.StartDev(t, image, root)
	writeJWTTestAPI(t, address, root, "sys/auth/jwt-operator", map[string]any{"type": "jwt"})
	writeJWTTestAPI(t, address, root, "sys/policies/acl/jwt-test", map[string]any{
		"policy": `path "sys/policies/acl/jwt-test" { capabilities = ["read"] }`,
	})
	writeJWTTestAPI(t, address, root, "auth/jwt-operator/role/openbao-operator", map[string]any{
		"role_type": "jwt", "user_claim": "sub", "bound_audiences": []string{audience},
		"bound_subject": subject, "token_policies": []string{"jwt-test"}, "token_no_default_policy": true,
	})

	for _, step := range []struct {
		name                 string
		keys                 []map[string]string
		wantOld, wantNew     bool
		wantVerificationKeys int
	}{
		{name: "before rollover", keys: []map[string]string{oldKey}, wantOld: true, wantVerificationKeys: 1},
		{name: "overlap", keys: []map[string]string{oldKey, nextAlgorithm, newKey},
			wantOld: true, wantNew: true, wantVerificationKeys: 2},
		{name: "after retirement", keys: []map[string]string{nextAlgorithm, newKey},
			wantNew: true, wantVerificationKeys: 1},
	} {
		t.Run(step.name, func(t *testing.T) {
			data, err := json.Marshal(map[string]any{"keys": step.keys})
			require.NoError(t, err)
			published.Store(data)
			keys, err := adapterauth.FetchJWKSKeys(t.Context(), &rest.Config{Host: issuer.URL}, issuer.URL, issuer.URL+"/jwks")
			require.NoError(t, err)
			require.Len(t, keys, step.wantVerificationKeys)
			writeJWTTestAPI(t, address, root, "auth/jwt-operator/config", map[string]any{
				"jwt_validation_pubkeys": keys, "bound_issuer": issuer.URL, "jwt_supported_algs": []string{"RS256"},
			})

			// Give each stage a fresh manager so previously issued OpenBao tokens cannot satisfy a login.
			manager := adapteropenbao.NewClientManager(portopenbao.ClientConfig{JWTAuthStrategy: portopenbao.JWTAuthStrategyStandard})
			defer manager.Close()
			factory := manager.FactoryFor(string(target.UID), nil)
			for _, login := range []struct {
				token string
				want  bool
			}{{oldToken, step.wantOld}, {newToken, step.wantNew}} {
				client, err := factory.NewWithJWT(t.Context(), address, portauth.RoleNameOperator, login.token)
				if login.want {
					require.NoError(t, err)
					_, err = client.ReadACLPolicy(t.Context(), "jwt-test")
					require.NoError(t, err)
				} else {
					require.Error(t, err)
					require.True(t, portopenbao.IsStatus(err, 400) || portopenbao.IsStatus(err, 403))
				}
			}
		})
	}
}

func rolloverTestToken(t *testing.T, id string, claims map[string]any) (map[string]string, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	header, err := json.Marshal(map[string]string{"alg": "RS256", "kid": id})
	require.NoError(t, err)
	payload, err := json.Marshal(claims)
	require.NoError(t, err)
	encode := base64.RawURLEncoding.EncodeToString
	message := encode(header) + "." + encode(payload)
	digest := sha256.Sum256([]byte(message))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	require.NoError(t, err)
	return map[string]string{
		"kty": "RSA", "kid": id, "alg": "RS256",
		"n": encode(key.N.Bytes()), "e": encode(big.NewInt(int64(key.E)).Bytes()),
	}, message + "." + encode(signature)
}
