package storageenv

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"

	"github.com/kubebao/openbao-operator/internal/port/blobstore"
)

// AzureIdentityConfig contains the effective destination and the authentication
// inputs available when preparing or starting a Hardened Azure Job.
type AzureIdentityConfig struct {
	StorageAccount        string
	Endpoint              string
	Container             string
	ConnectionString      string
	AccountKey            string
	AllowWorkloadIdentity bool
}

// ErrAzureAccountOrContainer identifies target settings that no credential can override.
var ErrAzureAccountOrContainer = errors.New("configure the Azure storage account and container")

// SelectAzureIdentity resolves a Hardened Job's storage method and destination
// without acquiring a token or contacting Azure. Only the method and a digest
// of the destination go into the Job. Neither depends on rotating key material.
func SelectAzureIdentity(cfg AzureIdentityConfig) (string, error) {
	hosts := blobstore.AzureBearerHosts(cfg.StorageAccount)
	if len(hosts) == 0 || cfg.Container == "" {
		return "", ErrAzureAccountOrContainer
	}
	endpoint := cfg.Endpoint
	if endpoint == "" {
		endpoint = "https://" + cfg.StorageAccount + ".blob.core.windows.net"
	}
	method := "accountKey"
	switch {
	case cfg.ConnectionString != "":
		var err error
		method, endpoint, err = azureConnectionIdentity(cfg.StorageAccount, cfg.ConnectionString)
		if err != nil {
			return "", err
		}
	case cfg.AccountKey != "":
		if _, err := azblob.NewSharedKeyCredential(cfg.StorageAccount, cfg.AccountKey); err != nil {
			return "", errors.New("provide a valid Azure accountKey")
		}
	case cfg.AllowWorkloadIdentity:
		method = "workloadIdentity"
	default:
		return "", errors.New("provide an Azure connectionString or accountKey in the storage Secret or declare workload identity")
	}
	service, err := parseAzureService(endpoint)
	if err != nil {
		return "", err
	}
	if method == "workloadIdentity" && !azureBearerHostAllowed(service.Host, hosts) {
		return "", errors.New("use the configured account's HTTPS Blob endpoint for Azure workload identity")
	}
	if azureAccountConflict(cfg.StorageAccount, service.Hostname()) {
		return "", errors.New("the Azure Blob endpoint must match the configured storage account")
	}
	destination := cfg.StorageAccount + "\n" + service.String() + "\n" + cfg.Container
	return fmt.Sprintf("%s:%x", method, sha256.Sum256([]byte(destination))), nil
}

func parseAzureService(endpoint string) (*url.URL, error) {
	service, err := url.Parse(endpoint)
	if err != nil || service.Scheme != "https" || service.Hostname() == "" || service.User != nil ||
		strings.ContainsAny(endpoint, "?#") || !validAzureServicePort(service) {
		return nil, errors.New("configure a valid HTTPS Azure Blob service URL without credentials, query or fragment")
	}
	return service, nil
}

func azureBearerHostAllowed(authority string, hosts []string) bool {
	host := strings.TrimSuffix(authority, ":443")
	// Match the credential transport's ASCII host and default port policy.
	return slices.ContainsFunc(hosts, func(want string) bool {
		return len(host) == len(want) && strings.EqualFold(host, want)
	})
}

func validAzureServicePort(service *url.URL) bool {
	if service.Port() == "" {
		return !strings.HasSuffix(service.Host, ":")
	}
	port, err := strconv.ParseUint(service.Port(), 10, 16)
	return err == nil && port > 0
}

func azureAccountConflict(account, hostname string) bool {
	host := strings.TrimSuffix(strings.ToLower(hostname), ".")
	name, suffix, _ := strings.Cut(host, ".")
	switch strings.TrimPrefix(suffix, "privatelink.") {
	case "blob.core.windows.net", "blob.core.usgovcloudapi.net", "blob.core.chinacloudapi.cn", "blob.core.cloudapi.de":
		return strings.TrimSuffix(name, "-secondary") != account
	}
	// A custom service URL need not contain the account name.
	return false
}

var errAzureConnection = errors.New("provide an unambiguous Azure connectionString for the configured account with an account key or shared access signature")

func azureConnectionIdentity(account, connection string) (string, string, error) {
	fields, ok := azureConnectionFields(connection)
	if !ok {
		return "", "", errAzureConnection
	}
	name, named := fields["AccountName"]
	if named && name != account {
		return "", "", errAzureConnection
	}
	key, hasKey := fields["AccountKey"]
	sas, hasSAS := fields["SharedAccessSignature"]
	if hasKey == hasSAS || (hasKey && (!named || strings.TrimSpace(key) == "")) {
		return "", "", errAzureConnection
	}
	// Use the SDK's effective service URL, including any BlobEndpoint override.
	// Client construction validates the key locally and makes no requests.
	client, err := azblob.NewClientFromConnectionString(connection, nil)
	if err != nil {
		return "", "", errAzureConnection
	}
	if hasKey {
		return "connectionString-key", client.URL(), nil
	}
	service, query, _ := strings.Cut(client.URL(), "?")
	if query != sas || !validAzureSASQuery(query) {
		return "", "", errAzureConnection
	}
	return "connectionString-sas", service, nil
}

func azureConnectionFields(connection string) (map[string]string, bool) {
	// The SDK accepts duplicate fields and can construct an anonymous client
	// for empty credentials. Reject those inputs before using its effective URL.
	fields := make(map[string]string)
	for part := range strings.SplitSeq(strings.TrimRight(connection, ";"), ";") {
		key, value, ok := strings.Cut(part, "=")
		if !ok || key == "" || strings.TrimSpace(key) != key {
			return nil, false
		}
		for _, field := range []string{"AccountName", "AccountKey", "SharedAccessSignature", "BlobEndpoint",
			"DefaultEndpointsProtocol", "EndpointSuffix"} {
			if strings.EqualFold(key, field) && key != field {
				return nil, false
			}
		}
		if _, exists := fields[key]; exists {
			return nil, false
		}
		fields[key] = value
	}
	return fields, true
}

// Check the signature field and reject ambiguous parameters. Azure verifies
// the signature, scope, and expiry when the executor uses the SAS.
func validAzureSASQuery(query string) bool {
	values, err := url.ParseQuery(query)
	if err != nil || strings.ContainsAny(query, "?#") || strings.TrimSpace(values.Get("sig")) == "" {
		return false
	}
	for name, items := range values {
		if name == "" || len(items) != 1 || (name != "sig" && strings.EqualFold(name, "sig")) {
			return false
		}
	}
	return true
}
