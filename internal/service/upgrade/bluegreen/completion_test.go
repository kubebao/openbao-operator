package bluegreen

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

const promotedSetUID = "promoted-uid"

func TestBlueGreenWaitsBeforeStartingAnotherUpgrade(t *testing.T) {
	for _, name := range []string{
		"legacy", "new version", "change strategy", "recovered label", "prefix removed", "unrevisioned Blue",
	} {
		t.Run(name, func(t *testing.T) {
			cluster := newBlueGreenCluster()
			cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyBlueGreen
			cluster.Spec.Upgrade.PreUpgradeSnapshot = true
			bg := cluster.Status.BlueGreen
			bg.Phase = openbaov1alpha1.PhaseIdle
			bg.BlueImage = cluster.Spec.Image
			bg.BlueRevision = upgrade.OpenBaoClusterRevision(cluster.Spec.Version, cluster.Spec.Image, cluster.Spec.Replicas)
			target := cluster.Spec.Version
			switch name {
			case "unrevisioned Blue":
				cluster.Status.CurrentVersion = "v" + target
				bg.BlueRevision = ""
				bg.BlueControllerRevision = "original-voters"
			case "prefix removed":
				cluster.Status.CurrentVersion = "v" + target
				bg.BlueRevision = upgrade.OpenBaoClusterRevision(cluster.Status.CurrentVersion, cluster.Spec.Image, cluster.Spec.Replicas)
			case "recovered label":
				// Recovery can read a Pod version without the requested v prefix.
				bg.GreenVersion = target
				cluster.Status.CurrentVersion = target
				cluster.Spec.Version = "v" + target
				bg.BlueRevision = upgrade.OpenBaoClusterRevision(cluster.Spec.Version, cluster.Spec.Image, cluster.Spec.Replicas)
				target = cluster.Spec.Version
			case "new version":
				bg.GreenVersion = target
				cluster.Spec.Version = "2.5.1"
				cluster.Spec.Image = "openbao/openbao:2.5.1"
			case "change strategy":
				bg.GreenVersion = target
				cluster.Spec.Upgrade.Strategy = openbaov1alpha1.UpdateStrategyRollingUpdate
			}
			scheme := newBlueGreenTestScheme(t)
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cluster).WithObjects(cluster).Build()
			_, err := upgrade.NewStrategyTransitionManager(c).Reconcile(t.Context(), logr.Discard(), cluster)
			require.NoError(t, err)
			require.Equal(t, openbaov1alpha1.UpdateStrategyBlueGreen, cluster.Status.AcceptedUpgradeStrategy)

			manager := &Manager{client: c, reader: c, scheme: scheme}
			result, err := manager.Reconcile(t.Context(), logr.Discard(), cluster)
			require.NoError(t, err)
			require.Positive(t, result.RequeueAfter)
			require.Nil(t, cluster.Status.OperationLock)
			require.Empty(t, bg.OperationID)
			require.Empty(t, bg.GreenRevision)
			require.Empty(t, bg.PreUpgradeSnapshotJobName)
			require.Equal(t, target, upgrade.BlueGreenCompletionVersion(cluster))
		})
	}
}

func TestBlueGreenPrefixChangeStartsUpgradeForNewImage(t *testing.T) {
	const version = "2.7.3"
	for _, tt := range []struct {
		name, current, requested, blueImage, image string
	}{
		{"new digest", version, "v" + version, "example.com/bao@sha256:" + strings.Repeat("a", 64),
			"example.com/bao@sha256:" + strings.Repeat("b", 64)},
		{"new default tag", "v" + version, version, constants.GetOpenBaoImage("v" + version), ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := newBlueGreenCluster()
			cluster.Status.CurrentVersion = tt.current
			cluster.Spec.Version, cluster.Spec.Image = tt.requested, tt.image
			bg := cluster.Status.BlueGreen
			bg.Phase, bg.BlueImage = openbaov1alpha1.PhaseIdle, tt.blueImage
			bg.BlueRevision = upgrade.OpenBaoClusterRevision(tt.current, tt.blueImage, cluster.Spec.Replicas)
			sts := executionTestStatefulSet(cluster, bg.BlueRevision, cluster.Spec.Replicas, tt.blueImage)
			scheme := newBlueGreenTestScheme(t)
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cluster).WithObjects(cluster, sts).Build()
			manager := &Manager{client: c, reader: c, scheme: scheme}

			_, err := manager.Reconcile(t.Context(), logr.Discard(), cluster)
			require.NoError(t, err)
			require.Equal(t, openbaov1alpha1.PhaseDeployingGreen, cluster.Status.BlueGreen.Phase)
			require.Equal(t, tt.current, cluster.Status.CurrentVersion)
			require.Equal(t, tt.requested, cluster.Status.BlueGreen.GreenVersion)
			require.Equal(t, tt.image, cluster.Status.BlueGreen.GreenImage)
			require.NotNil(t, cluster.Status.OperationLock)
		})
	}
}

