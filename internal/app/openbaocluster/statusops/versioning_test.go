package statusops

import (
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

func TestObservedVersionFromPods_UsesLeaderWhenUnambiguous(t *testing.T) {
	pod0 := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cluster-0",
			Labels: map[string]string{
				portopenbao.LabelVersion: "2.0.0",
			},
		},
	}
	leader := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cluster-1",
			Labels: map[string]string{
				portopenbao.LabelVersion: "2.1.0",
			},
		},
	}

	state := &StatusState{
		Pods:        []corev1.Pod{pod0, leader},
		Pod0:        &pod0,
		LeaderCount: 1,
		LeaderName:  "cluster-1",
	}

	got := ObservedVersionFromPods(state)
	assert.Equal(t, "2.1.0", got)
}

func TestObservedVersionFromPods_IgnoresLeaderVersionWhenAmbiguous(t *testing.T) {
	pod0 := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cluster-0",
			Labels: map[string]string{
				portopenbao.LabelVersion: "2.0.0",
			},
		},
	}
	leaderCandidate := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cluster-1",
			Labels: map[string]string{
				portopenbao.LabelVersion: "2.1.0",
			},
		},
	}

	state := &StatusState{
		Pods:        []corev1.Pod{pod0, leaderCandidate},
		Pod0:        &pod0,
		LeaderCount: 2,
		LeaderName:  "cluster-1",
	}

	got := ObservedVersionFromPods(state)
	assert.Equal(t, "2.0.0", got)
}

func TestReconcileCurrentVersion_SkipsWhenRollingUpgradeStatusExists(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			Initialized:    true,
			CurrentVersion: "2.4.3",
			Upgrade: &openbaov1alpha1.UpgradeProgress{
				TargetVersion: "2.4.4",
				Failure: &openbaov1alpha1.ControllerErrorStatus{
					Reason: "UpgradeFailed",
				},
			},
		},
	}

	state := &StatusState{
		RollingUpgradeInProgress: true,
		UpgradeInProgress:        false,
		UpgradeFailed:            true,
	}

	ReconcileCurrentVersion(logr.Discard(), cluster, state, "2.4.4")
	assert.Equal(t, "2.4.3", cluster.Status.CurrentVersion)
}

func TestReconcileCurrentVersion_DoesNotRegressWhenObservedVersionIsLower(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			Initialized:    true,
			CurrentVersion: "2.4.4",
		},
	}

	state := &StatusState{
		RollingUpgradeInProgress: false,
		BlueGreenInProgress:      false,
		UpgradeInProgress:        false,
	}

	ReconcileCurrentVersion(logr.Discard(), cluster, state, "2.4.3")
	assert.Equal(t, "2.4.4", cluster.Status.CurrentVersion)
}

func TestReconcileCurrentVersion_AdvancesWhenObservedVersionIsHigher(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			Initialized:    true,
			CurrentVersion: "2.4.3",
		},
	}

	state := &StatusState{
		RollingUpgradeInProgress: false,
		BlueGreenInProgress:      false,
		UpgradeInProgress:        false,
	}

	ReconcileCurrentVersion(logr.Discard(), cluster, state, "2.4.4")
	assert.Equal(t, "2.4.4", cluster.Status.CurrentVersion)
}

func TestReconcileCurrentVersion_AdvancesAfterRollingUpgradeFinalization(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Version: "2.4.4",
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			Initialized:    true,
			CurrentVersion: "2.4.3",
			Upgrade:        nil, // rolling manager finalized by clearing upgrade status only
		},
	}

	state := &StatusState{
		RollingUpgradeInProgress: false,
		BlueGreenInProgress:      false,
		UpgradeInProgress:        false,
	}

	ReconcileCurrentVersion(logr.Discard(), cluster, state, "2.4.4")
	assert.Equal(t, "2.4.4", cluster.Status.CurrentVersion)
}

func TestReconcileCurrentVersion_PublishesCompletedRollingUpgrade(t *testing.T) {
	completedAt := metav1.Now()
	cluster := &openbaov1alpha1.OpenBaoCluster{
		Spec: openbaov1alpha1.OpenBaoClusterSpec{Version: "2.6.3"},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			Initialized:    true,
			CurrentVersion: "2.6.1",
			Upgrade: &openbaov1alpha1.UpgradeProgress{
				FromVersion: "2.6.1", TargetVersion: "2.6.2", CompletedAt: &completedAt,
			},
		},
	}
	progress := cluster.Status.Upgrade.DeepCopy()
	ReconcileCurrentVersion(logr.Discard(), cluster, &StatusState{RollingUpgradeInProgress: true}, "")
	assert.Equal(t, "2.6.2", cluster.Status.CurrentVersion)
	assert.Equal(t, progress, cluster.Status.Upgrade)
}

