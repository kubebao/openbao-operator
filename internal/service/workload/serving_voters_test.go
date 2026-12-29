package workload

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func servingCluster() *api.OpenBaoCluster {
	cluster := newMinimalCluster("bao", "tenant")
	cluster.UID = "serving-cluster-uid"
	return cluster
}

func servingSet(cluster *api.OpenBaoCluster, revision string) (*appsv1.StatefulSet, *corev1.Pod) {
	sts := newRevisionInferenceStatefulSet(cluster, revision, "openbao:2.7.3", 1)
	sts.Generation = 2
	sts.Status = appsv1.StatefulSetStatus{
		Replicas: 1, ObservedGeneration: 2, ReadyReplicas: 1, UpdatedReplicas: 1, UpdateRevision: "published",
	}
	sts.Spec.UpdateStrategy.Type = appsv1.OnDeleteStatefulSetStrategyType
	pod := newRevisionInferencePod(sts, 0, true)
	pod.UID = types.UID(pod.Name)
	pod.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.UpdateRevision
	return sts, pod
}

func TestObserveServingVotersBootstrap(t *testing.T) {
	t.Parallel()
	cluster := servingCluster()
	cluster.Spec.Replicas = 5
	cluster.Spec.Upgrade = &api.UpgradeConfig{Strategy: api.UpdateStrategyBlueGreen}
	cluster.Status = api.OpenBaoClusterStatus{AcceptedUpgradeStrategy: api.UpdateStrategyBlueGreen}
	initial, voter := servingSet(cluster, "original")
	reader, readPod := servingSet(cluster, "read")
	readPod.Labels[constants.LabelOpenBaoWorkloadPool] = constants.LabelValueOpenBaoWorkloadPoolReadReplica
	require.Equal(t, resourceidentity.ReadReplicaStatefulSetName(cluster), reader.Name)
	edited, candidate := servingSet(cluster, portworkload.ResolveVoterTopology(cluster).BlueRevision)
	for _, tc := range []struct {
		name    string
		objects []client.Object
		known   bool
	}{
		{"before publication", nil, false},
		{"only reader", []client.Object{reader, readPod}, false},
		{"initial set survives a request edit", []client.Object{initial, voter, reader, readPod}, true},
		{"never use the requested name to break a tie", []client.Object{initial, edited, candidate}, false},
		{"two healthy pools", []client.Object{initial, voter, edited, candidate}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ObserveServingVoters(t.Context(), revisionInferenceTestClient(t, tc.objects...), cluster)
			require.NoError(t, err)
			require.Equal(t, tc.known, got.Available())
			if !tc.known {
				require.Nil(t, got.ReadyReplicas)
				require.Empty(t, got.Pods)
				return
			}
			require.Equal(t, initial.UID, got.StatefulSet.UID)
			require.Equal(t, int32(1), got.PublishedReplicas)
			require.Equal(t, voter.UID, got.Pods[0].UID)
			require.Nil(t, cluster.Status.BlueGreen)
		})
	}
}

