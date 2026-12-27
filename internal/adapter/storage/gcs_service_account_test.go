package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	"cloud.google.com/go/storage"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	"google.golang.org/api/option"
)

const gcsTestTokenURL = "https://oauth2.googleapis.com/token"

// Add raw fields so tests can express duplicate keys, escaped names and null.
func gcsTestAccount(t *testing.T) func(string) []byte {
	t.Helper()
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(generateTestServiceAccountJSON(t), &fields))
	delete(fields, "token_uri")
	doc, err := json.Marshal(fields)
	require.NoError(t, err)
	return func(extra string) []byte {
		if extra == "" {
			return doc
		}
		return []byte(strings.TrimSuffix(string(doc), "}") + "," + extra + "}")
	}
}

func gcsTokenTestResponse(t *testing.T, req *http.Request) *http.Response {
	t.Helper()
	require.Equal(t, http.MethodPost, req.Method)
	require.NoError(t, req.ParseForm())
	require.NoError(t, req.Body.Close())
	require.NotEmpty(t, req.PostForm.Get("assertion"))
	return &http.Response{StatusCode: http.StatusOK, Request: req, Header: make(http.Header),
		Body: io.NopCloser(strings.NewReader(`{"access_token":"fixture","expires_in":3600,"token_type":"Bearer"}`))}
}

