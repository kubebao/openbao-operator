//go:build integration

package workload

import (
	"context"
	"fmt"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	appsapply "k8s.io/client-go/applyconfigurations/apps/v1"
	coreapply "k8s.io/client-go/applyconfigurations/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

const (
	rollingHandoffConfig  = "after-strategy-handoff"
	handoffLibraryPath    = "/usr/local/lib"
	blueHandoffConfig     = "before-strategy-handoff"
	laterVoterImage       = "later-image"
	imageThenEdit         = "image-then-edit"
	imageResolutionChange = "image-resolution-change"
	changedOnRetry        = "changed-on-retry"
	changedPoolOnRetry    = "changed-pool-on-retry"
	initOnRetry           = "init-on-retry"
	bothOnRetry           = "both-on-retry"
	removedPullSecret     = "removed-pull-secret"
	pendingPullRemoval    = "pending-pull-removal"
	pendingCreate         = "pending-create"
	unreadyCorrection     = "unready-correction"
	temporaryConvergence  = "temporary-convergence"
	repeatedHandoff       = "repeated-handoff"
	replacedAfterReverse  = "replaced-after-reverse"
	failedHandoffCleanup  = "failed-handoff-cleanup"
	delayedRestart        = "delayed-restart"
	externalMetadata      = "external-metadata"
	externalEnv           = "external-env"
	sharedEnvName         = "shared-env-name"
	sharedEnvValue        = "shared-env-value"
	laterVoterRestart     = "later-restart"
	editBeforeObservation = "two-edits-before-observation"
	editAfterObservation  = "two-edits-after-observation"
)

func TestPromotedVoterHandoffWithConfigDriftRealAPI(t *testing.T) {
	environment := &envtest.Environment{}
	config, err := environment.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, environment.Stop()) })
	live, err := client.NewWithWatch(config, client.Options{Scheme: testScheme})
	require.NoError(t, err)
	for _, scenario := range []struct {
		name              string
		updateRevision    string
		replicas, updated int32
	}{
		{"distinct", "promoted-template", 3, 0},
		{"matching", "promoted-running", 3, 3},
		{"published-before-acceptance", "promoted-running", 3, 3},
		{"single", "promoted-running", 1, 1},
		{"single-distinct", "promoted-template", 1, 0},
		{"later-configuration", "promoted-running", 1, 1},
		{laterVoterRestart, "promoted-running", 1, 1},
		{laterVoterImage, "promoted-running", 1, 1},
		{imageThenEdit, "promoted-running", 1, 1},
		{imageResolutionChange, "promoted-running", 1, 1},
		{changedOnRetry, "promoted-running", 1, 1},
		{changedPoolOnRetry, "promoted-running", 3, 3},
		{repeatedHandoff, "promoted-running", 3, 3},
		{temporaryConvergence, "promoted-running", 3, 3},
		{initOnRetry, "promoted-running", 3, 3},
		{bothOnRetry, "promoted-running", 3, 3},
		{removedPullSecret, "promoted-running", 1, 1},
		{pendingPullRemoval, "promoted-running", 1, 1},
		{pendingCreate, "promoted-running", 1, 1},
		{unreadyCorrection, "promoted-running", 1, 1},
		{replacedAfterReverse, "promoted-running", 3, 3},
		{failedHandoffCleanup, "promoted-running", 1, 1},
		{delayedRestart, "promoted-running", 1, 1},
		{externalMetadata, "promoted-running", 1, 1},
		{externalEnv, "promoted-running", 1, 1},
		{sharedEnvName, "promoted-running", 1, 1},
		{sharedEnvValue, "promoted-running", 1, 1},
		{editBeforeObservation, "promoted-running", 1, 1},
		{editAfterObservation, "promoted-running", 1, 1},
		{"unready-after-acceptance", "promoted-running", 3, 3},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			testPromotedVoterHandoff(t, live, scenario.name, scenario.updateRevision, scenario.replicas, scenario.updated)
		})
	}
}