func TestReconcileCurrentVersion_FallsBackToSpecVersionAfterInitialization(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Version: "2.4.4",
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			Initialized:    true,
			CurrentVersion: "",
		},
	}

	state := &StatusState{
		RollingUpgradeInProgress: false,
		BlueGreenInProgress:      false,
		UpgradeInProgress:        false,
	}

	ReconcileCurrentVersion(logr.Discard(), cluster, state, "")
	assert.Equal(t, "2.4.4", cluster.Status.CurrentVersion)
}

func TestReconcileCurrentVersion_DoesNotFallbackToSpecVersionDuringBlueGreenUpgrade(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Version: "2.4.4",
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			Initialized:    true,
			CurrentVersion: "",
		},
	}

	state := &StatusState{
		RollingUpgradeInProgress: false,
		BlueGreenInProgress:      true,
		UpgradeInProgress:        true,
	}

	ReconcileCurrentVersion(logr.Discard(), cluster, state, "")
	assert.Equal(t, "", cluster.Status.CurrentVersion)
}

func TestReconcileCurrentVersion_RecognizesLegacyBlueGreenCompletion(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Version:  "2.4.4",
			Image:    "openbao/openbao:2.4.4",
			Replicas: 3,
			Upgrade: &openbaov1alpha1.UpgradeConfig{
				Strategy: openbaov1alpha1.UpdateStrategyBlueGreen,
			},
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			Initialized:    true,
			CurrentVersion: "2.4.3",
			BlueGreen: &openbaov1alpha1.BlueGreenStatus{
				Phase:        openbaov1alpha1.PhaseIdle,
				BlueRevision: upgrade.OpenBaoClusterRevision("2.4.4", "openbao/openbao:2.4.4", 3),
			},
		},
	}

	// A RollingUpdate can reuse the pool name. Returning to BlueGreen
	// with that name does not prove that the old request completed.
	returned := cluster.DeepCopy()
	returned.Status.BlueGreen.BlueControllerRevision = "rolling-version"
	returned.Status.BlueGreen.BlueImage = "openbao/openbao:2.4.3"
	ReconcileCurrentVersion(logr.Discard(), returned, &StatusState{}, "")
	assert.Equal(t, "2.4.3", returned.Status.CurrentVersion)

	ReconcileCurrentVersion(logr.Discard(), cluster, &StatusState{}, "2.4.4")
	assert.Equal(t, "2.4.4", cluster.Status.CurrentVersion)
}

func TestReconcileCurrentVersion_PublishesOnlyPromotedTarget(t *testing.T) {
	const previous, promoted, requested = "2.4.3", "v2.4.4", "2.4.5"
	for _, tt := range []struct {
		name, observed, want string
	}{
		{"missing label", "", promoted},
		{"matching label", "2.4.4", promoted},
		{"previous label", previous, previous},
		{"later request", requested, previous},
		{"different build", "2.4.4+other", previous},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := &openbaov1alpha1.OpenBaoCluster{}
			cluster.Spec.Version = requested
			cluster.Status.Initialized = true
			cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyBlueGreen
			cluster.Status.CurrentVersion = previous
			cluster.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{
				Phase: openbaov1alpha1.PhaseIdle, BlueRevision: "promoted", GreenVersion: promoted,
			}
			ReconcileCurrentVersion(logr.Discard(), cluster, &StatusState{}, tt.observed)
			assert.Equal(t, tt.want, cluster.Status.CurrentVersion)
			assert.Equal(t, promoted, cluster.Status.BlueGreen.GreenVersion)
			if tt.want == promoted {
				// AdminOps consumed the acknowledgement. A later Pod label must
				// not undo the version spelling that it acknowledged.
				cluster.Status.BlueGreen.GreenVersion = ""
				ReconcileCurrentVersion(logr.Discard(), cluster, &StatusState{}, "2.4.4")
				assert.Equal(t, promoted, cluster.Status.CurrentVersion)
			}
		})
	}
}

