package openbaocluster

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
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/configuration"
	"github.com/kubebao/openbao-operator/internal/service/workload"
)

const (
	heldReferencedKey = "referenced-key"
	heldOtherOwnerUID = "unrelated-owner-uid"
	heldVoters        = "example"
	heldReaders       = "example-read"
)

// heldRaft keeps the peers. Like the adapter, it calls the operator's check
// only for a peer that is still present.
type heldRaft struct {
	peers         map[string]bool
	before, after func()
}

func (r *heldRaft) RemoveVoterForScaleDown(
	ctx context.Context, _ logr.Logger, _ *openbaov1alpha1.OpenBaoCluster, name string, current, _ int32, check func(context.Context) error,
) (bool, error) {
	victim := fmt.Sprintf("%s-%d", name, current-1)
	if !r.peers[victim] {
		return false, nil
	}
	if r.before != nil {
		r.before()
	}
	if err := check(ctx); err != nil {
		return false, fmt.Errorf("cannot prepare removal of %s: %w", victim, err)
	}
	delete(r.peers, victim)
	if r.after != nil {
		r.after()
	}
	return true, nil
}

func (r *heldRaft) RemoveReadReplicaForScaleDown(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, name string, current, desired int32, check func(context.Context) error,
) error {
	_, err := r.RemoveVoterForScaleDown(ctx, logger, cluster, name, current, desired, check)
	return err
}

// heldObjects are the stored objects that a test can change before it starts.
type heldObjects struct {
	cluster       *openbaov1alpha1.OpenBaoCluster
	voters, reads *appsv1.StatefulSet
	key           *corev1.Secret
	withoutKey    bool
}

func (o *heldObjects) useReference() {
	o.cluster.Spec.Unseal.CredentialsSecretRef = &corev1.LocalObjectReference{Name: heldReferencedKey}
}

func mountReferencedKey(set *appsv1.StatefulSet) {
	for i := range set.Spec.Template.Spec.Volumes {
		if v := &set.Spec.Template.Spec.Volumes[i]; v.Name == constants.VolumeUnseal {
			v.Secret.SecretName = heldReferencedKey
		}
	}
}

type heldFixture struct {
	t       *testing.T
	c       client.Client
	r       *infraReconciler
	raft    *heldRaft
	patched func(types.PatchType) error
}

