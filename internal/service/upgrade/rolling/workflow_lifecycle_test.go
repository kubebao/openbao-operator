package rolling

import (
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	controllermetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

func TestRollingRetryWaitRestoresFailedGauge(t *testing.T) {
	cluster, _ := rollingLifecycleObjects(true)
	cluster.Namespace = "failure-wait"
	cluster.Status.Initialized = true
	cluster.Status.Upgrade.Failure = &openbaov1alpha1.ControllerErrorStatus{Reason: upgrade.ReasonUpgradeFailed}
	upgrade.NewMetrics(cluster.Namespace, cluster.Name).SetStatus(upgrade.UpgradeStatusRunning)
	before := lifecycleMetric(t, "openbao_upgrade_failure_total", cluster.Namespace)
	_, err := (&Manager{}).Reconcile(t.Context(), logr.Discard(), cluster)
	require.NoError(t, err)
	require.EqualValues(t, upgrade.UpgradeStatusFailed, lifecycleMetric(t, "openbao_upgrade_status", cluster.Namespace))
	require.Equal(t, before, lifecycleMetric(t, "openbao_upgrade_failure_total", cluster.Namespace))
}

func rollingLifecycleObjects(completing bool) (*openbaov1alpha1.OpenBaoCluster, []client.Object) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{UID: "cluster", Name: "lifecycle-cluster"},
		Spec:       openbaov1alpha1.OpenBaoClusterSpec{Version: "2.6.2", Replicas: 1},
		Status:     openbaov1alpha1.OpenBaoClusterStatus{CurrentVersion: "2.6.1"},
	}
	if completing {
		startedAt := metav1.NewTime(time.Now().Add(-time.Minute))
		cluster.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{
			FromVersion: "2.6.1", TargetVersion: "2.6.2", StartedAt: &startedAt,
		}
	}
	meta := rollingTestPool(cluster)
	meta.Annotations = map[string]string{constants.AnnotationClusterGeneration: "0"}
	sts := &appsv1.StatefulSet{
		ObjectMeta: meta,
		Spec:       appsv1.StatefulSetSpec{Replicas: ptr.To(cluster.Spec.Replicas)},
		Status:     appsv1.StatefulSetStatus{ReadyReplicas: 1, UpdatedReplicas: 1, CurrentRevision: "updated", UpdateRevision: "updated"},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: cluster.Name + "-0", Labels: map[string]string{
			constants.LabelAppInstance: cluster.Name, constants.LabelAppName: constants.LabelValueAppNameOpenBao,
			constants.LabelAppManagedBy: constants.LabelValueAppManagedByOpenBaoOperator, appsv1.StatefulSetRevisionLabel: "updated",
		}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
	ca := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: cluster.Name + constants.SuffixTLSCA}, Data: map[string][]byte{"ca.crt": []byte("test-ca")}}
	return cluster, []client.Object{sts, pod, ca}
}

func lifecycleMetric(t *testing.T, metricName, namespace string) float64 {
	t.Helper()
	families, err := controllermetrics.Registry.Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() != metricName {
			continue
		}
		for _, metric := range family.Metric {
			var ns, strategy string
			for _, label := range metric.Label {
				switch label.GetName() {
				case "namespace":
					ns = label.GetValue()
				case "strategy":
					strategy = label.GetValue()
				}
			}
			if ns != namespace {
				continue
			}
			if metric.Gauge != nil {
				return metric.GetGauge().GetValue()
			}
			require.Equal(t, string(openbaov1alpha1.UpdateStrategyRollingUpdate), strategy)
			return metric.GetCounter().GetValue()
		}
	}
	return 0
}
