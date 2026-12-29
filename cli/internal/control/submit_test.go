package control

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kubebao/openbao-operator/cli/internal/operations"
	"github.com/kubebao/openbao-operator/client/adapter"
	"github.com/kubebao/openbao-operator/client/evidence"
)

const original = `{"apiVersion":"kubebao.org/v1alpha1","kind":"OpenBaoCluster",
    "metadata":{"name":"prod","namespace":"team","uid":"cluster-1","resourceVersion":"opaque-1","generation":7},
    "spec":{"paused":false,"upgrade":{"strategy":"RollingUpdate"}},
    "status":{"observedGeneration":7,"acceptedUpgradeStrategy":"RollingUpdate"}}`

func initialCluster(t *testing.T) evidence.Cluster {
	t.Helper()
	cluster, err := adapter.ProjectCluster([]byte(original), adapter.ProjectionOptions{
		Contract: adapter.KubeBaoV1Alpha1, Origin: "test", CollectedAt: time.Now().UTC(), Limits: adapter.DefaultProjectionLimits(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return cluster
}

func pauseRequest(t *testing.T) Request {
	t.Helper()
	plan, err := operations.PreparePause(initialCluster(t), adapter.KubeBaoV1Alpha1, true)
	if err != nil {
		t.Fatal(err)
	}
	return Request{FormatVersion: requestVersion, Control: &plan}
}

func TestRestartReceiptRequiresNewGenerationAndExactMarker(t *testing.T) {
	t.Parallel()
	marker := "2026-12-27T18:40:00.001Z"
	plan, err := operations.PrepareRestart(initialCluster(t), adapter.KubeBaoV1Alpha1, marker)
	if err != nil {
		t.Fatal(err)
	}
	request := Request{FormatVersion: requestVersion, Restart: &plan}
	for _, tc := range []struct {
		generation, marker string
		outcome            Outcome
	}{
		{"8", marker, OutcomeAccepted},
		{"7", marker, OutcomeUnknown},
		{"8", "2026-12-27T18:39:59Z", OutcomeUnknown},
		{"8", "", OutcomeUnknown},
	} {
		response := strings.NewReplacer(`"generation":7`, `"generation":`+tc.generation,
			`"spec":{`, `"spec":{"runtime":{"restartAt":"`+tc.marker+`"},`).Replace(original)
		body := &responseBody{Reader: strings.NewReader(response)}
		result := sendResponse(t, request, &http.Response{StatusCode: http.StatusOK, Body: body}, nil)
		if result.Outcome != tc.outcome || (result.Receipt != nil) != (tc.outcome == OutcomeAccepted) {
			t.Errorf("generation %s and marker %q gave %+v", tc.generation, tc.marker, result)
		}
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type responseBody struct {
	io.Reader
	reads, closes int
	err           error
}

func (b *responseBody) Read(buf []byte) (int, error) {
	b.reads++
	return b.Reader.Read(buf)
}

func (b *responseBody) Close() error {
	b.closes++
	return b.err
}

func TestPatchResponseMustConfirmIdentityAndValue(t *testing.T) {
	t.Parallel()
	plan := pauseRequest(t)
	valid := strings.NewReplacer(`"paused":false`, `"paused":true`, `"generation":7`, `"generation":8`, "opaque-1", "opaque-2").
		Replace(original)
	for _, tc := range []struct{ name, from, to string }{
		{"valid", "", ""},
		{"replacement", "cluster-1", "cluster-2"},
		{"wrong namespace", "team", "other"},
		{"wrong name", `"prod"`, `"other"`},
		{"wrong group", "kubebao.org", "openbao.org"},
		{"no revision", `"resourceVersion":"opaque-2",`, ""},
		{"stale generation", `"generation":8`, `"generation":6`},
		{"wrong value", `"paused":true`, `"paused":false`},
		{"invalid value", `"paused":true`, `"paused":null`},
		{"deleting", `"generation":8`, `"generation":8,"deletionTimestamp":"2026-11-11T12:00:00Z"`},
		{"duplicate", `"paused":true`, `"paused":false,"paused":true`},
		{"malformed", valid, "PRIVATE_RESPONSE"},
		{"empty", valid, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &responseBody{Reader: strings.NewReader(strings.Replace(valid, tc.from, tc.to, 1))}
			result := sendResponse(t, plan, &http.Response{StatusCode: http.StatusOK, Body: body}, nil)
			if tc.name == "valid" {
				if result.Outcome != OutcomeAccepted || result.Receipt == nil {
					t.Fatalf("missing receipt: %+v", result)
				}
			} else if result.Outcome != OutcomeUnknown || result.Receipt != nil {
				t.Fatalf("unverified response became a receipt: %+v", result)
			}
		})
	}
}

func sendResponse(t *testing.T, plan Request, resp *http.Response, transportErr error) Result {
	t.Helper()
	request, err := plan.patch(t.Context(), "https://api.invalid/prefix", false)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	result := plan.send(roundTrip(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Method != http.MethodPatch || req.GetBody != nil ||
			req.URL.RequestURI() != "/prefix/apis/kubebao.org/v1alpha1/namespaces/team/openbaoclusters/prod" {
			t.Errorf("wrong endpoint or replayable request: %s %s", req.Method, req.URL)
		}
		return resp, transportErr
	}), request)
	raw, err := json.Marshal(result)
	if err != nil || calls != 1 || result.Requests != 1 || result.StartedAt.IsZero() || result.CompletedAt.Before(result.StartedAt) ||
		strings.Contains(string(raw), "PRIVATE") || resp.Body.(*responseBody).closes != 1 {
		t.Fatalf("unsafe transport result: %d calls, %+v", calls, result)
	}
	return result
}

func TestRejectedPatchDoesNotReadProviderBody(t *testing.T) {
	t.Parallel()
	plan := pauseRequest(t)
	for status, want := range map[int]Outcome{
		401: OutcomeDenied, 403: OutcomeDenied, 404: OutcomeNotFound, 409: OutcomeConflict, 412: OutcomeConflict,
		400: OutcomeInvalid, 415: OutcomeInvalid, 422: OutcomeInvalid, 429: OutcomeRateLimited, 500: OutcomeUnknown, 307: OutcomeUnknown,
	} {
		body := &responseBody{Reader: strings.NewReader("PRIVATE_FAILURE")}
		result := sendResponse(t, plan, &http.Response{StatusCode: status, Body: body}, nil)
		if result.Outcome != want || result.Receipt != nil || body.reads != 0 || result.StatusCode != status {
			t.Errorf("status %d: %+v reads %d", status, result, body.reads)
		}
	}
}

func TestResponseBoundsAndCancellation(t *testing.T) {
	t.Parallel()
	plan := pauseRequest(t)
	failure := errors.New("PRIVATE_FAILURE")
	for _, tc := range []struct {
		name                   string
		length                 int64
		closeErr, transportErr error
	}{
		{"oversize", 1 << 30, nil, nil}, {"close", 0, failure, nil}, {"transport", 0, nil, failure},
	} {
		body := &responseBody{Reader: strings.NewReader(strings.Replace(original, "false", "true", 1)), err: tc.closeErr}
		result := sendResponse(t, plan, &http.Response{StatusCode: http.StatusOK, ContentLength: tc.length, Body: body}, tc.transportErr)
		if result.Outcome != OutcomeUnknown || result.Receipt != nil || tc.name != "close" && body.reads != 0 {
			t.Errorf("%s: %+v reads %d", tc.name, result, body.reads)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req, err := plan.patch(ctx, "https://api.invalid", false)
	if err != nil {
		t.Fatal(err)
	}
	result := plan.send(roundTrip(func(*http.Request) (*http.Response, error) {
		t.Fatal("cancelled request reached transport")
		return nil, nil
	}), req)
	if result.Requests != 0 || result.Outcome != OutcomeNotSubmitted {
		t.Fatalf("cancelled patch: %+v", result)
	}
	path := filepath.Join(t.TempDir(), "request.json")
	if err := writeRequest(ctx, path, plan); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled save: %v", err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("cancelled save published a file: %v", err)
	}
}
