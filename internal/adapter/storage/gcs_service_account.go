package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"syscall"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

var (
	errGCSServiceAccount = errors.New("invalid GCS service account JSON: use a service_account key without web or installed fields")
	errGCSTokenURI       = errors.New("invalid GCS token_uri: omit it, leave it empty or use " + google.JWTTokenURL)
)

// Only mounted service accounts use this client. ADC may use other credential
// providers. Object requests have a separate client and origin policy.
func mountedGCSCredentials(ctx context.Context, data []byte, transport http.RoundTripper) (*google.Credentials, error) {
	if err := validateGCSServiceAccount(data); err != nil {
		return nil, err
	}
	client := &http.Client{Transport: gcsServiceAccountTransport{next: transport}}
	ctx = context.WithValue(ctx, oauth2.HTTPClient, client)
	creds, err := google.CredentialsFromJSONWithType(ctx, data, google.ServiceAccount, gcsRWScope)
	if err != nil {
		// The library can include field values in its error.
		return nil, errGCSServiceAccount
	}
	return creds, nil
}

// Inspect the top-level keys in order. Decoding to a map would discard duplicate
// keys, and encoding/json also accepts case-insensitive matches for struct tags.
func validateGCSServiceAccount(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	if start, err := dec.Token(); err != nil || start != json.Delim('{') {
		return errGCSServiceAccount
	}
	seenTokenURI := false
	for dec.More() {
		key, err := dec.Token()
		name, ok := key.(string)
		if err != nil || !ok {
			return errGCSServiceAccount
		}
		switch {
		case strings.EqualFold(name, "web"), strings.EqualFold(name, "installed"):
			// The Google loader tries OAuth client records before the service
			// account fields, even when the top-level type is service_account.
			return errGCSServiceAccount
		case strings.EqualFold(name, "token_uri"):
			if seenTokenURI || name != "token_uri" {
				return errGCSTokenURI
			}
			value, err := dec.Token()
			uri, ok := value.(string)
			if err != nil || !ok || (uri != "" && uri != google.JWTTokenURL) {
				return errGCSTokenURI
			}
			seenTokenURI = true
		default:
			var field json.RawMessage
			if err := dec.Decode(&field); err != nil {
				return errGCSServiceAccount
			}
		}
	}
	// The typed loader validates the complete JSON document and credential type.
	return nil
}

type gcsServiceAccountTransport struct {
	next http.RoundTripper
}

func (t gcsServiceAccountTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	u := req.URL
	if req.Method != http.MethodPost || u == nil || u.Opaque != "" || u.String() != google.JWTTokenURL ||
		(req.Host != "" && req.Host != u.Host) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errGCSTokenURI
	}
	resp, err := t.next.RoundTrip(req)
	if err == nil && resp != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	// Stop redirects before net/http parses Location or sends another request.
	// Malformed headers and OAuth error bodies can contain sensitive data.
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil || resp == nil {
		return nil, gcsTokenTransportError(err)
	}
	if resp.StatusCode >= 400 && resp.StatusCode < 600 {
		// OAuth uses the status code to classify temporary failures. Discard
		// the original request, headers, status text and response body.
		return &http.Response{
			StatusCode: resp.StatusCode,
			Status:     fmt.Sprintf("HTTP %d", resp.StatusCode),
			Body:       http.NoBody,
		}, nil
	}
	return nil, fmt.Errorf("the GCS service account token exchange returned HTTP %d", resp.StatusCode)
}

// OAuth formats transport failures as text. The storage SDK recognizes these
// messages when it decides whether to retry an idempotent object request.
func gcsTokenTransportError(err error) error {
	const failure = "could not reach the GCS service account token endpoint"
	switch {
	case err == nil:
		return errors.New(failure)
	case errors.Is(err, syscall.ECONNRESET):
		return errors.New(failure + ": connection reset")
	case errors.Is(err, syscall.ECONNREFUSED):
		return errors.New(failure + ": connection refused")
	case errors.Is(err, syscall.EPIPE):
		return errors.New(failure + ": broken pipe")
	}
	// net/http does not export these errors. Only accept the exact messages.
	switch err.Error() {
	case "http: server closed idle connection":
		return errors.New(failure + ": server closed idle connection")
	case "http2: client connection lost":
		return errors.New(failure + ": client connection lost")
	}
	return errors.New(failure)
}
