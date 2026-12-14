package statusapply

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
)

const (
	persistMe               = "persist-me"
	concurrentTargetVersion = "2.5.0"
	concurrentFromVersion   = "2.4.4"
	concurrentRetryMarker   = "retry-1"
)

type stagedReader struct {
	first client.Reader
	then  client.Reader
	mu    sync.Mutex
	calls int
}

func newConcurrentApplyTestClient(base client.WithWatch, initialReadWriters int32) (client.WithWatch, *atomic.Int32) {
	var conflictCount atomic.Int32
	var initialReadCount atomic.Int32
	initialReadsComplete := make(chan struct{})

	guarded := interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}

			readNumber := initialReadCount.Add(1)
			if readNumber == initialReadWriters {
				close(initialReadsComplete)
			}
			if readNumber <= initialReadWriters {
				<-initialReadsComplete
			}
			return nil
		},
		SubResourceApply: func(ctx context.Context, c client.Client, subResource string, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
			err := c.SubResource(subResource).Apply(ctx, obj, opts...)
			if apierrors.IsConflict(err) {
				conflictCount.Add(1)
			}
			return err
		},
	})
	return guarded, &conflictCount
}

func (r *stagedReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.calls++
	if r.calls == 1 {
		return r.first.Get(ctx, key, obj, opts...)
	}
	return r.then.Get(ctx, key, obj, opts...)
}

func (r *stagedReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	return r.then.List(ctx, list, opts...)
}

func TestMutateAndApplyOpenBaoClusterAdminOpsStatus_ReadBackContract(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		withoutUpgrade bool
		mutate         OpenBaoClusterAdminOpsStatusMutator
	}{
		{name: "upgrade unchanged", mutate: func(*openbaov1alpha1.OpenBaoCluster) error { return nil }},
		{name: "upgrade cleared", mutate: func(obj *openbaov1alpha1.OpenBaoCluster) error {
			obj.Status.Upgrade = nil
			return nil
		}},
		{name: "failure cleared", mutate: func(obj *openbaov1alpha1.OpenBaoCluster) error {
			obj.Status.Upgrade.Failure = nil
			return nil
		}},
		{name: "failure timestamp cleared", mutate: func(obj *openbaov1alpha1.OpenBaoCluster) error {
			obj.Status.Upgrade.Failure.At = nil
			return nil
		}},
		{name: "step-down timestamp cleared", mutate: func(obj *openbaov1alpha1.OpenBaoCluster) error {
			obj.Status.Upgrade.LastStepDownTime = nil
			return nil
		}},
		{name: "no upgrade", withoutUpgrade: true, mutate: func(*openbaov1alpha1.OpenBaoCluster) error { return nil }},
	}

	for _, tt := range tests {
		for _, readFails := range []bool{false, true} {
			outcome := "observed result"
			if readFails {
				outcome = "read error"
			}
			t.Run(tt.name+"/"+outcome, func(t *testing.T) {
				t.Parallel()
				now := metav1.Now()
				cluster := &openbaov1alpha1.OpenBaoCluster{
					ObjectMeta: metav1.ObjectMeta{Name: "readback", Namespace: "default"},
					Status: openbaov1alpha1.OpenBaoClusterStatus{
						Upgrade: &openbaov1alpha1.UpgradeProgress{
							TargetVersion:    concurrentTargetVersion,
							Failure:          &openbaov1alpha1.ControllerErrorStatus{Reason: "failed", At: &now},
							LastStepDownTime: &now,
						},
					},
				}
				if tt.withoutUpgrade {
					cluster.Status.Upgrade = nil
				}
				c := fake.NewClientBuilder().WithScheme(newOpenBaoClusterStatusTestScheme(t)).
					WithStatusSubresource(cluster).WithObjects(cluster).Build()
				readErr := errors.New("read-back unavailable")
				var observed *openbaov1alpha1.OpenBaoCluster
				reader := &stagedReader{first: c, then: interceptor.NewClient(c, interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if readFails {
							return readErr
						}
						if err := c.Get(ctx, key, obj, opts...); err != nil {
							return err
						}
						// Model another writer's update between the apply and read-back.
						updated := obj.(*openbaov1alpha1.OpenBaoCluster)
						updated.ResourceVersion = "later-version"
						updated.Status.Backup.LastFailureReason = "concurrent update"
						observed = updated.DeepCopy()
						return nil
					},
				})}
				mutations := 0
				updated, outcome, err := MutateAndApplyOpenBaoClusterAdminOpsStatusWithReader(
					context.Background(), reader, c, cluster,
					func(obj *openbaov1alpha1.OpenBaoCluster) error {
						mutations++
						obj.Status.Backup = &openbaov1alpha1.BackupStatus{LastFailureReason: persistMe}
						return tt.mutate(obj)
					}, OpenBaoClusterAdminOpsStatusApplyOptions{},
				)
				if outcome != WriteAccepted {
					t.Fatalf("outcome = %v, want WriteAccepted", outcome)
				}
				if readFails {
					if !errors.Is(err, readErr) || updated != nil {
						t.Fatalf("result = (%+v, %v), want (nil, read-back error)", updated, err)
					}
				} else if err != nil || !reflect.DeepEqual(updated, observed) {
					t.Fatalf("result = (%+v, %v), want observed object %+v", updated, err, observed)
				}
				if mutations != 1 {
					t.Fatalf("mutation calls = %d, want 1", mutations)
				}
				stored := &openbaov1alpha1.OpenBaoCluster{}
				if err := c.Get(context.Background(), client.ObjectKeyFromObject(cluster), stored); err != nil {
					t.Fatal(err)
				}
				if stored.Status.Backup == nil || stored.Status.Backup.LastFailureReason != persistMe {
					t.Fatalf("stored backup = %+v, want successful apply even if read-back fails", stored.Status.Backup)
				}
			})
		}
	}
}

