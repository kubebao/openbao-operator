package workload

import (
	"context"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

const conflictingReaderVersion = "2.7.99"

type readerWithdrawalFixture struct {
	cluster         *api.OpenBaoCluster
	voters, readers *appsv1.StatefulSet
	pod             *corev1.Pod
	spec            StatefulSetSpec
}

func newReaderWithdrawalFixture(t *testing.T) *readerWithdrawalFixture {
	t.Helper()
	_, c, v, _ := voterTemplateFixture(t)
	c.Generation = 5
	c.Spec.Replicas = 1
	c.Spec.Profile = api.ProfileDevelopment
	c.Spec.TLS.Enabled = false
	v.Labels = resourceidentity.Labels(c)
	target := "openbao/openbao:v" + c.Spec.Version
	v.Annotations = map[string]string{
		constants.AnnotationOpenBaoOwnerUID:   string(c.UID),
		constants.AnnotationClusterGeneration: "4",
		constants.AnnotationResolvedMainImage: target,
	}
	v.Spec.Replicas = ptr.To(int32(1))
	v.Spec.Template.Spec.Containers[0].Image = target
	v.Status.Replicas = 1
	r := v.DeepCopy()
	r.Name, r.UID = resourceidentity.ReadReplicaStatefulSetName(c), "read-set"
	r.Spec.Template.Spec.InitContainers = []corev1.Container{{Name: configInitContainerName, Image: c.Spec.InitContainer.Image}}
	r.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(int32(0))
	v.Annotations[constants.AnnotationVoterTemplateVersion] = "v" + c.Spec.Version
	v.Annotations[constants.AnnotationVoterPrefixHold] = string(v.UID)
	v.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(int32(1))
	v.Status.CurrentReplicas, v.Status.ReadyReplicas = 1, 1
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: v.Name + "-0", Namespace: c.Namespace, UID: "original-voter",
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(v, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
			Labels:          map[string]string{appsv1.StatefulSetRevisionLabel: v.Status.CurrentRevision, portopenbao.LabelVersion: c.Spec.Version}},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: constants.ContainerBao, Image: c.Spec.Image}}},
		Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
	return &readerWithdrawalFixture{c, v, r, pod, StatefulSetSpec{
		Name: r.Name, Pool: constants.LabelValueOpenBaoWorkloadPoolReadReplica, Image: c.Spec.Image,
	}}
}

func (f *readerWithdrawalFixture) run(t *testing.T, hooks interceptor.Funcs, readers ...client.Object) (*appsv1.StatefulSet, error) {
	t.Helper()
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: configMapNameForSpec(f.cluster, f.spec), Namespace: f.cluster.Namespace}}
	c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(f.cluster, f.voters, f.readers, f.pod, cm).
		WithObjects(readers...).WithInterceptorFuncs(hooks).Build()
	m := NewManager(c, testScheme, "").WithReader(c)
	err := m.GuardReaderWithdrawal(t.Context(), logr.Discard(), f.cluster, f.voters, f.readers, f.spec)
	after := &appsv1.StatefulSet{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(f.readers), after))
	return after, err
}

func TestReaderWithdrawalChecksHeldTarget(t *testing.T) {
	for _, tt := range []struct {
		name    string
		restore bool
	}{
		{"different version", false},
		{"running without registration", false},
		{"wrong owner", false},
		{"unknown image", false},
		{"failed pull", true},
		{"same version", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newReaderWithdrawalFixture(t)
			reader := f.pod.DeepCopy()
			reader.Name, reader.UID = f.readers.Name+"-0", "target-reader"
			reader.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(f.readers, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
			reader.Spec.Containers[0].Image = f.readers.Annotations[constants.AnnotationResolvedMainImage]
			reader.Labels[portopenbao.LabelVersion] = "v" + f.cluster.Status.CurrentVersion
			switch tt.name {
			case "different version":
				reader.Labels[portopenbao.LabelVersion] = conflictingReaderVersion
			case "running without registration":
				delete(reader.Labels, portopenbao.LabelVersion)
				reader.Status = corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
					Name: constants.ContainerBao, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				}}}
			case "wrong owner":
				reader.OwnerReferences[0].UID = "previous"
			case "unknown image":
				reader.Spec.Containers[0].Image = "unrelated"
			case "failed pull":
				delete(reader.Labels, portopenbao.LabelVersion)
				reader.Status = corev1.PodStatus{Phase: corev1.PodPending}
			}
			after, err := f.run(t, interceptor.Funcs{}, reader)
			require.Error(t, err, "even a successful template patch must wait for recovery")
			if tt.restore {
				require.Equal(t, f.spec.Image, portworkload.OpenBaoContainerImage(&after.Spec.Template.Spec))
			} else {
				require.Equal(t, f.readers.ResourceVersion, after.ResourceVersion)
			}
		})
	}
}

