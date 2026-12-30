package bluegreen

import (
	"fmt"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func candidateFixture(t *testing.T) (*api.OpenBaoCluster, *appsv1.StatefulSet, []corev1.Pod) {
	t.Helper()
	c := promotionCluster()
	bg := c.Status.BlueGreen
	set := executionTestStatefulSet(c, bg.GreenRevision, bg.GreenReplicas, bg.GreenImage)
	set.UID = bg.Commitment.GreenUID
	set.Spec.Template.Annotations = map[string]string{constants.AnnotationConfigHash: "accepted-config"}
	set.Spec.Template.Spec.InitContainers = []corev1.Container{{
		Name: constants.ContainerConfigInit, Image: c.Spec.InitContainer.Image,
		VolumeMounts: []corev1.VolumeMount{{Name: constants.VolumeConfig, MountPath: constants.PathConfig, ReadOnly: true}},
	}}
	set.Spec.Template.Spec.Volumes = []corev1.Volume{{Name: constants.VolumeConfig, VolumeSource: corev1.VolumeSource{
		ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: set.Name + "-config"}},
	}}}
	fingerprint, err := portworkload.TemplateFingerprint(&set.Spec.Template)
	require.NoError(t, err)
	bg.Commitment.GreenTemplateHash = fingerprint
	set.Status = appsv1.StatefulSetStatus{CurrentRevision: bg.Commitment.GreenControllerRevision,
		UpdateRevision: bg.Commitment.GreenControllerRevision, Replicas: bg.GreenReplicas, ReadyReplicas: bg.GreenReplicas, CurrentReplicas: bg.GreenReplicas}
	pods := make([]corev1.Pod, bg.GreenReplicas)
	for i := range pods {
		pod := newRevisionPod(c, bg.GreenRevision, fmt.Sprintf("%s-%d", set.Name, i))
		pod.UID = types.UID("uid-" + pod.Name)
		pod.Labels = resourceidentity.VoterPodSelectorLabelsWithRevision(c, bg.GreenRevision)
		pod.Labels[appsv1.StatefulSetRevisionLabel] = set.Status.UpdateRevision
		pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(set, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
		template := set.Spec.Template.DeepCopy()
		pod.Annotations = template.Annotations
		pod.Spec = template.Spec
		markPodReadyUnsealed(pod)
		pods[i] = *pod
	}
	return c, set, pods
}

func TestPromotionNeedsIntactCandidate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*appsv1.StatefulSet, []corev1.Pod)
	}{
		{"recreated pool", func(s *appsv1.StatefulSet, _ []corev1.Pod) { s.UID = "replacement-workload" }},
		{"foreign owner", func(s *appsv1.StatefulSet, _ []corev1.Pod) { s.OwnerReferences[0].UID = "foreign-cluster" }},
		{"changed controller revision", func(s *appsv1.StatefulSet, _ []corev1.Pod) { s.Status.UpdateRevision = "later" }},
		{"repeated ordinal", func(_ *appsv1.StatefulSet, p []corev1.Pod) { p[1].Name = p[0].Name }},
		{"repeated identity", func(_ *appsv1.StatefulSet, p []corev1.Pod) { p[1].UID = p[0].UID }},
		{"foreign pod", func(_ *appsv1.StatefulSet, p []corev1.Pod) { p[1].OwnerReferences[0].UID = "foreign-statefulset" }},
		{"different init image", func(_ *appsv1.StatefulSet, p []corev1.Pod) { p[1].Spec.InitContainers[0].Image = "injected-init" }},
		{"different projection", func(_ *appsv1.StatefulSet, p []corev1.Pod) { p[1].Spec.Volumes[0].ConfigMap.Name = "other-config" }},
		{"different config hash", func(_ *appsv1.StatefulSet, p []corev1.Pod) {
			p[1].Annotations[constants.AnnotationConfigHash] = "unaccepted"
		}},
		{"mixed template", func(_ *appsv1.StatefulSet, p []corev1.Pod) { p[1].Labels[appsv1.StatefulSetRevisionLabel] = "old" }},
		{"sealed", func(_ *appsv1.StatefulSet, p []corev1.Pod) { p[1].Labels[portopenbao.LabelSealed] = "true" }},
		{"not ready", func(_ *appsv1.StatefulSet, p []corev1.Pod) { p[1].Status.Conditions = nil }},
		{"terminating", func(_ *appsv1.StatefulSet, p []corev1.Pod) { now := metav1.Now(); p[1].DeletionTimestamp = &now }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, s, p := candidateFixture(t)
			tc.change(s, p)
			binding, _ := candidateBinding(c, s, p)
			require.Empty(t, binding)
		})
	}
}

