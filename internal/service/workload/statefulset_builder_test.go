package workload

import (
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

const testRuntimeRestartAt = "2026-01-19T00:00:00Z"

func TestResolvePodSecurity(t *testing.T) {
	user, group := ptr.To(constants.UserOpenBao), ptr.To(constants.GroupOpenBao)
	override := &corev1.PodSecurityContext{
		RunAsUser:  ptr.To(int64(1001)),
		RunAsGroup: ptr.To(int64(2001)),
		FSGroup:    ptr.To(int64(3001)),
	}
	onlyUser := &corev1.PodSecurityContext{RunAsUser: override.RunAsUser}
	for _, tt := range []struct {
		name                        string
		platform                    string
		override                    *corev1.PodSecurityContext
		wantUser, wantGroup, wantFS *int64
	}{
		{"Kubernetes", constants.PlatformKubernetes, nil, user, group, group},
		{"unknown platform", "", nil, user, group, group},
		{"OpenShift", constants.PlatformOpenShift, nil, nil, nil, nil},
		{"override Kubernetes", constants.PlatformKubernetes, override,
			override.RunAsUser, override.RunAsGroup, override.FSGroup},
		{"override OpenShift", constants.PlatformOpenShift, onlyUser, override.RunAsUser, nil, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sc := resolvePodSecurity(tt.override, tt.platform, false)
			require.Equal(t, tt.wantUser, sc.RunAsUser)
			require.Equal(t, tt.wantGroup, sc.RunAsGroup)
			require.Equal(t, tt.wantFS, sc.FSGroup)
			require.Equal(t, ptr.To(true), sc.RunAsNonRoot)
			require.Equal(t, corev1.SeccompProfileTypeRuntimeDefault, sc.SeccompProfile.Type)
		})
	}
}

func TestPodSecurityOverrideFields(t *testing.T) {
	override := &corev1.PodSecurityContext{
		RunAsNonRoot:        ptr.To(false),
		FSGroupChangePolicy: ptr.To(corev1.FSGroupChangeOnRootMismatch),
		SupplementalGroups:  []int64{123},
		Sysctls:             []corev1.Sysctl{{Name: "net.ipv4.ip_unprivileged_port_start", Value: "80"}},
		SeccompProfile:      &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeLocalhost, LocalhostProfile: ptr.To("bao")},
		WindowsOptions:      &corev1.WindowsSecurityContextOptions{RunAsUserName: ptr.To("bao")},
		SELinuxOptions:      &corev1.SELinuxOptions{Type: "ignored"},
		AppArmorProfile:     &corev1.AppArmorProfile{Type: corev1.AppArmorProfileTypeUnconfined},
	}
	want := override.DeepCopy()
	want.SELinuxOptions = nil
	want.AppArmorProfile = nil
	require.Equal(t, want, resolvePodSecurity(override, constants.PlatformOpenShift, false))

	want.AppArmorProfile = &corev1.AppArmorProfile{Type: corev1.AppArmorProfileTypeRuntimeDefault}
	got := resolvePodSecurity(override, constants.PlatformOpenShift, true)
	override.SupplementalGroups[0] = 999
	*override.SeccompProfile.LocalhostProfile = "changed"
	require.Equal(t, want, got)
}

func TestBuildStatefulSet_MaintenanceAnnotations(t *testing.T) {
	cluster := newMinimalCluster("maintenance-cluster", "default")
	cluster.Spec.Maintenance = &openbaov1alpha1.MaintenanceConfig{
		Enabled: true,
	}
	cluster.Spec.Runtime = &openbaov1alpha1.RuntimeConfig{
		RestartAt: testRuntimeRestartAt,
	}

	statefulSet, err := buildStatefulSetWithRevision(cluster, "test-config", true, "", "", "", constants.PlatformKubernetes)
	if err != nil {
		t.Fatalf("buildStatefulSetWithRevision() error = %v", err)
	}

	if got := statefulSet.Annotations[constants.AnnotationMaintenance]; got != maintenanceAnnotationEnabledValue {
		t.Fatalf("expected StatefulSet annotation %q to be %q, got %q", constants.AnnotationMaintenance, maintenanceAnnotationEnabledValue, got)
	}

	if got := statefulSet.Spec.Template.Annotations[constants.AnnotationRestartAt]; got != testRuntimeRestartAt {
		t.Fatalf("expected Pod template annotation %q to be set, got %q", constants.AnnotationRestartAt, got)
	}
}