func TestMutateAndApplyOpenBaoClusterAdminOpsStatus_UsesLatestStateAndPreservesSiblingFields(t *testing.T) {
	t.Parallel()

	stored := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "adminops-mutate",
			Namespace: "default",
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			Backup:          &openbaov1alpha1.BackupStatus{LastFailureReason: persistMe},
			UpgradeRequests: &openbaov1alpha1.UpgradeRequestStatus{LastHandledRetry: "before"},
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(newOpenBaoClusterStatusTestScheme(t)).
		WithStatusSubresource(stored).
		WithObjects(stored.DeepCopy()).
		Build()

	// Stale caller state intentionally omits Backup.
	stale := stored.DeepCopy()
	stale.Status.Backup = nil

	updated, _, err := MutateAndApplyOpenBaoClusterAdminOpsStatusWithReader(context.Background(), nil, k8sClient, stale, func(obj *openbaov1alpha1.OpenBaoCluster) error {
		obj.Status.BreakGlass = &openbaov1alpha1.BreakGlassStatus{Active: true, Nonce: "nonce-1"}
		return nil
	}, OpenBaoClusterAdminOpsStatusApplyOptions{})
	if err != nil {
		t.Fatalf("MutateAndApplyOpenBaoClusterAdminOpsStatusWithReader() error = %v", err)
	}

	if updated.Status.Backup == nil || updated.Status.Backup.LastFailureReason != persistMe {
		t.Fatalf("updated.Status.Backup = %#v, want preserved backup state", updated.Status.Backup)
	}
	if updated.Status.BreakGlass == nil || !updated.Status.BreakGlass.Active || updated.Status.BreakGlass.Nonce != "nonce-1" {
		t.Fatalf("updated.Status.BreakGlass = %#v, want break-glass state set", updated.Status.BreakGlass)
	}

	reloaded := &openbaov1alpha1.OpenBaoCluster{}
	if err := k8sClient.Get(context.Background(), client.ObjectKeyFromObject(stored), reloaded); err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if !reflect.DeepEqual(reloaded.Status.Backup, updated.Status.Backup) {
		t.Fatalf("stored backup = %#v, want %#v", reloaded.Status.Backup, updated.Status.Backup)
	}
}

