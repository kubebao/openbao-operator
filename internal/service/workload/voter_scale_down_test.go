package workload

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

const previousVoterVersion = "2.4.3"

func TestPlanVoterScaleDown(t *testing.T) {
	legacyVoters := func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
		delete(s.Annotations, constants.AnnotationOpenBaoOwnerUID)
		*s.Spec.Replicas = 2
		s.Status.Replicas, s.Status.CurrentReplicas, s.Status.ReadyReplicas = 2, 2, 2
		s.Status.CurrentRevision = s.Status.UpdateRevision
	}
	for _, tt := range []struct {
		name   string
		mutate func(*api.OpenBaoCluster, *appsv1.StatefulSet)
		want   voterScaleDownAction
	}{
		{name: "published ordinary rollout", want: continueVoterRollout},
		{name: "settled rollout", want: checkScaleDownSafety, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Status.CurrentRevision = s.Status.UpdateRevision
		}},
		{name: "legacy two-to-one", want: backfillVoterOwnerUID, mutate: legacyVoters},
		{name: "legacy three-to-two", want: backfillVoterOwnerUID, mutate: func(c *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			legacyVoters(c, s)
			*s.Spec.Replicas = 3
			s.Status.Replicas, s.Status.CurrentReplicas, s.Status.ReadyReplicas = 3, 3, 3
		}},
		{name: "conflicting owner UID", want: checkScaleDownSafety, mutate: func(c *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			legacyVoters(c, s)
			s.Annotations[constants.AnnotationOpenBaoOwnerUID] = "different"
		}},
		{name: "legacy voter unavailable", want: checkScaleDownSafety, mutate: func(c *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			legacyVoters(c, s)
			s.Status.ReadyReplicas--
		}},
		{name: "frozen version", want: waitForVoterPublication, mutate: func(c *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			c.Status.CurrentVersion = previousVoterVersion
			s.Annotations[constants.AnnotationClusterGeneration] = "2"
			*s.Spec.UpdateStrategy.RollingUpdate.Partition = 3
			s.Status.Replicas, s.Status.CurrentReplicas, s.Status.ReadyReplicas = 3, 3, 3
		}},
		{name: "active upgrade", want: waitForVoterPublication, mutate: func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) {
			c.Status.Upgrade = &api.UpgradeProgress{}
		}},
		{name: "pending version", want: verifyCurrentVoterImage, mutate: func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) {
			c.Spec.Version = "2.4.5"
		}},
		{name: "pending image", want: verifyCurrentVoterImage, mutate: func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) {
			c.Spec.Image = "mirror.example.com/openbao/openbao:" + c.Spec.Version
		}},
		{name: "unknown version", want: waitForVoterPublication, mutate: func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) {
			c.Status.CurrentVersion = ""
		}},
		{name: "frozen upgrade from an earlier request", want: waitForVoterPublication, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterTemplateVersion] = requestedVoterVersion
		}},
		{name: "unobserved write", want: waitForVoterPublication, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Generation++
		}},
		{name: "future source", want: waitForVoterPublication, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationClusterGeneration] = "3"
		}},
		{name: "wrong owner", want: waitForVoterPublication, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.OwnerReferences[0].UID = "previous-cluster"
		}},
		{name: "different image", want: waitForVoterPublication, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Spec.Template.Spec.Containers[0].Image = "unpublished"
		}},
		{name: "deferred", want: waitForVoterPublication, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterRolloutTemplate] = deferredVoterTemplate + "template"
		}},
		{name: "deferred fingerprint cannot publish a repair", want: waitForVoterPublication, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterRolloutTemplate] = deferredVoterTemplate + "template"
			s.Annotations[constants.AnnotationVoterTemplateRepair] = s.Annotations[constants.AnnotationVoterRolloutTemplate]
			s.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
		}},
		{name: "repair without OnDelete", want: waitForVoterPublication, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterTemplateRepair] = "template"
		}},
		{name: "published repair", want: continueVoterRollout, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
			s.Annotations[constants.AnnotationVoterTemplateRepair] = s.Annotations[constants.AnnotationVoterRolloutTemplate]
		}},
		{name: "repair awaiting final health check", want: continueVoterRollout, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
			s.Annotations[constants.AnnotationVoterTemplateRepair] = s.Annotations[constants.AnnotationVoterRolloutTemplate]
			s.Status.CurrentRevision = s.Status.UpdateRevision
		}},
		{name: "unpublished repair", want: waitForVoterPublication, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
			s.Annotations[constants.AnnotationVoterTemplateRepair] = "not-published"
		}},
		{name: "retry during repair", want: waitForVoterPublication, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
			s.Annotations[constants.AnnotationVoterTemplateRepair] = s.Annotations[constants.AnnotationVoterRolloutTemplate]
			s.Annotations[constants.AnnotationVoterRetryHold] = "held"
		}},
		{name: "retry", want: waitForVoterPublication, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterRetryHold] = "held"
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, cluster, sts, _ := voterTemplateFixture(t)
			cluster.Generation++
			cluster.Spec.Replicas = 1
			sts.Annotations[constants.AnnotationOpenBaoOwnerUID] = string(cluster.UID)
			sts.Annotations[constants.AnnotationClusterGeneration] = "1"
			sts.Annotations[constants.AnnotationResolvedMainImage] = cluster.Spec.Image
			sts.Spec.Template.Spec.Containers[0].Image = cluster.Spec.Image
			if tt.mutate != nil {
				tt.mutate(cluster, sts)
			}
			spec := StatefulSetSpec{Name: cluster.Name, Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: 1}
			require.Equal(t, tt.want, readVoterTemplate(sts).planVoterScaleDown(cluster, spec))
		})
	}
}