// Create the promoted template before removing any inputs. A second
// field manager can retain all or part of the original request.
func createPromotedTemplate(t *testing.T, live client.WithWatch, m *Manager, cluster *api.OpenBaoCluster, spec StatefulSetSpec, scenario string) *appsv1.StatefulSet {
	t.Helper()
	ctx, logger, namespace := t.Context(), logr.Discard(), cluster.Namespace
	if scenario == sharedEnvName || scenario == sharedEnvValue {
		cluster.Spec.Unseal = &api.UnsealConfig{
			Type:                 portopenbao.SealTypePKCS11,
			CredentialsSecretRef: &corev1.LocalObjectReference{Name: "provider"},
			PKCS11: &api.PKCS11SealConfig{
				Lib: "/usr/local/lib/provider.so", TokenLabel: "OpenBao", KeyLabel: "test", Mechanism: "AES_GCM",
				Runtime: &api.PKCS11RuntimeConfig{LibraryPath: handoffLibraryPath},
			},
		}
	}
	if scenario == removedPullSecret || scenario == pendingPullRemoval || scenario == externalMetadata {
		cluster.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "retired"}}
	}
	if scenario == externalMetadata {
		cluster.Spec.PodMetadata = &api.PodMetadataConfig{Labels: map[string]string{"example.org/team": "storage"}}
	}
	seedVotersWithContent(t, live, cluster, spec.Name, spec.Replicas, "", blueHandoffConfig)
	if scenario == pendingPullRemoval || scenario == pendingCreate {
		// The StatefulSet exists even when the ownership patch after Create fails.
		blocked := interceptor.NewClient(live, interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if _, ok := obj.(*appsv1.StatefulSet); ok {
					return apierrors.NewServiceUnavailable("interrupted ownership conversion")
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		})
		err := NewManager(blocked, testScheme, "").WithReader(live).EnsureStatefulSet(ctx, logger, cluster, blueHandoffConfig, spec)
		require.ErrorContains(t, err, "interrupted ownership conversion")
	} else {
		require.NoError(t, m.EnsureStatefulSet(ctx, logger, cluster, blueHandoffConfig, spec))
	}
	sts := &appsv1.StatefulSet{}
	key := client.ObjectKey{Namespace: namespace, Name: spec.Name}
	require.NoError(t, live.Get(ctx, key, sts))
	if scenario == sharedEnvName || scenario == sharedEnvValue {
		// Sharing the merge key keeps the entry. Only sharing the value
		// also preserves the existing runtime setting after an omission.
		entry := coreapply.EnvVar().WithName(portopenbao.EnvLDLibraryPath)
		if scenario == sharedEnvValue {
			entry.WithValue(handoffLibraryPath)
		}
		server := coreapply.Container().WithName(constants.ContainerBao).WithEnv(entry)
		pod := coreapply.PodTemplateSpec().WithSpec(coreapply.PodSpec().WithContainers(server))
		apply := appsapply.StatefulSet(sts.Name, namespace).WithSpec(appsapply.StatefulSetSpec().WithTemplate(pod))
		require.NoError(t, live.Apply(ctx, apply, client.FieldOwner("environment-manager")))
		require.NoError(t, live.Get(ctx, key, sts))
		require.Contains(t, sts.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: portopenbao.EnvLDLibraryPath, Value: handoffLibraryPath})
		cluster.Spec.Unseal.PKCS11.Runtime.LibraryPath = ""
	}
	if scenario == externalEnv {
		// Another manager owns the additional variable. Omitting it from
		// Workload's apply does not remove it or request a restart.
		server := coreapply.Container().WithName(constants.ContainerBao).
			WithEnv(coreapply.EnvVar().WithName("EXTERNAL_INPUT").WithValue("west")).
			WithVolumeMounts(coreapply.VolumeMount().WithName("workspace").WithMountPath("/workspace"))
		volume := coreapply.Volume().WithName("workspace").WithEmptyDir(coreapply.EmptyDirVolumeSource())
		pod := coreapply.PodTemplateSpec().WithSpec(coreapply.PodSpec().WithContainers(server).WithVolumes(volume))
		apply := appsapply.StatefulSet(sts.Name, namespace).WithSpec(appsapply.StatefulSetSpec().WithTemplate(pod))
		require.NoError(t, live.Apply(ctx, apply, client.FieldOwner("environment-manager")))
		require.NoError(t, live.Get(ctx, key, sts))
	}
	if scenario == externalMetadata {
		// The other manager shares a label and owns an annotation. Both
		// keys survive when the operator omits them from the next apply.
		pod := coreapply.PodTemplateSpec().WithLabels(cluster.Spec.PodMetadata.Labels).
			WithAnnotations(map[string]string{"example.org/region": "west"}).
			WithSpec(coreapply.PodSpec().WithImagePullSecrets(coreapply.LocalObjectReference().WithName("retired")))
		apply := appsapply.StatefulSet(sts.Name, namespace).WithSpec(appsapply.StatefulSetSpec().WithTemplate(pod))
		require.NoError(t, live.Apply(ctx, apply, client.FieldOwner("metadata-manager")))
		require.NoError(t, live.Get(ctx, key, sts))
		// An unrelated manager does not preserve operator-only keys.
		withoutHash := sts.DeepCopy()
		delete(withoutHash.Spec.Template.Annotations, constants.AnnotationConfigHash)
		withoutHash.Spec.UpdateStrategy.Type = appsv1.RollingUpdateStatefulSetStrategyType
		withoutHash.Status = appsv1.StatefulSetStatus{}
		admitted, err := m.previewTemplate(ctx, cluster, sts, withoutHash)
		require.NoError(t, err)
		require.NotContains(t, admitted.Annotations, constants.AnnotationConfigHash)
		before := sts.DeepCopy()
		require.NoError(t, live.Get(ctx, key, sts))
		require.Equal(t, before, sts)
		cluster.Spec.PodMetadata = nil
		cluster.Spec.ImagePullSecrets = nil
	}
	return sts
}