func TestReaderWithdrawalHoldsOnConflictingEvidence(t *testing.T) {
	for name, change := range map[string]func(*readerWithdrawalFixture){
		"stale voter owner":  func(f *readerWithdrawalFixture) { delete(f.voters.Annotations, constants.AnnotationOpenBaoOwnerUID) },
		"stale reader owner": func(f *readerWithdrawalFixture) { f.readers.OwnerReferences[0].UID = "other-cluster" },
		"hold predates set":  func(f *readerWithdrawalFixture) { f.voters.UID = "recreated-set" },
		"stale status":       func(f *readerWithdrawalFixture) { f.voters.Status.ObservedGeneration-- },
		"same generation":    func(f *readerWithdrawalFixture) { f.readers.Annotations[constants.AnnotationClusterGeneration] = "5" },
		"voter released":     func(f *readerWithdrawalFixture) { *f.voters.Spec.UpdateStrategy.RollingUpdate.Partition = 0 },
		"unready voter":      func(f *readerWithdrawalFixture) { f.pod.Status.Conditions[0].Status = corev1.ConditionFalse },
		"replaced voter":     func(f *readerWithdrawalFixture) { f.pod.OwnerReferences[0].UID = "other-set" },
		"mixed revisions": func(f *readerWithdrawalFixture) {
			f.pod.Labels[appsv1.StatefulSetRevisionLabel] = f.voters.Status.UpdateRevision
		},
		"other version":           func(f *readerWithdrawalFixture) { f.pod.Labels[portopenbao.LabelVersion] = "2.7.3" },
		"different image":         func(f *readerWithdrawalFixture) { f.spec.Image = "mirror.example/other:2.4.4" },
		"reader annotation drift": func(f *readerWithdrawalFixture) { delete(f.readers.Annotations, constants.AnnotationResolvedMainImage) },
		"unknown earlier reader": func(f *readerWithdrawalFixture) {
			f.readers.Spec.Template.Spec.Containers[0].Image = "previous-image"
			f.readers.Annotations[constants.AnnotationResolvedMainImage] = "previous-image"
		},
		"deferred without fingerprint": func(f *readerWithdrawalFixture) {
			f.voters.Annotations[constants.AnnotationVoterRolloutTemplate] = deferredVoterTemplate
		},
		"repair held": func(f *readerWithdrawalFixture) {
			f.voters.Annotations[constants.AnnotationVoterTemplateRepair] = "repair-hold"
		},
		"retry held":       func(f *readerWithdrawalFixture) { f.voters.Annotations[constants.AnnotationVoterRetryHold] = "true" },
		"active upgrade":   func(f *readerWithdrawalFixture) { f.cluster.Status.Upgrade = &api.UpgradeProgress{} },
		"operation locked": func(f *readerWithdrawalFixture) { f.cluster.Status.OperationLock = &api.OperationLockStatus{} },
		"paused workload":  func(f *readerWithdrawalFixture) { f.cluster.Spec.Paused = true },
		"drained but registered": func(f *readerWithdrawalFixture) {
			*f.readers.Spec.Replicas = 0
			f.readers.Status.Replicas = 0
			f.cluster.Status.ReadReplicas = &api.ReadReplicaStatus{RegisteredReplicas: 1}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newReaderWithdrawalFixture(t)
			change(f)
			after, err := f.run(t, interceptor.Funcs{})
			require.Error(t, err)
			require.Equal(t, f.readers.ResourceVersion, after.ResourceVersion)
			require.Equal(t, f.readers.Spec, after.Spec)
		})
	}
}

