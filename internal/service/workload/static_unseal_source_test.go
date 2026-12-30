package workload

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

const (
	staticReferencedKey = "referenced-key"
	staticEarlierUID    = "earlier-cluster"
	staticOtherKind     = "Other"
	staticVoter         = "voter"
	staticReader        = "reader"
	staticGreen         = "green"
	staticBlue          = "blue"
)

// staticKeyFixture is an initialized cluster whose spec references a key. No
// Secret in it holds usable key material.
type staticKeyFixture struct {
	cluster   *openbaov1alpha1.OpenBaoCluster
	generated string
}

func newStaticKeyFixture(referenced bool) staticKeyFixture {
	cluster := workloadOwnershipCluster()
	cluster.Status.Initialized = true
	cluster.Status.CurrentVersion = cluster.Spec.Version
	cluster.Spec.TLS.Enabled = false
	cluster.Spec.Unseal = &openbaov1alpha1.UnsealConfig{Type: "static"}
	if referenced {
		cluster.Spec.Unseal.CredentialsSecretRef = &corev1.LocalObjectReference{Name: staticReferencedKey}
	}
	return staticKeyFixture{cluster: cluster, generated: resourceidentity.UnsealSecretName(cluster)}
}

func (f staticKeyFixture) blueGreen() {
	f.cluster.Spec.Upgrade = &openbaov1alpha1.UpgradeConfig{Strategy: openbaov1alpha1.UpdateStrategyBlueGreen}
	f.cluster.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{
		Phase: openbaov1alpha1.PhaseDeployingGreen, BlueRevision: "blue", GreenRevision: "green",
	}
}

func (f staticKeyFixture) owned(name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Name: name, Namespace: f.cluster.Namespace,
		OwnerReferences: []metav1.OwnerReference{*workloadOwnershipRef(f.cluster)},
		Annotations:     map[string]string{constants.AnnotationOpenBaoOwnerUID: string(f.cluster.UID)},
	}
}

func (f staticKeyFixture) secret(change func(*corev1.Secret)) *corev1.Secret {
	secret := &corev1.Secret{ObjectMeta: f.owned(f.generated)}
	if change != nil {
		change(secret)
	}
	return secret
}

func (f staticKeyFixture) pool(name, key string) *appsv1.StatefulSet {
	set := workloadOwnershipStatefulSet(name, f.cluster.Namespace, workloadOwnershipRef(f.cluster), 3)
	set.Annotations = f.owned(name).Annotations
	set.Labels = resourceidentity.Labels(f.cluster)
	set.Spec.Template.Spec.Volumes = []corev1.Volume{{Name: unsealVolumeName, VolumeSource: corev1.VolumeSource{
		Secret: &corev1.SecretVolumeSource{SecretName: key},
	}}}
	return set
}

func (f staticKeyFixture) publish(t *testing.T, mgr *Manager, pool string) error {
	t.Helper()
	switch pool {
	case staticGreen:
		return mgr.EnsureStatefulSetWithRevision(t.Context(), logr.Discard(), f.cluster, "fixture", "", "", "green", true)
	case staticReader:
		return mgr.EnsureStatefulSet(t.Context(), logr.Discard(), f.cluster, "fixture",
			StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolReadReplica, Replicas: 1})
	default:
		return mgr.EnsureStatefulSet(t.Context(), logr.Discard(), f.cluster, "fixture", StatefulSetSpec{Replicas: 3})
	}
}

func mountedStaticKey(t *testing.T, mgr *Manager, namespace, name string) string {
	t.Helper()
	set := &appsv1.StatefulSet{}
	err := mgr.client.Get(t.Context(), client.ObjectKey{Namespace: namespace, Name: name}, set)
	if apierrors.IsNotFound(err) {
		return ""
	}
	require.NoError(t, err)
	volume, ok := statefulSetVolume(set, unsealVolumeName)
	require.True(t, ok)
	return volume.Secret.SecretName
}