func testPromotedVoterHandoff(t *testing.T, live client.WithWatch, scenario, updateRevision string, replicas, updated int32) {
	t.Helper()
	namespace := "promoted-" + scenario
	ctx, logger := t.Context(), logr.Discard()
	require.NoError(t, live.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}))
	require.NoError(t, live.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: namespace}}))
	cluster := newMinimalCluster("bao", namespace)
	cluster.Generation = 1
	cluster.Spec.Replicas = replicas
	cluster.Spec.TLS.Enabled = false
	cluster.Spec.Upgrade = &api.UpgradeConfig{Strategy: api.UpdateStrategyBlueGreen}
	cluster.Status.Initialized = true
	cluster.Status.CurrentVersion = cluster.Spec.Version
	cluster.Status.AcceptedUpgradeStrategy = api.UpdateStrategyBlueGreen
	cluster.Status.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseIdle, BlueRevision: "promoted"}
	m := NewManager(live, testScheme, "")
	spec := StatefulSetSpec{Name: "bao-promoted", Revision: "promoted", Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: replicas}
	sts := createPromotedTemplate(t, live, m, cluster, spec, scenario)
	key := client.ObjectKeyFromObject(sts)
	uid := sts.UID
	sts.Status = appsv1.StatefulSetStatus{ObservedGeneration: sts.Generation, Replicas: replicas, CurrentReplicas: replicas, ReadyReplicas: replicas,
		CurrentRevision: "promoted-running", UpdateRevision: updateRevision, UpdatedReplicas: updated}
	require.NoError(t, live.Status().Update(ctx, sts))
	podUIDs := map[string]types.UID{}
	for ordinal := range replicas {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-%d", sts.Name, ordinal), Namespace: namespace,
			Labels:          map[string]string{appsv1.StatefulSetRevisionLabel: sts.Status.CurrentRevision},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: constants.ContainerBao, Image: cluster.Spec.Image}}}}
		require.NoError(t, live.Create(ctx, pod))
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		require.NoError(t, live.Status().Update(ctx, pod))
		podUIDs[pod.Name] = pod.UID
	}
	cluster.Spec.Upgrade.Strategy = api.UpdateStrategyRollingUpdate
	cluster.Generation++
	if scenario == "published-before-acceptance" {
		// Workload sees the request before AdminOps accepts it.
		require.NoError(t, m.EnsureStatefulSet(ctx, logger, cluster, blueHandoffConfig, spec))
		require.NoError(t, live.Get(ctx, key, sts))
		require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
		require.Equal(t, "2", sts.Annotations[constants.AnnotationVoterHandoffGeneration])
	}
	cluster.Status.AcceptedUpgradeStrategy = api.UpdateStrategyRollingUpdate
	if scenario == sharedEnvName {
		require.NoError(t, m.EnsureStatefulSet(ctx, logger, cluster, rollingHandoffConfig, spec))
		require.NoError(t, live.Get(ctx, key, sts))
		require.Contains(t, sts.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: portopenbao.EnvLDLibraryPath})
		require.NotContains(t, sts.Annotations[constants.AnnotationVoterRolloutTemplate], deferredVoterTemplate)
		require.Zero(t, portworkload.VoterPartition(sts))
		return
	}
	if scenario == removedPullSecret || scenario == pendingPullRemoval {
		require.Len(t, sts.Spec.Template.Spec.ImagePullSecrets, 1)
		cluster.Spec.ImagePullSecrets = nil
		require.NoError(t, m.EnsureStatefulSet(ctx, logger, cluster, rollingHandoffConfig, spec))
		require.NoError(t, live.Get(ctx, key, sts))
		require.Empty(t, sts.Spec.Template.Spec.ImagePullSecrets)
		require.NotContains(t, sts.Annotations[constants.AnnotationVoterRolloutTemplate], deferredVoterTemplate)
		require.Zero(t, portworkload.VoterPartition(sts))
		return
	}
	publishedTemplate := sts.Spec.Template.DeepCopy()
	if scenario == "matching" {
		// If the API cannot preview ownership, keep the promoted strategy.
		before := sts.DeepCopy()
		blocked := NewManager(blockVoterPublication(live), testScheme, "").WithReader(live)
		err := blocked.EnsureStatefulSet(ctx, logger, cluster, rollingHandoffConfig, spec)
		require.ErrorContains(t, err, "preview StatefulSet")
		require.True(t, apierrors.IsServiceUnavailable(err))
		require.NoError(t, live.Get(ctx, key, sts))
		require.Equal(t, before.ResourceVersion, sts.ResourceVersion)
	}
	for _, kind := range []string{"ConfigMap", "StatefulSet"} {
		blocked := interceptor.NewClient(live, interceptor.Funcs{Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			if object, ok := obj.(client.Object); ok && object.GetObjectKind().GroupVersionKind().Kind == kind &&
				len((&client.ApplyOptions{}).ApplyOptions(opts).DryRun) == 0 {
				return apierrors.NewServiceUnavailable("injected handoff publication failure")
			}
			return c.Apply(ctx, obj, opts...)
		}})
		err := NewManager(blocked, testScheme, "").WithReader(live).EnsureStatefulSet(ctx, logger, cluster, rollingHandoffConfig, spec)
		require.True(t, apierrors.IsServiceUnavailable(err), "publication of %s must fail after locking the strategy: %v", kind, err)
		require.NoError(t, live.Get(ctx, key, sts))
		require.Equal(t, uid, sts.UID)
		require.Equal(t, appsv1.RollingUpdateStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
		require.Equal(t, replicas, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
		require.Contains(t, sts.Annotations[constants.AnnotationVoterRolloutTemplate], deferredVoterTemplate)
		require.Equal(t, publishedTemplate, &sts.Spec.Template, "failed publication retains the existing Pod template")
		require.Equal(t, "2", sts.Annotations[constants.AnnotationVoterHandoffGeneration])
	}
	if scenario == failedHandoffCleanup {
		// Interrupt the separate cleanup after a successful template write.
		blocked := interceptor.NewClient(live, interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if obj.GetUID() == uid && obj.GetAnnotations()[constants.AnnotationVoterHandoffGeneration] == "" {
				return apierrors.NewServiceUnavailable("handoff cleanup interrupted")
			}
			return c.Patch(ctx, obj, patch, opts...)
		}})
		err := NewManager(blocked, testScheme, "").WithReader(live).EnsureStatefulSet(ctx, logger, cluster, rollingHandoffConfig, spec)
		require.True(t, apierrors.IsServiceUnavailable(err), "cleanup failure: %v", err)
		require.NoError(t, live.Get(ctx, key, sts))
		require.Equal(t, "2", sts.Annotations[constants.AnnotationClusterGeneration])
		require.Equal(t, "2", sts.Annotations[constants.AnnotationVoterHandoffGeneration])
	}
	switch scenario {
	case changedOnRetry, changedPoolOnRetry, repeatedHandoff, replacedAfterReverse, temporaryConvergence, initOnRetry, bothOnRetry:
		// The lock committed but the cluster generation on the template
		// still predates the switch. Resolution now returns a digest.
		require.Equal(t, "1", sts.Annotations[constants.AnnotationClusterGeneration])
		if scenario != initOnRetry {
			spec.Image = "openbao/openbao@sha256:" + computeConfigHash("retry")
		}
		if scenario == initOnRetry || scenario == bothOnRetry {
			spec.InitContainerImage = "example.org/init@sha256:" + computeConfigHash("init-retry")
		}
		if replicas > 1 {
			sts.Status.ObservedGeneration = sts.Generation
			require.NoError(t, live.Status().Update(ctx, sts))
		}
	}
	require.NoError(t, m.EnsureStatefulSet(ctx, logger, cluster, rollingHandoffConfig, spec))
	require.NoError(t, live.Get(ctx, key, sts))
	require.Equal(t, uid, sts.UID)
	require.Equal(t, appsv1.RollingUpdateStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
	require.Equal(t, replicas, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	require.Contains(t, sts.Annotations[constants.AnnotationVoterRolloutTemplate], deferredVoterTemplate)
	require.NotContains(t, sts.Annotations, constants.AnnotationVoterHandoffGeneration)
	// Simulate the StatefulSet controller observing the new template. The
	// original Pods still run the revision that was current at promotion.
	sts.Status.ObservedGeneration = sts.Generation
	sts.Status.UpdateRevision = "rolling-template"
	sts.Status.UpdatedReplicas = 0
	require.NoError(t, live.Status().Update(ctx, sts))
	restarted := NewManager(live, testScheme, "")
	require.NoError(t, restarted.EnsureStatefulSet(ctx, logger, cluster, rollingHandoffConfig, spec))
	result, err := restarted.ReconcileVoterRollout(ctx, logger, cluster)
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter, "the strategy change must not start a voter replacement")
	require.NoError(t, live.Get(ctx, key, sts))
	require.Contains(t, sts.Annotations[constants.AnnotationVoterRolloutTemplate], deferredVoterTemplate)
	require.Equal(t, replicas, *sts.Spec.UpdateStrategy.RollingUpdate.Partition, "SSA and controller reconstruction preserve the frozen promoted voters")
	// Check the original voters before any subsequent request, including
	// when the resolved image changed during an interrupted publication.
	for name, originalUID := range podUIDs {
		pod := &corev1.Pod{}
		require.NoError(t, live.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, pod))
		require.Equal(t, originalUID, pod.UID)
		require.Nil(t, pod.DeletionTimestamp)
	}
	switch scenario {
	case changedPoolOnRetry:
		require.Equal(t, spec.Image, sts.Annotations[constants.AnnotationResolvedMainImage])
		testRestartAfterPoolResolution(t, live, cluster, spec, sts, true)
		return
	case initOnRetry, bothOnRetry:
		init := portworkload.FindContainer(sts.Spec.Template.Spec.InitContainers, configInitContainerName)
		require.NotNil(t, init)
		require.Equal(t, spec.InitContainerImage, init.Image)
		require.Equal(t, scenario == bothOnRetry, sts.Annotations[constants.AnnotationVoterPreviousImage] != "")
		return
	case repeatedHandoff, replacedAfterReverse, temporaryConvergence:
		testRepeatedHandoff(t, live, cluster, spec, sts, scenario)
		return
	case changedOnRetry:
		require.Equal(t, cluster.Spec.Image, sts.Annotations[constants.AnnotationVoterPreviousImage])
		spec.Image = ""
		testSingleVoterRequest(t, live, cluster, spec, sts, laterVoterImage)
		return
	case sharedEnvValue:
		require.Contains(t, sts.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: portopenbao.EnvLDLibraryPath, Value: handoffLibraryPath})
	case externalEnv:
		server := sts.Spec.Template.Spec.Containers[0]
		require.Contains(t, server.Env, corev1.EnvVar{Name: "EXTERNAL_INPUT", Value: "west"})
		require.Contains(t, server.VolumeMounts, corev1.VolumeMount{Name: "workspace", MountPath: "/workspace"})
		volume, exists := statefulSetVolume(sts, "workspace")
		require.True(t, exists)
		require.NotNil(t, volume.EmptyDir)
	case externalMetadata:
		require.Equal(t, "storage", sts.Spec.Template.Labels["example.org/team"])
		require.Equal(t, "west", sts.Spec.Template.Annotations["example.org/region"])
		require.Equal(t, []corev1.LocalObjectReference{{Name: "retired"}}, sts.Spec.Template.Spec.ImagePullSecrets)
	case "later-configuration", unreadyCorrection, laterVoterRestart, delayedRestart, laterVoterImage, imageThenEdit, imageResolutionChange, editBeforeObservation, editAfterObservation:
		testSingleVoterRequest(t, live, cluster, spec, sts, scenario)
		return
	}
	// Accept the reverse strategy switch with the same promoted voters.
	// A later switch must not inherit the obsolete rolling hold.
	cluster.Generation++
	cluster.Spec.Upgrade.Strategy = api.UpdateStrategyBlueGreen
	cluster.Status.AcceptedUpgradeStrategy = api.UpdateStrategyBlueGreen
	if scenario == "unready-after-acceptance" {
		// Readiness can change after AdminOps accepts the reverse switch.
		sts.Status.ReadyReplicas--
		require.NoError(t, live.Status().Update(ctx, sts))
	}
	require.NoError(t, restarted.EnsureStatefulSet(ctx, logger, cluster, blueHandoffConfig, spec))
	require.NoError(t, live.Get(ctx, key, sts))
	require.Equal(t, uid, sts.UID)
	require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
	require.Nil(t, sts.Spec.UpdateStrategy.RollingUpdate)
	require.Empty(t, sts.Annotations[constants.AnnotationVoterRolloutTemplate])
	require.NotContains(t, sts.Annotations, constants.AnnotationVoterPreviousImage)
	for name, originalUID := range podUIDs {
		pod := &corev1.Pod{}
		require.NoError(t, live.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, pod))
		require.Equal(t, originalUID, pod.UID)
	}
}