func TestBlueGreenVersionRegistration(t *testing.T) {
	const target = "v2.7.3+build.5"
	cluster := &openbaov1alpha1.OpenBaoCluster{}
	cluster.Spec.Version = "2.7.4"
	cluster.Status.Initialized = true
	cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyBlueGreen
	cluster.Status.CurrentVersion = "2.7.2"
	cluster.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{
		Phase: openbaov1alpha1.PhaseIdle, BlueRevision: "promoted", GreenVersion: target,
	}
	publish := func(label string) string {
		ReconcileCurrentVersion(logr.Discard(), cluster, &StatusState{}, label)
		return cluster.Status.CurrentVersion
	}
	assert.Equal(t, "2.7.2", publish("2.7.3-build.6"))
	assert.Equal(t, "2.7.2", publish("2.7.3"))
	assert.Equal(t, target, publish("2.7.3-build.5"))
	cluster.Status.BlueGreen.GreenVersion = ""
	assert.Equal(t, target, publish("2.7.3-build.5"))
}

func TestBlueGreenPrefixChangeRequiresMatchingImage(t *testing.T) {
	const current, requested = "v2.7.3", "2.7.3"
	for _, tt := range []struct {
		name, blueImage, image, want string
	}{
		{"same custom image", "example.com/bao:stable", "example.com/bao:stable", requested},
		{"different custom image", "example.com/bao:stable", "example.com/bao:next", current},
		{"same default image", constants.GetOpenBaoImage(requested), "", requested},
		{"different default image", constants.GetOpenBaoImage(current), "", current},
		{"missing image evidence", "", "", current},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := &openbaov1alpha1.OpenBaoCluster{}
			cluster.Spec.Version, cluster.Spec.Image = requested, tt.image
			cluster.Status.Initialized = true
			cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyBlueGreen
			cluster.Status.CurrentVersion = current
			cluster.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{
				Phase: openbaov1alpha1.PhaseIdle, BlueRevision: "blue", BlueImage: tt.blueImage,
			}
			// A bare registration label alone cannot confirm an image change.
			ReconcileCurrentVersion(logr.Discard(), cluster, &StatusState{}, requested)
			assert.Equal(t, tt.want, cluster.Status.CurrentVersion)
		})
	}
}

func TestVersionRegistrationAfterStrategyChange(t *testing.T) {
	for _, tt := range []struct{ current, label, want string }{
		{"2.7.3-rc.1+build.5", "2.7.3-rc.1-build.5", "2.7.3-rc.1+build.5"},
		{"2.7.3-rc.1+build.5", "2.7.4", "2.7.4"},
		{"v2.7.3", "2.7.3", "2.7.3"},
	} {
		t.Run(tt.label, func(t *testing.T) {
			cluster := &openbaov1alpha1.OpenBaoCluster{}
			cluster.Status.Initialized = true
			cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyRollingUpdate
			cluster.Status.CurrentVersion = tt.current
			cluster.Spec.Version = tt.current
			ReconcileCurrentVersion(logr.Discard(), cluster, &StatusState{}, tt.label)
			assert.Equal(t, tt.want, cluster.Status.CurrentVersion)
		})
	}
}

