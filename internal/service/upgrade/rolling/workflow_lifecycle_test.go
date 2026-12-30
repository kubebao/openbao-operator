package rolling

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	controllermetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	openbaoapi "github.com/kubebao/openbao-operator/internal/platform/testutil/openbao"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

const lifecycleStatusWrite = "status-write"

func TestRollingLifecyclePersistenceOrdering(t *testing.T) {
	const partitionWrite = "partition"
	t.Parallel()
	for _, completing := range []bool{false, true} {
		operation := "start"
		if completing {
			operation = "complete"
		}
		for _, failure := range []string{"none", partitionWrite, lifecycleStatusWrite, "read-back"} {
			if completing && failure == partitionWrite {
				continue
			}
			t.Run(operation+"/"+failure, func(t *testing.T) {
				t.Parallel()
				cluster, objects := rollingLifecycleObjects(completing)
				if completing {
					completedAt := metav1.Now()
					cluster.Status.Upgrade.CompletedAt = &completedAt
					cluster.Status.CurrentVersion = cluster.Status.Upgrade.TargetVersion
				}
				cluster.Namespace = operation + "-" + failure
				for _, obj := range objects {
					obj.SetNamespace(cluster.Namespace)
				}
				base := fake.NewClientBuilder().WithScheme(newRollingEventTestScheme(t)).
					WithObjects(append(objects, withoutUpgradeStatus(cluster))...).
					WithStatusSubresource(&openbaov1alpha1.OpenBaoCluster{}).Build()
				if completing {
					seedUpgradeStatus(t, base, cluster)
				}
				recorder := events.NewFakeRecorder(10)
				metricName := "openbao_upgrade_total"
				if completing {
					metricName = "openbao_upgrade_success_total"
				}
				before := lifecycleMetric(t, metricName, cluster.Namespace)
				var writes []string
				applied := false
				writeErr := errors.New("injected lifecycle write failure")
				assertNotReported := func() {
					t.Helper()
					require.Empty(t, recorder.Events, "events must follow successful persistence and read-back")
					require.Equal(t, before, lifecycleMetric(t, metricName, cluster.Namespace))
				}
				recordStatusWrite := func(write func() error) error {
					writes = append(writes, lifecycleStatusWrite)
					assertNotReported()
					if failure == lifecycleStatusWrite {
						return writeErr
					}
					err := write()
					applied = err == nil
					return err
				}
				c := interceptor.NewClient(base, interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						writes = append(writes, partitionWrite)
						assertNotReported()
						if failure == partitionWrite {
							return writeErr
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
					SubResourceApply: func(ctx context.Context, c client.Client, subresource string, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
						return recordStatusWrite(func() error { return c.SubResource(subresource).Apply(ctx, obj, opts...) })
					},
					SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						return recordStatusWrite(func() error { return c.SubResource(subresource).Patch(ctx, obj, patch, opts...) })
					},
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, ok := obj.(*openbaov1alpha1.OpenBaoCluster); ok && applied {
							writes = append(writes, "read-back")
							assertNotReported()
							if failure == "read-back" {
								return writeErr
							}
						}
						return c.Get(ctx, key, obj, opts...)
					},
				})
				manager := &Manager{
					client: c, reader: c, recorder: recorder, adminOpsMutator: testAdminOpsMutator(c),
					clientFactory: func(portopenbao.ClientConfig) (portopenbao.ClusterActions, error) {
						return &openbaoapi.MockClusterActions{IsHealthyFunc: func(context.Context) (bool, error) { return true, nil }}, nil
					},
				}
				var err error
				if completing {
					_, err = manager.finishPublishedUpgrade(t.Context(), logr.Discard(), cluster)
				} else {
					err = manager.startUpgradeExecutionIfNeeded(t.Context(), logr.Discard(), cluster, "")
				}
				if failure != "none" {
					require.ErrorIs(t, err, writeErr)
					assertNotReported()
				} else {
					require.NoError(t, err)
					require.Equal(t, before+1, lifecycleMetric(t, metricName, cluster.Namespace))
					reason := upgrade.ReasonUpgradeStarted
					if completing {
						reason = upgrade.ReasonUpgradeComplete
					}
					expectEventContains(t, recorder, reason, "2.6.1", "2.6.2")
					require.Empty(t, recorder.Events)
				}
				wantWrites := []string{partitionWrite}
				if completing {
					wantWrites = nil
				}
				if failure != partitionWrite {
					wantWrites = append(wantWrites, lifecycleStatusWrite)
					if failure != lifecycleStatusWrite {
						wantWrites = append(wantWrites, "read-back")
					}
				}
				require.Equal(t, wantWrites, writes)
				stored := &openbaov1alpha1.OpenBaoCluster{}
				require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(cluster), stored))
				if applied == completing {
					require.Nil(t, stored.Status.Upgrade)
				} else {
					require.NotNil(t, stored.Status.Upgrade)
					if !completing {
						require.NotEmpty(t, stored.Status.Upgrade.ExecutionID)
					}
					require.Equal(t, "2.6.1", stored.Status.Upgrade.FromVersion)
					require.Equal(t, "2.6.2", stored.Status.Upgrade.TargetVersion)
				}
				require.Equal(t, cluster.Status.CurrentVersion, stored.Status.CurrentVersion, "the status controller owns the observed version")
			})
		}
	}
}