func testSingleVoterRequest(t *testing.T, live client.WithWatch, cluster *api.OpenBaoCluster, spec StatefulSetSpec, sts *appsv1.StatefulSet, scenario string) {
	t.Helper()
	ctx, logger := t.Context(), logr.Discard()
	key := client.ObjectKeyFromObject(sts)
	restarted := NewManager(live, testScheme, "")
	if scenario == imageResolutionChange {
		// Re-resolving the image of the idle cluster must neither release the
		// voter nor forget the image it still runs. Retry the same publication.
		resolved := spec
		resolved.Image = "openbao/openbao@sha256:" + computeConfigHash("before-edit")
		for range 2 {
			require.NoError(t, restarted.EnsureStatefulSet(ctx, logger, cluster, rollingHandoffConfig, resolved))
			require.NoError(t, live.Get(ctx, key, sts))
			require.Equal(t, cluster.Spec.Image, sts.Annotations[constants.AnnotationVoterPreviousImage])
			require.Contains(t, sts.Annotations[constants.AnnotationVoterRolloutTemplate], deferredVoterTemplate)
			sts.Status.ObservedGeneration = sts.Generation
			sts.Status.UpdateRevision = "resolved-template"
			require.NoError(t, live.Status().Update(ctx, sts))
			_, err := restarted.ReconcileVoterRollout(ctx, logger, cluster)
			require.NoError(t, err)
			require.NoError(t, live.Get(ctx, key, sts))
			require.EqualValues(t, 1, portworkload.VoterPartition(sts))
		}
	}
	// A later request must not inherit the promotion hold. Act only
	// after the StatefulSet controller observes the new publication.
	cluster.Generation++
	content := "independent-edit"
	imageEdit := scenario == laterVoterImage || scenario == imageThenEdit || scenario == imageResolutionChange
	if imageEdit {
		cluster.Spec.Image = "mirror.example.org/openbao:" + cluster.Spec.Version
		content = rollingHandoffConfig
	}
	if scenario == imageResolutionChange {
		spec.Image = "mirror.example.org/openbao@sha256:" + computeConfigHash("verified")
	}
	if scenario == laterVoterRestart || scenario == delayedRestart {
		cluster.Spec.Runtime = &api.RuntimeConfig{RestartAt: "2026-12-19T15:00:00Z"}
		content = rollingHandoffConfig
		if scenario == delayedRestart {
			// Publish the generation while read replicas still need to restart.
			spec.RestartAt = new(string)
			require.NoError(t, restarted.EnsureStatefulSet(ctx, logger, cluster, content, spec))
			require.NoError(t, live.Get(ctx, key, sts))
			require.Equal(t, fmt.Sprint(cluster.Generation), sts.Annotations[constants.AnnotationClusterGeneration])
			require.Contains(t, sts.Annotations[constants.AnnotationVoterRolloutTemplate], deferredVoterTemplate)
			// The image resolves differently when the voter restart is due.
			spec.Image = "openbao/openbao@sha256:" + computeConfigHash("restart")
		}
		spec.RestartAt = &cluster.Spec.Runtime.RestartAt
	}
	require.NoError(t, restarted.EnsureStatefulSet(ctx, logger, cluster, content, spec))
	require.NoError(t, live.Get(ctx, key, sts))
	require.EqualValues(t, 1, portworkload.VoterPartition(sts))
	require.Less(t, sts.Status.ObservedGeneration, sts.Generation)
	if scenario == editBeforeObservation || scenario == editAfterObservation || scenario == imageThenEdit || scenario == imageResolutionChange {
		first := sts.Annotations[constants.AnnotationVoterRolloutTemplate]
		require.Len(t, first, 64)
		if scenario == editAfterObservation {
			sts.Status.ObservedGeneration = sts.Generation
			sts.Status.UpdateRevision = "first-request"
			require.NoError(t, live.Status().Update(ctx, sts))
		}
		if scenario == imageResolutionChange {
			// A Warn fallback can return the requested tag for the same generation.
			require.Equal(t, spec.Image, sts.Annotations[constants.AnnotationResolvedMainImage])
			spec.Image = ""
		} else {
			// A second request can arrive before Workload releases the first.
			cluster.Generation++
			content = "second-edit"
		}
		restarted = NewManager(live, testScheme, "")
		require.NoError(t, restarted.EnsureStatefulSet(ctx, logger, cluster, content, spec))
		require.NoError(t, live.Get(ctx, key, sts))
		require.EqualValues(t, 1, portworkload.VoterPartition(sts))
		require.Less(t, sts.Status.ObservedGeneration, sts.Generation)
		latest := sts.Annotations[constants.AnnotationVoterRolloutTemplate]
		require.Len(t, latest, 64)
		require.NotEqual(t, first, latest)
		if scenario == imageResolutionChange {
			// Verification recovers before the controller releases the voter.
			require.Equal(t, cluster.Spec.Image, sts.Annotations[constants.AnnotationResolvedMainImage])
			spec.Image = "mirror.example.org/openbao@sha256:" + computeConfigHash("verified")
			require.NoError(t, restarted.EnsureStatefulSet(ctx, logger, cluster, content, spec))
			require.NoError(t, live.Get(ctx, key, sts))
			require.Equal(t, first, sts.Annotations[constants.AnnotationVoterRolloutTemplate])
		}
	}
	_, err := restarted.ReconcileVoterRollout(ctx, logger, cluster)
	require.NoError(t, err)
	require.NoError(t, live.Get(ctx, key, sts))
	require.EqualValues(t, 1, portworkload.VoterPartition(sts))
	sts.Status.ObservedGeneration = sts.Generation
	sts.Status.UpdateRevision = "new-request"
	require.NoError(t, live.Status().Update(ctx, sts))
	if imageEdit {
		require.Equal(t, getContainerImage(cluster, spec.Image), sts.Annotations[constants.AnnotationResolvedMainImage])
		testUnexpectedVoterImage(t, live, cluster, sts)
	}
	// The StatefulSet counters can lag the voter. Check the Pod as well.
	pod := &corev1.Pod{}
	require.NoError(t, live.Get(ctx, client.ObjectKey{Namespace: sts.Namespace, Name: sts.Name + "-0"}, pod))
	pod.Status.Conditions[0].Status = corev1.ConditionFalse
	require.NoError(t, live.Status().Update(ctx, pod))
	_, err = restarted.ReconcileVoterRollout(ctx, logger, cluster)
	require.NoError(t, err)
	require.NoError(t, live.Get(ctx, key, sts))
	require.EqualValues(t, 1, portworkload.VoterPartition(sts))
	if scenario == unreadyCorrection {
		// Once both observations agree, release the partition for the
		// corrected template. Kubernetes manages Pod replacement.
		sts.Status.ReadyReplicas = 0
		require.NoError(t, live.Status().Update(ctx, sts))
	} else {
		pod.Status.Conditions[0].Status = corev1.ConditionTrue
		require.NoError(t, live.Status().Update(ctx, pod))
	}
	restarted = NewManager(live, testScheme, "")
	require.NoError(t, restarted.EnsureStatefulSet(ctx, logger, cluster, content, spec))
	_, err = restarted.ReconcileVoterRollout(ctx, logger, cluster)
	require.NoError(t, err)
	require.NoError(t, live.Get(ctx, key, sts))
	require.Zero(t, portworkload.VoterPartition(sts))
	if scenario == unreadyCorrection {
		// The operator must not delete the only Pod, even if the
		// StatefulSet controller waits for it to become ready.
		original := &corev1.Pod{}
		require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(pod), original))
		require.Equal(t, pod.UID, original.UID)
		require.Nil(t, original.DeletionTimestamp)
	}
	if scenario == delayedRestart {
		require.Equal(t, cluster.Spec.Runtime.RestartAt, sts.Spec.Template.Annotations[constants.AnnotationRestartAt])
	}
	require.NotContains(t, sts.Annotations[constants.AnnotationVoterRolloutTemplate], deferredVoterTemplate)
	require.NotContains(t, sts.Annotations, constants.AnnotationVoterPreviousImage)
}

