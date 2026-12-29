package control

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/kubebao/openbao-operator/cli/internal/collect"
	"github.com/kubebao/openbao-operator/cli/internal/operations"
	"github.com/kubebao/openbao-operator/client/adapter"
	"github.com/kubebao/openbao-operator/client/evidence"
)

// Outcome classifies the result of one submitted PATCH.
type Outcome string

const (
	// OutcomeNotSubmitted means cancellation prevented the transport call.
	OutcomeNotSubmitted Outcome = "not_submitted"
	// OutcomeAccepted means the API returned the requested value for the bound target.
	// It does not establish that the operator observed or applied the control.
	OutcomeAccepted Outcome = "accepted"
	// OutcomeDryRunAccepted means a dry-run PATCH returned the requested value. Nothing was persisted.
	OutcomeDryRunAccepted Outcome = "dry_run_accepted"
	// OutcomeDenied means the API server returned HTTP 401 or 403.
	OutcomeDenied Outcome = "denied"
	// OutcomeConflict means the API server returned HTTP 409 or 412.
	OutcomeConflict Outcome = "conflict"
	// OutcomeNotFound means the API server returned HTTP 404.
	OutcomeNotFound Outcome = "not_found"
	// OutcomeInvalid includes validation failures and JSON Patch test failures
	// reported as HTTP 422. The status code alone cannot distinguish them.
	OutcomeInvalid Outcome = "invalid"
	// OutcomeRateLimited means the API server returned HTTP 429.
	OutcomeRateLimited Outcome = "rate_limited"
	// OutcomeUnknown means the response cannot establish whether the PATCH persisted.
	// Do not resubmit automatically. Read the bound target and assess its state.
	OutcomeUnknown Outcome = "unknown"
)

// Receipt records the API response identity and generation. A dry-run receipt is
// hypothetical and must not be used as evidence that any value was persisted.
type Receipt struct {
	Reference  evidence.Reference `json:"reference"`
	Generation evidence.Integer   `json:"generation"`
}

// Result contains bounded classifications and approved fields only. Provider
// messages, raw response bodies, and transport error strings are excluded.
type Result struct {
	Outcome     Outcome   `json:"outcome"`
	DryRun      bool      `json:"dryRun,omitempty"`
	StatusCode  int       `json:"statusCode"`
	Receipt     *Receipt  `json:"receipt,omitempty"`
	Requests    int       `json:"requests"`
	Bytes       int       `json:"bytes"`
	StartedAt   time.Time `json:"startedAt"`
	CompletedAt time.Time `json:"completedAt"`
}

func (r *Result) canObserve() bool {
	return r != nil && !r.DryRun && (r.Outcome == OutcomeAccepted || r.Outcome == OutcomeUnknown)
}

// Both controls and restarts reach the transport through this path. Only a
// fresh plan can reach dispatch. Observe never passes a saved plan here.
func dispatch(ctx context.Context, client *collect.ControlClient, options Options, plan Request) (*Result, string, int) {
	if options.DryRun == options.Submit || options.Submit != (options.RequestFile != "") ||
		options.DryRun && options.Wait || options.RequestTimeout <= 0 || plan.Validate() != nil {
		return nil, "invalid_control_request", 1
	}
	endpoint, transport := client.Connection()
	request, err := plan.patch(ctx, endpoint, options.DryRun)
	if err != nil {
		return nil, "invalid_control_request", 1
	}
	if options.Submit && writeRequest(ctx, options.RequestFile, plan) != nil {
		return nil, "request_not_saved", 1
	}
	ctx, cancel := context.WithTimeout(ctx, options.RequestTimeout)
	defer cancel()
	result := plan.send(transport, request.WithContext(ctx))
	return &result, string(result.Outcome), submissionCode(result.Outcome)
}

func submissionCode(outcome Outcome) int {
	switch outcome {
	case OutcomeAccepted, OutcomeDryRunAccepted:
		return 0
	case OutcomeUnknown, OutcomeNotSubmitted:
		return 3
	default:
		return 1
	}
}

type patchOperation struct {
	Operation string `json:"op"`
	Path      string `json:"path"`
	Value     any    `json:"value"`
}