// newHeldFixture lets the operator publish both pools with its generated key,
// so that their configuration is current, and then reports them as settled.
func newHeldFixture(t *testing.T, change func(*heldObjects)) *heldFixture {
	t.Helper()
	t.Setenv(constants.EnvOperatorVersion, "1.2.3")
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: heldVoters, Namespace: "default", UID: "cluster-uid", Generation: 1},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Profile: openbaov1alpha1.ProfileDevelopment, Version: "2.6.4", Image: "openbao/openbao:2.6.4", Replicas: 3,
			ReadReplicas:  &openbaov1alpha1.ReadReplicaConfig{Replicas: 2},
			Storage:       openbaov1alpha1.StorageConfig{Size: "10Gi"},
			InitContainer: &openbaov1alpha1.InitContainerConfig{Image: "openbao-init:test"},
			Network:       &openbaov1alpha1.NetworkConfig{APIServerCIDR: "10.43.0.1/32", APIServerEndpointIPs: []string{"192.0.2.10"}},
			Unseal:        &openbaov1alpha1.UnsealConfig{Type: "static"},
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{Initialized: true, CurrentVersion: "2.6.4"},
	}
	owner := *metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))
	key := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: resourceidentity.UnsealSecretName(cluster), Namespace: cluster.Namespace, Labels: resourceidentity.Labels(cluster),
		Annotations: map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)}, OwnerReferences: []metav1.OwnerReference{owner},
	}}
	tls := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: resourceidentity.TLSServerSecretName(cluster), Namespace: cluster.Namespace}}
	reference := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: heldReferencedKey, Namespace: cluster.Namespace}}

	f := &heldFixture{t: t, raft: &heldRaft{peers: map[string]bool{}}}
	connect := func(objects ...client.Object) {
		c := fake.NewClientBuilder().WithScheme(scheme).WithReturnManagedFields().WithObjects(objects...).
			WithStatusSubresource(&appsv1.StatefulSet{}, &openbaov1alpha1.OpenBaoCluster{}).
			WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if obj.GetObjectKind().GroupVersionKind().Kind == "StatefulSet" {
						obj.SetUID(types.UID(obj.GetName() + "-uid"))
						obj.SetGeneration(1)
					}
					return c.Create(ctx, obj, opts...)
				},
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, set := obj.(*appsv1.StatefulSet); set && f.patched != nil {
						if err := f.patched(patch.Type()); err != nil {
							return err
						}
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			}).Build()
		f.c = c
		f.r = NewInfraReconciler(InfraDependencies{
			Kubernetes: InfraKubernetesRuntime{Client: c, APIReader: c, Scheme: scheme, OperatorNamespace: "openbao-operator-system"},
			ScaleDown:  InfraScaleDownRuntime{Runtime: f.raft, ReadReplicaRuntime: f.raft},
		})
	}
	base := make([]client.Object, 0, 4+cluster.Spec.Replicas)
	base = append(base, cluster, key, tls, reference)
	claims := make([]metav1.PartialObjectMetadata, 0, cluster.Spec.Replicas)
	for ordinal := range cluster.Spec.Replicas {
		claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Namespace: cluster.Namespace, Name: fmt.Sprintf("data-%s-%d", cluster.Name, ordinal), UID: types.UID(fmt.Sprintf("original-%d", ordinal)),
			Annotations: map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)},
		}}
		claims = append(claims, metav1.PartialObjectMetadata{ObjectMeta: claim.ObjectMeta})
		base = append(base, claim)
	}
	spec := workload.StatefulSetSpec{Replicas: cluster.Spec.Replicas}
	content, err := configuration.Render(cluster, configuration.RenderOptions{})
	require.NoError(t, err)
	cluster.Status.EnsureInstallation().Voters = &openbaov1alpha1.InstalledPool{StatefulSetUID: "old-set", Generation: 1, RequestGeneration: cluster.Generation, RecoveryID: spec.PoolRecoveryID(cluster, content, "", claims)}
	connect(base...)
	for range 3 {
		require.NoError(t, f.reconcile())
	}

	o := &heldObjects{cluster: f.cluster(), voters: f.set(heldVoters), reads: f.set(heldReaders), key: key}
	configs := &corev1.ConfigMapList{}
	require.NoError(t, f.c.List(t.Context(), configs))
	o.cluster.Spec.Maintenance = &openbaov1alpha1.MaintenanceConfig{Enabled: true}
	o.cluster.Generation++
	for _, set := range []*appsv1.StatefulSet{o.voters, o.reads} {
		require.NotEmpty(t, set.UID)
		settleHeldPool(set)
	}
	o.cluster.Status.Installation().Voters.StatefulSetUID = string(o.voters.UID)
	change(o)
	objects := []client.Object{o.cluster, o.voters, o.reads, tls, reference}
	if !o.withoutKey {
		objects = append(objects, key)
	}
	for i := range configs.Items {
		objects = append(objects, &configs.Items[i])
	}
	for _, set := range []*appsv1.StatefulSet{o.voters, o.reads} {
		for i := range *set.Spec.Replicas {
			name := fmt.Sprintf("%s-%d", set.Name, i)
			f.raft.peers[name] = true
			claim := set.Spec.VolumeClaimTemplates[0].DeepCopy()
			claim.Namespace, claim.Name = cluster.Namespace, "data-"+name
			claim.Status.Capacity = claim.Spec.Resources.Requests.DeepCopy()
			claim.Status.Phase = corev1.ClaimBound
			objects = append(objects, claim)
			objects = append(objects, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: set.Namespace, UID: types.UID(name + "-uid"), Labels: resourceidentity.Labels(cluster),
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
			}})
		}
	}
	for _, obj := range objects {
		obj.SetResourceVersion("")
	}
	connect(objects...)
	return f
}

func settleHeldPool(set *appsv1.StatefulSet) {
	n := *set.Spec.Replicas
	set.Status = appsv1.StatefulSetStatus{ObservedGeneration: set.Generation, Replicas: n, ReadyReplicas: n, CurrentReplicas: n,
		UpdatedReplicas: n, AvailableReplicas: n, CurrentRevision: "revision", UpdateRevision: "revision"}
}