func TestVoterImageForRequest(t *testing.T) {
	t.Parallel()
	tag := resourceidentity.OpenBaoSpecImage(servingCluster())
	const other = "openbao/openbao:v2.4.4"
	digestA := "openbao/openbao@sha256:" + strings.Repeat("a", 64)
	digestB := "openbao/openbao@sha256:" + strings.Repeat("b", 64)
	for _, tc := range []struct {
		name, requested, source, published string
		verify, current                    bool
	}{
		{"exact digest", digestA, digestA, digestA, false, true},
		{"held digest", digestB, digestA, digestA, true, false},
		{"held tag", other, tag, tag, false, false},
		{"held verified tag", other, tag, digestA, true, false},
		{"retired rolling operation", tag, other, digestA, true, false},
		{"resolved tag", tag, tag, digestA, true, true},
		{"resolution missing", tag, "", digestA, true, false},
		{"unverified tag", tag, tag, digestA, false, false},
		{"wrong repository", "other/openbao:2.4.4", "other/openbao:2.4.4", digestA, true, false},
		{"wrong digest", digestB, digestB, digestA, true, false},
		{"unverified exact tag", tag, tag, tag, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := servingCluster()
			c.Generation, c.Spec.Replicas = 1, 1
			c.Spec.Image = tc.requested
			c.Spec.ImageVerification = &api.ImageVerificationConfig{Enabled: tc.verify}
			c.Status.CurrentVersion = c.Spec.Version
			sts, pod := servingSet(c, "")
			sts.Annotations[constants.AnnotationClusterGeneration] = "1"
			sts.Annotations[constants.AnnotationVoterTemplateVersion] = c.Spec.Version
			sts.Annotations[constants.AnnotationResolvedMainImage] = tc.published
			sts.Spec.Template.Spec.Containers[0].Image = tc.published
			publication := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Image: tc.published, VoterImageSource: tc.source}
			recordVoterSource(c, publication, nil, sts)
			pod.Spec.Containers[0].Image = tc.published
			v := ServingVoters{StatefulSet: sts, Pods: []corev1.Pod{*pod}, PublishedReplicas: 1}
			require.Equal(t, tc.current, v.PublishedForRequest(c))

			// Accepting RollingUpdate leaves the OnDelete publication in place
			// until Workload publishes the requested image.
			c.Status.AcceptedUpgradeStrategy = api.UpdateStrategyRollingUpdate
			c.Status.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseIdle, BlueImage: tc.source}
			sts.Spec.UpdateStrategy.Type = appsv1.OnDeleteStatefulSetStrategyType
			require.Equal(t, tc.current, v.PublishedForRequest(c))
		})
	}
}

func TestVoterSourceOnlyMarksOrdinaryPublication(t *testing.T) {
	t.Parallel()
	c := servingCluster()
	c.Generation = 2
	c.Spec.ImageVerification = &api.ImageVerificationConfig{Enabled: true}
	requested := resourceidentity.OpenBaoSpecImage(c)
	resolved := "openbao/openbao@sha256:" + strings.Repeat("c", 64)
	const (
		voter  = constants.LabelValueOpenBaoWorkloadPoolVoter
		reader = constants.LabelValueOpenBaoWorkloadPoolReadReplica
	)
	for _, tc := range []struct {
		name, pool, source, verified, previous, want string
	}{
		{"verified tag", voter, requested, resolved, "", requested},
		{"recovered pin", voter, resolved, resolved, resolved, requested},
		{"changed template", voter, resolved, resolved, "old-image", ""},
		{"different source", voter, "openbao/openbao:another", resolved, resolved, ""},
		{"joining Green", voter, "", resolved, "", ""},
		{"repair preserves older image", voter, requested, "different-image", resolved, ""},
		{"reader", reader, requested, resolved, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			desired, _ := servingSet(c, "blue")
			desired.Spec.Template.Spec.Containers[0].Image = resolved
			desired.Annotations[constants.AnnotationResolvedMainImage] = resolved
			spec := StatefulSetSpec{Pool: tc.pool, VoterImageSource: tc.source, Image: tc.verified}
			var existing *appsv1.StatefulSet
			if tc.previous != "" {
				existing = desired.DeepCopy()
				existing.Spec.Template.Spec.Containers[0].Image = tc.previous
				existing.Annotations[constants.AnnotationVoterTemplateSource] = requested
				existing.Annotations[constants.AnnotationClusterGeneration] = "1"
				existing.Annotations[constants.AnnotationVoterTemplateVersion] = c.Spec.Version
			}
			before := desired.Spec.DeepCopy()
			recordVoterSource(c, spec, existing, desired)
			require.Equal(t, tc.want, desired.Annotations[constants.AnnotationVoterTemplateSource])
			require.Equal(t, before, &desired.Spec)
		})
	}
}

