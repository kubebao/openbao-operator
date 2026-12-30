package workload

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func TestVoterRevisionRule(t *testing.T) {
	_, cluster, rolling, _ := voterTemplateFixture(t)
	rolling.Name = "bao-17"
	marker := rolling.Annotations[constants.AnnotationVoterRolloutTemplate]
	frozen := rolling.DeepCopy()
	*frozen.Spec.UpdateStrategy.RollingUpdate.Partition = 3
	frozen.Status.Replicas, frozen.Status.CurrentReplicas, frozen.Status.ReadyReplicas = 3, 3, 3
	frozen.Annotations[constants.AnnotationVoterRolloutTemplate] = deferredVoterTemplate + marker
	onDelete := rolling.DeepCopy()
	onDelete.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
	blueGreen := cluster.DeepCopy()
	blueGreen.Status.AcceptedUpgradeStrategy = api.UpdateStrategyBlueGreen
	repair := onDelete.DeepCopy()
	repair.Annotations[constants.AnnotationVoterTemplateRepair] = marker
	retry := onDelete.DeepCopy()
	retry.Annotations[constants.AnnotationVoterRetryHold] = voterRetryHoldValue
	retry.Annotations[constants.AnnotationVoterRetryReset] = "checkpoint"

	replace := voterDisruption{target: "bao-17-1", replacing: true}
	unavailable := replace
	unavailable.retryPod = &corev1.Pod{}
	ready := replace
	ready.retryPod = &corev1.Pod{Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}

	// Each entry gives the required revision for ordinals 0, 1 and 2.
	// An empty entry leaves the revision unrestricted.
	allUpdated := [3]string{"new", "new", "new"}
	higherUpdated := [3]string{"", "", "new"}
	for _, tt := range []struct {
		name    string
		cluster *api.OpenBaoCluster
		set     *appsv1.StatefulSet
		action  voterDisruption
		want    [3]string
	}{
		{"normal replacement", cluster, rolling, replace, higherUpdated},
		{"first ordinal", cluster, rolling, voterDisruption{target: "bao-17-0"}, [3]string{"", "new", "new"}},
		{"last ordinal", cluster, rolling, voterDisruption{target: "bao-17-2"}, [3]string{}},
		{"completion", cluster, rolling, voterDisruption{}, allUpdated},
		{"repair", cluster, repair, replace, [3]string{}},
		{"repair completion", cluster, repair, voterDisruption{}, allUpdated},
		{"BlueGreen OnDelete", blueGreen, onDelete, replace, [3]string{}},
		{"BlueGreen rolling", blueGreen, rolling, replace, higherUpdated},
		{"retained promotion", cluster, frozen, replace, [3]string{"old", "old", "old"}},
		{"promotion without replacement", cluster, frozen, voterDisruption{target: replace.target}, higherUpdated},
		{"promotion completion", cluster, frozen, voterDisruption{}, allUpdated},
		{"unavailable retry", cluster, retry, unavailable, [3]string{}},
		{"ready retry", cluster, retry, ready, higherUpdated},
		{"ready retry takes precedence over BlueGreen", blueGreen, retry, ready, higherUpdated},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rule, err := tt.action.revisionRule(tt.cluster, tt.set)
			require.NoError(t, err)
			for ordinal, want := range tt.want {
				name := fmt.Sprintf("%s-%d", tt.set.Name, ordinal)
				for _, revision := range []string{"old", "new", ""} {
					live := &corev1.Pod{Spec: *tt.set.Spec.Template.Spec.DeepCopy()}
					live.Name = name
					live.Labels = map[string]string{appsv1.StatefulSetRevisionLabel: revision}
					err := rule.check(tt.set, int32(ordinal), live)
					require.Equal(t, want == "" || want == revision, err == nil, "%s revision %q: %v", name, revision, err)
					if want == "new" && revision == want {
						live.Spec.Containers[0].Image += "-different"
						require.ErrorContains(t, rule.check(tt.set, int32(ordinal), live), "published image")
					}
				}
			}
		})
	}
}

func TestVoterRevisionRuleRejectsInvalidTargetBeforePodReads(t *testing.T) {
	_, cluster, sts, _ := voterTemplateFixture(t)
	// A premature Pod read returns NotFound instead of the validation error.
	reader := fake.NewClientBuilder().Build()
	for _, target := range []string{"bao", "other-1", "bao--1", "bao-+1", "bao-01", "bao-3", "bao-4294967297"} {
		_, err := observeVoterPods(t.Context(), reader, cluster, sts, voterDisruption{target: target})
		require.ErrorContains(t, err, "outside the voter StatefulSet", target)
	}

	action := voterDisruption{target: "other-1", retryPod: &corev1.Pod{}}
	_, err := observeVoterPods(t.Context(), reader, cluster, sts, action)
	require.ErrorContains(t, err, "retry hold and checkpoint")
	sts.Generation++
	_, err = observeVoterPods(t.Context(), reader, cluster, sts, action)
	require.ErrorContains(t, err, "has not observed")
}