func TestVoterRevisionsConverged(t *testing.T) {
	_, cluster, sts, _ := voterTemplateFixture(t)
	sts.Annotations[constants.AnnotationOpenBaoOwnerUID] = string(cluster.UID)
	sts.Status.CurrentRevision = sts.Status.UpdateRevision
	sts.Status.ReadyReplicas = 2
	require.True(t, VoterRevisionsConverged(cluster, sts), "readiness is a separate scale-down check")
	require.False(t, VoterRevisionsConverged(cluster, nil))
	for _, tc := range []struct {
		name   string
		change func(*appsv1.StatefulSet)
	}{
		{"unobserved generation", func(s *appsv1.StatefulSet) { s.Generation++ }},
		{"no revisions", func(s *appsv1.StatefulSet) { s.Status.CurrentRevision, s.Status.UpdateRevision = "", "" }},
		{"mixed revisions", func(s *appsv1.StatefulSet) { s.Status.CurrentRevision = "old" }},
		{"repair", func(s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterTemplateRepair] = s.Annotations[constants.AnnotationVoterRolloutTemplate]
		}},
		{"retry", func(s *appsv1.StatefulSet) { s.Annotations[constants.AnnotationVoterRetryHold] = voterRetryHoldValue }},
		{"previous owner", func(s *appsv1.StatefulSet) { s.OwnerReferences[0].UID = "previous-cluster" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := sts.DeepCopy()
			tc.change(changed)
			require.False(t, VoterRevisionsConverged(cluster, changed))
		})
	}
}

