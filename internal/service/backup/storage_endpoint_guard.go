package backup

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"

	"github.com/kubebao/openbao-operator/internal/adapter/storage"
	"github.com/kubebao/openbao-operator/internal/port/blobstore"
)

type endpointResolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

var defaultStorageEndpointResolver endpointResolver = net.DefaultResolver

// ValidateStorageEndpointAccess rejects storage endpoints that resolve to local or metadata-adjacent addresses.
func ValidateStorageEndpointAccess(ctx context.Context, cfg storage.Config) error {
	return validateStorageEndpointAccessWithResolver(ctx, cfg, defaultStorageEndpointResolver)
}

func validateStorageEndpointAccessWithResolver(ctx context.Context, cfg storage.Config, resolver endpointResolver) error {
	if err := validateEndpointURLAccess(ctx, resolver, "storage endpoint", cfg.Endpoint); err != nil {
		return err
	}
	if s3VirtualHostedEndpointShouldBeChecked(cfg) {
		endpoint, err := s3VirtualHostedEndpoint(cfg.Endpoint, cfg.Bucket)
		if err != nil {
			return err
		}
		if err := validateEndpointURLAccess(ctx, resolver, "s3 virtual-hosted endpoint", endpoint); err != nil {
			return err
		}
	}

	if cfg.Azure != nil {
		for _, endpoint := range azureConnectionStringEndpointCandidates(cfg.Azure.ConnectionString) {
			if err := validateEndpointURLAccess(ctx, resolver, endpoint.description, endpoint.url); err != nil {
				return err
			}
		}
	}

	return nil
}

func s3VirtualHostedEndpointShouldBeChecked(cfg storage.Config) bool {
	if cfg.Endpoint == "" || cfg.Bucket == "" {
		return false
	}
	if cfg.Provider != "" && cfg.Provider != storage.ProviderS3 {
		return false
	}
	if cfg.S3 != nil && cfg.S3.UsePathStyle {
		return false
	}
	return true
}

func s3VirtualHostedEndpoint(endpoint, bucket string) (string, error) {
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		if err != nil {
			return "", fmt.Errorf("storage endpoint must be an absolute URL with host: %w", err)
		}
		return "", fmt.Errorf("storage endpoint must be an absolute URL with host")
	}

	host := blobstore.NormalizeEndpointHost(parsed.Hostname())
	if host == "" || net.ParseIP(host) != nil || strings.Contains(host, ":") {
		return "", nil
	}

	parsed.User = nil
	virtualHost := bucket + "." + host
	if port := parsed.Port(); port != "" {
		virtualHost = net.JoinHostPort(virtualHost, port)
	}
	parsed.Host = virtualHost
	return parsed.String(), nil
}

func validateEndpointURLAccess(ctx context.Context, resolver endpointResolver, description, rawEndpoint string) error {
	rawEndpoint = strings.TrimSpace(rawEndpoint)
	if rawEndpoint == "" {
		return nil
	}

	parsed, err := url.Parse(rawEndpoint)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		// A parse error includes the raw URL, which can contain a signed query.
		return fmt.Errorf("%s must be an absolute URL with host", description)
	}

	host := blobstore.NormalizeEndpointHost(parsed.Hostname())
	addr, err := blobstore.CheckEndpointHost(description, host)
	if err != nil || addr.IsValid() {
		return err
	}

	if resolver == nil {
		return fmt.Errorf("%s resolver is required", description)
	}
	addrs, err := resolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return fmt.Errorf("%s host %q could not be resolved: %w", description, host, err)
	}
	return blobstore.CheckEndpointAddresses(description, host, addrs)
}

type storageEndpointCandidate struct {
	description string
	url         string
}

func azureConnectionStringEndpointCandidates(connectionString string) []storageEndpointCandidate {
	connectionString = strings.TrimSpace(connectionString)
	if connectionString == "" {
		return nil
	}

	values := parseAzureConnectionString(connectionString)
	if blobEndpoint := values["blobendpoint"]; blobEndpoint != "" {
		return []storageEndpointCandidate{{
			description: "azure connection string BlobEndpoint",
			url:         blobEndpoint,
		}}
	}

	accountName := values["accountname"]
	endpointSuffix := strings.TrimPrefix(values["endpointsuffix"], ".")
	if accountName == "" || endpointSuffix == "" {
		return nil
	}

	protocol := values["defaultendpointsprotocol"]
	if protocol == "" {
		protocol = "https"
	}

	return []storageEndpointCandidate{{
		description: "azure connection string EndpointSuffix",
		url:         fmt.Sprintf("%s://%s.blob.%s", protocol, accountName, endpointSuffix),
	}}
}

func parseAzureConnectionString(connectionString string) map[string]string {
	values := make(map[string]string)
	for _, part := range strings.Split(connectionString, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		key, value, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		values[strings.ToLower(strings.TrimSpace(key))] = strings.TrimSpace(value)
	}
	return values
}