func TestRollingFailureReporting(t *testing.T) {
	for _, tc := range []struct {
		name     string
		writeErr error
		reported bool
	}{
		{"accepted", nil, true},
		{"rejected", rollingAttemptChanged(), false},
		{"read-back", fmt.Errorf("read cluster: %w", adminops.ErrStatusReadBack), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster, _ := rollingLifecycleObjects(true)
			cluster.Namespace = "failure-" + tc.name
			upgrade.NewMetrics(cluster.Namespace, cluster.Name).SetStatus(upgrade.UpgradeStatusRunning)
			const failureMetric = "openbao_upgrade_failure_total"
			before := lifecycleMetric(t, failureMetric, cluster.Namespace)
			audits := 0
			logger := funcr.NewJSON(func(line string) {
				var fields map[string]any
				require.NoError(t, json.Unmarshal([]byte(line), &fields))
				if fields["event_type"] == logging.EventUpgradeFailed {
					audits++
				}
			}, funcr.Options{})
			m := &Manager{adminOpsMutator: func(
				context.Context, *openbaov1alpha1.OpenBaoCluster, func(*openbaov1alpha1.OpenBaoCluster) error, adminops.OwnershipPolicy,
			) error {
				require.Zero(t, audits)
				require.Equal(t, before, lifecycleMetric(t, failureMetric, cluster.Namespace))
				return tc.writeErr
			}}
			m.recordUpgradeFailure(t.Context(), logger, cluster, cluster.Status.Upgrade.DeepCopy(), upgrade.ReasonUpgradeFailed, "step failed", "write failed")
			status := lifecycleMetric(t, "openbao_upgrade_status", cluster.Namespace)
			failures := lifecycleMetric(t, failureMetric, cluster.Namespace) - before
			if tc.reported {
				require.EqualValues(t, upgrade.UpgradeStatusFailed, status)
				require.EqualValues(t, 1, failures)
				require.Equal(t, 1, audits)
			} else {
				require.EqualValues(t, upgrade.UpgradeStatusRunning, status)
				require.Zero(t, failures)
				require.Zero(t, audits)
			}
		})
	}
}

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