func TestScaleDownChecksRepairBeforeReleasingVoters(t *testing.T) {
	const published = "published"
	for _, tc := range []struct {
		name                                                        string
		rolling, oldRevision, oldImage, unready, foreign, finishing bool
	}{
		{name: "all repaired", finishing: true},
		{name: "partition release", rolling: true},
		{name: "stale updated count", oldRevision: true},
		{name: "old image with new revision", oldImage: true},
		{name: "still starting", unready: true},
		{name: "different owner", foreign: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newMinimalCluster("bao", "ns")
			cluster.Generation = 1
			cluster.Status.Initialized = true
			cluster.Status.CurrentVersion = cluster.Spec.Version
			sts, err := buildStatefulSet(cluster, published, true, "", "", "")
			require.NoError(t, err)
			require.NoError(t, resourceapply.PrepareOwned(sts, cluster, testScheme))
			sts.UID = "repairing-voters"
			sts.Annotations[constants.AnnotationVoterRolloutTemplate] = "repair"
			sts.Annotations[constants.AnnotationClusterGeneration] = "1"
			sts.Annotations[constants.AnnotationResolvedMainImage] = cluster.Spec.Image
			if !tc.rolling {
				sts.Annotations[constants.AnnotationVoterTemplateRepair] = "repair"
				sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
			}
			sts.Status = appsv1.StatefulSetStatus{
				Replicas: 3, ReadyReplicas: 3, UpdatedReplicas: 3, CurrentRevision: "old", UpdateRevision: "next",
			}
			cluster.Spec.Replicas = 2
			cluster.Generation++
			spec := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: 2}
			cm := workloadConfigMap(cluster, configMapNameForSpec(cluster, spec), map[string]string{configFileName: published})
			require.NoError(t, resourceapply.PrepareOwned(cm, cluster, testScheme))
			objects := make([]client.Object, 0, 2+*sts.Spec.Replicas)
			objects = append(objects, sts, cm)
			for i := range *sts.Spec.Replicas {
				pod := newRevisionInferencePod(sts, i, i != 1 || !tc.unready)
				pod.UID = types.UID(pod.Name)
				pod.Annotations = sts.Spec.Template.ObjectMeta.DeepCopy().Annotations
				pod.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.UpdateRevision
				if i == 1 && tc.oldRevision {
					pod.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.CurrentRevision
				}
				if i == 1 && tc.oldImage {
					pod.Spec.Containers[0].Image += "-previous"
				}
				if i == 1 && tc.foreign {
					pod.OwnerReferences[0].UID = "another-set"
				}
				objects = append(objects, pod)
			}
			m := NewManager(revisionInferenceTestClient(t, objects...), testScheme, "")
			changed := errors.New("scale-down decision changed")
			check := func(content string, finishingRepair bool) (bool, error) {
				require.Equal(t, published, content)
				require.Equal(t, tc.finishing, finishingRepair)
				return false, changed
			}
			result, err := m.ReconcileVoterRolloutBeforeScaleDown(t.Context(), logr.Discard(), cluster, spec, sts, nil, check)
			require.ErrorIs(t, err, changed, "even a completed repair must check the scale-down decision")
			require.Equal(t, VoterScaleDownWaitForRollout, result)
		})
	}
}

func TestRetryKeepsRestoredStrategyWithPendingGrowth(t *testing.T) {
	_, c, sts, _ := voterTemplateFixture(t)
	c.Spec.Replicas = 5
	c.Status.Upgrade = &api.UpgradeProgress{TargetVersion: c.Spec.Version, Failure: &api.ControllerErrorStatus{Reason: "PodNotReady"}}
	sts.Spec.UpdateStrategy = portworkload.PartitionedStrategy(sts, 0)
	plan := assessVoters(c, sts, StatefulSetSpec{Replicas: c.Spec.Replicas})
	require.EqualValues(t, 3, plan.Replicas)
	desired := sts.DeepCopy()
	desired.Spec.Replicas = &plan.Replicas
	v := readVoterTemplate(sts)
	require.Equal(t, keepVoterTemplate, v.planPublication(c, desired, v.fingerprint), "the completed retry reset must survive a delayed acknowledgement")
}

func TestVoterReplicasDuringRetry(t *testing.T) {
	for _, tt := range []struct {
		name   string
		mutate func(*api.OpenBaoCluster, *appsv1.StatefulSet)
		want   int32
	}{
		{name: "hold for retry publication", want: 3},
		{name: "no failure", want: 1, mutate: func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) {
			c.Status.Upgrade.Failure = nil
		}},
		{name: "different target", want: 1, mutate: func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) {
			c.Spec.Version = requestedVoterVersion
		}},
		{name: "unowned hold", want: 1, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.OwnerReferences[0].UID = "unrelated-cluster"
		}},
		{name: "conflicting repair", want: 1, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterTemplateRepair] = s.Annotations[constants.AnnotationVoterRolloutTemplate]
		}},
		{name: "retry hold absent", want: 1, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			delete(s.Annotations, constants.AnnotationVoterRetryHold)
		}},
		{name: "automatic replacement enabled", want: 1, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Spec.UpdateStrategy.Type = appsv1.RollingUpdateStatefulSetStrategyType
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, cluster, sts, _ := voterTemplateFixture(t)
			cluster.Status.Upgrade = &api.UpgradeProgress{
				TargetVersion: cluster.Spec.Version, Failure: &api.ControllerErrorStatus{Reason: "PodNotReady"},
			}
			sts.Annotations[constants.AnnotationOpenBaoOwnerUID] = string(cluster.UID)
			sts.Annotations[constants.AnnotationVoterRetryHold] = voterRetryHoldValue
			sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
			if tt.mutate != nil {
				tt.mutate(cluster, sts)
			}
			plan := assessVoters(cluster, sts, StatefulSetSpec{Replicas: 1})
			require.Equal(t, VoterChange{Replicas: tt.want}, plan)
			// A pending growth must leave the failed attempt's voters in
			// place, including the pass before Workload installs its hold.
			cluster.Spec.Replicas = 5
			plan = assessVoters(cluster, sts, StatefulSetSpec{Replicas: 5})
			if cluster.Status.Upgrade.Failure != nil {
				require.Equal(t, VoterChange{Replicas: 3}, plan)
			} else {
				require.Equal(t, VoterChange{Replicas: 5}, plan)
			}
		})
	}
}

