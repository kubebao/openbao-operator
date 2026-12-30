package workload

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func TestDataClaimPoolUsesRecordedRevisions(t *testing.T) {
	c := &api.OpenBaoCluster{}
	c.Name = "db"
	c.Status.BlueGreen = &api.BlueGreenStatus{BlueRevision: "blue", GreenRevision: "green", Phase: api.PhaseCleanup}
	for _, check := range []struct {
		name, pool string
		ordinal    int64
	}{
		{"data-db-blue-12", constants.LabelValueOpenBaoWorkloadPoolVoter, 12},
		{"data-db-green-0", constants.LabelValueOpenBaoWorkloadPoolVoter, 0},
		{"data-db-read-4", constants.LabelValueOpenBaoWorkloadPoolReadReplica, 4},
		{"data-db-0", "", 0}, {"data-db-read-01", "", 0}, {"data-db-other-4", "", 0}, {"data-db-blue--1", "", 0},
	} {
		got, ordinal := DataClaimPool(c, check.name)
		require.Equal(t, check.pool, got, check.name)
		require.Equal(t, check.ordinal, ordinal, check.name)
	}
}

func TestResolveReaderStorage(t *testing.T) {
	c := &api.OpenBaoCluster{}
	c.Spec.Storage = api.StorageConfig{Size: "12Gi", StorageClassName: ptr.To("fast")}
	c.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 1}
	const pool = constants.LabelValueOpenBaoWorkloadPoolReadReplica
	request, err := ResolveDataStorage(&c.Spec, pool)
	require.NoError(t, err)
	require.Equal(t, "fast", request.ClassName)
	c.Spec.ReadReplicas.Storage = &api.ReadReplicaStorageConfig{
		Size: ptr.To(resource.MustParse("12288Mi")), StorageClassName: ptr.To(""),
	}
	same, err := ResolveDataStorage(&c.Spec, pool)
	require.NoError(t, err)
	require.True(t, same.Size.Equal(request.Size))
	require.Equal(t, request.ClassName, same.ClassName)
	c.Spec.ReadReplicas.Storage.StorageClassName = ptr.To("other")
	different, err := ResolveDataStorage(&c.Spec, pool)
	require.NoError(t, err)
	require.Equal(t, "other", different.ClassName)
	voter, field := StorageClass(&c.Spec, constants.LabelValueOpenBaoWorkloadPoolVoter)
	require.Equal(t, "fast", voter)
	require.Equal(t, request.ClassField, field)
	require.Equal(t, request.ClassField, same.ClassField)
	require.NotEqual(t, request.SizeField, same.SizeField)
	c.Spec.ReadReplicas.Storage.Size = ptr.To(resource.MustParse("11Gi"))
	_, err = ResolveDataStorage(&c.Spec, pool)
	require.ErrorContains(t, err, "cannot be smaller")
}