func TestBlueGreenReleaseFailurePreservesCompletionInputs(t *testing.T) {
	cluster := newPhaseMachineCluster()
	cluster.Status.BlueGreen.Phase = openbaov1alpha1.PhaseCleanup
	core.CaptureBlueGreenTarget(cluster)
	cluster.Status.BlueGreen.GreenRevision = upgrade.OpenBaoClusterRevision(cluster.Spec.Version, cluster.Spec.Image, cluster.Spec.Replicas)
	cluster.Status.OperationLock = &openbaov1alpha1.OperationLockStatus{
		Operation: openbaov1alpha1.ClusterOperationUpgrade, Holder: core.UpgradeOperationLockHolder,
	}
	before := cluster.Status.BlueGreen.DeepCopy()
	scheme := newBlueGreenTestScheme(t)
	interrupted := errors.New("interrupted lock release")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).
		WithStatusSubresource(cluster).WithInterceptorFuncs(interceptor.Funcs{
		SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
			return interrupted
		},
	}).Build()
	manager := &Manager{client: c, reader: c, scheme: scheme}
	_, err := manager.completeBlueGreenUpgrade(t.Context(), logr.Discard(), cluster)
	require.ErrorIs(t, err, interrupted)
	require.Equal(t, before, cluster.Status.BlueGreen)
}

func TestCompletionRecognizesDefaultImageAfterReplicaEdit(t *testing.T) {
	cluster := newPhaseMachineCluster()
	cluster.Spec.Version, cluster.Spec.Image = "2.5.0-rc.1", ""
	core.CaptureBlueGreenTarget(cluster)
	bg := cluster.Status.BlueGreen
	bg.Phase = openbaov1alpha1.PhaseCleanup
	bg.GreenRevision = upgrade.OpenBaoClusterRevision(bg.GreenVersion, bg.GreenImage, bg.GreenReplicas)
	image := constants.GetOpenBaoImage(cluster.Spec.Version)
	sts := executionTestStatefulSet(cluster, bg.GreenRevision, bg.GreenReplicas, image)
	manager := &Manager{reader: fake.NewClientBuilder().WithScheme(newBlueGreenTestScheme(t)).WithObjects(sts).Build()}

	cluster.Spec.Replicas = 5
	require.NoError(t, manager.ensureExecutionState(t.Context(), cluster))
	require.Equal(t, image, bg.GreenImage)
	_, err := manager.completeBlueGreenUpgrade(t.Context(), logr.Discard(), cluster)
	require.NoError(t, err)
	require.Equal(t, openbaov1alpha1.PhaseIdle, bg.Phase)
	require.Equal(t, cluster.Spec.Version, bg.GreenVersion)
	require.EqualValues(t, 3, bg.BlueReplicas)
}

func TestLegacyCompletionUsesMatchingRevisionWithoutPodLabels(t *testing.T) {
	cluster := newPhaseMachineCluster()
	cluster.Spec.Version = "2.5.0+build.5"
	manager := &Manager{}
	bg := cluster.Status.BlueGreen
	bg.Phase = openbaov1alpha1.PhaseCleanup
	bg.GreenRevision = manager.calculateRevision(cluster)
	core.CaptureBlueGreenTarget(cluster)
	bg.GreenVersion = "2.5.0-build.5"
	_, err := manager.completeBlueGreenUpgrade(t.Context(), logr.Discard(), cluster)
	require.NoError(t, err)
	require.Equal(t, openbaov1alpha1.PhaseIdle, bg.Phase)
	require.Equal(t, cluster.Spec.Version, bg.GreenVersion)
}