// Each pool must mount the key an existing pool already uses. If the ownership
// records are incomplete or conflict, it waits until they are restored.
func TestStaticUnsealPublicationKeepsOriginalKey(t *testing.T) {
	missing := func(*corev1.Secret) {}
	records := []staticKeyRecord{
		{name: "both records"},
		{name: "controller only", partial: true, change: func(s *corev1.Secret) { s.Annotations = nil }},
		{name: "annotation only", partial: true, change: func(s *corev1.Secret) { s.OwnerReferences = nil }},
		{name: "foreign controller", partial: true, change: func(s *corev1.Secret) { s.OwnerReferences[0].UID = staticEarlierUID }},
		{name: "foreign annotation", partial: true, change: func(s *corev1.Secret) {
			s.Annotations[constants.AnnotationOpenBaoOwnerUID] = staticEarlierUID
		}},
		{name: "wrong controller type", partial: true, change: func(s *corev1.Secret) { s.OwnerReferences[0].Kind = staticOtherKind }},
		{name: "foreign records", absent: true, change: func(s *corev1.Secret) {
			s.OwnerReferences[0].UID = staticEarlierUID
			s.Annotations[constants.AnnotationOpenBaoOwnerUID] = staticEarlierUID
		}},
		{name: "no records", absent: true, change: func(s *corev1.Secret) { s.OwnerReferences, s.Annotations = nil, nil }},
		{name: "missing", absent: true, change: missing},
	}
	for _, pool := range []string{staticVoter, staticReader, staticGreen} {
		for _, original := range []string{"generated", staticReferencedKey} {
			for _, record := range records {
				t.Run(pool+"/"+original+"/"+record.name, func(t *testing.T) {
					checkStaticKeyPublication(t, pool, original, record)
				})
			}
		}
	}
}

type staticKeyRecord struct {
	name    string
	change  func(*corev1.Secret)
	partial bool
	absent  bool
}

func checkStaticKeyPublication(t *testing.T, pool, original string, record staticKeyRecord) {
	t.Helper()
	f := newStaticKeyFixture(true)
	key := original
	if original == "generated" {
		key = f.generated
	}
	reader := resourceidentity.ReadReplicaStatefulSetName(f.cluster)
	source, target := f.cluster.Name, reader
	switch pool {
	case staticVoter: // Only the reader still records the key.
		source, target = reader, f.cluster.Name
	case staticGreen:
		f.blueGreen()
		source, target = f.cluster.Name+"-blue", f.cluster.Name+"-green"
	}
	objects := []client.Object{f.pool(source, key)}
	if record.name != "missing" {
		objects = append(objects, f.secret(record.change))
	}
	mgr := workloadOwnershipManager(f.cluster, objects...)

	if pool == staticVoter {
		seedVotersWithContent(t, mgr.client, f.cluster, f.cluster.Name, 3, key, "fixture")
	}
	// The generated key wins with both records, the reference with none.
	selected := !record.partial && (record.absent == (key == staticReferencedKey))
	err := f.publish(t, mgr, pool)
	if selected {
		require.NoError(t, err)
		require.Equal(t, key, mountedStaticKey(t, mgr, f.cluster.Namespace, target))
		return
	}
	require.ErrorIs(t, err, portopenbao.ErrStaticUnsealSourceUnverified)
	require.Empty(t, mountedStaticKey(t, mgr, f.cluster.Namespace, target))
	require.Equal(t, key, mountedStaticKey(t, mgr, f.cluster.Namespace, source))

	require.NoError(t, client.IgnoreNotFound(mgr.client.Delete(t.Context(), f.secret(nil))))
	if key == f.generated {
		require.NoError(t, mgr.client.Create(t.Context(), f.secret(nil)))
	}
	require.NoError(t, f.publish(t, mgr, pool))
	require.Equal(t, key, mountedStaticKey(t, mgr, f.cluster.Namespace, target))
}

func TestStaticUnsealGreenRequiresGeneratedKeyOwnership(t *testing.T) {
	for _, tt := range []struct {
		name   string
		exists bool
		change func(*corev1.Secret)
		want   error
	}{
		{name: "owned", exists: true},
		{name: "missing", want: ErrStatefulSetPrerequisitesMissing},
		{name: "controller only", exists: true, want: portopenbao.ErrStaticUnsealSourceUnverified,
			change: func(s *corev1.Secret) { s.Annotations = nil }},
		{name: "no records", exists: true, want: portopenbao.ErrStaticUnsealSourceUnverified,
			change: func(s *corev1.Secret) { s.OwnerReferences, s.Annotations = nil, nil }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newStaticKeyFixture(false)
			f.blueGreen()
			objects := []client.Object{f.pool(f.cluster.Name+"-blue", f.generated)}
			if tt.exists {
				objects = append(objects, f.secret(tt.change))
			}
			mgr := workloadOwnershipManager(f.cluster, objects...)
			err := f.publish(t, mgr, staticGreen)
			if tt.want == nil {
				require.NoError(t, err)
				require.Equal(t, f.generated, mountedStaticKey(t, mgr, f.cluster.Namespace, f.cluster.Name+"-green"))
				return
			}
			require.ErrorIs(t, err, tt.want)
			if errors.Is(err, portopenbao.ErrStaticUnsealSourceUnverified) {
				require.ErrorContains(t, err, "publish Green StatefulSet with")
			}
			require.Empty(t, mountedStaticKey(t, mgr, f.cluster.Namespace, f.cluster.Name+"-green"))
		})
	}
}

