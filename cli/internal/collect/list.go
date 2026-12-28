package collect

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/kubebao/openbao-operator/cli/internal/evidence"
	"github.com/kubebao/openbao-operator/client/diagnose"
	shared "github.com/kubebao/openbao-operator/client/evidence"
)

// List reads OpenBaoClusters in the selected namespace, or in every namespace, after API selection.
// The snapshot retains one analysis input per cluster, sorted by namespace and name.
// A partial list keeps the clusters that were read and reports an incomplete result.
func (c *Client) List(ctx context.Context, allNamespaces bool) evidence.Snapshot {
	list := evidence.Snapshot{SchemaVersion: "v1", ResultCode: "completed", StartedAt: time.Now().UTC(), Collection: []evidence.Step{}}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	if c.contract != "" || c.selectAPI(ctx, &list) {
		c.list(ctx, &list, allNamespaces)
	}
	list.Target = c.target
	if allNamespaces {
		list.Target.Namespace = ""
	}
	list.CompletedAt = time.Now().UTC()
	return list
}

func (c *Client) list(ctx context.Context, list *evidence.Snapshot, allNamespaces bool) {
	request := c.request(c.contract, c.target.APIGroup, "v1alpha1", "openbaoclusters", shared.ReadList)
	if allNamespaces {
		request.Scope.Namespace, request.AllowAllNamespaces = "", true
	}
	result, err := c.shared.Clusters(ctx, request)
	if err != nil {
		list.ResultCode = "incomplete"
		return
	}
	list.Collection = append(list.Collection, evidence.ReadStep(result.Collection, nil))
	if result.Collection.Outcome != shared.CollectionComplete {
		list.ResultCode = "incomplete"
	}
	capture := &diagnose.Capture{}
	for _, cluster := range result.Observations {
		capture.Clusters = append(capture.Clusters, diagnose.ClusterInput{
			Subject: cluster.Reference.Identity, Observation: &cluster, Collection: result.Collection,
		})
	}
	slices.SortFunc(capture.Clusters, func(a, b diagnose.ClusterInput) int {
		return cmp.Or(cmp.Compare(a.Subject.Namespace, b.Subject.Namespace), cmp.Compare(a.Subject.Name, b.Subject.Name))
	})
	list.NormalizedEvidence = capture
}
