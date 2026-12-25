package resourceownership

import (
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

func TestRecordsClusterHistory(t *testing.T) {
	const earlier = "earlier-uid"
	cluster := &openbaov1alpha1.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "default", UID: "cluster-uid"}}
	noController := func(s *appsv1.StatefulSet) { s.OwnerReferences = nil }
	staleController := func(s *appsv1.StatefulSet) { s.OwnerReferences[0].UID = earlier }
	wrongKind := func(s *appsv1.StatefulSet) { s.OwnerReferences[0].Kind = "OpenBaoRestore" }
	wrongName := func(s *appsv1.StatefulSet) { s.OwnerReferences[0].Name = "other" }
	noAnnotation := func(s *appsv1.StatefulSet) { s.Annotations = nil }
	staleAnnotation := func(s *appsv1.StatefulSet) { s.Annotations[constants.AnnotationOpenBaoOwnerUID] = earlier }
	emptyAnnotation := func(s *appsv1.StatefulSet) { s.Annotations[constants.AnnotationOpenBaoOwnerUID] = "" }
	labels := func(values map[string]string) func(*appsv1.StatefulSet) {
		return func(s *appsv1.StatefulSet) { s.Labels = values }
	}
	const managedBy = constants.LabelValueAppManagedByOpenBaoOperator

	for _, tt := range []struct {
		name     string
		change   []func(*appsv1.StatefulSet)
		recorded bool
		conflict bool
	}{
		{name: "both owner records", recorded: true},
		{name: "both owner records without labels", change: []func(*appsv1.StatefulSet){labels(nil)}, recorded: true},
		{name: "legacy", change: []func(*appsv1.StatefulSet){noAnnotation}, recorded: true},
		{name: "legacy with only the required labels", recorded: true, change: []func(*appsv1.StatefulSet){noAnnotation,
			labels(map[string]string{constants.LabelAppManagedBy: managedBy, constants.LabelOpenBaoCluster: "cluster"})}},

		{name: "stale controller", change: []func(*appsv1.StatefulSet){staleController}, conflict: true},
		{name: "stale annotation", change: []func(*appsv1.StatefulSet){staleAnnotation}, conflict: true},
		{name: "stale annotation without labels", change: []func(*appsv1.StatefulSet){staleAnnotation, labels(nil)}, conflict: true},
		{name: "empty annotation", change: []func(*appsv1.StatefulSet){emptyAnnotation}, conflict: true},
		{name: "annotation only", change: []func(*appsv1.StatefulSet){noController, labels(nil)}, conflict: true},
		{name: "wrong controller kind", change: []func(*appsv1.StatefulSet){wrongKind}, conflict: true},
		{name: "wrong controller name", change: []func(*appsv1.StatefulSet){wrongName}, conflict: true},
		{name: "legacy with wrong controller kind", change: []func(*appsv1.StatefulSet){noAnnotation, wrongKind}, conflict: true},
		{name: "legacy managed for another cluster", conflict: true, change: []func(*appsv1.StatefulSet){noAnnotation,
			labels(map[string]string{constants.LabelAppManagedBy: managedBy, constants.LabelOpenBaoCluster: "other"})}},

		{name: "earlier cluster", change: []func(*appsv1.StatefulSet){staleController, staleAnnotation}},
		{name: "earlier legacy cluster", change: []func(*appsv1.StatefulSet){staleController, noAnnotation}},
		{name: "labels only", change: []func(*appsv1.StatefulSet){noController, noAnnotation}},
		{name: "controller only", change: []func(*appsv1.StatefulSet){noAnnotation, labels(nil)}},
		{name: "controller and managed-by label", change: []func(*appsv1.StatefulSet){noAnnotation,
			labels(map[string]string{constants.LabelAppManagedBy: managedBy})}},
		{name: "controller and cluster label", change: []func(*appsv1.StatefulSet){noAnnotation,
			labels(map[string]string{constants.LabelOpenBaoCluster: "cluster"})}},
		{name: "controller managed by another tool", change: []func(*appsv1.StatefulSet){noAnnotation,
			labels(map[string]string{constants.LabelAppManagedBy: "other", constants.LabelOpenBaoCluster: "cluster"})}},
		{name: "no records", change: []func(*appsv1.StatefulSet){noController, noAnnotation, labels(nil)}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			set := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
				Name: "pool", Namespace: cluster.Namespace, Labels: resourceidentity.Labels(cluster),
				OwnerReferences: []metav1.OwnerReference{
					*metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))},
				Annotations: map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)},
			}}
			for _, change := range tt.change {
				change(set)
			}
			before := set.DeepCopy()
			recorded, err := RecordsClusterHistory(set, cluster)
			require.Equal(t, tt.recorded, recorded)
			require.Equal(t, before, set)
			if tt.conflict {
				require.ErrorContains(t, err, "StatefulSet default/pool has conflicting or incomplete ownership records")
				return
			}
			require.NoError(t, err)
		})
	}
}