func (f *heldFixture) reconcile() error {
	c := f.cluster()
	var next portworkload.UpgradeCandidate
	_, err := f.r.WithCandidate(&next).Reconcile(f.t.Context(), logr.Discard(), c)
	if err == nil && next.PublishVoters != nil {
		c.Status.OperationLock = &openbaov1alpha1.OperationLockStatus{Operation: openbaov1alpha1.ClusterOperationUpgrade, Holder: constants.UpgradeLockHolder}
		c.Status.SetRollingPreparation(&openbaov1alpha1.RollingPreparation{Attempt: "fixture", FromVersion: c.Status.CurrentVersion, TargetVersion: c.Spec.Version, PoolUID: string(next.Voters.UID), TargetHash: next.TransitionHash})
		require.NoError(f.t, f.c.Status().Update(f.t.Context(), c))
		_, err = next.PublishVoters(f.t.Context(), logr.Discard(), c, nil)
	}
	return err
}

func (f *heldFixture) get(name string, obj client.Object) {
	f.t.Helper()
	require.NoError(f.t, f.c.Get(f.t.Context(), client.ObjectKey{Namespace: "default", Name: name}, obj))
}

func (f *heldFixture) cluster() *openbaov1alpha1.OpenBaoCluster {
	cluster := &openbaov1alpha1.OpenBaoCluster{}
	f.get(heldVoters, cluster)
	return cluster
}

func (f *heldFixture) set(name string) *appsv1.StatefulSet {
	set := &appsv1.StatefulSet{}
	f.get(name, set)
	return set
}

func (f *heldFixture) updateCluster(change func(*openbaov1alpha1.OpenBaoCluster)) {
	f.t.Helper()
	cluster := f.cluster()
	change(cluster)
	cluster.Generation++
	require.NoError(f.t, f.c.Update(f.t.Context(), cluster))
}

func (f *heldFixture) requireHold(err error) {
	f.t.Helper()
	require.ErrorIs(f.t, err, portopenbao.ErrStaticUnsealSourceUnverified)
	reason, _ := operatorerrors.Reason(err)
	require.Equal(f.t, constants.ReasonPrerequisitesMissing, reason)
}

func shrinkVoters(o *heldObjects)  { o.cluster.Spec.Replicas = 2 }
func shrinkReaders(o *heldObjects) { o.cluster.Spec.ReadReplicas.Replicas = 1 }

// Publication stops while the static key is unverified. A scale down must stop
// before it removes a peer, and must write the count for a peer already removed.
func TestStaticUnsealHoldDoesNotStrandRemovedPeer(t *testing.T) {
	votersMountReference := func(o *heldObjects) { o.useReference(); mountReferencedKey(o.voters) }
	readersMountReference := func(o *heldObjects) { o.useReference(); mountReferencedKey(o.reads) }
	keyLostRecord := func(o *heldObjects) { o.key.Annotations = nil }
	newConfig := func(o *heldObjects) {
		o.cluster.Spec.Configuration = &openbaov1alpha1.OpenBaoConfiguration{LogLevel: "debug"}
	}
	twoVoters := func(o *heldObjects) {
		o.cluster.Spec.Replicas, *o.voters.Spec.Replicas = 1, 2
		settleHeldPool(o.voters)
	}
	for _, tt := range []struct {
		name   string
		pool   string
		change []func(*heldObjects)
		held   bool
	}{
		{name: "matching readers", pool: heldReaders, change: []func(*heldObjects){(*heldObjects).useReference, shrinkReaders}},
		{name: "matching voters", pool: heldVoters, change: []func(*heldObjects){(*heldObjects).useReference, shrinkVoters}},
		{name: "matching voters with mismatched readers", pool: heldVoters, change: []func(*heldObjects){readersMountReference, shrinkVoters}},

		{name: "mismatched readers", pool: heldReaders, held: true, change: []func(*heldObjects){readersMountReference, shrinkReaders}},
		{name: "readers with mismatched voters", pool: heldReaders, held: true, change: []func(*heldObjects){votersMountReference, shrinkReaders}},
		{name: "readers with an incomplete key owner", pool: heldReaders, held: true, change: []func(*heldObjects){keyLostRecord, shrinkReaders}},
		{name: "readers without the generated key", pool: heldReaders, held: true,
			change: []func(*heldObjects){func(o *heldObjects) { o.withoutKey = true }, shrinkReaders}},
		{name: "mismatched voters", pool: heldVoters, held: true, change: []func(*heldObjects){votersMountReference, shrinkVoters}},
		{name: "mismatched voters with new configuration", pool: heldVoters, held: true,
			change: []func(*heldObjects){votersMountReference, newConfig, shrinkVoters}},
		{name: "two mismatched voters", pool: heldVoters, held: true, change: []func(*heldObjects){votersMountReference, twoVoters}},
		{name: "voters with an incomplete key owner", pool: heldVoters, held: true, change: []func(*heldObjects){keyLostRecord, shrinkVoters}},

		{name: "withdrawn mismatched readers", pool: heldReaders,
			change: []func(*heldObjects){readersMountReference, func(o *heldObjects) { o.cluster.Spec.ReadReplicas = nil }}},
		{name: "withdrawn readers with mismatched voters", pool: heldReaders, held: true,
			change: []func(*heldObjects){votersMountReference, func(o *heldObjects) { o.cluster.Spec.ReadReplicas = nil }}},
	} {
		for _, removed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/already removed %t", tt.name, removed), func(t *testing.T) {
				f := newHeldFixture(t, func(o *heldObjects) {
					for _, change := range tt.change {
						change(o)
					}
				})
				before := f.set(tt.pool)
				size := *before.Spec.Replicas
				victim := fmt.Sprintf("%s-%d", tt.pool, size-1)
				if removed {
					delete(f.raft.peers, victim)
				}
				err := f.reconcile()
				stored := f.set(tt.pool)
				require.Equal(t, before.Spec.Template.Spec.Volumes, stored.Spec.Template.Spec.Volumes)
				switch {
				case removed && size == 2 && tt.pool == heldVoters:
					// An absent peer cannot prove the original majority of two.
					require.Equal(t, size, *stored.Spec.Replicas)
				case tt.held && !removed:
					f.requireHold(err)
					require.True(t, f.raft.peers[victim], "the peer was removed during the hold")
					require.Equal(t, before.Spec, stored.Spec)
					require.Equal(t, "true", stored.Annotations[constants.AnnotationMaintenance])
				default:
					require.False(t, f.raft.peers[victim])
					require.Equal(t, size-1, *stored.Spec.Replicas, "Raft and the StatefulSet disagree")
				}
			})
		}
	}
}