func TestBuildStatefulSetForSpec_UsesPoolSpecificRestartOverride(t *testing.T) {
	cluster := newMinimalCluster("read-restart-override-cluster", "default")
	cluster.Spec.Runtime = &openbaov1alpha1.RuntimeConfig{
		RestartAt: testRuntimeRestartAt,
	}

	override := "2026-01-20T00:00:00Z"
	statefulSet, err := buildStatefulSetForSpec(cluster, "test-config", true, StatefulSetSpec{
		Name:      "read-restart-override-cluster-read",
		Pool:      constants.LabelValueOpenBaoWorkloadPoolReadReplica,
		Replicas:  1,
		RestartAt: &override,
	}, constants.PlatformKubernetes)
	if err != nil {
		t.Fatalf("buildStatefulSetForSpec() error = %v", err)
	}

	if got := statefulSet.Spec.Template.Annotations[constants.AnnotationRestartAt]; got != override {
		t.Fatalf("expected pool-specific restart override %q, got %q", override, got)
	}
}

func TestBuildStatefulSet_DeletesPVCsOnlyWhenScaledDown(t *testing.T) {
	cluster := newMinimalCluster("scaledown-pvc-cluster", "default")

	statefulSet, err := buildStatefulSetWithRevision(cluster, "test-config", true, "", "", "", constants.PlatformKubernetes)
	if err != nil {
		t.Fatalf("buildStatefulSetWithRevision() error = %v", err)
	}

	retentionPolicy := statefulSet.Spec.PersistentVolumeClaimRetentionPolicy
	if retentionPolicy == nil {
		t.Fatal("expected StatefulSet PVC retention policy")
	}
	if got := retentionPolicy.WhenScaled; got != appsv1.DeletePersistentVolumeClaimRetentionPolicyType {
		t.Fatalf("WhenScaled = %q, want %q", got, appsv1.DeletePersistentVolumeClaimRetentionPolicyType)
	}
	if got := retentionPolicy.WhenDeleted; got != appsv1.RetainPersistentVolumeClaimRetentionPolicyType {
		t.Fatalf("WhenDeleted = %q, want %q", got, appsv1.RetainPersistentVolumeClaimRetentionPolicyType)
	}
}