func TestPrefixUpgradePublicationRequiresMatchingEvidence(t *testing.T) {
	m, cluster, sts, _ := voterTemplateFixture(t)
	cluster.Spec.Version = "v" + cluster.Status.CurrentVersion
	sts.Annotations[constants.AnnotationOpenBaoOwnerUID] = string(cluster.UID)
	sts.Annotations[constants.AnnotationClusterGeneration] = "1"
	sts.Annotations[constants.AnnotationVoterTemplateVersion] = cluster.Spec.Version
	sts.Annotations[constants.AnnotationResolvedMainImage] = cluster.Spec.Image
	sts.Spec.Template.Spec.Containers[0].Image = cluster.Spec.Image
	fingerprint := strings.Repeat("a", 64)
	sts.Annotations[constants.AnnotationVoterRolloutTemplate] = deferredVoterTemplate + fingerprint
	publication, ok := m.ObserveVoterUpgrade(cluster, sts)
	require.True(t, ok)
	require.Equal(t, fingerprint, publication.Fingerprint)

	for _, tc := range []struct {
		name   string
		change func(*appsv1.StatefulSet)
	}{
		{"unobserved write", func(s *appsv1.StatefulSet) { s.Generation++ }},
		{"replaced owner", func(s *appsv1.StatefulSet) { s.OwnerReferences[0].UID = otherVoterOwner }},
		{"another image", func(s *appsv1.StatefulSet) {
			s.Spec.Template.Spec.Containers[0].Image = cluster.Spec.Image + "-changed"
		}},
		{"withdrawn prefix", func(s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterTemplateVersion] = cluster.Status.CurrentVersion
		}},
		{"repair", func(s *appsv1.StatefulSet) { s.Annotations[constants.AnnotationVoterTemplateRepair] = fingerprint }},
		{"retry", func(s *appsv1.StatefulSet) { s.Annotations[constants.AnnotationVoterRetryHold] = voterRetryHoldValue }},
		{"invalid fingerprint", func(s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterRolloutTemplate] = deferredVoterTemplate + strings.Repeat("x", 64)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := sts.DeepCopy()
			tc.change(changed)
			_, accepted := m.ObserveVoterUpgrade(cluster, changed)
			require.False(t, accepted)
		})
	}
}

func frozenUpgradeFixture(t *testing.T) (*Manager, *api.OpenBaoCluster, *appsv1.StatefulSet) {
	t.Helper()
	m, cluster, sts, _ := voterTemplateFixture(t)
	cluster.Status.CurrentVersion = previousVoterVersion
	sts.Annotations[constants.AnnotationOpenBaoOwnerUID] = string(cluster.UID)
	sts.Annotations[constants.AnnotationClusterGeneration] = "1"
	sts.Annotations[constants.AnnotationResolvedMainImage] = cluster.Spec.Image
	sts.Annotations[constants.AnnotationVoterRolloutTemplate] = strings.Repeat("a", 64)
	sts.Spec.Template.Spec.Containers[0].Image = cluster.Spec.Image
	*sts.Spec.UpdateStrategy.RollingUpdate.Partition = 3
	sts.Status.Replicas, sts.Status.CurrentReplicas, sts.Status.ReadyReplicas = 3, 3, 3
	return m, cluster, sts
}