func TestReaderWithdrawalRechecksLiveEvidence(t *testing.T) {
	for _, change := range []string{"restore hold", "new generation", "voter patch", "reader patch"} {
		t.Run(change, func(t *testing.T) {
			f := newReaderWithdrawalFixture(t)
			reads := 0
			hooks := interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if err := c.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					switch fresh := obj.(type) {
					case *api.OpenBaoCluster:
						reads++
						if reads == 2 && change == "restore hold" {
							fresh.Annotations = map[string]string{constants.AnnotationRestoreHold: "restore-uid"}
						}
						if reads == 2 && change == "new generation" {
							fresh.Generation++
						}
					case *appsv1.StatefulSet:
						if key.Name == f.voters.Name && change == "voter patch" {
							fresh.ResourceVersion = "49"
						}
					}
					return nil
				},
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
					require.Equal(t, "reader patch", change)
					next := f.readers.DeepCopy()
					next.Annotations["example.org/observation"] = "new"
					require.NoError(t, c.Update(ctx, next))
					return c.Patch(ctx, obj, p, opts...)
				},
			}
			after, err := f.run(t, hooks)
			require.Error(t, err)
			if change == "reader patch" {
				require.True(t, apierrors.IsConflict(err), "%v", err)
			}
			require.Equal(t, f.readers.Spec, after.Spec)
		})
	}
}

func TestReaderWithdrawalRestoresVerifiedImages(t *testing.T) {
	digest := "@sha256:" + strings.Repeat("a", 64)
	for _, change := range []string{"hardened", "tagged server", "tagged init", "development", "drained"} {
		t.Run(change, func(t *testing.T) {
			f := newReaderWithdrawalFixture(t)
			f.cluster.Spec.Profile = api.ProfileHardened
			f.spec.InitContainerImage = "example.org/init" + digest
			if change == "tagged init" {
				f.spec.InitContainerImage = f.cluster.Spec.InitContainer.Image
			}
			if change == "development" {
				f.cluster.Spec.Profile = api.ProfileDevelopment
				f.readers.Labels[constants.LabelOpenBaoDigestEnforcement] = constants.LabelValueDigestEnforcementRequired
			} else if change != "tagged server" {
				f.spec.Image = "example.org/bao" + digest
				f.pod.Spec.Containers[0].Image = f.spec.Image
				f.voters.Annotations[constants.AnnotationVoterDigestSource] = f.spec.Image
			}
			if change == "drained" {
				*f.readers.Spec.Replicas = 0
				f.readers.Status.Replicas = 0
			}
			after, err := f.run(t, interceptor.Funcs{})
			if change == "drained" {
				require.NoError(t, err)
				require.Equal(t, f.readers.ResourceVersion, after.ResourceVersion)
				return
			}
			require.Error(t, err)
			if change == "tagged server" || change == "tagged init" {
				require.ErrorContains(t, err, "digest-pinned")
				require.Equal(t, f.readers.ResourceVersion, after.ResourceVersion)
				return
			}
			require.ErrorContains(t, err, "waiting for readers to recover")
			require.EqualValues(t, 1, *after.Spec.Replicas)
			require.Equal(t, f.spec.Image, portworkload.OpenBaoContainerImage(&after.Spec.Template.Spec))
			require.Equal(t, f.spec.Image, after.Annotations[constants.AnnotationResolvedMainImage])
			require.Equal(t, string(f.cluster.Spec.Profile), after.Labels[constants.LabelOpenBaoProfile])
			if change == "development" {
				require.NotContains(t, after.Labels, constants.LabelOpenBaoDigestEnforcement)
			} else {
				require.Equal(t, constants.LabelValueDigestEnforcementRequired, after.Labels[constants.LabelOpenBaoDigestEnforcement])
				require.Equal(t, f.spec.InitContainerImage, after.Spec.Template.Spec.InitContainers[0].Image)
			}
		})
	}
}

