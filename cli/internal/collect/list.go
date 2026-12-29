package collect

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/kubebao/openbao-operator/cli/internal/evidence"
	shared "github.com/kubebao/openbao-operator/client/evidence"
)

// Inventory retains all usable rows from the requested scope.
type Inventory struct {
	evidence.Read
	Clusters []shared.Cluster
}

// List reads OpenBaoClusters in the selected namespace, or in every namespace, after API selection.
// A partial list keeps the clusters that were read and reports an incomplete result.
func (c *Client) List(ctx context.Context, allNamespaces bool) Inventory {
	list := Inventory{
		Read: evidence.Read{
			SchemaVersion: "v2",
			ResultCode:    "completed",
			StartedAt:     time.Now().UTC(),
			Collection:    []evidence.Step{},
		},
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	if c.contract != "" || c.selectAPI(ctx, &list.Read) {
		c.list(ctx, &list, allNamespaces)
	}
	list.Target = c.target
	if allNamespaces {
		list.Target.Namespace = ""
	}
	list.CompletedAt = time.Now().UTC()
	return list
}

func (c *Client) list(ctx context.Context, list *Inventory, allNamespaces bool) {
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
	list.Clusters = result.Observations
	slices.SortFunc(list.Clusters, func(a, b shared.Cluster) int {
		left, right := a.Reference.Identity, b.Reference.Identity
		return cmp.Or(cmp.Compare(left.Namespace, right.Namespace), cmp.Compare(left.Name, right.Name))
	})
}