func TestFrozenVoterUpgradeEvidence(t *testing.T) {
	m, cluster, sts := frozenUpgradeFixture(t)
	sts.Status.ReadyReplicas--

	// A full partition can protect a legacy template during recovery even
	// when a voter is unavailable. AdminOps needs an exact target version.
	for _, tt := range []struct {
		name       string
		version    string
		generation int64
		frozen     bool
		accepted   bool
	}{
		{name: "legacy", generation: 1, frozen: true},
		{name: "equivalent version", version: "v" + cluster.Spec.Version, generation: 1, frozen: true},
		{name: "exact version", version: cluster.Spec.Version, generation: 1, frozen: true, accepted: true},
		{name: "later edit", version: cluster.Spec.Version, generation: 2, accepted: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster.Generation = tt.generation
			sts.Annotations[constants.AnnotationVoterTemplateVersion] = tt.version
			require.Equal(t, tt.frozen, FrozenVoterUpgrade(cluster, sts))
			_, frozen := FrozenVoterPublicationForReadRecovery(cluster, sts)
			require.False(t, frozen, "one voter is unavailable")
			ready := sts.DeepCopy()
			ready.Status.ReadyReplicas = *ready.Spec.Replicas
			observed, frozen := FrozenVoterPublicationForReadRecovery(cluster, ready)
			require.Equal(t, tt.accepted, frozen)
			publication, ok := m.ObserveVoterUpgrade(cluster, sts)
			require.Equal(t, tt.accepted, ok)
			require.Equal(t, publication, observed)
			if ok {
				require.EqualValues(t, 1, publication.Generation)
			}
		})
	}
}

func TestFrozenVoterReadRecoveryBeforeRelease(t *testing.T) {
	_, cluster, sts := frozenUpgradeFixture(t)
	cluster.Generation++
	cluster.Spec.Replicas = 5 // A late edit must not change the accepted population.
	sts.Annotations[constants.AnnotationVoterTemplateVersion] = cluster.Spec.Version
	now := metav1.Now()
	cluster.Status.Upgrade = &api.UpgradeProgress{
		ExecutionID: "attempt", StartedAt: &now, CurrentPartition: 3,
		Inputs: &api.RollingUpgradeInputs{Replicas: 3}, TargetVersion: cluster.Spec.Version,
	}
	published, ok := FrozenVoterPublicationForReadRecovery(cluster, sts)
	require.True(t, ok)
	require.EqualValues(t, 3, published.Replicas)
	for name, change := range map[string]func(*api.UpgradeProgress){
		"missing start":       func(p *api.UpgradeProgress) { p.StartedAt = nil },
		"missing execution":   func(p *api.UpgradeProgress) { p.ExecutionID = "" },
		"different count":     func(p *api.UpgradeProgress) { p.Inputs.Replicas++ },
		"released partition":  func(p *api.UpgradeProgress) { p.CurrentPartition-- },
		"completed voter":     func(p *api.UpgradeProgress) { p.CompletedPods = []int32{2} },
		"leader stepped down": func(p *api.UpgradeProgress) { p.LastStepDownTime = &now },
	} {
		t.Run(name, func(t *testing.T) {
			changed := cluster.DeepCopy()
			change(changed.Status.Upgrade)
			publication, frozen := FrozenVoterPublicationForReadRecovery(changed, sts)
			require.False(t, frozen)
			require.Empty(t, publication)
		})
	}
}

func TestFrozenVoterPublicationReplicas(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*appsv1.StatefulSet)
		action VoterAction
	}{
		{name: "same target at an earlier generation", action: RefreshVoterUpgrade},
		{name: "legacy rollout marker", action: RefreshVoterUpgrade, change: func(s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterRolloutTemplate] = "template"
		}},
		{name: "unknown target", action: FinishVoterRollout, change: func(s *appsv1.StatefulSet) {
			delete(s.Annotations, constants.AnnotationVoterTemplateVersion)
		}},
		{name: "different target", change: func(s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterTemplateVersion] = requestedVoterVersion
		}},
		{name: "another cluster", change: func(s *appsv1.StatefulSet) { s.OwnerReferences[0].UID = "other-cluster" }},
		{name: "retry hold", change: func(s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterRetryHold] = voterRetryHoldValue
		}},
		{name: "repair hold", change: func(s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterTemplateRepair] = s.Annotations[constants.AnnotationVoterRolloutTemplate]
		}},
		{name: "unobserved write", change: func(s *appsv1.StatefulSet) { s.Generation++ }},
		{name: "unready voter", change: func(s *appsv1.StatefulSet) { s.Status.ReadyReplicas-- }},
		{name: "partition released", change: func(s *appsv1.StatefulSet) { *s.Spec.UpdateStrategy.RollingUpdate.Partition-- }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, cluster, sts := frozenUpgradeFixture(t)
			cluster.Generation++
			cluster.Spec.Replicas = 1
			sts.Annotations[constants.AnnotationVoterTemplateVersion] = cluster.Spec.Version
			if tt.change != nil {
				tt.change(sts)
			}
			require.False(t, FrozenVoterUpgrade(cluster, sts), "a stale generation cannot authorize recovery")
			change := assessVoters(cluster, sts, StatefulSetSpec{Replicas: cluster.Spec.Replicas})
			want := tt.action
			if want == ReconcileVoters {
				want = PrepareVoterUpgrade
			}
			require.Equal(t, VoterChange{Replicas: *sts.Spec.Replicas, Action: want}, change)
		})
	}
}

