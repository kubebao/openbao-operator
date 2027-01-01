package core

import (
	"context"
	"errors"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/go-logr/logr"
	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
)

func TestIsOperationLockHeld(t *testing.T) {
	t.Parallel()

	heldErr := &opslifecycle.HeldError{
		Operation: openbaov1alpha1.ClusterOperationBackup,
		Holder:    "controller/backup",
	}

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "held error", err: heldErr, want: true},
		{name: "wrapped held error", err: errors.Join(errors.New("wrapper"), heldErr), want: true},
		{name: "unrelated error", err: errors.New("boom"), want: false},
		{name: "nil error", err: nil, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := IsOperationLockHeld(tt.err); got != tt.want {
				t.Fatalf("IsOperationLockHeld()=%v, want %v", got, tt.want)
			}
		})
	}
}

func TestAcquireAndReleaseUpgradeOperationLock(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	if err := openbaov1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme() error: %v", err)
	}

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "openbao",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Version:  "2.4.0",
			Image:    "openbao/openbao:2.4.0",
			Replicas: 3,
			TLS:      openbaov1alpha1.TLSConfig{Mode: openbaov1alpha1.TLSModeOperatorManaged},
			Storage:  openbaov1alpha1.StorageConfig{Size: "10Gi"},
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&openbaov1alpha1.OpenBaoCluster{}).
		WithObjects(cluster).
		WithReturnManagedFields().
		Build()

	lock, err := AcquireUpgradeLockWithReaderIf(t.Context(), nil, k8sClient, logr.Discard(), cluster, "starting upgrade", nil)
	if err != nil {
		t.Fatalf("AcquireUpgradeLockWithReaderIf() unexpected error: %v", err)
	}
	if lock.Blocked || cluster.Status.OperationLock == nil {
		t.Fatal("AcquireUpgradeLockWithReaderIf() did not acquire the upgrade lock")
	}
	if cluster.Status.OperationLock.Holder != UpgradeOperationLockHolder {
		t.Fatalf("lock holder=%q, want %q", cluster.Status.OperationLock.Holder, UpgradeOperationLockHolder)
	}

	stale := cluster.DeepCopy()
	stale.Status.SetRollingPreparation(&openbaov1alpha1.RollingPreparation{Attempt: "other"})
	if err := ReleaseUpgradeLockIfHeldWithReaderIf(t.Context(), nil, k8sClient, logr.Discard(), stale, nil); err == nil {
		t.Fatal("released a reservation after another reconciliation changed the preparation")
	}
	stale = cluster.DeepCopy()
	stale.Status.OperationLock.AcquiredAt = nil
	if err := ReleaseUpgradeLockIfHeldWithReaderIf(t.Context(), nil, k8sClient, logr.Discard(), stale, nil); err == nil {
		t.Fatal("released a different reservation held by the same controller")
	}

	if err := ReleaseUpgradeLockIfHeldWithReaderIf(context.Background(), nil, k8sClient, logr.Discard(), cluster, nil); err != nil {
		t.Fatalf("ReleaseUpgradeLockIfHeldWithReaderIf() unexpected error: %v", err)
	}
	if cluster.Status.OperationLock != nil {
		t.Fatalf("ReleaseUpgradeLockIfHeldWithReaderIf() did not clear in-memory lock")
	}

	stored := &openbaov1alpha1.OpenBaoCluster{}
	if err := k8sClient.Get(context.Background(), types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}, stored); err != nil {
		t.Fatalf("Get() error: %v", err)
	}
	if stored.Status.OperationLock != nil {
		t.Fatalf("stored cluster lock status = %+v, want nil", stored.Status.OperationLock)
	}
}

func TestAcquireUpgradeLockBlocked(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	if err := openbaov1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme() error: %v", err)
	}

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "openbao",
			Namespace: "default",
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			OperationLock: &openbaov1alpha1.OperationLockStatus{
				Operation: openbaov1alpha1.ClusterOperationBackup,
				Holder:    "controller/backup",
				Message:   "backup running",
			},
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&openbaov1alpha1.OpenBaoCluster{}).
		WithObjects(cluster).
		Build()

	result, err := AcquireUpgradeLockWithReaderIf(context.Background(), nil, k8sClient, logr.Discard(), cluster, "starting upgrade", nil)
	if err != nil {
		t.Fatalf("AcquireUpgradeLockWithReaderIf() unexpected error: %v", err)
	}
	if !result.Blocked {
		t.Fatal("AcquireUpgradeLockWithReaderIf() Blocked=false, want true")
	}
	if !IsOperationLockHeld(result.LockErr) {
		t.Fatalf("AcquireUpgradeLockWithReaderIf() lockErr=%v, want held lock error", result.LockErr)
	}
}

func TestReleaseUpgradeLockIfHeldIgnoresForeignLock(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	if err := openbaov1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme() error: %v", err)
	}

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "openbao",
			Namespace: "default",
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			OperationLock: &openbaov1alpha1.OperationLockStatus{
				Operation: openbaov1alpha1.ClusterOperationBackup,
				Holder:    "controller/backup",
			},
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&openbaov1alpha1.OpenBaoCluster{}).
		WithObjects(cluster).
		Build()

	if err := ReleaseUpgradeLockIfHeldWithReaderIf(context.Background(), nil, k8sClient, logr.Discard(), cluster, nil); err != nil {
		t.Fatalf("ReleaseUpgradeLockIfHeldWithReaderIf() unexpected error: %v", err)
	}
	if cluster.Status.OperationLock == nil {
		t.Fatal("foreign lock was cleared unexpectedly")
	}
}

func TestUpgradeOperationLockRequiresCluster(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		invoke  func() error
		wantErr string
	}{
		{
			name: "acquire nil cluster",
			invoke: func() error {
				_, err := AcquireUpgradeLockWithReaderIf(context.Background(), nil, nil, logr.Discard(), nil, "message", nil)
				return err
			},
			wantErr: "cluster is required",
		},
		{
			name: "release nil cluster",
			invoke: func() error {
				return ReleaseUpgradeLockIfHeldWithReaderIf(context.Background(), nil, nil, logr.Discard(), nil, nil)
			},
			wantErr: "cluster is required",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.invoke()
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error=%q, want contains %q", err.Error(), tt.wantErr)
			}
		})
	}
}