func TestPromotionRechecksBeforeRestartedEffect(t *testing.T) {
	c, s, pods := candidateFixture(t)
	bg := c.Status.BlueGreen
	blue := executionTestStatefulSet(c, bg.BlueRevision, bg.BlueReplicas, "openbao:2.4.4")
	blue.UID = bg.Commitment.BlueUID
	target, err := (&Manager{}).resolveGreen(t.Context(), logr.Discard(), c)
	require.NoError(t, err)
	bg.Commitment.TargetHash = target.hash
	binding, err := candidateBinding(c, s, pods)
	require.NoError(t, err)
	require.NotEmpty(t, binding)
	bg.Commitment.SyncBinding = binding
	scheme := newBlueGreenTestScheme(t)
	objects := candidateObjects(pods, blue, s)
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	m := &Manager{client: cli, reader: cli, scheme: scheme, workloadRuntime: &workloadRuntimeStub{}}
	_, err = m.decideSyncPromotion(logr.Discard(), c, binding, "observed-sync")
	require.NoError(t, err)
	publishOffer(c)
	c.Spec.Upgrade.Requests.Promote = bg.Commitment.Promotion.ID
	got, err := m.decideSyncPromotion(logr.Discard(), c, binding, "observed-sync")
	require.NoError(t, err)
	require.Equal(t, api.PhasePromoting, got.nextPhase)
	bg.Phase = got.nextPhase
	c = c.DeepCopy()
	c.Spec.Upgrade.Requests = nil
	require.NoError(t, m.verifyPromotion(t.Context(), c))
	s.UID = "new-pool"
	require.NoError(t, cli.Delete(t.Context(), s))
	s.ResourceVersion = ""
	require.NoError(t, cli.Create(t.Context(), s))
	require.Error(t, m.verifyPromotion(t.Context(), c))
}

