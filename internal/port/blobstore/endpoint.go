package blobstore

import (
	"fmt"
	"net/netip"
	"regexp"
	"strings"
)

var (
	ambiguousNumericHostPattern = regexp.MustCompile(`(?i)^(0x[0-9a-f]+|[0-9]+)(\.(0x[0-9a-f]+|[0-9]+)){0,3}$`)
	// These cloud identity endpoints use ULA addresses rather than IPv6 link-local addresses.
	// https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/configuring-IMDS-new-instances.html
	// https://docs.aws.amazon.com/eks/latest/userguide/pod-identities.html
	// https://docs.cloud.google.com/compute/docs/metadata/overview
	awsInstanceMetadataIPv6    = netip.MustParseAddr("fd00:ec2::254")
	awsPodIdentityIPv6         = netip.MustParseAddr("fd00:ec2::23")
	googleInstanceMetadataIPv6 = netip.MustParseAddr("fd20:ce::254")
)

// NormalizeEndpointHost canonicalizes a host before classification or lookup.
func NormalizeEndpointHost(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	host = strings.TrimSuffix(host, ".")
	return host
}

func isForbiddenEndpointAddress(addr netip.Addr) bool {
	addr = addr.Unmap().WithZone("")
	return !addr.IsValid() ||
		addr.IsLoopback() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsUnspecified() ||
		addr.IsMulticast() ||
		addr == awsInstanceMetadataIPv6 ||
		addr == awsPodIdentityIPv6 ||
		addr == googleInstanceMetadataIPv6
}

// CheckEndpointHost checks a normalized host. A zero address and no error
// mean the caller must resolve the name and check every returned address.
func CheckEndpointHost(description, host string) (netip.Addr, error) {
	if host == "" {
		return netip.Addr{}, fmt.Errorf("%s must include a host", description)
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return netip.Addr{}, fmt.Errorf("%s host %q is not allowed", description, host)
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if isForbiddenEndpointAddress(addr) {
			return netip.Addr{}, fmt.Errorf("%s host %q is not allowed", description, host)
		}
		return addr.Unmap(), nil
	}
	if ambiguousNumericHostPattern.MatchString(host) {
		return netip.Addr{}, fmt.Errorf("%s host %q uses ambiguous numeric IP encoding", description, host)
	}
	if strings.Contains(host, ":") {
		return netip.Addr{}, fmt.Errorf("%s host %q uses ambiguous IP encoding", description, host)
	}

	return netip.Addr{}, nil
}

// CheckEndpointAddresses validates one DNS response for the current request.
func CheckEndpointAddresses(description, host string, addrs []netip.Addr) error {
	if len(addrs) == 0 {
		return fmt.Errorf("%s host %q did not resolve to any IP addresses", description, host)
	}
	for _, addr := range addrs {
		if isForbiddenEndpointAddress(addr) {
			return fmt.Errorf("%s host %q resolves to forbidden address %s", description, host, addr)
		}
	}

	return nil
}