// patch uses the validated endpoint of the initial GET and its exact revision.
func (r Request) patch(ctx context.Context, base string, dryRun bool) (*http.Request, error) {
	target := r.Target()
	id := target.Identity
	version := strings.TrimPrefix(target.APIVersion, id.Group+"/")
	endpoint, err := url.JoinPath(base, "apis", id.Group, version, "namespaces", id.Namespace, "openbaoclusters", id.Name)
	if err != nil {
		return nil, err
	}
	if dryRun {
		endpoint += "?dryRun=All"
	}
	generation, change := r.change()
	patch, err := json.Marshal([]patchOperation{
		{"test", "/metadata/uid", id.UID},
		{"test", "/metadata/resourceVersion", *target.ResourceVersion.Value},
		{"test", "/metadata/generation", *generation.Value},
		change,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, endpoint, bytes.NewReader(patch))
	if err != nil {
		return nil, err
	}
	req.GetBody = nil // The transport cannot replay this patch.
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json-patch+json")
	return req, nil
}

func (r Request) change() (evidence.Integer, patchOperation) {
	if p := r.Restart; p != nil {
		if p.RuntimeState == evidence.ObjectReported {
			return p.Generation, patchOperation{"add", "/spec/runtime/restartAt", p.RestartAt}
		}
		return p.Generation, patchOperation{"add", "/spec/runtime", map[string]string{"restartAt": p.RestartAt}}
	}
	p := r.Control
	if p.Control == operations.ControlMaintenance {
		if p.MaintenanceState == evidence.ObjectReported {
			return p.Generation, patchOperation{"add", "/spec/maintenance/enabled", p.Enabled}
		}
		return p.Generation, patchOperation{"add", "/spec/maintenance", map[string]bool{"enabled": p.Enabled}}
	}
	return p.Generation, patchOperation{"add", "/spec/paused", p.Enabled}
}

// send calls RoundTrip once. Only an unambiguous response for this target
// can replace the unknown outcome after dispatch.
func (r Request) send(transport http.RoundTripper, request *http.Request) (result Result) {
	ctx := request.Context()
	result = Result{Outcome: OutcomeNotSubmitted, DryRun: request.URL.RawQuery == "dryRun=All", StartedAt: time.Now().UTC()}
	defer func() { result.CompletedAt = time.Now().UTC() }()
	if ctx.Err() != nil {
		return result
	}
	result.Outcome, result.Requests = OutcomeUnknown, 1
	response, err := transport.RoundTrip(request)
	if response == nil {
		return result
	}
	if err != nil || response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		if response.Body != nil {
			_ = response.Body.Close()
		}
		if err == nil {
			result.StatusCode, result.Outcome = response.StatusCode, statusOutcome(response.StatusCode)
		}
		return result
	}
	result.StatusCode = response.StatusCode
	if response.Body == nil {
		return result
	}
	limits := adapter.DefaultProjectionLimits()
	budget := min(8*1024*1024, limits.MaxBytes)
	if ctx.Err() != nil || response.ContentLength > int64(budget) {
		_ = response.Body.Close()
		return result
	}
	body, readErr := io.ReadAll(io.LimitReader(response.Body, int64(budget)+1))
	closeErr := response.Body.Close()
	result.Bytes = len(body)
	if readErr != nil || closeErr != nil || len(body) > budget || ctx.Err() != nil {
		return result
	}
	receipt := r.receipt(body, limits)
	if receipt == nil || ctx.Err() != nil {
		return result
	}
	result.Outcome, result.Receipt = OutcomeAccepted, receipt
	if result.DryRun {
		result.Outcome = OutcomeDryRunAccepted
	}
	return result
}

func statusOutcome(status int) Outcome {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return OutcomeDenied
	case http.StatusConflict, http.StatusPreconditionFailed:
		return OutcomeConflict
	case http.StatusNotFound:
		return OutcomeNotFound
	case http.StatusBadRequest, http.StatusUnprocessableEntity, http.StatusUnsupportedMediaType:
		return OutcomeInvalid
	case http.StatusTooManyRequests:
		return OutcomeRateLimited
	default:
		return OutcomeUnknown
	}
}

func (r Request) receipt(raw []byte, limits adapter.ProjectionLimits) *Receipt {
	target := r.Target()
	var contract adapter.Contract
	if r.Restart != nil {
		contract = r.Restart.Contract
	} else {
		contract = r.Control.Contract
	}
	cluster, err := adapter.ProjectCluster(raw, adapter.ProjectionOptions{
		Origin: target.Identity.Origin, CollectedAt: time.Now().UTC(), Contract: contract, Limits: limits,
	})
	if err != nil || cluster.Reference.Identity != target.Identity || cluster.Reference.APIVersion != target.APIVersion ||
		cluster.Reference.ResourceVersion.State != evidence.ValueReported || cluster.DeletionTimestamp.State != evidence.ValueUnknown ||
		cluster.Generation.State != evidence.ValueReported || !r.matches(cluster) {
		return nil
	}
	return &Receipt{Reference: cluster.Reference, Generation: cluster.Generation}
}

func (r Request) matches(cluster evidence.Cluster) bool {
	if plan := r.Restart; plan != nil {
		marker := cluster.Runtime.RestartAt
		return *cluster.Generation.Value > *plan.Generation.Value && cluster.Runtime.State == evidence.ObjectReported &&
			marker.State == evidence.ValueReported && marker.Value != nil && *marker.Value == plan.RestartAt
	}
	value := cluster.Paused
	if r.Control.Control == operations.ControlMaintenance {
		value = cluster.Maintenance.Enabled
	}
	return *cluster.Generation.Value >= *r.Control.Generation.Value && value.Value != nil && *value.Value == r.Control.Enabled &&
		(value.State == evidence.ValueReported || value.State == evidence.ValueImplied)
}