func TestGCSMountedServiceAccountDefaults(t *testing.T) {
	account := gcsTestAccount(t)
	for _, tc := range []struct{ name, fields string }{
		{"absent", ""},
		{"empty", `"token_uri":""`},
		{"standard", `"token_uri":"https://oauth2.googleapis.com/token"`},
		{"escaped", `"token\u005furi":"https:\/\/oauth2.googleapis.com\/to\u006ben"`},
		{"extension", `"extra":{"token_uri":"unused","web":[],"installed":{}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client := &http.Client{Transport: originTestTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				require.Equal(t, gcsTestTokenURL, req.URL.String())
				return gcsTokenTestResponse(t, req), nil
			})}
			creds, err := buildGCSCredentials(t.Context(), account(tc.fields), client)
			require.NoError(t, err)
			require.Zero(t, calls)
			for range 2 {
				token, err := creds.TokenSource.Token()
				require.NoError(t, err)
				require.True(t, token.Valid())
			}
			require.Equal(t, 1, calls, "reuse the token until refresh is needed")
		})
	}
}

func TestGCSMountedServiceAccountRejectsTokenURI(t *testing.T) {
	account := gcsTestAccount(t)
	const field = `"token_uri":"https://oauth2.googleapis.com/token"`
	for _, tc := range []struct{ name, fields string }{
		{"host", `"token_uri":"https://private.example.test/token"`},
		{"scheme", `"token_uri":"http://oauth2.googleapis.com/token"`},
		{"scheme case", `"token_uri":"HTTPS://oauth2.googleapis.com/token"`},
		{"host case", `"token_uri":"https://OAUTH2.googleapis.com/token"`},
		{"port", `"token_uri":"https://oauth2.googleapis.com:443/token"`},
		{"user info", `"token_uri":"https://private@oauth2.googleapis.com/token"`},
		{"path", `"token_uri":"https://oauth2.googleapis.com/token/"`},
		{"encoded path", `"token_uri":"https://oauth2.googleapis.com/to%6Ben"`},
		{"query", `"token_uri":"https://oauth2.googleapis.com/token?private"`},
		{"empty query", `"token_uri":"https://oauth2.googleapis.com/token?"`},
		{"empty fragment", `"token_uri":"https://oauth2.googleapis.com/token#"`},
		{"whitespace", `"token_uri":" "`},
		{"padded", `"token_uri":" https://oauth2.googleapis.com/token"`},
		{"null", `"token_uri":null`},
		{"number", `"token_uri":1`},
		{"object", `"token_uri":{}`},
		{"array", `"token_uri":[]`},
		{"duplicate", field + "," + field},
		{"escaped duplicate", field + `,"token\u005furi":""`},
		{"case", `"TOKEN_URI":""`},
		{"folded", `"to\u212Aen_uri":""`},
		{"case collision", field + `,"Token_URI":""`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := newGCSBucketHTTPClient(t.Context(), GCSClientConfig{
				Endpoint: "https://" + gcsStorageHost, CredentialsJSON: account(tc.fields),
			})
			require.ErrorIs(t, err, errGCSTokenURI)
			require.NotContains(t, err.Error(), "private")
		})
	}
}

func TestGCSMountedServiceAccountRejectsMixedFormats(t *testing.T) {
	account := gcsTestAccount(t)
	const client = `:{"token_uri":"https://private.example.test/token","redirect_uris":["https://example.test"]}`
	for _, field := range []string{`"web"`, `"Installed"`, `"w\u0065b"`, `"in\u017Ftalled"`} {
		_, err := buildGCSCredentials(t.Context(), account(field+client), gcsCredentialHTTPClient)
		require.ErrorIs(t, err, errGCSServiceAccount)
	}
	for _, doc := range []string{`{"type":"private"}`, `{"type":"service_account"`, `{}{}`, `[]`, `null`} {
		_, err := buildGCSCredentials(t.Context(), []byte(doc), gcsCredentialHTTPClient)
		require.ErrorIs(t, err, errGCSServiceAccount)
		require.NotContains(t, err.Error(), "private")
	}
}

type gcsTestBody struct {
	io.Reader
	closed bool
}

func (b *gcsTestBody) Close() error {
	b.closed = true
	return nil
}

func TestGCSMountedServiceAccountStopsRedirects(t *testing.T) {
	account := generateTestServiceAccountJSON(t)
	for _, tc := range []struct {
		code     int
		location string
	}{
		{301, "/private"}, {302, "https://private.example.test/token"}, {303, "http://private.example.test"},
		{307, gcsTestTokenURL}, {308, "/token"}, {307, "https://[private"}, {302, ""}, {300, ""}, {400, ""},
	} {
		t.Run(fmt.Sprintf("%d/%s", tc.code, tc.location), func(t *testing.T) {
			calls := 0
			body := &gcsTestBody{Reader: strings.NewReader("private response body")}
			client := &http.Client{Transport: originTestTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				require.Equal(t, gcsTestTokenURL, req.URL.String())
				if calls > 1 {
					return gcsTokenTestResponse(t, req), nil
				}
				require.Equal(t, http.MethodPost, req.Method)
				require.NoError(t, req.Body.Close())
				h := make(http.Header)
				if tc.location != "" {
					h.Set("Location", tc.location)
				}
				return &http.Response{Request: req, StatusCode: tc.code, Header: h, Body: body}, nil
			})}
			creds, err := buildGCSCredentials(t.Context(), account, client)
			require.NoError(t, err)
			_, err = creds.TokenSource.Token()
			require.ErrorContains(t, err, fmt.Sprintf("HTTP %d", tc.code))
			require.NotContains(t, err.Error(), "private")
			require.True(t, body.closed)
			require.Equal(t, 1, calls)
			// A later caller can retry from the original destination.
			_, err = creds.TokenSource.Token()
			require.NoError(t, err)
			require.Equal(t, 2, calls)
		})
	}
}

func TestGCSMountedServiceAccountMetadataRetry(t *testing.T) {
	// Skip the SDK's default credential lookup. Both transports run in memory.
	t.Setenv("STORAGE_EMULATOR_HOST", "https://storage.invalid")
	account := generateTestServiceAccountJSON(t)
	for _, tc := range []struct {
		name  string
		fault error
		code  int
		retry bool
	}{
		{"reset", fmt.Errorf("private: %w", syscall.ECONNRESET), 0, true},
		{"refused", fmt.Errorf("private: %w", syscall.ECONNREFUSED), 0, true},
		{"pipe", fmt.Errorf("private: %w", syscall.EPIPE), 0, true},
		{"idle", errors.New("http: server closed idle connection"), 0, true},
		{"lost", errors.New("http2: client connection lost"), 0, true},
		{"timeout", nil, 408, true},
		{"rate limit", nil, 429, true},
		{"internal", nil, 500, true},
		{"unavailable", nil, 503, true},
		{"unclassified", errors.New("private header"), 0, false},
		{"permission", fmt.Errorf("private: %w", syscall.EACCES), 0, false},
		{"redirect", nil, 307, false},
		{"bad request", nil, 400, false},
		{"forbidden", nil, 403, false},
		{"bad gateway", nil, 502, false},
		{"gateway timeout", nil, 504, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts int
			token := originTestTransport(func(req *http.Request) (*http.Response, error) {
				posts++
				require.Equal(t, http.MethodPost, req.Method)
				require.Equal(t, gcsTestTokenURL, req.URL.String())
				if posts > 1 {
					return gcsTokenTestResponse(t, req), nil
				}
				require.NoError(t, req.Body.Close())
				if tc.fault != nil {
					return nil, tc.fault
				}
				return &http.Response{StatusCode: tc.code, Request: req, Header: make(http.Header),
					Status: "private status", Body: io.NopCloser(strings.NewReader("private body"))}, nil
			})
			reads, err := readGCSObjectMetadata(t, account, token)
			if tc.retry {
				require.NoError(t, err)
				require.Equal(t, 2, posts)
				require.Equal(t, 1, reads)
				return
			}
			require.Error(t, err)
			require.NotContains(t, err.Error(), "private")
			require.Equal(t, 1, posts)
			require.Zero(t, reads)
		})
	}
}

func readGCSObjectMetadata(t *testing.T, account []byte, token http.RoundTripper) (int, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	creds, err := buildGCSCredentials(ctx, account, &http.Client{Transport: token})
	require.NoError(t, err)
	reads := 0
	object := originTestTransport(func(req *http.Request) (*http.Response, error) {
		reads++
		require.Equal(t, http.MethodGet, req.Method)
		require.Equal(t, "Bearer fixture", req.Header.Get("Authorization"))
		return &http.Response{StatusCode: http.StatusOK, Request: req, Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader(`{"name":"snapshot","size":"42"}`))}, nil
	})
	client, err := storage.NewClient(ctx, option.WithHTTPClient(&http.Client{
		Transport: &oauth2.Transport{Base: object, Source: creds.TokenSource},
	}))
	require.NoError(t, err)
	defer func() { require.NoError(t, client.Close()) }()

	// One idempotent read. Only the storage SDK decides whether to retry.
	attrs, err := client.Bucket("backups").Object("snapshot").Attrs(ctx)
	if err == nil {
		require.EqualValues(t, 42, attrs.Size)
	}
	return reads, err
}

func TestGCSMountedServiceAccountSanitizesHTTPFailure(t *testing.T) {
	body := &gcsTestBody{Reader: strings.NewReader("private body")}
	client := &http.Client{Transport: originTestTransport(func(req *http.Request) (*http.Response, error) {
		require.NoError(t, req.Body.Close())
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Status: "private status",
			Request: req, Header: http.Header{"Location": {"https://private.invalid"}}, Body: body}, nil
	})}
	creds, err := buildGCSCredentials(t.Context(), generateTestServiceAccountJSON(t), client)
	require.NoError(t, err)
	_, err = creds.TokenSource.Token()
	require.ErrorContains(t, err, "HTTP 503")
	require.NotContains(t, err.Error(), "private")
	require.True(t, body.closed)
	var failure *oauth2.RetrieveError
	require.ErrorAs(t, err, &failure)
	require.Empty(t, failure.Body)
	require.Empty(t, failure.Response.Header)
	require.Nil(t, failure.Response.Request)
}

func TestGCSMountedServiceAccountOmitsTransportDetails(t *testing.T) {
	client := &http.Client{Transport: originTestTransport(func(req *http.Request) (*http.Response, error) {
		require.NoError(t, req.Body.Close())
		return nil, errors.New("malformed response header containing private details: http2: client connection lost")
	})}
	creds, err := buildGCSCredentials(t.Context(), generateTestServiceAccountJSON(t), client)
	require.NoError(t, err)
	_, err = creds.TokenSource.Token()
	require.ErrorContains(t, err, "token endpoint")
	require.NotContains(t, err.Error(), "private")
	require.NotContains(t, err.Error(), "connection lost")
}

func TestGCSServiceAccountTransportChecksRequest(t *testing.T) {
	guard := gcsServiceAccountTransport{next: originTestTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("unexpected token exchange")
		return nil, nil
	})}
	for _, change := range []func(*http.Request){
		func(r *http.Request) { r.Method = http.MethodGet },
		func(r *http.Request) { r.Host = "other.example.test" },
		func(r *http.Request) { r.URL.Host = "other.example.test" },
		func(r *http.Request) { r.URL.Path = "/other" },
		func(r *http.Request) { r.URL.RawQuery = "private" },
		func(r *http.Request) { r.URL.Opaque = "//oauth2.googleapis.com/token" },
		func(r *http.Request) { r.URL = nil },
	} {
		body := &gcsTestBody{Reader: strings.NewReader("private")}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, gcsTestTokenURL, body)
		require.NoError(t, err)
		change(req)
		resp, err := guard.RoundTrip(req)
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		require.Nil(t, resp)
		require.ErrorIs(t, err, errGCSTokenURI)
		require.True(t, body.closed)
	}
}