func TestReaderWithdrawalAfterDigestCleanupInterrupted(t *testing.T) {
	for _, tt := range []struct {
		name  string
		allow bool
	}{
		{"settled", true},
		{"configuration held", true},
		{"voter already released", false},
		{"partly updated", false},
		{"missing update revision", false},
		{"changed Pod image", false},
		{"old observation", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newReaderWithdrawalFixture(t)
			source := "example.org/bao@sha256:" + strings.Repeat("a", 64)
			f.spec.Image = source
			v := f.voters
			v.Spec.Template.Spec.Containers[0].Image = source
			v.Annotations[constants.AnnotationVoterDigestSource] = source
			v.Annotations[constants.AnnotationResolvedMainImage] = source
			v.Annotations[constants.AnnotationVoterTemplateVersion] = f.cluster.Spec.Version
			f.pod.Spec.Containers[0].Image = source
			*f.readers.Spec.Replicas = 0
			f.readers.Status = appsv1.StatefulSetStatus{ObservedGeneration: f.readers.Generation}
			switch tt.name {
			case "settled":
				v.Status.UpdateRevision = v.Status.CurrentRevision
				v.Status.UpdatedReplicas = 1
				*v.Spec.UpdateStrategy.RollingUpdate.Partition = 0
			case "voter already released":
				*v.Spec.UpdateStrategy.RollingUpdate.Partition = 0
			case "partly updated":
				v.Status.UpdatedReplicas = 1
			case "missing update revision":
				v.Status.UpdateRevision = ""
			case "changed Pod image":
				f.pod.Spec.Containers[0].Image = f.cluster.Spec.Image
			case "old observation":
				v.Generation++
			}
			after, err := f.run(t, interceptor.Funcs{})
			if tt.allow {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			require.Equal(t, f.readers.ResourceVersion, after.ResourceVersion)
		})
	}
}

