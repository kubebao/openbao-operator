package rolling

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	controllermetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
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

func TestStepDownFailureReportingAfterLostStatusReply(t *testing.T) {
	for _, test := range []struct {
		name      string
		code      int
		committed bool
	}{
		{"committed", http.StatusForbidden, true},
		{"unconfirmed", http.StatusUnauthorized, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			cluster := retryExecutionCluster()
			cluster.Namespace = "failure-" + test.name
			cluster.Status.Upgrade.Failure = nil
			cluster.Status.Upgrade.Inputs = &openbaov1alpha1.RollingUpgradeInputs{Replicas: 3}
			base := fake.NewClientBuilder().WithScheme(newSchemeWithRBAC()).WithStatusSubresource(cluster).WithObjects(withoutUpgradeStatus(cluster)).Build()
			seedUpgradeStatus(t, base, cluster)
			observed := cluster.Status.Upgrade.DeepCopy()
			recorder := events.NewFakeRecorder(2)
			writes := 0
			writer := interceptor.NewClient(base, interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					writes++
					if test.committed {
						require.NoError(t, c.SubResource(sub).Patch(ctx, obj, patch, opts...))
					}
					return context.DeadlineExceeded
				},
			})
			m := &Manager{reader: base, recorder: recorder, adminOpsMutator: testAdminOpsMutator(writer)}
			before := lifecycleMetric(t, "openbao_upgrade_failure_total", cluster.Namespace)
			result := portworkload.VoterRollout{SteppingDown: "execution-2", StepDownError: portopenbao.NewAPIError("step-down", test.code, nil)}
			done, err := m.verifyVoterProgress(ctx, testLogger(), cluster, nil, result)
			require.False(t, done)
			require.ErrorIs(t, err, result.StepDownError)
			require.Equal(t, upgrade.ReasonStepDownFailed, cluster.Status.Upgrade.Failure.Reason)
			m.recordUpgradeFailure(ctx, testLogger(), cluster, observed, upgrade.ReasonStepDownFailed, err.Error(), "lost status reply")
			require.Equal(t, 1, writes)
			if test.committed {
				expectEventContains(t, recorder, corev1.EventTypeWarning, upgrade.ReasonStepDownFailed)
				before++
			}
			require.Empty(t, recorder.Events)
			require.Equal(t, before, lifecycleMetric(t, "openbao_upgrade_failure_total", cluster.Namespace))
		})
	}
}
