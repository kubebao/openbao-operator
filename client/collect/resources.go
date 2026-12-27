package collect

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/kubebao/openbao-operator/client/adapter"
	"github.com/kubebao/openbao-operator/client/evidence"
)

type projection[T any] struct {
	kind      string
	resource  string
	one       func([]byte, adapter.ProjectionOptions) (T, error)
	list      func([]byte, adapter.ProjectionOptions) (adapter.Page[T], error)
	reference func(T) evidence.Reference
}

// Clusters reads OpenBaoCluster resources in the requested GET or LIST scope. It performs no discovery.
func (c *Client) Clusters(ctx context.Context, request Request) (Result[evidence.Cluster], error) {
	return resources(ctx, c, request, projection[evidence.Cluster]{
		kind:      "OpenBaoCluster",
		resource:  "openbaoclusters",
		one:       adapter.ProjectCluster,
		list:      adapter.ProjectClusterList,
		reference: func(value evidence.Cluster) evidence.Reference { return value.Reference },
	})
}

// Restores reads OpenBaoRestore resources in the requested GET or LIST scope. It performs no discovery.
func (c *Client) Restores(ctx context.Context, request Request) (Result[evidence.Restore], error) {
	return resources(ctx, c, request, projection[evidence.Restore]{
		kind:      "OpenBaoRestore",
		resource:  "openbaorestores",
		one:       adapter.ProjectRestore,
		list:      adapter.ProjectRestoreList,
		reference: func(value evidence.Restore) evidence.Reference { return value.Reference },
	})
}

// StatefulSets reads apps/v1 StatefulSets in the requested GET or LIST scope. It performs no discovery.
func (c *Client) StatefulSets(ctx context.Context, request Request) (Result[evidence.StatefulSet], error) {
	return resources(ctx, c, request, projection[evidence.StatefulSet]{
		kind:      "StatefulSet",
		resource:  "statefulsets",
		one:       adapter.ProjectStatefulSet,
		list:      adapter.ProjectStatefulSetList,
		reference: func(value evidence.StatefulSet) evidence.Reference { return value.Metadata.Reference },
	})
}

// Pods reads core v1 Pods in the requested GET or LIST scope. It performs no discovery.
func (c *Client) Pods(ctx context.Context, request Request) (Result[evidence.Pod], error) {
	return resources(ctx, c, request, projection[evidence.Pod]{
		kind:      "Pod",
		resource:  "pods",
		one:       adapter.ProjectPod,
		list:      adapter.ProjectPodList,
		reference: func(value evidence.Pod) evidence.Reference { return value.Metadata.Reference },
	})
}

func projectionOutcome(err error) evidence.CollectionOutcome {
	var failure *adapter.ProjectionError
	if errors.As(err, &failure) {
		switch failure.Code {
		case adapter.CodeProjectionLimit:
			return evidence.CollectionSizeLimit
		case adapter.CodeUnsupportedContract:
			return evidence.CollectionUnsupported
		}
	}
	return evidence.CollectionInvalid
}

func resources[T any](ctx context.Context, client *Client, request Request, project projection[T]) (result Result[T], err error) {
	if (request.Scope.Action != evidence.ReadGet || project.one == nil) &&
		(request.Scope.Action != evidence.ReadList || project.list == nil) {
		return result, evidence.At("scope.action", ErrInvalidRequest)
	}
	if err := client.validate(request, project.kind, project.resource); err != nil {
		return result, err
	}
	started := time.Now().UTC()
	ctx, cancel := context.WithTimeout(ctx, request.Limits.Timeout)
	defer cancel()
	result = Result[T]{
		Observations: []T{},
		Collection: evidence.Collection{
			Scope:    request.Scope,
			Interval: evidence.Interval{StartedAt: started},
			Outcome:  evidence.CollectionPartial,
		},
	}
	defer finish(ctx, &result, project)
	seen, tokens := map[candidateKey]bool{}, map[string]bool{}
	version, next := "", ""
	for result.Requests < request.Limits.MaxPages {
		page, ok := readPage(ctx, client, request, project, &result, next)
		if !ok {
			return result, nil
		}
		if request.Scope.Action == evidence.ReadList && version != "" && page.ResourceVersion != version {
			result.Collection.Outcome = evidence.CollectionInvalid
			return result, nil
		}
		version = page.ResourceVersion
		size, outcome := admit(page, request, project, seen, result.Collection.Items, result.RetainedBytes)
		result.Collection.Outcome = outcome
		if outcome != evidence.CollectionComplete {
			return result, nil
		}
		result.Collection.Items += len(page.Observations)
		if request.ExpectedUID != "" && project.reference(page.Observations[0]).Identity.UID != request.ExpectedUID {
			result.Collection.Outcome = evidence.CollectionReplaced
			return result, nil
		}
		result.Observations = append(result.Observations, page.Observations...)

		result.RetainedBytes += size
		if page.Continue == "" {
			return result, nil
		}
		if tokens[page.Continue] {
			result.Collection.Outcome = evidence.CollectionPaginationLoop
			return result, nil
		}
		tokens[page.Continue] = true
		next = page.Continue
	}
	result.Collection.Outcome = evidence.CollectionPageLimit
	return result, nil
}