func TestStaticUnsealHoldAllowsFullReaderWithdrawal(t *testing.T) {
	f := newHeldFixture(t, func(o *heldObjects) {
		o.useReference()
		mountReferencedKey(o.reads)
		o.cluster.Spec.ReadReplicas = nil
	})
	key := client.ObjectKey{Namespace: "default", Name: heldReaders}
	for range 4 {
		require.NoError(t, f.reconcile())
		set := &appsv1.StatefulSet{}
		if err := f.c.Get(t.Context(), key, set); apierrors.IsNotFound(err) {
			require.Equal(t, map[string]bool{"example-0": true, "example-1": true, "example-2": true}, f.raft.peers)
			return
		}
		settleHeldPool(set)
		require.NoError(t, f.c.Status().Update(t.Context(), set))
	}
	t.Fatal("the read pool was not deleted")
}

// The cluster, the pool, and the key can all change after planning.
func TestStaticUnsealRemovalUsesCurrentState(t *testing.T) {
	loseKeyRecord := func(f *heldFixture) {
		key := &corev1.Secret{}
		f.get("example-unseal-key", key)
		key.Annotations = nil
		require.NoError(f.t, f.c.Update(f.t.Context(), key))
	}
	for _, pool := range []string{heldVoters, heldReaders} {
		for _, tt := range []struct {
			name   string
			before func(*heldFixture)
			after  func(*heldFixture)
			held   bool
			shrunk bool
		}{
			{name: "key record lost before removal", before: loseKeyRecord, held: true},
			{name: "key record lost after removal", after: loseKeyRecord, shrunk: true},
			{name: "mount changed", before: func(f *heldFixture) {
				set := f.set(pool)
				mountReferencedKey(set)
				require.NoError(f.t, f.c.Update(f.t.Context(), set))
			}},
			{name: "paused", before: func(f *heldFixture) {
				f.updateCluster(func(c *openbaov1alpha1.OpenBaoCluster) { c.Spec.Paused = true })
			}},
			{name: "restore hold", before: func(f *heldFixture) {
				f.updateCluster(func(c *openbaov1alpha1.OpenBaoCluster) {
					c.Annotations = map[string]string{constants.AnnotationRestoreHold: "restore"}
				})
			}},
		} {
			t.Run(pool+"/"+tt.name, func(t *testing.T) {
				f := newHeldFixture(t, func(o *heldObjects) {
					if pool == heldVoters {
						shrinkVoters(o)
					} else {
						shrinkReaders(o)
					}
				})
				if tt.before != nil {
					f.raft.before = func() { tt.before(f) }
				}
				if tt.after != nil {
					f.raft.after = func() { tt.after(f) }
				}
				size := *f.set(pool).Spec.Replicas
				err := f.reconcile()
				if tt.held {
					f.requireHold(err)
				} else {
					require.NoError(t, err)
				}
				want := size
				if tt.shrunk {
					want--
				}
				require.Equal(t, want, *f.set(pool).Spec.Replicas)
				require.Equal(t, !tt.shrunk, f.raft.peers[fmt.Sprintf("%s-%d", pool, size-1)])
			})
		}
	}
}

