package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPublishedSealFiles(t *testing.T) {
	paths, err := PublishedSealFiles(`
listener "tcp" { tls_client_key = "ignore" }
seal "transit" {
 token = "ignore"
 tls_ca_cert = "ca.pem"
 tls_client_cert = "client.pem"
 tls_client_key = "client.key"
}
seal "gcpckms" { credentials = "alternate.json" }
seal "kmip" {
 client_cert = "kmip.pem"
 client_key = "kmip.key"
 ca_cert = "kmip-ca.pem"
}
seal "static" { current_key = "ignore" }
seal "custom" {
 ca_file = "/etc/bao/seal-creds/ca.crt"
 special_file = "/etc/bao/seal-creds/special"
 endpoint = "https://kms-broker.example.com:8443"
 other_directory = "/etc/bao/seal-creds-elsewhere/file"
}
plugin "kms" "custom" { command = "custom" }
plugin "auth" "other" {}
seal "other" { ignored = "/etc/bao/seal-creds/unused" }
`, "ignored.json")
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"ca.pem", "client.pem", "client.key", "alternate.json", "kmip.pem", "kmip.key", "kmip-ca.pem",
		"/etc/bao/seal-creds/ca.crt", "/etc/bao/seal-creds/special"}, paths)
	for _, input := range []string{`seal "transit" { tls_client_cert = private_value }`, `seal "gcpckms" { credentials = "private_value"`} {
		paths, err := PublishedSealFiles(input, "")
		require.Error(t, err)
		require.NotContains(t, err.Error(), "private_value")
		require.Empty(t, paths)
	}
}
