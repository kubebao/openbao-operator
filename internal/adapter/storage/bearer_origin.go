package storage

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

var errStorageBearerOrigin = errors.New("cloud bearer authentication requires an approved HTTPS storage origin")

// A bearerOrigin identifies one provider-owned host on the default HTTPS port.
type bearerOrigin string

func selectBearerOrigin(endpoint string, insecureSkipVerify bool, hosts ...string) (bearerOrigin, error) {
	if insecureSkipVerify {
		return "", fmt.Errorf("%w with certificate verification enabled", errStorageBearerOrigin)
	}
	u, err := url.Parse(endpoint)
	if err == nil {
		for _, host := range hosts {
			origin := bearerOrigin(host)
			if origin.allows(u) {
				return origin, nil
			}
		}
	}
	return "", fmt.Errorf("%w (allowed hosts: %s)", errStorageBearerOrigin, strings.Join(hosts, ", "))
}

func (o bearerOrigin) allows(u *url.URL) bool {
	return u != nil && u.Scheme == "https" && u.User == nil && u.Opaque == "" && o.matchesHost(u.Host)
}

func (o bearerOrigin) matchesHost(authority string) bool {
	host := strings.TrimSuffix(authority, ":443")
	// Approved hostnames are ASCII. Exclude Unicode case-fold equivalents.
	return len(host) == len(o) && strings.EqualFold(host, string(o))
}

// bearerOriginTransport checks every request, including redirects and SDK-generated upload URLs.
type bearerOriginTransport struct {
	origin bearerOrigin
	next   http.RoundTripper
}

func (t bearerOriginTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !t.origin.allows(req.URL) || (req.Host != "" && !t.origin.matchesHost(req.Host)) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errStorageBearerOrigin
	}
	return t.next.RoundTrip(req)
}