func TestLegacyCompletionWaitsForPromotedVoterVersion(t *testing.T) {
	const savedLabel = "saved label"
	for _, name := range []string{
		"missing label", "invalid label", "previous controller", "terminating voter",
		"different cluster", "out of range", "conflicting versions", "read replica", "ambiguous version", savedLabel,
	} {
		t.Run(name, func(t *testing.T) {
			cluster := newPhaseMachineCluster()
			bg := cluster.Status.BlueGreen
			bg.Phase = openbaov1alpha1.PhaseRestoringReadReplicas
			bg.BlueRevision, bg.GreenRevision = bg.GreenRevision, ""
			cluster.Status.OperationLock = &openbaov1alpha1.OperationLockStatus{
				Operation: openbaov1alpha1.ClusterOperationUpgrade, Holder: core.UpgradeOperationLockHolder,
			}
			sts := executionTestStatefulSet(cluster, bg.BlueRevision, 3, cluster.Spec.Image)
			sts.UID = promotedSetUID
			sts.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))}
			require.NoError(t, resourceownership.SetOwnerUIDAnnotation(sts, cluster))
			sts.Spec.Template.Labels = resourceidentity.VoterPodSelectorLabelsWithRevision(cluster, bg.BlueRevision)
			pod := newRevisionPod(cluster, bg.BlueRevision, sts.Name+"-0")
			pod.UID = "voter-uid"
			pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
			pod.Labels = resourceidentity.VoterPodSelectorLabelsWithRevision(cluster, bg.BlueRevision)
			pod.Labels[portopenbao.LabelVersion] = cluster.Spec.Version
			cluster.Spec.Version, cluster.Spec.Image = "2.6.0", "openbao:2.6.0"
			before, voter := sts.DeepCopy(), pod.DeepCopy()
			objects := []client.Object{before, voter}
			switch name {
			case "missing label":
				delete(voter.Labels, portopenbao.LabelVersion)
			case "invalid label":
				voter.Labels[portopenbao.LabelVersion] = "unknown"
			case "ambiguous version", savedLabel:
				voter.Labels[portopenbao.LabelVersion] = "2.5.0-build.5"
				if name == savedLabel {
					// Older controllers persisted a Pod label while recovering the image and count.
					bg.GreenVersion = voter.Labels[portopenbao.LabelVersion]
				}
			case "read replica":
				voter.Labels = resourceidentity.ReadReplicaPodSelectorLabels(cluster)
				voter.Labels[portopenbao.LabelVersion] = cluster.Status.CurrentVersion
			case "previous controller":
				voter.OwnerReferences[0].UID = "retired-uid"
			case "terminating voter":
				now := metav1.Now()
				voter.DeletionTimestamp, voter.Finalizers = &now, []string{"example.com/wait"}
			case "different cluster":
				before.OwnerReferences[0].UID = "previous-cluster"
			case "out of range":
				voter.Name = sts.Name + "-3"
			case "conflicting versions":
				other := voter.DeepCopy()
				other.Name, other.UID = sts.Name+"-1", "other-uid"
				other.Labels[portopenbao.LabelVersion] = cluster.Status.CurrentVersion
				objects = append(objects, other)
			}
			reconcile := func(objects ...client.Object) error {
				t.Helper()
				c := fake.NewClientBuilder().WithScheme(newBlueGreenTestScheme(t)).
					WithStatusSubresource(cluster).WithObjects(cluster).WithObjects(objects...).Build()
				manager := &Manager{client: c, reader: c}
				require.NoError(t, manager.ensureExecutionState(t.Context(), cluster))
				_, err := manager.handlePhaseRestoringReadReplicas(t.Context(), logr.Discard(), cluster)
				return err
			}
			originalVersion := bg.GreenVersion
			err := reconcile(objects...)
			if name == "ambiguous version" || name == savedLabel {
				// No trust bundle is available for the voter health read.
				require.True(t, apierrors.IsNotFound(err), "expected missing trust bundle, got %v", err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, openbaov1alpha1.PhaseRestoringReadReplicas, bg.Phase)
			require.NotNil(t, cluster.Status.OperationLock)
			require.Equal(t, originalVersion, bg.GreenVersion)
			require.NotEmpty(t, bg.GreenImage)
			require.EqualValues(t, 3, bg.GreenReplicas)

			// A restarted manager must retry even after it recovered the image and counts.
			require.NoError(t, reconcile(sts, pod))
			require.Equal(t, openbaov1alpha1.PhaseIdle, bg.Phase)
			require.Nil(t, cluster.Status.OperationLock)
			require.Equal(t, "2.5.0", bg.GreenVersion)
		})
	}
}