func TestMutateAndApplyOpenBaoClusterAdminOpsStatusWithReader_UsesProvidedReaderForFreshState(t *testing.T) {
	t.Parallel()

	scheme := newOpenBaoClusterStatusTestScheme(t)
	key := types.NamespacedName{Name: "adminops-mutate-reader", Namespace: "default"}

	live := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      key.Name,
			Namespace: key.Namespace,
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			Backup: &openbaov1alpha1.BackupStatus{
				LastFailureReason: persistMe,
			},
		},
	}
	cached := live.DeepCopy()
	cached.Status.Backup = nil

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&openbaov1alpha1.OpenBaoCluster{}).
		WithObjects(cached.DeepCopy()).
		Build()
	reader := &stagedReader{
		first: fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&openbaov1alpha1.OpenBaoCluster{}).
			WithObjects(live.DeepCopy()).
			Build(),
		then: k8sClient,
	}

	updated, _, err := MutateAndApplyOpenBaoClusterAdminOpsStatusWithReader(context.Background(), reader, k8sClient, cached, func(obj *openbaov1alpha1.OpenBaoCluster) error {
		obj.Status.BreakGlass = &openbaov1alpha1.BreakGlassStatus{
			Active: true,
			Nonce:  "nonce-1",
		}
		return nil
	}, OpenBaoClusterAdminOpsStatusApplyOptions{})
	if err != nil {
		t.Fatalf("MutateAndApplyOpenBaoClusterAdminOpsStatusWithReader() error = %v", err)
	}

	if updated.Status.Backup == nil || updated.Status.Backup.LastFailureReason != persistMe {
		t.Fatalf("updated.Status.Backup = %#v, want preserved backup state", updated.Status.Backup)
	}
	if updated.Status.BreakGlass == nil || !updated.Status.BreakGlass.Active || updated.Status.BreakGlass.Nonce != "nonce-1" {
		t.Fatalf("updated.Status.BreakGlass = %#v, want break-glass state set", updated.Status.BreakGlass)
	}

	stored := &openbaov1alpha1.OpenBaoCluster{}
	if err := k8sClient.Get(context.Background(), key, stored); err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if stored.Status.Backup == nil || stored.Status.Backup.LastFailureReason != "persist-me" {
		t.Fatalf("stored.Status.Backup = %#v, want preserved backup state", stored.Status.Backup)
	}
}

func TestMutateAndApplyOpenBaoClusterAdminOpsStatus_PropagatesMutatorError(t *testing.T) {
	t.Parallel()

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "adminops-mutate-error",
			Namespace: "default",
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(newOpenBaoClusterStatusTestScheme(t)).
		WithStatusSubresource(cluster).
		WithObjects(cluster.DeepCopy()).
		Build()

	wantErr := errors.New("boom")
	_, outcome, err := MutateAndApplyOpenBaoClusterAdminOpsStatusWithReader(
		context.Background(),
		nil,
		k8sClient,
		cluster,
		func(obj *openbaov1alpha1.OpenBaoCluster) error {
			return wantErr
		},
		OpenBaoClusterAdminOpsStatusApplyOptions{},
	)
	if outcome != NotWritten {
		t.Fatalf("outcome = %v, want NotWritten after the mutator rejected the update", outcome)
	}
	if !errors.Is(err, wantErr) {
		t.Fatalf("MutateAndApplyOpenBaoClusterAdminOpsStatusWithReader() error = %v, want %v", err, wantErr)
	}
}