func TestBuildStatefulSet_DefaultPlacementPolicy(t *testing.T) {
	cluster := newMinimalCluster("spread-cluster", "default")

	statefulSet, err := buildStatefulSetWithRevision(cluster, "test-config", true, "", "", "", constants.PlatformKubernetes)
	if err != nil {
		t.Fatalf("buildStatefulSetWithRevision() error = %v", err)
	}

	if got := statefulSet.Spec.Template.Labels[constants.LabelOpenBaoComponent]; got != constants.ComponentOpenBaoCluster {
		t.Fatalf("expected Pod label %q=%q, got %q", constants.LabelOpenBaoComponent, constants.ComponentOpenBaoCluster, got)
	}

	placementLabels := map[string]string{
		constants.LabelAppName:             constants.LabelValueAppNameOpenBao,
		constants.LabelAppInstance:         cluster.Name,
		constants.LabelAppManagedBy:        constants.LabelValueAppManagedByOpenBaoOperator,
		constants.LabelOpenBaoCluster:      cluster.Name,
		constants.LabelOpenBaoWorkloadPool: constants.LabelValueOpenBaoWorkloadPoolVoter,
		constants.LabelOpenBaoComponent:    constants.ComponentOpenBaoCluster,
	}

	affinity := statefulSet.Spec.Template.Spec.Affinity
	if affinity == nil || affinity.PodAntiAffinity == nil {
		t.Fatal("expected preferred pod anti-affinity to be configured")
	}

	terms := affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution
	if len(terms) != 1 {
		t.Fatalf("expected 1 preferred anti-affinity term, got %d", len(terms))
	}

	term := terms[0]
	if term.Weight != statefulSetPlacementPreferredWeight {
		t.Fatalf("expected anti-affinity weight %d, got %d", statefulSetPlacementPreferredWeight, term.Weight)
	}
	if term.PodAffinityTerm.TopologyKey != statefulSetTopologyKeyHostname {
		t.Fatalf("expected anti-affinity topology key %q, got %q", statefulSetTopologyKeyHostname, term.PodAffinityTerm.TopologyKey)
	}
	if term.PodAffinityTerm.LabelSelector == nil {
		t.Fatal("expected anti-affinity label selector")
	}
	if !reflect.DeepEqual(term.PodAffinityTerm.LabelSelector.MatchLabels, placementLabels) {
		t.Fatalf("anti-affinity MatchLabels = %#v, want %#v", term.PodAffinityTerm.LabelSelector.MatchLabels, placementLabels)
	}

	constraints := statefulSet.Spec.Template.Spec.TopologySpreadConstraints
	if len(constraints) != 2 {
		t.Fatalf("expected 2 topology spread constraints, got %d", len(constraints))
	}

	wantTopologyKeys := []string{statefulSetTopologyKeyHostname, statefulSetTopologyKeyZone}
	for i, wantTopologyKey := range wantTopologyKeys {
		constraint := constraints[i]
		if constraint.MaxSkew != 1 {
			t.Fatalf("constraint %d MaxSkew = %d, want 1", i, constraint.MaxSkew)
		}
		if constraint.TopologyKey != wantTopologyKey {
			t.Fatalf("constraint %d TopologyKey = %q, want %q", i, constraint.TopologyKey, wantTopologyKey)
		}
		if constraint.WhenUnsatisfiable != corev1.ScheduleAnyway {
			t.Fatalf("constraint %d WhenUnsatisfiable = %q, want %q", i, constraint.WhenUnsatisfiable, corev1.ScheduleAnyway)
		}
		if constraint.LabelSelector == nil {
			t.Fatalf("constraint %d missing LabelSelector", i)
		}
		if !reflect.DeepEqual(constraint.LabelSelector.MatchLabels, placementLabels) {
			t.Fatalf("constraint %d MatchLabels = %#v, want %#v", i, constraint.LabelSelector.MatchLabels, placementLabels)
		}
	}
}

func TestBuildStatefulSet_PodMetadata(t *testing.T) {
	cluster := newMinimalCluster("metadata-cluster", "default")
	cluster.Spec.PodMetadata = &openbaov1alpha1.PodMetadataConfig{
		Labels: map[string]string{
			"azure.workload.identity/use": "true",
			constants.LabelOpenBaoCluster: "should-not-override",
			"openbao-active":              "true",
			"openbao-sealed":              "false",
		},
		Annotations: map[string]string{
			"example.com/custom":          "enabled",
			configHashAnnotation:          "should-not-override",
			constants.AnnotationRestartAt: "should-not-override",
		},
	}
	cluster.Spec.Runtime = &openbaov1alpha1.RuntimeConfig{
		RestartAt: "2026-01-19T00:00:00Z",
	}
	cluster.Status.Restore = &openbaov1alpha1.ClusterRestoreStatus{
		Name: "restore-a",
		UID:  "restore-uid-a",
	}

	statefulSet, err := buildStatefulSetWithRevision(cluster, "test-config", true, "", "", "", constants.PlatformKubernetes)
	if err != nil {
		t.Fatalf("buildStatefulSetWithRevision() error = %v", err)
	}

	if got := statefulSet.Spec.Template.Labels["azure.workload.identity/use"]; got != "true" {
		t.Fatalf("expected custom pod label to be set, got %q", got)
	}
	if got := statefulSet.Spec.Template.Labels[constants.LabelOpenBaoCluster]; got != cluster.Name {
		t.Fatalf("expected operator-managed pod label %q=%q, got %q", constants.LabelOpenBaoCluster, cluster.Name, got)
	}
	if _, ok := statefulSet.Spec.Template.Labels["openbao-active"]; ok {
		t.Fatalf("did not expect CR podMetadata to set OpenBao service-registration label")
	}
	if _, ok := statefulSet.Spec.Template.Labels["openbao-sealed"]; ok {
		t.Fatalf("did not expect CR podMetadata to set OpenBao service-registration label")
	}

	if got := statefulSet.Spec.Template.Annotations["example.com/custom"]; got != "enabled" {
		t.Fatalf("expected custom pod annotation to be set, got %q", got)
	}
	if got := statefulSet.Spec.Template.Annotations[constants.AnnotationRestartAt]; got != "2026-01-19T00:00:00Z" {
		t.Fatalf("expected operator-managed restart annotation to win, got %q", got)
	}
	if got := statefulSet.Spec.Template.Annotations[constants.AnnotationRestoreRevision]; got != cluster.Status.Restore.UID {
		t.Fatalf("expected legacy restore annotation to remain unchanged, got %q", got)
	}
	if got := statefulSet.Spec.Template.Annotations[configHashAnnotation]; got == "" || got == "should-not-override" {
		t.Fatalf("expected operator-managed config hash annotation to win, got %q", got)
	}
}