func TestStaticUnsealHoldRetriesInterruptedCount(t *testing.T) {
	f := newHeldFixture(t, shrinkReaders)
	failed := errors.New("write failed")
	f.raft.after = func() {
		key := &corev1.Secret{}
		f.get("example-unseal-key", key)
		key.Annotations = nil
		require.NoError(t, f.c.Update(t.Context(), key))
		f.patched = func(types.PatchType) error { return failed }
	}
	require.ErrorIs(t, f.reconcile(), failed)
	require.False(t, f.raft.peers["example-read-1"])
	require.Equal(t, int32(2), *f.set(heldReaders).Spec.Replicas)

	f.patched = nil
	require.NoError(t, f.reconcile())
	require.Equal(t, int32(1), *f.set(heldReaders).Spec.Replicas)
	f.requireHold(f.reconcile())
}

// Publication recorded the owner UID of a pool from an earlier release and then
// granted maintenance. A hold must do the same, and only for this cluster.
func TestStaticUnsealHoldGrantsLegacyMaintenance(t *testing.T) {
	legacy := func(set *appsv1.StatefulSet) { delete(set.Annotations, constants.AnnotationOpenBaoOwnerUID) }
	for _, tt := range []struct {
		name     string
		change   func(*appsv1.StatefulSet)
		recorded func(*openbaov1alpha1.OpenBaoCluster)
		status   func(*openbaov1alpha1.OpenBaoClusterStatus)
		uid      string
		granted  bool
	}{
		{name: "both owner records", change: func(*appsv1.StatefulSet) {}, uid: "cluster-uid", granted: true},
		{name: "legacy", change: legacy, uid: "cluster-uid", granted: true},
		{name: "legacy without managed-by label", change: func(s *appsv1.StatefulSet) { legacy(s); delete(s.Labels, constants.LabelAppManagedBy) }},
		{name: "legacy without cluster label", change: func(s *appsv1.StatefulSet) { legacy(s); delete(s.Labels, constants.LabelOpenBaoCluster) }},
		{name: "legacy with another controller UID", change: func(s *appsv1.StatefulSet) { legacy(s); s.OwnerReferences[0].UID = heldOtherOwnerUID }},
		{name: "legacy with another controller kind", change: func(s *appsv1.StatefulSet) { legacy(s); s.OwnerReferences[0].Kind = "Other" }},
		{name: "conflicting owner UID", uid: heldOtherOwnerUID,
			change: func(s *appsv1.StatefulSet) { s.Annotations[constants.AnnotationOpenBaoOwnerUID] = heldOtherOwnerUID }},

		{name: "maintenance withdrawn during the pass", change: legacy, uid: "cluster-uid",
			recorded: func(c *openbaov1alpha1.OpenBaoCluster) { c.Spec.Maintenance.Enabled = false }},
		{name: "restore hold during the pass", change: legacy, uid: "cluster-uid",
			recorded: func(c *openbaov1alpha1.OpenBaoCluster) {
				c.Annotations = map[string]string{constants.AnnotationRestoreHold: "restore"}
			}},
		{name: "restore lock before the pass", change: legacy, status: func(s *openbaov1alpha1.OpenBaoClusterStatus) {
			s.OperationLock = &openbaov1alpha1.OperationLockStatus{Operation: openbaov1alpha1.ClusterOperationRestore, Holder: "restore"}
		}},
		{name: "break glass before the pass", change: legacy, status: func(s *openbaov1alpha1.OpenBaoClusterStatus) {
			s.BreakGlass = &openbaov1alpha1.BreakGlassStatus{Active: true}
		}},
	} {
		for _, pool := range []string{heldVoters, heldReaders} {
			t.Run(tt.name+"/"+pool, func(t *testing.T) {
				f := newHeldFixture(t, func(o *heldObjects) {
					o.useReference()
					mountReferencedKey(o.voters)
					set := o.voters
					if pool == heldReaders {
						set = o.reads
					}
					tt.change(set)
					if tt.status != nil {
						tt.status(&o.cluster.Status)
					}
				})
				if tt.recorded != nil {
					f.patched = func(kind types.PatchType) error {
						if kind == types.JSONPatchType { // The owner UID record.
							f.updateCluster(tt.recorded)
						}
						return nil
					}
				}
				before := f.set(pool)
				f.requireHold(f.reconcile())
				stored, pod := f.set(pool), &corev1.Pod{}
				f.get(pool+"-0", pod)
				require.Equal(t, before.Spec, stored.Spec)
				require.Equal(t, before.Labels, stored.Labels)
				require.Equal(t, before.OwnerReferences, stored.OwnerReferences)
				require.Equal(t, tt.uid, stored.Annotations[constants.AnnotationOpenBaoOwnerUID])
				for _, annotations := range []map[string]string{stored.Annotations, pod.Annotations} {
					_, granted := annotations[constants.AnnotationMaintenance]
					require.Equal(t, tt.granted, granted)
				}
				if !tt.granted {
					return
				}
				f.updateCluster(func(c *openbaov1alpha1.OpenBaoCluster) { c.Spec.Maintenance.Enabled = false })
				f.requireHold(f.reconcile())
				require.NotContains(t, f.set(pool).Annotations, constants.AnnotationMaintenance)
			})
		}
	}
}