func TestRollingExecutionCheckpointFailurePreventsExecutorEffects(t *testing.T) {
	for _, failure := range []string{"none", "preparation-write", "preparation-pruned", lifecycleStatusWrite, "read-back", "identity-pruned"} {
		t.Run(failure, func(t *testing.T) {
			cluster, objects := rollingLifecycleObjects(false)
			cluster.UID = "checkpoint-cluster"
			cluster.Spec.Replicas = 3
			cluster.Status.Initialized = true
			cluster.Spec.Upgrade = &openbaov1alpha1.UpgradeConfig{Image: "executor:test", JWTAuthRole: "upgrade"}
			sts := objects[0].(*appsv1.StatefulSet)
			sts.Spec.Replicas = ptr.To(cluster.Spec.Replicas)
			setStartPublication(cluster, sts)
			pod := objects[1].(*corev1.Pod)
			pod.Spec.Containers = []corev1.Container{{Name: constants.ContainerBao, Image: "old"}}
			pod.Labels[portopenbao.LabelActive] = "false"
			pod.Labels[appsv1.StatefulSetRevisionLabel] = oldRaftRevision
			for ordinal := 1; ordinal < 3; ordinal++ {
				sibling := pod.DeepCopy()
				sibling.Name = fmt.Sprintf("%s-%d", cluster.Name, ordinal)
				if ordinal == 2 {
					sibling.Labels[portopenbao.LabelActive] = "true"
				}
				objects = append(objects, sibling)
			}
			adoptRetryResetObjects(cluster, sts, objects[1:]...)
			base := fake.NewClientBuilder().WithScheme(newRollingEventTestScheme(t)).
				WithObjects(append(objects, cluster)...).WithStatusSubresource(&openbaov1alpha1.OpenBaoCluster{}).Build()
			writeErr := errors.New("injected execution checkpoint failure")
			applied, published, jobCreates := false, false, 0
			c := interceptor.NewClient(base, interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					checkpoint, ok := obj.(*openbaov1alpha1.OpenBaoCluster)
					if !ok || (checkpoint.Status.RollingPreparation() == nil && checkpoint.Status.Upgrade == nil) {
						return c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
					}
					if failure == "preparation-write" && !published || failure == lifecycleStatusWrite && published {
						return writeErr
					}
					err := c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
					applied = err == nil && published
					return err
				},
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*openbaov1alpha1.OpenBaoCluster); ok && applied && failure == "read-back" {
						return writeErr
					}
					err := c.Get(ctx, key, obj, opts...)
					if current, ok := obj.(*openbaov1alpha1.OpenBaoCluster); ok && err == nil && failure == "preparation-pruned" {
						current.Status.SetRollingPreparation(nil)
					}
					if current, ok := obj.(*openbaov1alpha1.OpenBaoCluster); ok && err == nil && applied && failure == "identity-pruned" && current.Status.Upgrade != nil {
						current.Status.Upgrade.ExecutionID = ""
					}
					return err
				},
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*batchv1.Job); ok {
						jobCreates++
						stored := &openbaov1alpha1.OpenBaoCluster{}
						require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(cluster), stored))
						require.NotEmpty(t, stored.Status.Upgrade.ExecutionID, "attempt checkpoint must precede executor creation")
					}
					return c.Create(ctx, obj, opts...)
				},
			})
			m := newManagerWithClientFactory(c, newRollingEventTestScheme(t), nil,
				func(portopenbao.ClientConfig) (portopenbao.ClusterActions, error) {
					return &openbaoapi.MockClusterActions{
						IsHealthyFunc: func(context.Context) (bool, error) { return true, nil },
						IsLeaderFunc:  func(context.Context) (bool, error) { return true, nil },
					}, nil
				}, nil).WithAdminOpsStatusMutator(testAdminOpsMutator(c)).WithVoterRolloutGuard(renderingRetryGuard{})
			next := publishedCandidate(t, sts)
			publish := next.Publish
			next.Publish = func(ctx context.Context, logger logr.Logger, live *openbaov1alpha1.OpenBaoCluster) (recon.Result, error) {
				require.NotNil(t, live.Status.RollingPreparation())
				require.NotEmpty(t, live.Status.RollingPreparation().Attempt)
				published = true
				return publish(ctx, logger, live)
			}
			_, err := m.WithCandidate(next).Reconcile(t.Context(), logr.Discard(), cluster)
			switch failure {
			case "none":
				require.NoError(t, err)
				require.Equal(t, 1, jobCreates)
			case "preparation-write", "preparation-pruned":
				require.Error(t, err)
				require.False(t, published)
				require.Zero(t, jobCreates)
				require.Nil(t, cluster.Status.Upgrade)
				return
			case "identity-pruned":
				require.ErrorContains(t, err, "execution identity was not persisted")
				require.Zero(t, jobCreates)
				require.NotNil(t, cluster.Status.Upgrade.Failure, "the failure must hold subsequent reconciles")
				_, err = m.Reconcile(t.Context(), logr.Discard(), cluster)
				require.NoError(t, err)
				require.Zero(t, jobCreates)
			default:
				require.ErrorIs(t, err, writeErr)
				require.Zero(t, jobCreates)
			}
			require.True(t, published, "execution failures occur after preparation and publication")
		})
	}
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