func TestRecoveredVoterImageRequiresContinuousRequest(t *testing.T) {
	t.Parallel()
	c := servingCluster()
	c.Generation = 3
	c.Spec.Replicas = 1
	c.Spec.ImageVerification = &api.ImageVerificationConfig{Enabled: true}
	c.Status.CurrentVersion = c.Spec.Version
	c.Status.AcceptedUpgradeStrategy = api.UpdateStrategyBlueGreen
	tag := c.Spec.Image
	pinned := "openbao/openbao@sha256:" + strings.Repeat("a", 64)
	c.Status.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseIdle, BlueRevision: "blue", BlueImage: pinned}
	first, pod := servingSet(c, "blue")
	first.Spec.Template.Spec.Containers[0].Image = pinned
	pod.Spec.Containers[0].Image = pinned
	first.Annotations[constants.AnnotationVoterTemplateSource] = tag
	first.Annotations[constants.AnnotationVoterTemplateVersion] = c.Spec.Version
	first.Annotations[constants.AnnotationResolvedMainImage] = pinned
	first.Annotations[constants.AnnotationClusterGeneration] = "1"
	spec := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Image: pinned, VoterImageSource: pinned}
	for _, tc := range []struct {
		name, intervening string
		want              bool
	}{
		{"same tag", tag, true},
		{"pin then retarget tag", pinned, false},
		{"another tag then retarget tag", "openbao/openbao:v2.4.4", false},
		{"intervening request not observed", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			live := c.DeepCopy()
			previous := first
			publish := func(generation int64, request string) {
				live.Generation, live.Spec.Image = generation, request
				desired := first.DeepCopy()
				delete(desired.Annotations, constants.AnnotationVoterTemplateSource)
				desired.Annotations[constants.AnnotationClusterGeneration] = strconv.FormatInt(generation, 10)
				recordVoterSource(live, spec, previous, desired)
				previous = desired
			}
			if tc.intervening != "" {
				publish(2, tc.intervening)
			}
			publish(3, tag)
			voters := ServingVoters{StatefulSet: previous, Pods: []corev1.Pod{*pod}, PublishedReplicas: 1}
			require.Equal(t, tc.want, voters.PublishedForRequest(live))
			// A retry with the same pin must not restore discarded evidence.
			publish(3, tag)
			voters.StatefulSet = previous
			require.Equal(t, tc.want, voters.PublishedForRequest(live))
			// An ordinary publication that resolves this tag can confirm it again.
			verified := spec
			verified.VoterImageSource = tag
			published := previous.DeepCopy()
			recordVoterSource(live, verified, previous, published)
			voters.StatefulSet = published
			require.True(t, voters.PublishedForRequest(live))
		})
	}
}

func TestObserveServingVotersUsesRecordedCutover(t *testing.T) {
	t.Parallel()
	cluster := servingCluster()
	cluster.Generation, cluster.Spec.Replicas = 1, 1
	cluster.Spec.Image = "openbao:2.7.3"
	cluster.Status = api.OpenBaoClusterStatus{CurrentVersion: "2.7.2", AcceptedUpgradeStrategy: api.UpdateStrategyBlueGreen}
	blue, source := servingSet(cluster, "blue")
	green, candidate := servingSet(cluster, "green")
	reserved, pod := servingSet(cluster, "read")
	blue.Annotations[constants.AnnotationClusterGeneration] = "1"
	blue.Annotations[constants.AnnotationVoterTemplateVersion] = cluster.Spec.Version
	blue.Annotations[constants.AnnotationResolvedMainImage] = cluster.Spec.Image
	blue.Annotations[constants.AnnotationVoterTemplateSource] = cluster.Spec.Image
	green.Annotations[constants.AnnotationClusterGeneration] = "1"
	green.Annotations[constants.AnnotationVoterTemplateVersion] = cluster.Spec.Version
	green.Annotations[constants.AnnotationResolvedMainImage] = cluster.Spec.Image
	reader := revisionInferenceTestClient(t, blue, source, green, candidate, reserved, pod)
	for _, tc := range []struct {
		name        string
		phase       api.BlueGreenPhase
		blue, green string
		want        *appsv1.StatefulSet
		current     bool
	}{
		{"idle Blue", api.PhaseIdle, "blue", "", blue, true},
		{"before promotion", api.PhasePromoting, "blue", "green", blue, false},
		{"before cleanup", api.PhaseDemotingBlue, "blue", "green", blue, false},
		{"cutover", api.PhaseCleanup, "blue", "green", green, false},
		{"reader restoration", api.PhaseRestoringReadReplicas, "green", "", green, false},
		{"rollback", api.PhaseRollbackCleanup, "blue", "green", blue, false},
		{"ambiguous identity", api.PhaseSyncing, "blue", "blue", nil, false},
		{"missing promoted pool", api.PhaseCleanup, "blue", "", nil, false},
		{"reader name", api.PhaseCleanup, "blue", "read", nil, false},
		{"unknown source", api.PhaseSyncing, "unrecorded", "green", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := cluster.DeepCopy()
			c.Status.BlueGreen = &api.BlueGreenStatus{Phase: tc.phase, BlueRevision: tc.blue, GreenRevision: tc.green}
			got, err := ObserveServingVoters(t.Context(), reader, c)
			require.NoError(t, err)
			require.Equal(t, tc.want != nil, got.Available())
			require.Equal(t, tc.current, got.PublishedForRequest(c))
			if tc.want == nil {
				require.Nil(t, got.ReadyReplicas)
				require.Nil(t, got.UpdatedReplicas())
				return
			}
			require.Equal(t, tc.want.UID, got.StatefulSet.UID)
			require.Equal(t, ptr.To(int32(1)), got.UpdatedReplicas())
		})
	}
	// Without a checkpoint after installation, a surviving candidate cannot prove cutover.
	got, err := ObserveServingVoters(t.Context(), revisionInferenceTestClient(t, green, candidate), cluster)
	require.NoError(t, err)
	require.Nil(t, got.ReadyReplicas)
}