// The hold comes before the publication that restores labels, so maintenance
// must reach a verified pool without them.
func TestStaticUnsealHoldMaintainsUnlabelledPool(t *testing.T) {
	loseLabel := func(f *heldFixture, name string, obj client.Object) {
		f.get(name, obj)
		delete(obj.GetLabels(), constants.LabelOpenBaoCluster)
		require.NoError(f.t, f.c.Update(f.t.Context(), obj))
	}
	for _, pool := range []string{heldVoters, heldReaders} {
		for _, tt := range []struct {
			name      string
			set, pod  bool
			afterward bool // The labels are lost after the grant.
			refused   bool
			change    func(*openbaov1alpha1.OpenBaoCluster)
		}{
			{name: "StatefulSet", set: true},
			{name: "Pod", pod: true},
			{name: "both", set: true, pod: true},
			{name: "both after the grant", set: true, pod: true, afterward: true},
			{name: "restore hold", set: true, pod: true, refused: true, change: func(c *openbaov1alpha1.OpenBaoCluster) {
				c.Annotations = map[string]string{constants.AnnotationRestoreHold: "restore"}
			}},
		} {
			t.Run(pool+"/"+tt.name, func(t *testing.T) {
				f := newHeldFixture(t, func(o *heldObjects) {
					o.useReference()
					mountReferencedKey(o.voters)
					if pool == heldReaders {
						mountReferencedKey(o.reads)
					}
					if tt.change != nil {
						tt.change(o.cluster)
					}
				})
				lose := func() {
					if tt.set {
						loseLabel(f, pool, &appsv1.StatefulSet{})
					}
					if tt.pod {
						loseLabel(f, pool+"-0", &corev1.Pod{})
					}
				}
				requireMaintenance := func(want bool) {
					t.Helper()
					pod := &corev1.Pod{}
					f.get(pool+"-0", pod)
					for _, annotations := range []map[string]string{f.set(pool).Annotations, pod.Annotations} {
						_, granted := annotations[constants.AnnotationMaintenance]
						require.Equal(t, want, granted)
					}
				}
				if !tt.afterward {
					lose()
				}
				before := f.set(pool)
				f.requireHold(f.reconcile())
				requireMaintenance(!tt.refused)
				if tt.afterward {
					lose()
					before = f.set(pool)
				}
				f.updateCluster(func(c *openbaov1alpha1.OpenBaoCluster) { c.Spec.Maintenance.Enabled = false })
				f.requireHold(f.reconcile())
				requireMaintenance(false)
				stored := f.set(pool)
				require.Equal(t, before.Spec, stored.Spec)
				require.Equal(t, before.Labels, stored.Labels)
				require.Equal(t, before.OwnerReferences, stored.OwnerReferences)
				require.Len(t, f.raft.peers, 5)
			})
		}
	}
}

