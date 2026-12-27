package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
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

func TestGCSMountedServiceAccountOmitsTransportDetails(t *testing.T) {
	client := &http.Client{Transport: originTestTransport(func(req *http.Request) (*http.Response, error) {
		require.NoError(t, req.Body.Close())
		return nil, errors.New("malformed response header containing private details")
	})}
	creds, err := buildGCSCredentials(t.Context(), generateTestServiceAccountJSON(t), client)
	require.NoError(t, err)
	_, err = creds.TokenSource.Token()
	require.ErrorContains(t, err, "token endpoint")
	require.NotContains(t, err.Error(), "private")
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
