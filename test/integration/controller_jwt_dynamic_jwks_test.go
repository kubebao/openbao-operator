//go:build integration

package integration

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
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

func TestControllerJWT_OpenBaoDynamicJWKSRolloverAndRollback(t *testing.T) {
	image := os.Getenv("OPENBAO_JWT_TEST_IMAGE")
	if image == "" {
		t.Skip("run make test-controller-jwt-openbao to enable the dynamic JWKS test")
	}

	const issuer = "https://issuer.example"
	target := jwtTarget(t, "dynamic-jwks")
	audience, err := portauth.ControllerJWTAudience(target, "")
	require.NoError(t, err)
	subject := "system:serviceaccount:" + target.Namespace + ":controller"
	now := time.Now()
	claims := map[string]any{
		"iss": issuer, "sub": subject, "aud": []string{audience},
		"iat": now.Add(-time.Minute).Unix(), "nbf": now.Add(-time.Minute).Unix(), "exp": now.Add(time.Hour).Unix(),
	}
	oldKey, oldToken := rolloverTestToken(t, "old", claims)
	newKey, newToken := rolloverTestToken(t, "new", claims)
	nextKey, nextToken := rolloverTestToken(t, "next", claims)

	var published atomic.Value
	publish := func(keys ...map[string]string) {
		t.Helper()
		data, err := json.Marshal(map[string]any{"keys": keys})
		require.NoError(t, err)
		published.Store(data)
	}
	publish(oldKey)
	jwks, localJWKS, ca, dockerOptions := startDynamicJWKSTestEndpoint(t, &published)
	readStaticKeys := func(want int) []string {
		t.Helper()
		keys, err := adapterauth.FetchJWKSKeys(t.Context(), &rest.Config{
			Host: localJWKS, TLSClientConfig: rest.TLSClientConfig{CAData: ca},
		}, localJWKS, localJWKS)
		require.NoError(t, err)
		require.Len(t, keys, want)
		return keys
	}

	root := uuid.NewString()
	address := openbaotest.StartDev(t, image, root, dockerOptions...)
	const liveConfig = "auth/jwt-operator/config"
	writeJWTTestAPI(t, address, root, "sys/auth/jwt-operator", map[string]any{"type": "jwt"})
	writeJWTTestAPI(t, address, root, "sys/policies/acl/jwt-test", map[string]any{
		"policy": "path \"sys/policies/acl/jwt-test\" { capabilities = [\"read\"] }",
	})
	role := map[string]any{
		"role_type": "jwt", "user_claim": "sub", "bound_audiences": []string{audience},
		"bound_subject": subject, "token_no_default_policy": true,
	}
	writeJWTTestAPI(t, address, root, "sys/auth/jwt-jwks-canary", map[string]any{"type": "jwt"})
	writeJWTTestAPI(t, address, root, "auth/jwt-jwks-canary/role/canary", role)
	role["token_policies"] = []string{"jwt-test"}
	writeJWTTestAPI(t, address, root, "auth/jwt-operator/role/openbao-operator", role)

	staticConfig := func(keys []string) map[string]any {
		return map[string]any{
			"bound_issuer": issuer, "jwt_supported_algs": []string{"RS256"}, "jwt_validation_pubkeys": keys,
		}
	}
	dynamicConfig := map[string]any{
		"bound_issuer": issuer, "jwt_supported_algs": []string{"RS256"}, "jwks_url": jwks,
		"jwks_ca_pem": string(ca), "skip_jwks_validation": false,
	}
	checkLiveLogin := func(token string, want bool) {
		t.Helper()
		// Avoid satisfying a check with an OpenBao token cached before the switch.
		manager := adapteropenbao.NewClientManager(portopenbao.ClientConfig{
			JWTAuthStrategy: portopenbao.JWTAuthStrategyStandard,
		})
		defer manager.Close()
		factory := manager.FactoryFor(string(target.UID), nil)
		client, err := factory.NewWithJWT(t.Context(), address, portauth.RoleNameOperator, token)
		if !want {
			require.Error(t, err)
			require.True(t, portopenbao.IsStatus(err, 400) || portopenbao.IsStatus(err, 403), "unexpected login error: %v", err)
			return
		}
		require.NoError(t, err)
		_, err = client.ReadACLPolicy(t.Context(), "jwt-test")
		require.NoError(t, err)
	}

	writeJWTTestAPI(t, address, root, liveConfig, staticConfig(readStaticKeys(1)))
	writeJWTTestAPI(t, address, root, "auth/jwt-jwks-canary/config", dynamicConfig)
	status, body := postJWTTestAPI(t, address, "", "auth/jwt-jwks-canary/login", map[string]any{
		"role": "canary", "jwt": oldToken,
	})
	require.Equal(t, http.StatusOK, status, "canary login")
	var result struct {
		Auth struct {
			ClientToken string `json:"client_token"`
		} `json:"auth"`
	}
	require.NoError(t, json.Unmarshal(body, &result))
	require.NotEmpty(t, result.Auth.ClientToken, "canary login did not issue an OpenBao token")
	checkLiveLogin(oldToken, true)

	writeJWTTestAPI(t, address, root, liveConfig, dynamicConfig)
	checkLiveLogin(oldToken, true)
	publish(oldKey, newKey)
	checkLiveLogin(newToken, true) // OpenBao must learn this key without a config write.
	checkLiveLogin(oldToken, true)

	// Reapply the approved config after retirement to refresh the verifier.
	publish(newKey)
	writeJWTTestAPI(t, address, root, liveConfig, dynamicConfig)
	checkLiveLogin(newToken, true)
	checkLiveLogin(oldToken, false)

	// The next prepublished key is not yet in the live verifier's cache.
	publish(newKey, nextKey)
	rollback := staticConfig(readStaticKeys(2))
	published.Store([]byte(nil))
	checkLiveLogin(nextToken, false)

	writeJWTTestAPI(t, address, root, liveConfig, rollback)
	checkLiveLogin(nextToken, true)
	checkLiveLogin(newToken, true)
	checkLiveLogin(oldToken, false)
}

func startDynamicJWKSTestEndpoint(
	t *testing.T, published *atomic.Value,
) (jwks, localJWKS string, ca []byte, dockerOptions []string) {
	t.Helper()
	const host = "host.docker.internal"
	if runtime.GOOS == "linux" {
		dockerOptions = []string{"--add-host", host + ":host-gateway"}
	}

	private, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	cert := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "JWKS test endpoint"},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(time.Hour),
		DNSNames:              []string{host},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &private.PublicKey, private)
	require.NoError(t, err)
	ca = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})

	// The disposable OpenBao container must reach the HTTPS endpoint on the
	// host. The server exposes only the public keys generated by this test.
	var config net.ListenConfig
	listener, err := config.Listen(t.Context(), "tcp4", "0.0.0.0:0")
	require.NoError(t, err)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /jwks", func(w http.ResponseWriter, _ *http.Request) {
		data := published.Load().([]byte)
		if len(data) == 0 {
			http.Error(w, "JWKS unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
	})
	server := &httptest.Server{
		Listener: listener,
		Config:   &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second},
		TLS: &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: private}},
		},
	}
	server.StartTLS()
	t.Cleanup(server.Close)

	_, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)
	jwks = "https://" + net.JoinHostPort(host, port) + "/jwks"
	localJWKS = "https://" + net.JoinHostPort("127.0.0.1", port) + "/jwks"
	return jwks, localJWKS, ca, dockerOptions
}