func TestRollingVersionUsesSettledVoterSpelling(t *testing.T) {
	const label, declared = "2.7.2", "v2.7.2"
	cluster := &openbaov1alpha1.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: "test", UID: "cluster"}}
	cluster.Status.Initialized = true
	cluster.Spec.Version = label // A prefix removal can arrive before Status catches up.
	image := constants.GetOpenBaoImage(declared)
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: cluster.Name, Namespace: cluster.Namespace, UID: "voters", Generation: 2,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))},
			Annotations:     map[string]string{constants.AnnotationVoterTemplateVersion: declared, constants.AnnotationResolvedMainImage: image},
		},
		Spec:   appsv1.StatefulSetSpec{Replicas: ptr.To(int32(1))},
		Status: appsv1.StatefulSetStatus{ObservedGeneration: 2, Replicas: 1, ReadyReplicas: 1, CurrentRevision: "old", UpdateRevision: "old"},
	}
	sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: constants.ContainerBao, Image: image}}
	for _, tc := range []struct {
		name, current, observed, want string
		mutate                        func(*appsv1.StatefulSet)
	}{
		{"initial", "", label, declared, nil},
		{"before registration", "", "", declared, nil},
		{"previous registration", label, label, declared, nil},
		{"temporary loss of registration", label, "", declared, nil},
		{"still partitioned", declared, label, declared, func(sts *appsv1.StatefulSet) {
			sts.Annotations[constants.AnnotationVoterTemplateVersion] = label
			sts.Status.UpdateRevision = "new"
		}},
		{"settled after a configuration edit", declared, label, label, func(sts *appsv1.StatefulSet) {
			sts.Annotations[constants.AnnotationVoterTemplateVersion] = label
		}},
		{"correction", declared, label, declared, nil},
		{"higher version", label, "2.7.3", "2.7.3", nil},
		{"legacy default image", label, label, declared, func(sts *appsv1.StatefulSet) {
			delete(sts.Annotations, constants.AnnotationVoterTemplateVersion)
		}},
		{"legacy without registration", "", "", declared, func(sts *appsv1.StatefulSet) {
			delete(sts.Annotations, constants.AnnotationVoterTemplateVersion)
		}},
		{"legacy bare image", declared, declared, label, func(sts *appsv1.StatefulSet) {
			delete(sts.Annotations, constants.AnnotationVoterTemplateVersion)
			sts.Annotations[constants.AnnotationResolvedMainImage] = constants.GetOpenBaoImage(label)
			sts.Spec.Template.Spec.Containers[0].Image = sts.Annotations[constants.AnnotationResolvedMainImage]
		}},
		{"legacy stale image", label, label, label, func(sts *appsv1.StatefulSet) {
			delete(sts.Annotations, constants.AnnotationVoterTemplateVersion)
			sts.Annotations[constants.AnnotationResolvedMainImage] = constants.GetOpenBaoImage(label)
		}},
		{"legacy custom repository", label, label, label, func(sts *appsv1.StatefulSet) {
			delete(sts.Annotations, constants.AnnotationVoterTemplateVersion)
			sts.Annotations[constants.AnnotationResolvedMainImage] = "example.invalid/custom:" + declared
			sts.Spec.Template.Spec.Containers[0].Image = sts.Annotations[constants.AnnotationResolvedMainImage]
		}},
		{"legacy digest", label, label, label, func(sts *appsv1.StatefulSet) {
			delete(sts.Annotations, constants.AnnotationVoterTemplateVersion)
			sts.Annotations[constants.AnnotationResolvedMainImage] = image + "@sha256:0123456789"
			sts.Spec.Template.Spec.Containers[0].Image = sts.Annotations[constants.AnnotationResolvedMainImage]
		}},
		{"wrong UID", "", label, label, func(sts *appsv1.StatefulSet) { sts.OwnerReferences[0].UID = "other" }},
		{"stale status", "", label, label, func(sts *appsv1.StatefulSet) { sts.Status.ObservedGeneration-- }},
		{"divergent revisions", "", label, label, func(sts *appsv1.StatefulSet) { sts.Status.UpdateRevision = "new" }},
		{"image mismatch", "", label, label, func(sts *appsv1.StatefulSet) { sts.Spec.Template.Spec.Containers[0].Image = "other" }},
		{"unavailable", "", label, label, func(sts *appsv1.StatefulSet) { sts.Status.ReadyReplicas = 0 }},
		{"other version", "", label, label, func(sts *appsv1.StatefulSet) { sts.Annotations[constants.AnnotationVoterTemplateVersion] = "v2.7.3" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observed := sts.DeepCopy()
			if tc.mutate != nil {
				tc.mutate(observed)
			}
			c := cluster.DeepCopy()
			c.Status.CurrentVersion = tc.current
			ReconcileCurrentVersion(logr.Discard(), c, &StatusState{StatefulSet: observed}, tc.observed)
			assert.Equal(t, tc.want, c.Status.CurrentVersion)
		})
	}
}

func TestBlueGreenSpellingRequiresCurrentImageRequest(t *testing.T) {
	const target = "v2.7.4"
	const previous = "2.7.4"
	const original = "openbao/openbao:2.7.4"
	for _, tt := range []struct{ name, image, want string }{
		{"unchanged", original, target},
		{"retarget", "openbao/openbao:v2.7.4", previous},
		{"removed override", "", previous},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := &openbaov1alpha1.OpenBaoCluster{}
			cluster.Spec.Version, cluster.Spec.Image = target, tt.image
			cluster.Status.Initialized = true
			cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyBlueGreen
			cluster.Status.CurrentVersion = previous
			cluster.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{
				Phase: openbaov1alpha1.PhaseIdle, BlueRevision: "promoted", BlueControllerRevision: "running",
				GreenVersion: target, GreenImage: original,
			}
			ReconcileCurrentVersion(logr.Discard(), cluster, &StatusState{}, previous)
			assert.Equal(t, tt.want, cluster.Status.CurrentVersion)
		})
	}
}