func TestCurrentVotersMatchPublication(t *testing.T) {
	for _, tt := range []struct {
		name    string
		mirror  bool
		frozen  bool
		version string
		mutate  func([]*corev1.Pod)
		want    bool
	}{
		{name: "same image across revisions", want: true},
		{name: "mirror confirmed by released voter", mirror: true, want: true},
		{name: "mirror before first release", mirror: true, frozen: true, version: "v2.4.4", want: true},
		{name: "no version before first release", mirror: true, frozen: true},
		{name: "frozen new version", mirror: true, frozen: true, version: requestedVoterVersion},
		{name: "unexpected replacement before first release", mirror: true, frozen: true, version: "2.4.4", mutate: func(pods []*corev1.Pod) {
			pods[2].Labels[appsv1.StatefulSetRevisionLabel] = rolloutNewRevision
			pods[2].Spec.Containers[0].Image = "published"
		}},
		{name: "updated voter has not registered", mirror: true, mutate: func(pods []*corev1.Pod) {
			delete(pods[2].Labels, portopenbao.LabelVersion)
		}},
		{name: "updated voter is not ready", mirror: true, mutate: func(pods []*corev1.Pod) {
			pods[2].Status.Conditions[0].Status = corev1.ConditionFalse
		}},
		{name: "updated voter reports a new version", mirror: true, mutate: func(pods []*corev1.Pod) {
			pods[2].Labels[portopenbao.LabelVersion] = "2.4.5"
		}},
		{name: "updated voter has a different owner", mirror: true, mutate: func(pods []*corev1.Pod) {
			pods[2].OwnerReferences[0].UID = "previous-set"
		}},
		{name: "different image on an updated voter", mirror: true, mutate: func(pods []*corev1.Pod) {
			pods[2].Spec.Containers[0].Image = "unpublished"
		}},
		{name: "updated voter below partition", mirror: true, mutate: func(pods []*corev1.Pod) {
			pods[1].Labels, pods[2].Labels = pods[2].Labels, pods[1].Labels
			pods[1].Spec, pods[2].Spec = pods[2].Spec, pods[1].Spec
		}},
		{name: "prior frozen upgrade", mutate: func(pods []*corev1.Pod) {
			current := pods[0].Labels[appsv1.StatefulSetRevisionLabel]
			for _, pod := range pods {
				pod.Labels[appsv1.StatefulSetRevisionLabel] = current
				pod.Spec.Containers[0].Image = "previous"
			}
		}},
		{name: "mixed current images", mutate: func(pods []*corev1.Pod) {
			pods[1].Spec.Containers[0].Image = "other"
		}},
		{name: "updated image differs", mutate: func(pods []*corev1.Pod) {
			pods[2].Spec.Containers[0].Image = "other"
		}},
		{name: "no current voters", mutate: func(pods []*corev1.Pod) {
			for _, pod := range pods {
				pod.Labels[appsv1.StatefulSetRevisionLabel] = rolloutNewRevision
			}
		}},
		{name: "missing revision", mutate: func(pods []*corev1.Pod) {
			delete(pods[1].Labels, appsv1.StatefulSetRevisionLabel)
		}},
		{name: "unrelated owner", mutate: func(pods []*corev1.Pod) {
			pods[0].OwnerReferences[0].UID = "foreign-set"
		}},
		{name: "missing main container", mutate: func(pods []*corev1.Pod) {
			pods[1].Spec.Containers[0].Name = "sidecar"
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, cluster, sts, _ := voterTemplateFixture(t)
			sts.Annotations[constants.AnnotationResolvedMainImage] = "published"
			if tt.frozen {
				sts.Annotations[constants.AnnotationVoterTemplateVersion] = tt.version
				*sts.Spec.UpdateStrategy.RollingUpdate.Partition = 3
				sts.Status.Replicas, sts.Status.CurrentReplicas, sts.Status.ReadyReplicas = 3, 3, 3
			}
			pods := make([]*corev1.Pod, *sts.Spec.Replicas)
			for i := range pods {
				pods[i] = &corev1.Pod{}
				key := client.ObjectKey{Namespace: sts.Namespace, Name: fmt.Sprintf("%s-%d", sts.Name, i)}
				require.NoError(t, m.reader.Get(t.Context(), key, pods[i]))
				pods[i].Spec.Containers = []corev1.Container{{Name: constants.ContainerBao, Image: "published"}}
				if tt.frozen {
					pods[i].Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.CurrentRevision
				}
				if tt.mirror {
					pods[i].Labels[portopenbao.LabelVersion] = "v" + cluster.Status.CurrentVersion
					if pods[i].Labels[appsv1.StatefulSetRevisionLabel] == sts.Status.CurrentRevision {
						pods[i].Spec.Containers[0].Image = "original"
					}
				}
			}
			if tt.mutate != nil {
				tt.mutate(pods)
			}
			for _, pod := range pods {
				status := pod.Status
				require.NoError(t, m.client.Update(t.Context(), pod))
				pod.Status = status
				require.NoError(t, m.client.Status().Update(t.Context(), pod))
			}
			err := m.checkVoterImages(t.Context(), readVoterTemplate(sts), cluster.Status.CurrentVersion)
			if tt.want {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, portworkload.ErrVoterTemplateRolloutPending)
			}
		})
	}
}