func TestBuildStatefulSet_PlacementPolicySpansRevisions(t *testing.T) {
	cluster := newMinimalCluster("bluegreen-cluster", "default")

	statefulSet, err := buildStatefulSetWithRevision(cluster, "test-config", true, "", "", "green-revision", constants.PlatformKubernetes)
	if err != nil {
		t.Fatalf("buildStatefulSetWithRevision() error = %v", err)
	}

	if got := statefulSet.Spec.Template.Labels[constants.LabelOpenBaoRevision]; got != "green-revision" {
		t.Fatalf("expected Pod label %q=%q, got %q", constants.LabelOpenBaoRevision, "green-revision", got)
	}

	selector := statefulSet.Spec.Template.Spec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0].PodAffinityTerm.LabelSelector
	if selector == nil {
		t.Fatal("expected anti-affinity selector")
	}
	if _, ok := selector.MatchLabels[constants.LabelOpenBaoRevision]; ok {
		t.Fatalf("expected placement selector to omit %q so it spans all cluster revisions", constants.LabelOpenBaoRevision)
	}
}

func TestBuildStatefulSet_SourceGenerationDoesNotRollPods(t *testing.T) {
	cluster := newMinimalCluster("source-generation", "default")
	cluster.Generation = 1
	first, err := buildStatefulSetWithRevision(cluster, "test-config", true, "openbao@sha256:verified", "", "", constants.PlatformKubernetes)
	if err != nil {
		t.Fatal(err)
	}
	cluster.Generation = 2
	next, err := buildStatefulSetWithRevision(cluster, "test-config", true, "openbao@sha256:verified", "", "", constants.PlatformKubernetes)
	if err != nil {
		t.Fatal(err)
	}
	if first.Annotations[constants.AnnotationClusterGeneration] != "1" || next.Annotations[constants.AnnotationClusterGeneration] != "2" {
		t.Fatal("StatefulSet must retain its source generation")
	}
	if !reflect.DeepEqual(first.Spec.Template, next.Spec.Template) {
		t.Fatal("source generation alone must not change the Pod template")
	}
}

func TestBuildStatefulSetMetricsListener(t *testing.T) {
	for _, tc := range []struct {
		name, profile string
		metrics       bool
		enabled       *bool
		port, want    int32
	}{
		{"metrics off", "AllNodes", false, ptr.To(true), 9202, 0},
		{"active", "Active", true, nil, 9202, 0},
		{"all nodes", "AllNodes", true, nil, 0, 8202},
		{"custom", "Active", true, ptr.To(true), 9202, 9202},
		{"withdraw", "Active", true, ptr.To(false), 9202, 0},
		{"padded profile", " AllNodes ", true, nil, 9202, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newMinimalCluster("metrics", "default")
			cluster.Spec.Observability = &openbaov1alpha1.ObservabilityConfig{Metrics: &openbaov1alpha1.MetricsConfig{
				Enabled: tc.metrics, ScrapeProfile: tc.profile,
				MetricsOnlyListener: &openbaov1alpha1.MetricsOnlyListenerConfig{Enabled: tc.enabled, Port: tc.port},
			}}
			sts, err := buildStatefulSet(cluster, "test-config", true, "", "", "kubernetes")
			require.NoError(t, err)
			containers := sts.Spec.Template.Spec.Containers
			require.NotEmpty(t, containers)
			require.Equal(t, "openbao", containers[0].Name)
			want := []corev1.ContainerPort{{Name: "api", ContainerPort: 8200, Protocol: "TCP"}, {Name: "cluster", ContainerPort: 8201, Protocol: "TCP"}}
			if tc.want != 0 {
				want = append(want, corev1.ContainerPort{Name: "metrics", ContainerPort: tc.want, Protocol: "TCP"})
			}
			require.ElementsMatch(t, want, containers[0].Ports)
		})
	}
}