func TestPromotedVoterVersionUsesServerForAmbiguousLabels(t *testing.T) {
	cluster := newPhaseMachineCluster()
	sts := executionTestStatefulSet(cluster, "green", 2, cluster.Spec.Image)
	sts.UID = promotedSetUID
	pod := newRevisionPod(cluster, "green", sts.Name+"-0")
	pod.UID = "voter-0"
	pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
	for _, tt := range []struct{ label, server, other, want string }{
		{"2.7.3-build.5", "2.7.3+build.5", "2.7.3+build.5", "2.7.3+build.5"},
		{"2.7.3-001", "2.7.3+001", "2.7.3+001", "2.7.3+001"},
		{"2.7.3-rc.1", "2.7.3-rc.1", "2.7.3-rc.1", "2.7.3-rc.1"},
		{"2.7.3-rc.1-build.5", "2.7.3-rc.1+build.5", "2.7.3-rc.1+build.5", "2.7.3-rc.1+build.5"},
		{"2.7.3-build.5", "2.7.3+build.5", "2.7.3-build.5", ""},
		{"2.7.3-build.5", "2.7.3+build.6", "2.7.3+build.6", ""},
		{"2.7.3-build.5", "", "", ""},
	} {
		t.Run(tt.label+"/"+tt.other, func(t *testing.T) {
			pod.Labels[portopenbao.LabelVersion] = tt.label
			other := pod.DeepCopy()
			other.Name, other.UID = sts.Name+"-1", "voter-1"
			got, err := promotedVoterVersion(t.Context(), sts, []corev1.Pod{*pod, *other}, func(_ context.Context, name string) (string, error) {
				if name == pod.Name {
					return tt.server, nil
				}
				require.Equal(t, other.Name, name)
				return tt.other, nil
			})
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestPromotedVotersHaveIndependentReadDeadlines(t *testing.T) {
	cluster := newPhaseMachineCluster()
	sts := executionTestStatefulSet(cluster, "green", 7, cluster.Spec.Image)
	sts.UID = promotedSetUID
	pods := make([]corev1.Pod, 7)
	for i := range pods {
		pod := newRevisionPod(cluster, "green", sts.Name+"-"+strconv.Itoa(i))
		pod.UID = types.UID(pod.Name)
		pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
		pod.Labels[portopenbao.LabelVersion] = "2.7.3-build.5"
		pods[i] = *pod
	}
	synctest.Test(t, func(t *testing.T) {
		reads := 0
		version, err := promotedVoterVersion(t.Context(), sts, pods, func(ctx context.Context, _ string) (string, error) {
			deadline, ok := ctx.Deadline()
			require.True(t, ok)
			require.Equal(t, portopenbao.DefaultRequestTimeout, time.Until(deadline))
			reads++
			time.Sleep(1500 * time.Millisecond)
			return "2.7.3+build.5", ctx.Err()
		})
		require.NoError(t, err)
		require.Equal(t, len(pods), reads)
		require.Equal(t, "2.7.3+build.5", version)
	})
}

func TestBlueGreenVerifiesRetainedImageBeforeUpgrade(t *testing.T) {
	const (
		first          = "add prefix"
		again          = "remove prefix"
		changed        = "different running digest"
		collision      = "target already names Blue"
		missing        = "missing voter"
		mixed          = "mixed pool"
		mixedCollision = "mixed pool with active target"
		foreign        = "mixed pool with a foreign Pod"
		invalid        = "mixed pool with an unknown revision"
		fallback       = "retained fallback tag"
		retarget       = "image edit before status"
	)
	for _, scenario := range []string{
		first, again, changed, collision, missing, mixed, mixedCollision, foreign, invalid, fallback, retarget,
	} {
		t.Run(scenario, func(t *testing.T) {
			cluster := newBlueGreenCluster()
			cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyBlueGreen
			cluster.Spec.ImageVerification = &openbaov1alpha1.ImageVerificationConfig{Enabled: true, PublicKey: "test-key"}
			scheme := newBlueGreenTestScheme(t)
			verified := "openbao/openbao@sha256:" + strings.Repeat("b", 64)
			different := "openbao/openbao@sha256:" + strings.Repeat("c", 64)
			verifier := &captureOperatorVerifier{digest: verified}
			m := &Manager{scheme: scheme, imageVerifier: verifier}
			bg := cluster.Status.BlueGreen
			bg.Phase = openbaov1alpha1.PhaseIdle
			bg.BlueRevision = m.calculateRevision(cluster)
			bg.BlueControllerRevision = "promoted"
			bg.BlueImage = verified
			if scenario == changed || scenario == collision {
				// A rolling image change kept the name of the promoted pool.
				bg.BlueImage = different
			}
			cluster.Status.CurrentVersion = cluster.Spec.Version
			if scenario == again || scenario == collision || scenario == mixedCollision {
				cluster.Status.CurrentVersion = "v" + cluster.Spec.Version
			} else {
				cluster.Spec.Version = "v" + cluster.Spec.Version
			}
			if scenario == fallback || scenario == mixed || scenario == foreign || scenario == invalid {
				cluster.Spec.Image = "openbao/openbao:v2.5.0"
			}
			sts := executionTestStatefulSet(cluster, bg.BlueRevision, cluster.Spec.Replicas, bg.BlueImage)
			sts.UID = promotedSetUID
			sts.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))}
			require.NoError(t, resourceownership.SetOwnerUIDAnnotation(sts, cluster))
			sts.Spec.Template.Labels = resourceidentity.VoterPodSelectorLabelsWithRevision(cluster, bg.BlueRevision)
			sts.Status.CurrentRevision, sts.Status.UpdateRevision = bg.BlueControllerRevision, bg.BlueControllerRevision
			objects := []client.Object{cluster, sts}
			for i := range int(cluster.Spec.Replicas) {
				if scenario == missing && i == 2 {
					continue
				}
				pod := newRevisionPod(cluster, bg.BlueRevision, sts.Name+"-"+strconv.Itoa(i))
				pod.UID = types.UID(pod.Name)
				pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
				pod.Labels = resourceidentity.VoterPodSelectorLabelsWithRevision(cluster, bg.BlueRevision)
				pod.Labels[appsv1.StatefulSetRevisionLabel] = bg.BlueControllerRevision
				pod.Spec = *sts.Spec.Template.Spec.DeepCopy()
				if scenario == fallback {
					// Under OnDelete a new digest in the template does not
					// replace voters that still run the original tag.
					pod.Spec.Containers[0].Image = "openbao/openbao:2.5.0"
					sts.Status.UpdateRevision = "published-digest"
				}
				switch scenario {
				case mixed, mixedCollision, foreign, invalid:
					sts.Status.UpdateRevision = "published-digest"
					if i == 0 {
						pod.Spec.Containers[0].Image = "openbao/openbao:2.5.0"
					} else {
						pod.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.UpdateRevision
					}
					if i == 2 && scenario == foreign {
						pod.OwnerReferences[0].UID = "other-controller"
					}
					if i == 2 && scenario == invalid {
						pod.Labels[appsv1.StatefulSetRevisionLabel] = "unknown"
					}
				}
				objects = append(objects, pod)
			}
			m.client = fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cluster).WithObjects(objects...).Build()
			m.reader = m.client
			result, done, err := m.prepareBlueGreenReconcile(t.Context(), logr.Discard(), cluster, &upgrade.RequestAcknowledgements{})
			require.Equal(t, cluster.Spec.Image, verifier.imageRef)
			require.Empty(t, bg.GreenRevision)
			if scenario == changed || scenario == fallback || scenario == mixed {
				require.NoError(t, err)
				require.False(t, done, "different running and requested images require a new Green pool")
				require.Empty(t, upgrade.BlueGreenCompletionVersion(cluster))
				return
			}
			require.True(t, done)
			require.Nil(t, cluster.Status.OperationLock)
			if scenario == collision || scenario == mixedCollision {
				require.ErrorContains(t, err, "active Blue revision")
				require.Empty(t, bg.GreenVersion)
				return
			}
			require.NoError(t, err)
			require.Positive(t, result.RequeueAfter)
			if scenario == missing || scenario == foreign || scenario == invalid {
				require.Empty(t, upgrade.BlueGreenCompletionVersion(cluster))
				return
			}
			require.Equal(t, cluster.Spec.Version, upgrade.BlueGreenCompletionVersion(cluster))
			// A second AdminOps pass can run before Status sees the request.
			pending := cluster.DeepCopy()
			_, done, err = m.prepareBlueGreenReconcile(t.Context(), logr.Discard(), pending, &upgrade.RequestAcknowledgements{})
			require.NoError(t, err)
			require.True(t, done)
			require.Equal(t, cluster.Spec.Image, pending.Status.BlueGreen.GreenImage)
			require.Equal(t, cluster.Spec.Version, pending.Status.BlueGreen.GreenVersion)
			pending.Spec.Version = "2.7.4"
			require.Empty(t, upgrade.BlueGreenCompletionVersion(pending))
			if scenario == retarget {
				cluster.Spec.Image = different
				require.Empty(t, upgrade.BlueGreenCompletionVersion(cluster))
			} else {
				cluster.Status.CurrentVersion = cluster.Spec.Version
			}
			_, done, err = m.prepareBlueGreenReconcile(t.Context(), logr.Discard(), cluster, &upgrade.RequestAcknowledgements{})
			require.NoError(t, err)
			require.True(t, done)
			require.Nil(t, cluster.Status.OperationLock)
			require.Empty(t, bg.GreenVersion)
			require.Empty(t, bg.GreenImage)
		})
	}
}