func testUnexpectedVoterImage(t *testing.T, live client.Client, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) {
	t.Helper()
	ctx := t.Context()
	pod := &corev1.Pod{}
	key := client.ObjectKey{Namespace: sts.Namespace, Name: sts.Name + "-0"}
	require.NoError(t, live.Get(ctx, key, pod))
	before := pod.Spec.Containers[0].Image
	require.NotEqual(t, cluster.Spec.Image, before)
	require.Equal(t, before, sts.Annotations[constants.AnnotationVoterPreviousImage])
	pod.Spec.Containers[0].Image = "another.example.org/openbao:unexpected"
	require.NoError(t, live.Update(ctx, pod))
	m := NewManager(live, testScheme, "")
	_, err := m.ReconcileVoterRollout(ctx, logr.Discard(), cluster)
	require.NoError(t, err)
	require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(sts), sts))
	require.EqualValues(t, 1, portworkload.VoterPartition(sts), "an unrelated image is not the previous publication")
	pod.Spec.Containers[0].Image = before
	require.NoError(t, live.Update(ctx, pod))
}

// AdminOps accepts a return to BlueGreen while the promoted voters still
// run the original tag. The active template already contains the digest.
func testRepeatedHandoff(t *testing.T, live client.WithWatch, cluster *api.OpenBaoCluster, spec StatefulSetSpec, sts *appsv1.StatefulSet, scenario string) {
	t.Helper()
	ctx, logger := t.Context(), logr.Discard()
	key := client.ObjectKeyFromObject(sts)
	cluster.Status.BlueGreen.BlueControllerRevision = sts.Status.CurrentRevision
	cluster.Status.BlueGreen.BlueImage = cluster.Spec.Image
	for _, strategy := range []api.UpdateStrategyType{api.UpdateStrategyBlueGreen, api.UpdateStrategyRollingUpdate} {
		cluster.Generation++
		cluster.Spec.Upgrade.Strategy = strategy
		cluster.Status.AcceptedUpgradeStrategy = strategy
		config := blueHandoffConfig
		if strategy == api.UpdateStrategyRollingUpdate {
			config = rollingHandoffConfig
		}
		for range 2 {
			m := NewManager(live, testScheme, "").WithReader(live)
			require.NoError(t, m.EnsureStatefulSet(ctx, logger, cluster, config, spec))
			require.NoError(t, live.Get(ctx, key, sts))
			require.Equal(t, spec.Image, sts.Annotations[constants.AnnotationResolvedMainImage])
			require.Equal(t, cluster.Spec.Image, sts.Annotations[constants.AnnotationVoterPreviousImage])
			if strategy == api.UpdateStrategyBlueGreen {
				require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
				require.Empty(t, sts.Annotations[constants.AnnotationVoterRolloutTemplate])
				sts.Status.UpdateRevision = "blue-template"
			} else {
				require.EqualValues(t, 3, portworkload.VoterPartition(sts))
				require.Contains(t, sts.Annotations[constants.AnnotationVoterRolloutTemplate], deferredVoterTemplate)
				sts.Status.UpdateRevision = "rolling-template"
			}
			sts.Status.ObservedGeneration = sts.Generation
			require.NoError(t, live.Status().Update(ctx, sts))
		}
		if scenario == temporaryConvergence && strategy == api.UpdateStrategyBlueGreen {
			// A temporary fallback to the original tag can restore matching
			// revisions. The next verification publishes the digest again.
			for _, image := range []string{"", "", spec.Image} {
				fallback := spec
				fallback.Image = image
				m := NewManager(live, testScheme, "").WithReader(live)
				require.NoError(t, m.EnsureStatefulSet(ctx, logger, cluster, config, fallback))
				require.NoError(t, live.Get(ctx, key, sts))
				require.Equal(t, cluster.Spec.Image, sts.Annotations[constants.AnnotationVoterPreviousImage])
				sts.Status.ObservedGeneration = sts.Generation
				sts.Status.UpdateRevision, sts.Status.UpdatedReplicas = sts.Status.CurrentRevision, 3
				if image != "" {
					sts.Status.UpdateRevision, sts.Status.UpdatedReplicas = "blue-template", 0
				}
				require.NoError(t, live.Status().Update(ctx, sts))
			}
		}
		if scenario == replacedAfterReverse {
			// A later revision cannot inherit the original image as proof,
			// even if the StatefulSet has another update pending.
			sts.Status.CurrentRevision = "new-running"
			require.NoError(t, live.Status().Update(ctx, sts))
			m := NewManager(live, testScheme, "").WithReader(live)
			require.NoError(t, m.EnsureStatefulSet(ctx, logger, cluster, config, spec))
			require.NoError(t, live.Get(ctx, key, sts))
			require.NotContains(t, sts.Annotations, constants.AnnotationVoterPreviousImage)
			return
		}
	}
	testRestartAfterPoolResolution(t, live, cluster, spec, sts, false)
}