func TestStaticUnsealVoterRecoveryChecksSurvivingPools(t *testing.T) {
	for _, tt := range []struct {
		name      string
		survivor  string
		key       string
		foreign   bool
		wantError bool
	}{
		{name: "reader with generated key", survivor: staticReader, wantError: true},
		{name: "reader with referenced key", survivor: staticReader, key: staticReferencedKey},
		{name: "reader of an earlier cluster", survivor: staticReader, foreign: true},
		{name: "Green with generated key", survivor: staticGreen, wantError: true},
		{name: "Green with referenced key", survivor: staticGreen, key: staticReferencedKey},
		{name: "no survivor"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newStaticKeyFixture(true)
			f.blueGreen()
			var objects []client.Object
			if tt.survivor != "" {
				key, name := tt.key, resourceidentity.ReadReplicaStatefulSetName(f.cluster)
				if key == "" {
					key = f.generated
				}
				if tt.survivor == staticGreen {
					name = f.cluster.Name + "-green"
				}
				set := f.pool(name, key)
				if tt.foreign {
					set.OwnerReferences[0].UID = staticEarlierUID
					set.Annotations[constants.AnnotationOpenBaoOwnerUID] = staticEarlierUID
				}
				objects = append(objects, set)
			}
			mgr := workloadOwnershipManager(f.cluster, objects...)
			seedVoterClaims(t, mgr.client, f.cluster, f.cluster.Name+"-blue", 3)
			err := mgr.EnsureStatefulSet(t.Context(), logr.Discard(), f.cluster, "fixture", StatefulSetSpec{Replicas: 3, Revision: "blue"})
			mounted := mountedStaticKey(t, mgr, f.cluster.Namespace, f.cluster.Name+"-blue")
			if tt.wantError {
				require.ErrorIs(t, err, portopenbao.ErrStaticUnsealSourceUnverified)
				require.Empty(t, mounted)
				return
			}
			// The mount agrees, but the promotion has not settled yet.
			require.ErrorIs(t, err, ErrStatefulSetPrerequisitesMissing)
			require.Empty(t, mounted)
			f.cluster.Status.BlueGreen.Phase = openbaov1alpha1.PhaseIdle
			require.NoError(t, mgr.EnsureStatefulSet(t.Context(), logr.Discard(), f.cluster, "fixture", StatefulSetSpec{Replicas: 3, Revision: "blue"}))
			require.Equal(t, staticReferencedKey, mountedStaticKey(t, mgr, f.cluster.Namespace, f.cluster.Name+"-blue"))
		})
	}
}