func TestDeploymentCapturesFirstGreenIdentity(t *testing.T) {
	c, s, pods := candidateFixture(t)
	bg := c.Status.BlueGreen
	bg.Phase = api.PhaseDeployingGreen
	bg.Commitment.GreenControllerRevision = ""
	fingerprint := bg.Commitment.GreenTemplateHash
	bg.Commitment.GreenUID, bg.Commitment.GreenTemplateHash = "", ""
	blue := executionTestStatefulSet(c, bg.BlueRevision, bg.BlueReplicas, "openbao:2.4.4")
	blue.UID = bg.Commitment.BlueUID
	pod := newRevisionPod(c, bg.BlueRevision, blue.Name+"-0")
	markPodReadyUnsealed(pod)
	objects := candidateObjects(pods, c, s, blue, pod)
	cli := fake.NewClientBuilder().WithScheme(newBlueGreenTestScheme(t)).WithObjects(objects...).Build()
	workload := &workloadRuntimeStub{greenTemplateErr: fmt.Errorf("mounted configuration or init image changed")}
	m := &Manager{client: cli, reader: cli, scheme: cli.Scheme(), workloadRuntime: workload}
	target, err := m.resolveGreen(t.Context(), logr.Discard(), c)
	require.NoError(t, err)
	_, err = m.handlePhaseDeployingGreen(t.Context(), logr.Discard(), c)
	require.ErrorContains(t, err, "does not match the accepted target")
	require.Nil(t, workload.checkedGreen)
	require.Empty(t, bg.Commitment.GreenUID)
	require.Empty(t, bg.Commitment.GreenTemplateHash)
	bg.Commitment.TargetHash = target.hash
	c.Spec.Replicas = bg.GreenReplicas + 2
	// A managed same-name replacement can have the correct revision, count
	// and main image but a different init image or mounted configuration.
	_, err = m.handlePhaseDeployingGreen(t.Context(), logr.Discard(), c)
	require.ErrorIs(t, err, workload.greenTemplateErr)
	require.Empty(t, bg.Commitment.GreenUID)
	require.Empty(t, bg.Commitment.GreenTemplateHash)
	require.Empty(t, bg.Commitment.GreenControllerRevision)
	require.NotNil(t, workload.checkedGreen)
	require.Equal(t, s.UID, workload.checkedGreen.UID)
	require.Equal(t, target.config, workload.lastConfigContent)
	require.Equal(t, target.image, workload.lastVerifiedImage)
	require.Equal(t, target.init, workload.lastVerifiedInitImage)
	require.Equal(t, bg.GreenReplicas, workload.lastCluster.Spec.Replicas)
	require.Equal(t, bg.GreenReplicas+2, c.Spec.Replicas)
	workload.greenTemplateErr = nil
	pending := s.DeepCopy()
	pending.Status.ReadyReplicas = 0
	_, waiting, err := m.observeDeployment(t.Context(), c, pending)
	require.NoError(t, err)
	require.True(t, waiting)
	require.Equal(t, s.UID, bg.Commitment.GreenUID)
	require.Equal(t, fingerprint, bg.Commitment.GreenTemplateHash)
	require.Empty(t, bg.Commitment.GreenControllerRevision)
	pending.Spec.Template.Annotations["example.org/drift"] = "later"
	_, _, err = m.observeDeployment(t.Context(), c, pending)
	require.Error(t, err)
	require.Equal(t, fingerprint, bg.Commitment.GreenTemplateHash)
	outcome, err := m.handlePhaseDeployingGreen(t.Context(), logr.Discard(), c)
	require.NoError(t, err)
	require.Equal(t, api.PhaseJoiningMesh, outcome.nextPhase)
	require.Equal(t, s.UID, bg.Commitment.GreenUID)
	require.Equal(t, fingerprint, bg.Commitment.GreenTemplateHash)
	require.Equal(t, s.Status.CurrentRevision, bg.Commitment.GreenControllerRevision)
	bg.Commitment.GreenUID = "different-candidate"
	_, err = m.handlePhaseDeployingGreen(t.Context(), logr.Discard(), c)
	require.Error(t, err)
}

func candidateObjects(pods []corev1.Pod, resources ...client.Object) []client.Object {
	objects := make([]client.Object, len(resources), len(resources)+len(pods))
	copy(objects, resources)
	for i := range pods {
		objects = append(objects, &pods[i])
	}
	return objects
}

func TestMissingGreenConfigStopsNewCutoverEffects(t *testing.T) {
	for _, phase := range []api.BlueGreenPhase{api.PhaseSyncing, api.PhasePromoting, api.PhaseDemotingBlue, api.PhaseCleanup} {
		t.Run(string(phase), func(t *testing.T) {
			ctx := t.Context()
			c, cli, _ := syncedAttempt(t)
			if phase != api.PhaseSyncing {
				c = acceptOffer(t, c, cli)
				c.Status.BlueGreen.Phase = phase
				c.Status.BlueGreen.Commitment.BluePeersRemoved = phase == api.PhaseCleanup
				require.NoError(t, cli.Status().Update(ctx, c))
			}
			bg := c.Status.BlueGreen
			target, err := (&Manager{}).resolveGreen(ctx, logr.Discard(), c)
			require.NoError(t, err)
			if phase != api.PhaseSyncing {
				c.Spec.Replicas = bg.GreenReplicas + 2
				c.Spec.Version = "2.5.2"
				c.Spec.Image = "openbao/openbao:2.5.2"
				c.Generation++
				require.NoError(t, cli.Update(ctx, c))
			}
			runtime := &workloadRuntimeStub{greenTemplateErr: fmt.Errorf("mounted Green configuration is missing")}
			m := &Manager{client: cli, reader: cli, scheme: cli.Scheme(), workloadRuntime: runtime, clusterOps: &clusterOpsStub{ok: true, podName: "green-0"}}
			_, err = m.reconcilePhase(ctx, logr.Discard(), c)
			require.ErrorIs(t, err, runtime.greenTemplateErr)
			require.Equal(t, target.config, runtime.lastConfigContent)
			require.Equal(t, target.image, runtime.lastVerifiedImage)
			require.Equal(t, target.init, runtime.lastVerifiedInitImage)
			require.Equal(t, bg.GreenVersion, runtime.lastCluster.Spec.Version)
			require.Equal(t, bg.GreenImage, runtime.lastCluster.Spec.Image)
			require.Equal(t, bg.GreenReplicas, runtime.lastCluster.Spec.Replicas)
			require.Equal(t, phase, bg.Phase)
			if phase == api.PhaseSyncing {
				require.Nil(t, bg.Commitment.Promotion)
			}
			blue := executionTestStatefulSet(c, bg.BlueRevision, bg.BlueReplicas, "openbao:2.4.4")
			require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(blue), blue))
			jobs := &batchv1.JobList{}
			require.NoError(t, cli.List(ctx, jobs))
			require.Len(t, jobs.Items, 1)
			require.Equal(t, syncJobKey(c).Name, jobs.Items[0].Name)
		})
	}
}

