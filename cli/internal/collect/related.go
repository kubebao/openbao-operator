package collect

import (
	"context"
	"time"

	"github.com/kubebao/openbao-operator/cli/internal/evidence"
	"github.com/kubebao/openbao-operator/client/adapter"
	clientcollect "github.com/kubebao/openbao-operator/client/collect"
	"github.com/kubebao/openbao-operator/client/diagnose"
	shared "github.com/kubebao/openbao-operator/client/evidence"
)

func (c *Client) CollectDiagnostic(ctx context.Context) evidence.Snapshot {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	snapshot := c.Collect(ctx)
	if snapshot.NormalizedEvidence == nil {
		return snapshot
	}
	input := &snapshot.NormalizedEvidence.Clusters[0]
	sets := c.request(adapter.KubernetesAppsV1, "apps", "v1", "statefulsets", shared.ReadList)
	pods := c.request(adapter.KubernetesCoreV1, "", "v1", "pods", shared.ReadList)
	restores := c.request(c.contract, c.target.APIGroup, "v1alpha1", "openbaorestores", shared.ReadList)
	sets.Scope.Selector, pods.Scope.Selector = "openbao.org/cluster="+c.target.Name, "openbao.org/cluster="+c.target.Name
	limits := sets.Limits
	limits.MaxPages, limits.MaxCandidates, limits.MaxBytes, limits.MaxRetainedBytes = 64, 3*maxCandidates, 48*1024*1024, 48*1024*1024
	result, err := c.shared.Related(
		ctx,
		*input.Observation,
		clientcollect.RelatedPlan{StatefulSets: &sets, Pods: &pods, Restores: &restores, Verify: c.clusterRequest(), Limits: limits},
	)
	if err != nil {
		snapshot.ResultCode = "incomplete"
		snapshot.CompletedAt = time.Now().UTC()
		return snapshot
	}
	input.Verification = &result.Verification
	if result.StatefulSets != nil {
		input.StatefulSets = &diagnose.ResourceInput[shared.StatefulSet]{
			Collection:   result.StatefulSets.Collection,
			Observations: result.StatefulSets.Observations,
		}
	}
	if result.Pods != nil {
		input.Pods = &diagnose.ResourceInput[shared.Pod]{
			Collection:   result.Pods.Collection,
			Observations: result.Pods.Observations,
		}
	}
	if result.Restores != nil {
		input.Restores = &diagnose.ResourceInput[shared.Restore]{
			Collection:   result.Restores.Collection,
			Observations: result.Restores.Observations,
		}
	}
	snapshot.Collection = append(snapshot.Collection, RelatedSteps(result)...)
	snapshot.Related = projectRelated(result)
	snapshot.ResultCode = evidence.DiagnosticResult(result.Outcome == shared.CollectionComplete, result.Verification.State)
	snapshot.CompletedAt = time.Now().UTC()
	return snapshot
}

// RelatedSteps projects the bounded workload, restore and verification reads
// for both diagnostic reports and read-only control observation.
func RelatedSteps(result clientcollect.RelatedResult) []evidence.Step {
	var steps []evidence.Step
	for _, read := range []*shared.Collection{
		relatedRead(result.StatefulSets), relatedRead(result.Pods), relatedRead(result.Restores),
	} {
		if read != nil {
			steps = append(steps, evidence.ReadStep(*read, nil))
		}
	}
	if result.Verification.Read.Outcome == "" {
		return steps
	}
	return append(steps, evidence.VerificationStep(result.Verification))
}

func relatedRead[T any](read *clientcollect.Result[T]) *shared.Collection {
	if read == nil {
		return nil
	}
	return &read.Collection
}