func TestReaderWithdrawalBeforeVoterPublication(t *testing.T) {
	for _, tt := range []struct {
		name  string
		allow bool
	}{
		{"original reader", true},
		{"same image", true},
		{"reader image differs", false},
		{"reader revision pending", false},
		{"reader version differs", false},
		{"unobserved reader", false},
		{"stale partition", false},
		{"unlocked voter", false},
		{"recreated voter set", false},
		{"unknown voter revision", false},
		{"new voter image", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newReaderWithdrawalFixture(t)
			v, r := f.voters, f.readers
			v.Status.UpdateRevision = v.Status.CurrentRevision
			v.Status.UpdatedReplicas = 1
			f.pod.Spec.Containers[0].Image = v.Annotations[constants.AnnotationResolvedMainImage]
			r.Status.UpdateRevision = r.Status.CurrentRevision
			r.Status.CurrentReplicas, r.Status.ReadyReplicas, r.Status.UpdatedReplicas = 1, 1, 1
			reader := f.pod.DeepCopy()
			reader.Name, reader.UID = r.Name+"-0", "original-reader"
			reader.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(r, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
			switch tt.name {
			case "same image":
				f.spec.Image = v.Annotations[constants.AnnotationResolvedMainImage]
			case "reader image differs":
				r.Annotations[constants.AnnotationResolvedMainImage] = f.spec.Image
				r.Spec.Template.Spec.Containers[0].Image = f.spec.Image
				reader.Spec.Containers[0].Image = f.spec.Image
			case "reader revision pending":
				r.Status.UpdateRevision = rolloutNewRevision
			case "reader version differs":
				reader.Labels[portopenbao.LabelVersion] = conflictingReaderVersion
			case "unobserved reader":
				r.Generation++
			case "stale partition":
				v.Generation++
			case "unlocked voter":
				*v.Spec.UpdateStrategy.RollingUpdate.Partition = 0
			case "recreated voter set":
				v.Annotations[constants.AnnotationVoterPrefixHold] = "previous-uid"
			case "unknown voter revision":
				v.Status.UpdateRevision = ""
			case "new voter image":
				f.pod.Spec.Containers[0].Image = f.spec.Image
			}
			after, err := f.run(t, interceptor.Funcs{}, reader)
			if tt.allow {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			require.Equal(t, r.ResourceVersion, after.ResourceVersion)
			require.Equal(t, r.Spec, after.Spec)
		})
	}
}

func TestReaderWithdrawalChecksPublishedMounts(t *testing.T) {
	f := newReaderWithdrawalFixture(t)
	f.cluster.Spec.AuditFileStorage = &api.AuditFileStorageConfig{Mode: api.AuditFileStorageModeManagedPVC, Size: "5Gi"}
	after, err := f.run(t, interceptor.Funcs{})
	require.ErrorContains(t, err, "waiting for readers to recover")
	require.Equal(t, f.spec.Image, portworkload.OpenBaoContainerImage(&after.Spec.Template.Spec))
	require.Equal(t, f.readers.Spec.Template.Spec.Volumes, after.Spec.Template.Spec.Volumes)
}

func TestReaderWithdrawalWithMissingPool(t *testing.T) {
	for _, scenario := range []string{"new pool", "remaining Pod", "remaining PVC", "remaining peer", "stale status", "unknown membership", "different voter", "non-voter"} {
		t.Run(scenario, func(t *testing.T) {
			f := newReaderWithdrawalFixture(t)
			f.spec.Replicas = 1
			f.cluster.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 1}
			server := portopenbao.RaftServer{NodeID: f.pod.Name, Voter: true, Leader: true}
			config := &portopenbao.RaftConfigurationResponse{Config: portopenbao.RaftConfiguration{Servers: []portopenbao.RaftServer{server}}}
			prior := metav1.ObjectMeta{Namespace: f.cluster.Namespace, Name: f.readers.Name + "-0"}
			var objects []client.Object
			switch scenario {
			case "remaining Pod":
				objects = append(objects, &corev1.Pod{ObjectMeta: prior})
			case "remaining PVC":
				prior.Name = dataVolumeName + "-" + prior.Name
				objects = append(objects, &corev1.PersistentVolumeClaim{ObjectMeta: prior})
			case "remaining peer":
				config.Config.Servers = append(config.Config.Servers, portopenbao.RaftServer{NodeID: prior.Name})
			case "stale status":
				f.cluster.Status.ReadReplicas = &api.ReadReplicaStatus{ReadyReplicas: 1}
			case "unknown membership":
				config = nil
			case "different voter":
				config.Config.Servers[0].NodeID = "other-0"
			case "non-voter":
				config.Config.Servers[0].Voter = false
			}
			c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(f.cluster, f.voters, f.pod).WithObjects(objects...).Build()
			m := NewManager(c, testScheme, "").WithReader(c).WithRaftMembershipReader(&rolloutMembership{configuration: config})
			err := m.GuardReaderWithdrawal(t.Context(), logr.Discard(), f.cluster, f.voters, nil, f.spec)
			if scenario == "new pool" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestReaderWithdrawalRequiresRetainedVolumes(t *testing.T) {
	for _, v := range []corev1.Volume{
		{Name: "config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "retained-config"}}}},
		{Name: "credentials", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "retained-credentials"}}},
		{Name: "audit", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "retained-audit"}}},
	} {
		t.Run(v.Name, func(t *testing.T) {
			f := newReaderWithdrawalFixture(t)
			f.readers.Spec.Template.Spec.Volumes = []corev1.Volume{v}
			after, err := f.run(t, interceptor.Funcs{})
			require.ErrorContains(t, err, "retained-"+v.Name)
			require.Equal(t, f.readers.ResourceVersion, after.ResourceVersion)
			require.Equal(t, f.readers.Spec, after.Spec)
		})
	}
}

func TestReaderWithdrawalWithRetainedDigestAndLiveReaders(t *testing.T) {
	for _, tt := range []struct {
		name    string
		restore bool
	}{
		{"ready reader", true},
		{"failed pull", true},
		{"settled voters", true},
		{"different source", false},
		{"unconfirmed source", false},
		{"different version", false},
		{"wrong owner", false},
		{"newer reader template", false},
		{"ready without registration", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newReaderWithdrawalFixture(t)
			v, r := f.voters, f.readers
			source := "example.org/bao@sha256:" + strings.Repeat("a", 64)
			f.spec.Image = source
			v.Spec.Template.Spec.Containers[0].Image = source
			v.Annotations[constants.AnnotationVoterDigestSource] = source
			v.Annotations[constants.AnnotationResolvedMainImage] = source
			v.Annotations[constants.AnnotationVoterTemplateVersion] = f.cluster.Spec.Version
			delete(v.Annotations, constants.AnnotationVoterPrefixHold)
			f.pod.Spec.Containers[0].Image = source
			reader := f.pod.DeepCopy()
			reader.Name, reader.UID = r.Name+"-0", "retained-reader"
			reader.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(r, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
			reader.Spec.Containers[0].Image = r.Annotations[constants.AnnotationResolvedMainImage]
			switch tt.name {
			case "failed pull":
				delete(reader.Labels, portopenbao.LabelVersion)
				reader.Status = corev1.PodStatus{Phase: corev1.PodPending}
			case "settled voters":
				v.Status.UpdateRevision = v.Status.CurrentRevision
				v.Status.UpdatedReplicas = 1
				*v.Spec.UpdateStrategy.RollingUpdate.Partition = 0
			case "different source":
				v.Annotations[constants.AnnotationVoterDigestSource] = f.cluster.Spec.Image
			case "unconfirmed source":
				delete(v.Annotations, constants.AnnotationVoterDigestSource)
			case "different version":
				reader.Labels[portopenbao.LabelVersion] = conflictingReaderVersion
			case "wrong owner":
				reader.OwnerReferences[0].UID = "other-reader-set"
			case "newer reader template":
				r.Annotations[constants.AnnotationClusterGeneration] = "5"
			case "ready without registration":
				delete(reader.Labels, portopenbao.LabelVersion)
			}
			after, err := f.run(t, interceptor.Funcs{}, reader)
			require.Error(t, err)
			if !tt.restore {
				require.Equal(t, r.ResourceVersion, after.ResourceVersion)
				return
			}
			require.ErrorContains(t, err, "waiting for readers to recover")
			require.Equal(t, source, after.Annotations[constants.AnnotationResolvedMainImage])
			require.Equal(t, source, portworkload.OpenBaoContainerImage(&after.Spec.Template.Spec))
			require.Equal(t, r.Spec.Replicas, after.Spec.Replicas)
		})
	}
}

func TestReaderWithdrawalRechecksReaderBeforePatch(t *testing.T) {
	f := newReaderWithdrawalFixture(t)
	reader := f.pod.DeepCopy()
	reader.Name, reader.UID = f.readers.Name+"-0", "pending-reader"
	reader.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(f.readers, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
	reader.Spec.Containers[0].Image = f.readers.Annotations[constants.AnnotationResolvedMainImage]
	reader.Status = corev1.PodStatus{Phase: corev1.PodPending}
	delete(reader.Labels, portopenbao.LabelVersion)
	observed, registered := false, false
	hooks := interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if key == client.ObjectKeyFromObject(reader) {
				observed = true
			}
			if _, ok := obj.(*api.OpenBaoCluster); ok && observed && !registered {
				reader.Labels[portopenbao.LabelVersion] = conflictingReaderVersion
				require.NoError(t, c.Update(ctx, reader))
				registered = true
			}
			return nil
		},
	}
	after, err := f.run(t, hooks, reader)
	require.True(t, registered)
	require.Error(t, err)
	require.Equal(t, f.readers.ResourceVersion, after.ResourceVersion)
}
