package workload

import (
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/utils/ptr"
)

func TestRollingTargetServiceLinks(t *testing.T) {
	sts := &appsv1.StatefulSet{}
	sts.Spec.Replicas = ptr.To(int32(1))
	managed, err := RollingTarget(sts)
	require.NoError(t, err)

	// Resume enables service links. Ordinary reconciliation omits the field.
	pod := &sts.Spec.Template.Spec
	pod.EnableServiceLinks = ptr.To(true)
	resumed, err := RollingTarget(sts)
	require.NoError(t, err)
	require.Equal(t, managed, resumed)
	require.Equal(t, ptr.To(true), pod.EnableServiceLinks)

	pod.EnableServiceLinks = ptr.To(false)
	restricted, err := RollingTarget(sts)
	require.NoError(t, err)
	require.NotEqual(t, managed, restricted)
}
