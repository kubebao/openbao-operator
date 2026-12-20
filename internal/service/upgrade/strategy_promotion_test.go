package upgrade

import (
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func TestReverseDeferredPromotion(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	for _, scenario := range []string{
		"idle", "single", "resolved image", "mixed images", "unobserved", "incomplete partition", "released voter", "retry", "repair",
		"other version", "prefix hold", "other digest", "other image", "other owner", "wrong owner kind",
		"missing UID", "unready", "no marker", "malformed marker", "wrong revision",
	} {
		t.Run(scenario, func(t *testing.T) {
			cluster := healthyStrategyTransitionCluster(api.UpdateStrategyRollingUpdate, api.UpdateStrategyBlueGreen, "")
			cluster.UID, cluster.Generation = "cluster", 3
			cluster.Status.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseIdle, BlueRevision: "blue", BlueImage: cluster.Spec.Image}
			if scenario == "single" {
				cluster.Spec.Replicas, cluster.Status.ReadyReplicas = 1, 1
			}
			sts := steadyStrategyStatefulSet(cluster, "bao-blue", "blue", "current")
			sts.UID = "voters"
			sts.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(cluster, api.GroupVersion.WithKind("OpenBaoCluster"))}
			sts.Annotations = map[string]string{
				constants.AnnotationOpenBaoOwnerUID:      string(cluster.UID),
				constants.AnnotationVoterTemplateVersion: cluster.Spec.Version,
				constants.AnnotationResolvedMainImage:    cluster.Spec.Image,
				constants.AnnotationClusterGeneration:    "2",
				constants.AnnotationVoterRolloutTemplate: portworkload.DeferredVoterTemplatePrefix + strings.Repeat("a", 64),
			}
			sts.Status.UpdateRevision, sts.Status.UpdatedReplicas = "next", 0
			partition := sts.Spec.UpdateStrategy.RollingUpdate.Partition
			*partition = cluster.Spec.Replicas
			switch scenario {
			case "unobserved":
				sts.Status.ObservedGeneration = 0
			case "incomplete partition":
				*partition--
			case "released voter":
				sts.Status.UpdatedReplicas = 1
			case "retry":
				sts.Annotations[constants.AnnotationVoterRetryHold] = "true"
			case "repair":
				sts.Annotations[constants.AnnotationVoterTemplateRepair] = "repair"
			case "other version":
				sts.Annotations[constants.AnnotationVoterTemplateVersion] = "v" + cluster.Spec.Version
			case "prefix hold":
				sts.Annotations[constants.AnnotationVoterPrefixHold] = string(sts.UID)
			case "other digest":
				sts.Annotations[constants.AnnotationVoterDigestSource] = "previous"
			case "malformed marker":
				sts.Annotations[constants.AnnotationVoterRolloutTemplate] = portworkload.DeferredVoterTemplatePrefix + strings.Repeat("x", 64)
			case "no marker":
				delete(sts.Annotations, constants.AnnotationVoterRolloutTemplate)
			}
			resolved := scenario == "resolved image" || scenario == "mixed images"
			if resolved {
				sts.Annotations[constants.AnnotationVoterPreviousImage] = cluster.Spec.Image
				digest := "quay.io/openbao/openbao@sha256:" + strings.Repeat("a", 64)
				sts.Annotations[constants.AnnotationResolvedMainImage] = digest
				sts.Spec.Template.Spec.Containers[0].Image = digest
			}
			objects := make([]client.Object, 0, 1+cluster.Spec.Replicas)
			objects = append(objects, sts)
			for ordinal := range cluster.Spec.Replicas {
				pod := readyStrategyPod(cluster, sts.Name, "blue", sts.Status.CurrentRevision, ordinal)
				pod.UID = types.UID(pod.Name)
				pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
				pod.Spec = *sts.Spec.Template.Spec.DeepCopy()
				if resolved && (scenario != "mixed images" || ordinal != 0) {
					pod.Spec.Containers[0].Image = sts.Annotations[constants.AnnotationVoterPreviousImage]
				}
				if ordinal == 0 {
					switch scenario {
					case "other image":
						pod.Spec.Containers[0].Image = "previous-image"
					case "other owner":
						pod.OwnerReferences[0].UID = "other"
					case "wrong owner kind":
						pod.OwnerReferences[0].Kind = "Job"
					case "missing UID":
						pod.UID = ""
					case "unready":
						pod.Status.Conditions[0].Status = corev1.ConditionFalse
					case "wrong revision":
						pod.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.UpdateRevision
					}
				}
				objects = append(objects, pod)
			}
			mgr := NewStrategyTransitionManager(fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build())
			_, err := mgr.Reconcile(t.Context(), logr.Discard(), cluster)
			if scenario != "idle" && scenario != "single" && scenario != "resolved image" {
				require.Error(t, err)
				require.Equal(t, api.UpdateStrategyRollingUpdate, cluster.Status.AcceptedUpgradeStrategy)
				return
			}
			require.NoError(t, err)
			require.Equal(t, api.UpdateStrategyBlueGreen, cluster.Status.AcceptedUpgradeStrategy)
			require.Equal(t, sts.Name, portworkload.StableVoterStatefulSetName(cluster))
			require.Equal(t, sts.Status.CurrentRevision, cluster.Status.BlueGreen.BlueControllerRevision)
			if resolved {
				// The digest was published under a full partition. The original
				// voters still run the tag, so it remains the active Blue image.
				require.Equal(t, cluster.Spec.Image, cluster.Status.BlueGreen.BlueImage)
				cluster.Spec.Version = "v" + cluster.Spec.Version
				require.Equal(t, cluster.Spec.Version, BlueGreenCompletionVersion(cluster))
				cluster.Spec.Image = sts.Annotations[constants.AnnotationResolvedMainImage]
				require.Empty(t, BlueGreenCompletionVersion(cluster))
			}
		})
	}
}