func TestBuildStatefulSet_ResolvedMainImageMatchesTemplate(t *testing.T) {
	t.Setenv(constants.EnvOpenBaoImageRepo, "example.org/openbao")
	const digest = "example.org/openbao@sha256:verified"
	const tag = "example.org/openbao:2.6.4"
	for _, tc := range []struct {
		name          string
		specImage     string
		resolvedImage string
		wantImage     string
	}{
		{name: "verified tag", specImage: tag, resolvedImage: digest, wantImage: digest},
		{name: "digest input", specImage: digest, resolvedImage: digest, wantImage: digest},
		{name: "verification disabled", specImage: tag, wantImage: tag},
		{name: "Warn fallback", specImage: tag, resolvedImage: tag, wantImage: tag},
		{name: "default repository override", wantImage: tag},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newMinimalCluster("resolved-image", "default")
			cluster.Spec.Version = "2.6.4"
			cluster.Spec.Image = tc.specImage
			sts, err := buildStatefulSetWithRevision(cluster, "test-config", true, tc.resolvedImage, "", "", constants.PlatformKubernetes)
			if err != nil {
				t.Fatal(err)
			}
			if got := sts.Annotations[constants.AnnotationResolvedMainImage]; got != tc.wantImage {
				t.Fatalf("resolved image marker = %q, want %q", got, tc.wantImage)
			}
			if got := sts.Spec.Template.Spec.Containers[0].Image; got != tc.wantImage {
				t.Fatalf("rendered image = %q, want %q", got, tc.wantImage)
			}
			if _, exists := sts.Spec.Template.Annotations[constants.AnnotationResolvedMainImage]; exists {
				t.Fatal("resolved image marker must be StatefulSet metadata only")
			}
			if got := sts.Annotations[constants.AnnotationVoterTemplateVersion]; got != cluster.Spec.Version {
				t.Fatalf("published voter version = %q, want %q", got, cluster.Spec.Version)
			}
			if _, exists := sts.Spec.Template.Annotations[constants.AnnotationVoterTemplateVersion]; exists {
				t.Fatal("published voter version must be StatefulSet metadata only")
			}
		})
	}
}

func TestFreshRestorePodHasNoKubernetesCredential(t *testing.T) {
	cluster := newMinimalCluster("fresh", "recovery")
	cluster.Annotations = map[string]string{constants.AnnotationRestoreOrigin: "request"}
	sts, err := buildStatefulSetWithRevision(cluster, "test-config", false, "", "", "", constants.PlatformKubernetes)
	if err != nil {
		t.Fatal(err)
	}
	pod := sts.Spec.Template.Spec
	if pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken ||
		pod.EnableServiceLinks == nil || *pod.EnableServiceLinks {
		t.Fatal("fresh server must disable API credential automount and service links")
	}
	for _, volume := range pod.Volumes {
		if volume.Projected == nil {
			continue
		}
		for _, source := range volume.Projected.Sources {
			if source.ServiceAccountToken != nil {
				t.Fatalf("unexpected ServiceAccount token projection in %s", volume.Name)
			}
		}
	}
}

func TestRetainedReaderImageDoesNotPublishANewerRequest(t *testing.T) {
	c := newMinimalCluster("example", "default")
	c.Generation = 9
	c.Spec.Version = "2.6.5"
	c.Spec.Image = "openbao/openbao:2.6.5"
	inputs := &openbaov1alpha1.RollingUpgradeInputs{Image: "openbao/openbao:2.6.4", Replicas: c.Spec.Replicas, ReadReplicas: 1}
	c.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{ExecutionID: "accepted", TargetVersion: "2.6.4", Inputs: inputs}
	spec := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolReadReplica, Name: "example-read", Replicas: 1}
	render := func() string {
		t.Helper()
		set, err := buildStatefulSetForSpec(c, "test-config", true, spec, constants.PlatformKubernetes)
		require.NoError(t, err)
		return set.Annotations[constants.AnnotationClusterGeneration]
	}
	require.Empty(t, render())
	c.Spec.Version = c.Status.Upgrade.TargetVersion
	require.Empty(t, render())
	c.Spec.Image = inputs.Image
	require.Equal(t, "9", render())
}