func TestObserveServingVotersRejectsMixedReads(t *testing.T) {
	t.Parallel()
	cluster := servingCluster()
	cluster.Status = api.OpenBaoClusterStatus{AcceptedUpgradeStrategy: api.UpdateStrategyRollingUpdate}
	sts, pod := servingSet(cluster, "")
	for name, change := range map[string]func(*appsv1.StatefulSet){
		"recreated":            func(s *appsv1.StatefulSet) { s.UID = "recreated-set" },
		"new publication":      func(s *appsv1.StatefulSet) { s.ResourceVersion = "later" },
		"terminating":          func(s *appsv1.StatefulSet) { s.DeletionTimestamp = ptr.To(metav1.Now()) },
		"missing owner marker": func(s *appsv1.StatefulSet) { s.Annotations = nil },
	} {
		t.Run(name, func(t *testing.T) {
			var gets int
			k := fake.NewClientBuilder().WithObjects(sts, pod).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
					gets++
					if err := c.Get(ctx, key, o, opts...); err != nil {
						return err
					}
					if gets == 2 {
						change(o.(*appsv1.StatefulSet))
					}
					return nil
				},
			}).Build()
			got, err := ObserveServingVoters(t.Context(), k, cluster)
			require.NoError(t, err)
			require.Equal(t, 2, gets)
			require.False(t, got.Available())
			require.False(t, got.PublishedForRequest(cluster))
			require.Nil(t, got.ReadyReplicas)
			require.Empty(t, got.Pods)
		})
	}
}

func TestObserveServingVotersRequiresCompleteBootstrap(t *testing.T) {
	t.Parallel()
	cluster := servingCluster()
	cluster.Status = api.OpenBaoClusterStatus{AcceptedUpgradeStrategy: api.UpdateStrategyBlueGreen}
	sts, pod := servingSet(cluster, "blue")
	other, _ := servingSet(cluster, "another")
	for name, change := range map[string]func(*appsv1.StatefulSetList){
		"continuation":         func(s *appsv1.StatefulSetList) { s.Continue = "another-set-page" },
		"partial":              func(s *appsv1.StatefulSetList) { s.RemainingItemCount = ptr.To(int64(1)) },
		"second pool appeared": func(s *appsv1.StatefulSetList) { s.Items = append(s.Items, *other) },
	} {
		t.Run(name, func(t *testing.T) {
			var lists int
			k := fake.NewClientBuilder().WithObjects(sts, pod).WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, dest client.ObjectList, opts ...client.ListOption) error {
					require.NoError(t, c.List(ctx, dest, opts...))
					if sets, ok := dest.(*appsv1.StatefulSetList); ok {
						lists++
						if lists == 2 {
							change(sets)
						}
					}
					return nil
				},
			}).Build()
			got, err := ObserveServingVoters(t.Context(), k, cluster)
			require.NoError(t, err)
			require.Equal(t, 2, lists)
			require.False(t, got.Available())
			require.Nil(t, got.ReadyReplicas)
			require.Nil(t, got.UpdatedReplicas())
		})
	}
}