func TestScaleDownAfterDeferredPromotion(t *testing.T) {
	const published = "published"
	const revision = "blue"
	const resolvedImage = "resolved image"
	for _, scenario := range []string{
		"activate", "missing input", resolvedImage, "mixed image references", "stale image", "foreign voter", "pending version", "pending image",
		"mixed revisions", "unready voter", "different config", "wrong published version", "unexpected registration", "missing promoted voter",
		"matching ready", "matching unobserved", "matching interrupted",
	} {
		t.Run(scenario, func(t *testing.T) {
			cluster := newMinimalCluster("bao", "ns")
			cluster.Generation = 2
			cluster.Status.Initialized = true
			cluster.Status.CurrentVersion = cluster.Spec.Version
			cluster.Status.AcceptedUpgradeStrategy = api.UpdateStrategyRollingUpdate
			cluster.Status.BlueGreen = &api.BlueGreenStatus{BlueRevision: revision, Phase: api.PhaseIdle}
			cluster.Status.SetServingVoters(&api.VoterPoolIdentity{Revision: revision, ControllerRevision: ""})
			sts, err := buildStatefulSetWithRevision(cluster, published, true, "", "", revision, "")
			require.NoError(t, err)
			require.NoError(t, resourceapply.PrepareOwned(sts, cluster, testScheme))
			sts.UID = "promoted-scale-down"
			fingerprint := strings.Repeat("a", 64)
			sts.Annotations[constants.AnnotationVoterRolloutTemplate] = deferredVoterTemplate + fingerprint
			partition := int32(3)
			sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType, RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: &partition}}
			sts.Status = appsv1.StatefulSetStatus{ObservedGeneration: sts.Generation, Replicas: 3, ReadyReplicas: 3, CurrentReplicas: 3, CurrentRevision: "current", UpdateRevision: "next"}
			if scenario == resolvedImage || scenario == "mixed image references" {
				sts.Annotations[constants.AnnotationVoterPreviousImage] = "openbao/openbao:retained"
			}
			cluster.Spec.Replicas = 2
			cluster.Generation++
			spec := StatefulSetSpec{Name: sts.Name, Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Revision: revision, Replicas: 2}
			cm := workloadConfigMap(cluster, configMapNameForSpec(cluster, spec), map[string]string{configFileName: published})
			require.NoError(t, resourceapply.PrepareOwned(cm, cluster, testScheme))
			matching := strings.HasPrefix(scenario, "matching ")
			if matching {
				sts.Status.UpdateRevision = sts.Status.CurrentRevision
				sts.Status.UpdatedReplicas = 3
				switch scenario {
				case "matching unobserved":
					sts.Generation++
				case "matching interrupted":
					sts.Status.ReadyReplicas--
				}
			}
			if scenario == "wrong published version" {
				sts.Annotations[constants.AnnotationVoterTemplateVersion] = "2.8.0"
			}
			if scenario == "pending image" {
				spec.Image = "openbao/openbao:next"
			}
			if scenario == "pending version" {
				cluster.Spec.Version = "2.8.0"
				growth := spec
				growth.Replicas = 5
				cluster.Spec.Replicas = 5
				require.Equal(t, VoterChange{Replicas: 3, Action: PrepareVoterUpgrade}, assessVoters(cluster, sts, growth))
				cluster.Spec.Replicas = spec.Replicas
			}
			if scenario == "different config" {
				cm.Data[configFileName] = "unexpected-bytes"
			}
			objects := make([]client.Object, 0, 2+*sts.Spec.Replicas)
			objects = append(objects, sts, cm)
			for i := range *sts.Spec.Replicas {
				pod := newRevisionInferencePod(sts, i, true)
				pod.UID = types.UID(pod.Name)
				pod.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.CurrentRevision
				if previous := sts.Annotations[constants.AnnotationVoterPreviousImage]; previous != "" {
					pod.Spec.Containers[0].Image = previous
				}
				if i == 1 {
					switch scenario {
					case "mixed image references":
						pod.Spec.Containers[0].Image = sts.Annotations[constants.AnnotationResolvedMainImage]
					case "stale image":
						pod.Spec.Containers[0].Image = "prior-server-image"
					case "unexpected registration":
						pod.Labels[portopenbao.LabelVersion] = "2.9.9"
					case "missing promoted voter":
						continue
					case "foreign voter":
						pod.OwnerReferences[0].UID = otherVoterOwner
					case "mixed revisions":
						pod.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.UpdateRevision
					case "unready voter":
						pod.Status.Conditions[0].Status = corev1.ConditionFalse
					}
				}
				objects = append(objects, pod)
			}
			m := NewManager(revisionInferenceTestClient(t, objects...), testScheme, "")
			require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
			checked := false
			check := func(content string, finishing bool) (bool, error) {
				checked = true
				require.False(t, finishing)
				require.Equal(t, published, content)
				return scenario != "missing input", nil
			}
			result, err := m.ReconcileVoterRolloutBeforeScaleDown(t.Context(), logr.Discard(), cluster, spec, sts, nil, check)
			require.NoError(t, err)
			if matching && scenario != "matching unobserved" {
				require.Equal(t, VoterScaleDownCheckSafety, result)
				if scenario == "matching ready" {
					// An absent peer cannot prove a majority of two voters.
					two := sts.DeepCopy()
					*two.Spec.Replicas = 2
					two.Status.Replicas, two.Status.ReadyReplicas = 2, 2
					two.Status.CurrentReplicas, two.Status.UpdatedReplicas = 2, 2
					require.Equal(t, checkDeferredVoterInputs, readVoterTemplate(two).planVoterScaleDown(cluster, spec))
				}
			} else {
				require.Equal(t, VoterScaleDownWaitForRollout, result)
			}
			require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
			require.EqualValues(t, 3, *sts.Spec.Replicas)
			activate := scenario == "activate" || scenario == resolvedImage || scenario == "pending version" || scenario == "pending image"
			require.Equal(t, activate || scenario == "missing input", checked)
			if activate {
				require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
				require.Equal(t, fingerprint, sts.Annotations[constants.AnnotationVoterRolloutTemplate])
				require.Equal(t, fingerprint, sts.Annotations[constants.AnnotationVoterTemplateRepair])
				require.Equal(t, cluster.Status.CurrentVersion, sts.Annotations[constants.AnnotationVoterTemplateVersion])
				require.Equal(t, cluster.Spec.Image, readVoterTemplate(sts).image)
				sts.Status.ObservedGeneration = sts.Generation
				require.Equal(t, continueVoterRollout, readVoterTemplate(sts).planVoterScaleDown(cluster, spec))
				return
			}
			require.Equal(t, deferredVoterTemplate+fingerprint, sts.Annotations[constants.AnnotationVoterRolloutTemplate])
			require.EqualValues(t, 3, portworkload.VoterPartition(sts))
		})
	}
}