// readPage performs one request within the remaining byte budget and projects
// its body. It records the request, bytes, and outcome in result, and reports
// false when collection must stop.
func readPage[T any](
	ctx context.Context,
	client *Client,
	request Request,
	project projection[T],
	result *Result[T],
	next string,
) (adapter.Page[T], bool) {
	if ctx.Err() != nil {
		result.Collection.Outcome = contextOutcome(ctx, nil)
		return adapter.Page[T]{}, false
	}
	budget := min(request.Limits.MaxResponseBytes, request.Projection.MaxBytes, request.Limits.MaxBytes-result.Bytes)
	if budget <= 0 {
		result.Collection.Outcome = evidence.CollectionSizeLimit
		return adapter.Page[T]{}, false
	}
	result.Requests++
	endpoint := client.requestURL(request.Scope, request.Limits.PageSize, next)
	raw, readBytes, outcome := client.read(ctx, endpoint, request.Scope.Action, budget)
	result.Bytes += readBytes
	result.Collection.Outcome = outcome
	if ctx.Err() != nil {
		result.Collection.Outcome = contextOutcome(ctx, nil)
		return adapter.Page[T]{}, false
	}
	if outcome != evidence.CollectionComplete {
		return adapter.Page[T]{}, false
	}
	page, err := projectPage(raw, request, project, time.Now().UTC())
	if err != nil {
		result.Collection.Outcome = projectionOutcome(err)
		return adapter.Page[T]{}, false
	}
	return page, true
}

func finish[T any](ctx context.Context, result *Result[T], project projection[T]) {
	slices.SortFunc(result.Observations, func(a, b T) int {
		return slices.Compare(identityParts(project.reference(a).Identity), identityParts(project.reference(b).Identity))
	})
	finishCollection(ctx, &result.Collection)
}

func finishCollection(ctx context.Context, collection *evidence.Collection) {
	completed := time.Now()
	if collection.Outcome == evidence.CollectionComplete {
		deadline, _ := ctx.Deadline()
		if ctx.Err() != nil || !completed.Before(deadline) {
			collection.Outcome = contextOutcome(ctx, context.DeadlineExceeded)
		}
	}
	collection.Interval.CompletedAt = completed.UTC()
}

func projectPage[T any](raw []byte, request Request, project projection[T], collected time.Time) (adapter.Page[T], error) {
	options := adapter.ProjectionOptions{
		Origin:      request.Scope.Origin,
		Contract:    request.Contract,
		CollectedAt: collected,
		Limits:      request.Projection,
	}
	if request.Scope.Action == evidence.ReadList {
		return project.list(raw, options)
	}
	value, err := project.one(raw, options)
	if err != nil {
		return adapter.Page[T]{}, err
	}
	return adapter.Page[T]{Observations: []T{value}}, nil
}

// A UID and a namespaced name must each be unique in the LIST snapshot.
type candidateKey struct {
	uid, namespace, name string
}

// admit checks one page against the scope and limits. A bad page cannot discard
// earlier admitted facts. The caller stops collection on any failure.
func admit[T any](
	page adapter.Page[T],
	request Request,
	project projection[T],
	seen map[candidateKey]bool,
	count, retained int,
) (int, evidence.CollectionOutcome) {
	if len(page.Observations) > request.Limits.MaxCandidates-count {
		return 0, evidence.CollectionSizeLimit
	}
	size := 0
	for _, value := range page.Observations {
		id := project.reference(value).Identity
		uid, name := candidateKey{uid: id.UID}, candidateKey{namespace: id.Namespace, name: id.Name}
		if !inScope(id, request.Scope, project.kind) || seen[uid] || seen[name] {
			return 0, evidence.CollectionInvalid
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			return 0, evidence.CollectionInvalid
		}
		if len(encoded) > request.Limits.MaxRetainedBytes-retained-size {
			return 0, evidence.CollectionSizeLimit
		}
		size += len(encoded)
		seen[uid], seen[name] = true, true
	}
	return size, evidence.CollectionComplete
}

// inScope reports whether an observed identity lies within the declared scope.
func inScope(id evidence.Identity, scope evidence.Scope, kind string) bool {
	if id.Origin != scope.Origin || id.Group != scope.Group || id.Kind != kind {
		return false
	}
	if scope.Namespace != "" && id.Namespace != scope.Namespace {
		return false
	}
	return scope.Name == "" || id.Name == scope.Name
}

func identityParts(id evidence.Identity) []string {
	return []string{id.Origin, id.Group, id.Kind, id.Namespace, id.Name, id.UID}
}