func TestUnreadyGreenCanRecoverMissingConfiguration(t *testing.T) {
	ctx := t.Context()
	c, cli, key := syncedAttempt(t)
	pod := &corev1.Pod{}
	require.NoError(t, cli.Get(ctx, key, pod))
	pod.Status.Phase = corev1.PodPending
	require.NoError(t, cli.Status().Update(ctx, pod))
	workload := &workloadRuntimeStub{greenTemplateErr: fmt.Errorf("waiting for mounted configuration")}
	m := &Manager{client: cli, reader: cli, scheme: cli.Scheme(), workloadRuntime: workload}
	binding, err := m.observeCandidate(ctx, c)
	require.Empty(t, binding)
	require.ErrorIs(t, err, workload.greenTemplateErr)
	workload.greenTemplateErr = nil
	binding, err = m.observeCandidate(ctx, c)
	require.NoError(t, err)
	require.Empty(t, binding, "repair alone cannot make a candidate ready")
}

func TestRepairRequiresMatchingGreenInputs(t *testing.T) {
	c, set, _ := candidateFixture(t)
	workload := &workloadRuntimeStub{}
	m := &Manager{workloadRuntime: workload}
	target, err := m.resolveGreen(t.Context(), logr.Discard(), c)
	require.NoError(t, err)
	commit := c.Status.BlueGreen.Commitment
	commit.TargetHash = target.hash
	commit.GreenUID, commit.GreenTemplateHash = "", ""
	changed := set.DeepCopy()
	changed.Spec.Template.Spec.InitContainers[0].Image = "admission-changed-init"
	require.ErrorContains(t, m.checkGreenTemplate(t.Context(), c, changed), "accepted target")
	require.Nil(t, workload.checkedGreen)
	c.Spec.TLS.Enabled = false
	require.ErrorContains(t, m.checkGreenTemplate(t.Context(), c, set), "accepted target")
	require.Nil(t, workload.checkedGreen)
}

func TestCommittedTemplateCanUseMountedConfigAfterInvalidProposal(t *testing.T) {
	c, set, _ := candidateFixture(t)
	workload := &workloadRuntimeStub{}
	m := &Manager{workloadRuntime: workload}
	target, err := m.resolveGreen(t.Context(), logr.Discard(), c)
	require.NoError(t, err)
	bg := c.Status.BlueGreen
	bg.Commitment.TargetHash = target.hash
	c.Spec.PodMetadata = &api.PodMetadataConfig{Annotations: map[string]string{"example.org/change": "queued"}}
	require.NoError(t, m.checkGreenTemplate(t.Context(), c, set))
	require.Equal(t, target.config, workload.lastConfigContent, "matching bytes can repair a missing projection")

	c.Spec.Configuration = &api.OpenBaoConfiguration{Listener: &api.ListenerConfig{ProxyProtocolBehavior: "allow_authorized"}}
	_, err = m.resolveGreen(t.Context(), logr.Discard(), c)
	require.ErrorContains(t, err, "proxyProtocolAuthorizedAddrs")
	require.NoError(t, m.checkGreenTemplate(t.Context(), c, set))
	require.Empty(t, workload.lastConfigContent, "a failed render cannot supply replacement bytes")
	require.Equal(t, bg.Commitment, workload.lastCluster.Status.BlueGreen.Commitment)
	workload.greenTemplateErr = fmt.Errorf("mounted config is missing")
	require.ErrorIs(t, m.checkGreenTemplate(t.Context(), c, set), workload.greenTemplateErr)
}