func TestVerifiedBlueImageSpelling(t *testing.T) {
	cluster := healthyStrategyTransitionCluster(api.UpdateStrategyBlueGreen, api.UpdateStrategyBlueGreen, "")
	cluster.Spec.ImageVerification = &api.ImageVerificationConfig{Enabled: true}
	revision := portworkload.OpenBaoClusterRevision(cluster.Spec.Version, cluster.Spec.Image, cluster.Spec.Replicas)
	digest := "quay.io/openbao/openbao@sha256:" + strings.Repeat("b", 64)
	cluster.Status.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseIdle, BlueRevision: revision, BlueControllerRevision: "converged", BlueImage: digest}
	cluster.Spec.Version = "v" + cluster.Spec.Version
	// A historical revision is not proof of the digest currently behind the tag.
	require.Empty(t, BlueGreenCompletionVersion(cluster))
	cluster.Status.BlueGreen.GreenVersion = cluster.Spec.Version
	require.Equal(t, cluster.Spec.Version, BlueGreenCompletionVersion(cluster))
	cluster.Status.BlueGreen.GreenVersion = ""
	cluster.Status.CurrentVersion, cluster.Spec.Version = cluster.Spec.Version, cluster.Status.CurrentVersion
	require.Empty(t, BlueGreenCompletionVersion(cluster))
	cluster.Spec.ImageVerification.Enabled = false
	require.Empty(t, BlueGreenCompletionVersion(cluster))
	cluster.Spec.ImageVerification.Enabled = true
	cluster.Status.BlueGreen.BlueImage = "example.org/mirror@sha256:" + strings.Repeat("b", 64)
	require.Empty(t, BlueGreenCompletionVersion(cluster))
	cluster.Status.BlueGreen.BlueImage = digest
	cluster.Spec.Image = "quay.io/openbao/openbao:another-tag"
	require.Empty(t, BlueGreenCompletionVersion(cluster))
	cluster.Spec.Image = "quay.io/openbao/openbao@sha256:" + strings.Repeat("c", 64)
	require.Empty(t, BlueGreenCompletionVersion(cluster))
}

func TestReturnedBlueRevisionDoesNotConfirmEarlierVersion(t *testing.T) {
	cluster := healthyStrategyTransitionCluster(api.UpdateStrategyBlueGreen, api.UpdateStrategyBlueGreen, "")
	revision := portworkload.OpenBaoClusterRevision(cluster.Spec.Version, cluster.Spec.Image, cluster.Spec.Replicas)
	// A rolling update kept the pool name. Returning to BlueGreen
	// recorded the running StatefulSet revision before the old version
	// and image were requested again.
	cluster.Status.CurrentVersion = "2.7.4"
	require.NotEqual(t, cluster.Spec.Version, cluster.Status.CurrentVersion)
	bg := &api.BlueGreenStatus{
		Phase: api.PhaseIdle, BlueRevision: revision, BlueControllerRevision: "rolling-version", BlueImage: "openbao/openbao:2.7.4",
	}
	cluster.Status.BlueGreen = bg
	require.Empty(t, BlueGreenCompletionVersion(cluster))

	// A legacy promotion without a controller revision can still
	// establish completion from the exact selected revision.
	bg.BlueControllerRevision = ""
	bg.BlueImage = cluster.Spec.Image
	require.Equal(t, cluster.Spec.Version, BlueGreenCompletionVersion(cluster))
}