// Conflicting ownership holds the voter even on the selected Secret. Records that
// a namespace user could write do not.
func TestStaticUnsealVoterRecoveryChecksSurvivorOwnership(t *testing.T) {
	const (
		managed     = "managed"
		conflicting = "conflicting"
		unrelated   = "unrelated"
	)
	for _, tt := range []struct {
		name   string
		change func(*appsv1.StatefulSet)
		want   string
	}{
		{name: "both records", want: managed, change: func(*appsv1.StatefulSet) {}},
		{name: "legacy controller and labels", want: managed, change: func(s *appsv1.StatefulSet) { s.Annotations = nil }},
		{name: "stale controller", want: conflicting, change: func(s *appsv1.StatefulSet) { s.OwnerReferences[0].UID = staticEarlierUID }},
		{name: "stale annotation", want: conflicting, change: func(s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationOpenBaoOwnerUID] = staticEarlierUID
		}},
		{name: "annotation only", want: conflicting, change: func(s *appsv1.StatefulSet) { s.OwnerReferences, s.Labels = nil, nil }},
		{name: "wrong controller type", want: conflicting, change: func(s *appsv1.StatefulSet) {
			s.OwnerReferences[0].Kind = staticOtherKind
			s.Annotations = nil
		}},
		{name: "legacy without managed-by label", want: unrelated, change: func(s *appsv1.StatefulSet) {
			s.Annotations = nil
			delete(s.Labels, constants.LabelAppManagedBy)
		}},
		{name: "legacy without cluster label", want: unrelated, change: func(s *appsv1.StatefulSet) {
			s.Annotations = nil
			delete(s.Labels, constants.LabelOpenBaoCluster)
		}},
		{name: "controller only", want: unrelated, change: func(s *appsv1.StatefulSet) { s.Annotations, s.Labels = nil, nil }},
		{name: "labels only", want: unrelated, change: func(s *appsv1.StatefulSet) { s.OwnerReferences, s.Annotations = nil, nil }},
		{name: "earlier cluster", want: unrelated, change: func(s *appsv1.StatefulSet) {
			s.OwnerReferences[0].UID = staticEarlierUID
			s.Annotations[constants.AnnotationOpenBaoOwnerUID] = staticEarlierUID
		}},
	} {
		for _, survivor := range []string{staticReader, staticGreen, staticBlue} {
			for _, matching := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/%s/matching=%t", survivor, tt.name, matching), func(t *testing.T) {
					f := newStaticKeyFixture(true)
					f.blueGreen()
					voter, name := staticBlue, f.cluster.Name+"-"+survivor
					switch survivor {
					case staticReader:
						name = resourceidentity.ReadReplicaStatefulSetName(f.cluster)
					case staticBlue: // Green serves during Cleanup, so Blue is the survivor.
						f.cluster.Status.BlueGreen.Phase = openbaov1alpha1.PhaseCleanup
						voter = staticGreen
					}
					mounted := f.generated
					if matching {
						mounted = staticReferencedKey
					}
					set := f.pool(name, mounted)
					tt.change(set)
					mgr := workloadOwnershipManager(f.cluster, set)
					key := client.ObjectKeyFromObject(set)
					before := &appsv1.StatefulSet{}
					require.NoError(t, mgr.client.Get(t.Context(), key, before))

					seedVoterClaims(t, mgr.client, f.cluster, f.cluster.Name+"-"+voter, 3)
					err := mgr.EnsureStatefulSet(t.Context(), logr.Discard(), f.cluster, "fixture", StatefulSetSpec{Replicas: 3, Revision: voter})
					published := mountedStaticKey(t, mgr, f.cluster.Namespace, f.cluster.Name+"-"+voter)
					if tt.want == unrelated || tt.want == managed && matching {
						// Source selection succeeded. Deployment and cleanup still own the voters.
						require.ErrorIs(t, err, ErrStatefulSetPrerequisitesMissing)
						require.Empty(t, published)
						f.cluster.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{BlueRevision: voter, Phase: openbaov1alpha1.PhaseIdle}
						require.NoError(t, mgr.EnsureStatefulSet(t.Context(), logr.Discard(), f.cluster, "fixture", StatefulSetSpec{Replicas: 3, Revision: voter}))
						require.Equal(t, staticReferencedKey, mountedStaticKey(t, mgr, f.cluster.Namespace, f.cluster.Name+"-"+voter))
					} else {
						require.ErrorIs(t, err, portopenbao.ErrStaticUnsealSourceUnverified)
						require.ErrorContains(t, err, name)
						require.Empty(t, published)
					}
					after := &appsv1.StatefulSet{}
					require.NoError(t, mgr.client.Get(t.Context(), key, after))
					require.Equal(t, before, after)
				})
			}
		}
	}
}