func testRestartAfterPoolResolution(t *testing.T, live client.WithWatch, cluster *api.OpenBaoCluster, spec StatefulSetSpec, sts *appsv1.StatefulSet, unavailable bool) {
	t.Helper()
	ctx, logger := t.Context(), logr.Discard()
	m := NewManager(live, testScheme, "").WithReader(live)
	cluster.Generation++
	cluster.Spec.Runtime = &api.RuntimeConfig{RestartAt: "2026-12-19T15:00:00Z"}
	spec.RestartAt = &cluster.Spec.Runtime.RestartAt
	key := client.ObjectKeyFromObject(sts)
	pod := &corev1.Pod{}
	require.NoError(t, live.Get(ctx, client.ObjectKey{Namespace: sts.Namespace, Name: sts.Name + "-2"}, pod))
	previous := pod.Spec.Containers[0].Image
	require.NotEqual(t, spec.Image, previous)
	require.Equal(t, previous, sts.Annotations[constants.AnnotationVoterPreviousImage])
	pod.Spec.Containers[0].Image = "other.example.org/bao:unknown"
	require.NoError(t, live.Update(ctx, pod))
	require.ErrorIs(t, m.EnsureStatefulSet(ctx, logger, cluster, rollingHandoffConfig, spec), portworkload.ErrVoterTemplateRolloutPending)
	require.NoError(t, live.Get(ctx, key, sts))
	require.EqualValues(t, 3, portworkload.VoterPartition(sts))
	require.Empty(t, sts.Annotations[constants.AnnotationVoterTemplateRepair])

	pod.Spec.Containers[0].Image = previous
	require.NoError(t, live.Update(ctx, pod))
	if unavailable {
		// The voter that needs the correction cannot first become ready.
		// A second unavailable Pod must still prevent repair.
		pod.Status.Conditions[0].Status = corev1.ConditionFalse
		require.NoError(t, live.Status().Update(ctx, pod))
		sts.Status.ReadyReplicas = 2
		require.NoError(t, live.Status().Update(ctx, sts))
		other := &corev1.Pod{}
		require.NoError(t, live.Get(ctx, client.ObjectKey{Namespace: sts.Namespace, Name: sts.Name + "-0"}, other))
		other.Status.Conditions[0].Status = corev1.ConditionFalse
		require.NoError(t, live.Status().Update(ctx, other))
		require.ErrorIs(t, m.EnsureStatefulSet(ctx, logger, cluster, rollingHandoffConfig, spec), portworkload.ErrVoterTemplateRolloutPending)
		other.Status.Conditions[0].Status = corev1.ConditionTrue
		require.NoError(t, live.Status().Update(ctx, other))
	}
	require.NoError(t, m.EnsureStatefulSet(ctx, logger, cluster, rollingHandoffConfig, spec))
	require.NoError(t, live.Get(ctx, key, sts))
	require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
	require.NotEmpty(t, sts.Annotations[constants.AnnotationVoterTemplateRepair])
	require.Equal(t, cluster.Spec.Runtime.RestartAt, sts.Spec.Template.Annotations[constants.AnnotationRestartAt])
	require.NotContains(t, sts.Annotations, constants.AnnotationVoterPreviousImage)

	// Staging the correction does not authorize Pod deletion. Without
	// fresh Raft observations the original target must remain in place.
	sts.Status.ObservedGeneration = sts.Generation
	sts.Status.UpdateRevision = "repair-template"
	require.NoError(t, live.Status().Update(ctx, sts))
	result, err := m.ReconcileVoterRollout(ctx, logger, cluster)
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	original := pod.UID
	require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(pod), pod))
	require.Equal(t, original, pod.UID)
	require.Nil(t, pod.DeletionTimestamp)
}