func TestMutateAndApplyOpenBaoClusterAdminOpsStatus_ConcurrentWritersPreserveSiblingFields(t *testing.T) {
	t.Parallel()

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "adminops-concurrent",
			Namespace:       "default",
			ResourceVersion: "1",
		},
	}

	baseClient := fake.NewClientBuilder().
		WithScheme(newOpenBaoClusterStatusTestScheme(t)).
		WithStatusSubresource(cluster).
		WithObjects(cluster.DeepCopy()).
		Build()
	k8sClient, conflictCount := newConcurrentApplyTestClient(baseClient, 3)

	errCh := make(chan error, 64)
	var wg sync.WaitGroup

	wg.Add(3)
	go func() {
		defer wg.Done()
		_, _, err := MutateAndApplyOpenBaoClusterAdminOpsStatusWithReader(context.Background(), nil, k8sClient, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
			obj.Status.Backup = &openbaov1alpha1.BackupStatus{
				LastFailureReason: "backup-writer",
			}
			return nil
		}, OpenBaoClusterAdminOpsStatusApplyOptions{})
		if err != nil {
			errCh <- err
		}
	}()

	go func() {
		defer wg.Done()
		_, _, err := MutateAndApplyOpenBaoClusterAdminOpsStatusWithReader(context.Background(), nil, k8sClient, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
			obj.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{
				TargetVersion:    concurrentTargetVersion,
				FromVersion:      concurrentFromVersion,
				CurrentPartition: 1,
			}
			obj.Status.UpgradeRequests = &openbaov1alpha1.UpgradeRequestStatus{
				LastHandledRetry: concurrentRetryMarker,
			}
			return nil
		}, OpenBaoClusterAdminOpsStatusApplyOptions{})
		if err != nil {
			errCh <- err
		}
	}()

	go func() {
		defer wg.Done()
		_, _, err := MutateAndApplyOpenBaoClusterAdminOpsStatusWithReader(context.Background(), nil, k8sClient, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
			obj.Status.BreakGlass = &openbaov1alpha1.BreakGlassStatus{
				Active: true,
				Nonce:  "nonce-concurrent",
			}
			obj.Status.AdminOps = &openbaov1alpha1.AdminOpsControllerStatus{
				LastError: &openbaov1alpha1.ControllerErrorStatus{
					Reason: "WrapperWrite",
				},
			}
			return nil
		}, OpenBaoClusterAdminOpsStatusApplyOptions{})
		if err != nil {
			errCh <- err
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent mutate+apply failed: %v", err)
	}
	if conflictCount.Load() == 0 {
		t.Fatal("concurrent mutate+apply conflict count = 0, want at least one retry")
	}

	stored := &openbaov1alpha1.OpenBaoCluster{}
	if err := k8sClient.Get(context.Background(), client.ObjectKeyFromObject(cluster), stored); err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if stored.Status.Backup == nil || stored.Status.Backup.LastFailureReason != "backup-writer" {
		t.Fatalf("stored backup = %#v, want backup writer state", stored.Status.Backup)
	}
	if stored.Status.Upgrade == nil || stored.Status.Upgrade.TargetVersion != concurrentTargetVersion {
		t.Fatalf("stored upgrade = %#v, want rolling writer state", stored.Status.Upgrade)
	}
	if stored.Status.UpgradeRequests == nil || stored.Status.UpgradeRequests.LastHandledRetry != concurrentRetryMarker {
		t.Fatalf("stored upgradeRequests = %#v, want retry marker", stored.Status.UpgradeRequests)
	}
	if stored.Status.BreakGlass == nil || !stored.Status.BreakGlass.Active || stored.Status.BreakGlass.Nonce != "nonce-concurrent" {
		t.Fatalf("stored breakGlass = %#v, want wrapper writer state", stored.Status.BreakGlass)
	}
	if stored.Status.AdminOps == nil || stored.Status.AdminOps.LastError == nil || stored.Status.AdminOps.LastError.Reason != "WrapperWrite" {
		t.Fatalf("stored adminOps = %#v, want wrapper writer adminops state", stored.Status.AdminOps)
	}
}