func TestObserveServingVotersListEvidence(t *testing.T) {
	t.Parallel()
	cluster := servingCluster()
	cluster.Status = api.OpenBaoClusterStatus{AcceptedUpgradeStrategy: api.UpdateStrategyRollingUpdate}
	sts, first := servingSet(cluster, "")
	sts.Spec.Replicas = ptr.To(int32(2))
	sts.Status.Replicas, sts.Status.ReadyReplicas, sts.Status.UpdatedReplicas = 2, 2, 2
	second := newRevisionInferencePod(sts, 1, true)
	second.UID = "second"
	second.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.UpdateRevision
	readErr := errors.New("list failed")
	for _, tc := range []struct {
		name   string
		change func(*corev1.PodList)
		err    error
	}{
		{"failed list with results", func(*corev1.PodList) {}, readErr},
		{"partial list", func(l *corev1.PodList) { l.Continue = "another-pod-page" }, nil},
		{"remaining items", func(l *corev1.PodList) { l.RemainingItemCount = ptr.To(int64(1)) }, nil},
		{"reader", func(l *corev1.PodList) {
			l.Items[0].Labels[constants.LabelOpenBaoWorkloadPool] = constants.LabelValueOpenBaoWorkloadPoolReadReplica
		}, nil},
		{"repeated ordinal", func(l *corev1.PodList) { l.Items[1].Name = l.Items[0].Name }, nil},
		{"extra identity", func(l *corev1.PodList) { l.Items = append(l.Items, l.Items[0]) }, nil},
		{"outside ordinal range", func(l *corev1.PodList) { l.Items[0].Name = sts.Name + "-2" }, nil},
		{"terminating", func(l *corev1.PodList) { l.Items[0].DeletionTimestamp = ptr.To(metav1.Now()) }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := fake.NewClientBuilder().WithObjects(sts, first, second).WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, dest client.ObjectList, opts ...client.ListOption) error {
					if err := c.List(ctx, dest, opts...); err != nil {
						return err
					}
					tc.change(dest.(*corev1.PodList))
					return tc.err
				},
			}).Build()
			got, err := ObserveServingVoters(t.Context(), k, cluster)
			require.ErrorIs(t, err, tc.err)
			require.False(t, got.Available())
			require.Empty(t, got.Pods)
			require.Nil(t, got.ReadyReplicas)
		})
	}
}

func TestServingVoterReadyEvidence(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*corev1.Pod){
		"no ready condition": func(p *corev1.Pod) { p.Status.Conditions = nil },
		"unknown":            func(p *corev1.Pod) { p.Status.Conditions[0].Status = corev1.ConditionUnknown },
		"conflicting": func(p *corev1.Pod) {
			p.Status.Conditions = append(p.Status.Conditions, corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionFalse})
		},
		"stale status":    func(p *corev1.Pod) { p.Status.ObservedGeneration = 1 },
		"stale condition": func(p *corev1.Pod) { p.Status.Conditions[0].ObservedGeneration = 1 },
		"terminal":        func(p *corev1.Pod) { p.Status.Phase = corev1.PodFailed },
	} {
		t.Run(name, func(t *testing.T) {
			pod := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Generation: 2}, Status: corev1.PodStatus{
				Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			}}
			change(&pod)
			require.Nil(t, observedReadyReplicas(1, []corev1.Pod{pod}))
			require.Nil(t, observedReadyReplicas(0, []corev1.Pod{pod}))
		})
	}
}