// A reader reduction runs before the voter template is published. While the
// reader mount holds that reduction, a voter update waits too. The guide relies
// on these ways to resume.
func TestHeldReaderReductionDelaysVoterUpdate(t *testing.T) {
	const cpu = "145m"
	voterUpdate := &corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu)}}
	updated := func(f *heldFixture) bool {
		for _, container := range f.set(heldVoters).Spec.Template.Spec.Containers {
			if container.Resources.Requests.Cpu().String() == cpu {
				return true
			}
		}
		return false
	}
	newFixture := func(t *testing.T) *heldFixture {
		t.Helper()
		return newHeldFixture(t, func(o *heldObjects) {
			o.useReference()
			mountReferencedKey(o.reads)
			shrinkReaders(o)
			o.cluster.Spec.Resources = voterUpdate
		})
	}
	const departing = heldReaders + "-1"

	t.Run("withdrawn before removal", func(t *testing.T) {
		f := newFixture(t)
		for range 2 {
			f.requireHold(f.reconcile())
			require.False(t, updated(f))
			require.True(t, f.raft.peers[departing])
		}
		f.updateCluster(func(c *openbaov1alpha1.OpenBaoCluster) { c.Spec.ReadReplicas.Replicas = 2 })
		f.requireHold(f.reconcile()) // The readers still mount another Secret.
		require.True(t, updated(f))
		require.Len(t, f.raft.peers, 5)
		require.Equal(t, int32(2), *f.set(heldReaders).Spec.Replicas)
	})
	// No source matches both pools when only the readers differ. A restored
	// source helps if both mount the original and the operator selected another.
	t.Run("original source restored", func(t *testing.T) {
		var original *corev1.Secret
		f := newHeldFixture(t, func(o *heldObjects) {
			o.useReference()
			shrinkReaders(o)
			o.cluster.Spec.Resources = voterUpdate
			original, o.withoutKey = o.key, true
		})
		f.requireHold(f.reconcile())
		require.False(t, updated(f))
		require.Len(t, f.raft.peers, 5)
		original.ResourceVersion = ""
		require.NoError(t, f.c.Create(t.Context(), original))
		require.NoError(t, f.reconcile())
		require.False(t, f.raft.peers[departing])
		reads := f.set(heldReaders)
		require.Equal(t, int32(1), *reads.Spec.Replicas)
		settleHeldPool(reads)
		require.NoError(t, f.c.Status().Update(t.Context(), reads))
		require.NoError(t, f.reconcile())
		require.True(t, updated(f))
		require.Len(t, f.raft.peers, 4)
	})
	t.Run("peer already removed", func(t *testing.T) {
		f := newFixture(t)
		delete(f.raft.peers, departing)
		require.NoError(t, f.reconcile())
		reads := f.set(heldReaders)
		require.Equal(t, int32(1), *reads.Spec.Replicas)
		settleHeldPool(reads)
		require.NoError(t, f.c.Status().Update(t.Context(), reads))
		f.requireHold(f.reconcile())
		require.True(t, updated(f))
		require.Len(t, f.raft.peers, 4)
	})
}

// Only the static key hold replaces a publication that recorded owner UIDs.
func TestAuditStorageHoldDoesNotRecordLegacyOwner(t *testing.T) {
	f := newHeldFixture(t, func(o *heldObjects) {
		delete(o.voters.Annotations, constants.AnnotationOpenBaoOwnerUID)
		pod := &o.voters.Spec.Template.Spec
		pod.Volumes = append(pod.Volumes, corev1.Volume{Name: constants.VolumeAuditFileStorage})
		pod.Containers[0].VolumeMounts = append(pod.Containers[0].VolumeMounts,
			corev1.VolumeMount{Name: constants.VolumeAuditFileStorage, MountPath: "/var/log/openbao/audit"})
	})
	require.ErrorIs(t, f.reconcile(), portopenbao.ErrAuditFileStorageMountBoundary)
	require.NotContains(t, f.set(heldVoters).Annotations, constants.AnnotationOpenBaoOwnerUID)
	require.NotContains(t, f.set(heldVoters).Annotations, constants.AnnotationMaintenance)
	require.Equal(t, "true", f.set(heldReaders).Annotations[constants.AnnotationMaintenance])
}