// A pool published with the wrong key keeps its mount until an administrator
// recreates it. A correct voter must not wait for a wrong reader.
func TestStaticUnsealExistingMismatchWaitsForRecreation(t *testing.T) {
	for _, wrong := range []string{staticVoter, staticReader} {
		t.Run(wrong, func(t *testing.T) {
			f := newStaticKeyFixture(true)
			reader := resourceidentity.ReadReplicaStatefulSetName(f.cluster)
			keys := map[string]string{f.cluster.Name: f.generated, reader: f.generated}
			target := f.cluster.Name
			if wrong == staticReader {
				target = reader
			}
			keys[target] = staticReferencedKey
			mgr := workloadOwnershipManager(f.cluster, f.secret(nil), f.pool(f.cluster.Name, keys[f.cluster.Name]), f.pool(reader, keys[reader]))

			before := &appsv1.StatefulSet{}
			key := client.ObjectKey{Namespace: f.cluster.Namespace, Name: target}
			require.NoError(t, mgr.client.Get(t.Context(), key, before))
			err := f.publish(t, mgr, wrong)
			require.ErrorIs(t, err, portopenbao.ErrStaticUnsealSourceUnverified)
			require.ErrorContains(t, err, target)
			after := &appsv1.StatefulSet{}
			require.NoError(t, mgr.client.Get(t.Context(), key, after))
			require.Equal(t, before, after)
			if wrong == staticReader {
				require.NoError(t, mgr.checkStaticUnsealMounts(t.Context(), f.cluster,
					f.pool(f.cluster.Name, f.generated), f.cluster.Name, f.generated))
			}

			require.NoError(t, mgr.client.Delete(t.Context(), after))
			if wrong == staticVoter {
				seedVotersWithContent(t, mgr.client, f.cluster, target, 3, f.generated, "fixture")
			}
			require.NoError(t, f.publish(t, mgr, wrong))
			require.Equal(t, f.generated, mountedStaticKey(t, mgr, f.cluster.Namespace, target))
		})
	}
}

func TestStaticUnsealReaderFollowsPromotedGreen(t *testing.T) {
	f := newStaticKeyFixture(true)
	f.blueGreen()
	f.cluster.Status.BlueGreen.Phase = openbaov1alpha1.PhaseCleanup
	mgr := workloadOwnershipManager(f.cluster, f.pool(f.cluster.Name+"-green", staticReferencedKey))
	require.NoError(t, f.publish(t, mgr, staticReader))

	mgr = workloadOwnershipManager(f.cluster, f.pool(f.cluster.Name+"-blue", staticReferencedKey))
	require.ErrorIs(t, f.publish(t, mgr, staticReader), portopenbao.ErrStaticUnsealSourceUnverified)
}

func TestRetainedClaimPreventsNewBootstrap(t *testing.T) {
	for _, suffix := range []string{"-0", "-2", "-read-0"} {
		t.Run(suffix, func(t *testing.T) {
			f := newStaticKeyFixture(true)
			f.cluster.Status = openbaov1alpha1.OpenBaoClusterStatus{}
			claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
				Namespace: f.cluster.Namespace, Name: "data-" + f.cluster.Name + suffix,
			}}
			mgr := workloadOwnershipManager(f.cluster, claim)
			err := f.publish(t, mgr, staticVoter)
			require.ErrorContains(t, err, "retained")
			require.Empty(t, mountedStaticKey(t, mgr, f.cluster.Namespace, f.cluster.Name))
		})
	}
}

func TestStaticUnsealNewClusterPublishesFirstVoter(t *testing.T) {
	for _, referenced := range []bool{false, true} {
		f := newStaticKeyFixture(referenced)
		f.cluster.Status = openbaov1alpha1.OpenBaoClusterStatus{}
		want, objects := staticReferencedKey, []client.Object(nil)
		if !referenced {
			want, objects = f.generated, []client.Object{f.secret(nil)}
		}
		mgr := workloadOwnershipManager(f.cluster, objects...)
		require.NoError(t, f.publish(t, mgr, staticVoter))
		require.Equal(t, want, mountedStaticKey(t, mgr, f.cluster.Namespace, f.cluster.Name))
	}
}

func TestStaticUnsealSourceReportsReadFailure(t *testing.T) {
	f := newStaticKeyFixture(true)
	mgr := workloadOwnershipManager(f.cluster)
	for _, denied := range []string{f.generated, resourceidentity.ReadReplicaStatefulSetName(f.cluster)} {
		t.Run(denied, func(t *testing.T) {
			mgr.reader = interceptor.NewClient(mgr.client.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if key.Name == denied {
						return apierrors.NewForbidden(corev1.Resource("test"), key.Name, nil)
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			err := f.publish(t, mgr, staticVoter)
			require.True(t, apierrors.IsForbidden(err))
			require.NotErrorIs(t, err, portopenbao.ErrStaticUnsealSourceUnverified)
			require.Empty(t, mountedStaticKey(t, mgr, f.cluster.Namespace, f.cluster.Name))
		})
	}
}
