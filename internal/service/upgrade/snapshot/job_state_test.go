package snapshot

import (
	"testing"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
)

func TestReadJob(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, batchv1.AddToScheme(scheme))
	cluster := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "test", UID: "original"}}
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "snapshot", Namespace: cluster.Namespace, UID: "job"}}
	require.NoError(t, opslifecycle.PrepareManagedJobOwner(job, cluster, scheme))
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(job).Build()

	missing, err := ReadJob(t.Context(), reader, cluster, "missing")
	require.NoError(t, err)
	require.Nil(t, missing)
	owned, err := ReadJob(t.Context(), reader, cluster, job.Name)
	require.NoError(t, err)
	require.NotNil(t, owned)
	require.Equal(t, job.UID, owned.UID)

	cluster.UID = "replacement"
	stale, err := ReadJob(t.Context(), reader, cluster, job.Name)
	require.Error(t, err)
	require.Nil(t, stale)
}
