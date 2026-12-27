package storageenv

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAzureIdentity(t *testing.T) {
	const (
		key        = "c3ludGhldGlj"
		connection = "AccountName=reader;AccountKey=" + key
		endpoint   = "https://reader.blob.core.windows.net"
		custom     = "BlobEndpoint=https://objects.example.test:8443/path;"
		sas        = "SharedAccessSignature=sv=2024-01-01&sig=synthetic"
	)
	for _, tc := range []struct {
		name, connection, key, endpoint, method string
		workload                                bool
	}{
		{"empty", "", "", "", "", false},
		{"declared", "", "", "", "workloadIdentity", true},
		{"sovereign cloud", "", "", "https://reader.blob.core.usgovcloudapi.net", "workloadIdentity", true},
		{"default bearer port", "", "", "https://READER.blob.core.chinacloudapi.cn:443", "workloadIdentity", true},
		{"custom bearer port", "", "", endpoint + ":8443", "", true},
		{"non-ASCII bearer host", "", "", "https://reader.blob.core.windowſ.net", "", true},
		{"wrong bearer host", "", "", "https://objects.example.test", "", true},
		{"key first", "", key, "", "accountKey", true},
		{"invalid key", "", "invalid!", "", "", true},
		{"connection first", connection, "invalid!", "", "connectionString-key", true},
		{"invalid connection", "invalid!", key, "", "", true},
		{"empty connection key", "AccountName=reader;AccountKey=", key, "", "", true},
		{"missing account", custom + "AccountKey=" + key, "", "", "", false},
		{"conflicting account", "AccountName=other;AccountKey=" + key, "", "", "", false},
		{"conflicting service", connection + ";BlobEndpoint=https://other.blob.core.windows.net", "", "", "", false},
		{"conflicting private host", "", key, "https://other.privatelink.blob.core.windows.net", "", false},
		{"secondary host", "", key, "https://reader-secondary.blob.core.windows.net", "accountKey", false},
		{"custom service", custom + connection, "", endpoint, "connectionString-key", false},
		{"SAS", custom + sas, "", "", "connectionString-sas", false},
		{"SAS derived host", "AccountName=reader;" + sas, "", "", "connectionString-sas", false},
		{"SAS other account", "BlobEndpoint=https://other.blob.core.windows.net;" + sas, "", "", "", false},
		{"missing signature", custom + "SharedAccessSignature=sv=test", "", "", "", false},
		{"duplicate signature", custom + sas + "&s%69g=other", "", "", "", false},
		{"ambiguous signature", custom + sas + "&Sig=other", "", "", "", false},
		{"duplicate SAS field", custom + sas + "&sv=other", "", "", "", false},
		{"ambiguous query", custom + "SharedAccessSignature=?sig=synthetic", "", "", "", false},
		{"empty port", "", key, endpoint + ":", "", false},
		{"invalid port", connection + ";BlobEndpoint=" + endpoint + ":65536", "", "", "", false},
		{"two credentials", connection + ";" + sas, "", "", "", false},
		{"duplicate", connection + ";AccountName=reader", "", "", "", false},
		{"case collision", connection + ";accountName=reader", "", "", "", false},
		{"ambiguous service", custom + connection + ";blobEndpoint=" + endpoint, "", "", "", false},
		{"query", connection + ";BlobEndpoint=" + endpoint + "?sig=synthetic", "", "", "", false},
		{"fragment", connection + ";BlobEndpoint=" + endpoint + "#extra", "", "", "", false},
		{"userinfo", "", key, "https://u@objects.example.test", "", false},
		{"HTTP", connection + ";BlobEndpoint=http://objects.example.test", "", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, err := SelectAzureIdentity(AzureIdentityConfig{
				StorageAccount: "reader", Container: "snapshots", Endpoint: tc.endpoint,
				ConnectionString: tc.connection, AccountKey: tc.key, AllowWorkloadIdentity: tc.workload,
			})
			if tc.method == "" {
				require.Error(t, err)
				require.Empty(t, id)
				for _, value := range []string{"synthetic", key, "invalid!", "example.test", "windows.net"} {
					require.NotContains(t, err.Error(), value)
				}
				return
			}
			require.NoError(t, err)
			require.Regexp(t, "^"+tc.method+":[0-9a-f]{64}$", id)
		})
	}
}

func TestAzureIdentityRejectsInvalidAccount(t *testing.T) {
	for _, name := range []string{"", "ab", strings.Repeat("a", 25), "Upper", "a.b", "a/b", "acc-ount", "account\n"} {
		for _, key := range []string{"", "c3ludGhldGlj"} {
			identity, err := SelectAzureIdentity(AzureIdentityConfig{
				StorageAccount: name, Container: "snapshots", AccountKey: key, AllowWorkloadIdentity: true,
			})
			require.Error(t, err)
			require.Empty(t, identity)
		}
	}
}

func TestAzureIdentityBindsOnlyMethodAndDestination(t *testing.T) {
	identity := func(account, container, connection string) string {
		t.Helper()
		id, err := SelectAzureIdentity(AzureIdentityConfig{
			StorageAccount: account, Container: container, ConnectionString: connection,
		})
		require.NoError(t, err)
		return id
	}
	const endpoint = "BlobEndpoint=https://objects.example.test:8443/account;"
	const shared = "AccountName=reader;AccountKey="
	const sas = "SharedAccessSignature=sv=2024-01-01&sig="
	keyID := identity("reader", "snapshots", endpoint+shared+"Zmlyc3Q=")
	require.Equal(t, keyID, identity("reader", "snapshots", endpoint+shared+"c2Vjb25k"))
	sasID := identity("reader", "snapshots", endpoint+sas+"first")
	require.Equal(t, sasID, identity("reader", "snapshots", endpoint+sas+"second"))
	require.NotEqual(t, keyID, sasID)
	require.NotEqual(t, sasID, identity("writer", "snapshots", endpoint+sas+"first"))
	require.NotEqual(t, sasID, identity("reader", "other", endpoint+sas+"first"))
	for _, change := range []string{"https://other.example.test:8443/account",
		"https://objects.example.test/account", "https://objects.example.test:8443/other"} {
		require.NotEqual(t, sasID, identity("reader", "snapshots", "BlobEndpoint="+change+";"+sas+"first"))
	}
	require.NotEqual(t, keyID, identity("reader", "snapshots", strings.Replace(endpoint, "8443", "443", 1)+shared+"Zmlyc3Q="))
}
