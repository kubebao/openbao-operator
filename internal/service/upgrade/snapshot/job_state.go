package snapshot

import (
	"context"
	"fmt"

	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
)

// ReadJob returns only Jobs managed by this cluster. A missing Job
// has no result. Transport errors and ownership conflicts block progress.
func ReadJob(ctx context.Context, reader client.Reader, cluster *api.OpenBaoCluster, name string) (*batchv1.Job, error) {
	job, err := opslifecycle.ReadManagedJob(ctx, reader, client.ObjectKey{Namespace: cluster.Namespace, Name: name}, cluster, api.GroupVersion.WithKind("OpenBaoCluster"), "observe pre-upgrade backup")
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get backup job %s: %w", name, err)
	}
	return job, nil
}
