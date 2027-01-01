package openbaocluster

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	configbuilder "github.com/kubebao/openbao-operator/internal/adapter/config"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	portauth "github.com/kubebao/openbao-operator/internal/port/auth"
)

func saveDiagnostic(_ context.Context, cluster *api.OpenBaoCluster, mutate func(*api.OpenBaoCluster) error, _ adminops.OwnershipPolicy) error {
	return mutate(cluster)
}

func trackOperation(calls *[]string, name string, delay time.Duration) Operation {
	return func(context.Context, logr.Logger, *api.OpenBaoCluster) (recon.Result, error) {
		*calls = append(*calls, name)
		return recon.Result{RequeueAfter: delay}, nil
	}
}

func TestLifecycleOperationOrder(t *testing.T) {
	c := &api.OpenBaoCluster{}
	var calls []string
	o := Operations{Upgrade: trackOperation(&calls, "upgrade", time.Minute), Backup: trackOperation(&calls, "backup", time.Hour)}
	for _, test := range []struct {
		name  string
		lock  *api.OperationLockStatus
		order []string
		delay time.Duration
	}{
		{"cleanup only", nil, []string{"upgrade", "backup"}, time.Minute},
		{"backup owner", &api.OperationLockStatus{Operation: api.ClusterOperationBackup}, []string{"backup"}, time.Hour},
		{"upgrade owner", &api.OperationLockStatus{Operation: api.ClusterOperationUpgrade}, []string{"upgrade"}, time.Minute},
		{"next pass after release", nil, []string{"upgrade", "backup"}, time.Minute},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls = nil
			c.Status.OperationLock = test.lock
			result, err := o.Reconcile(t.Context(), logr.Discard(), c, DefaultWorkloadResultPolicy(), nil)
			require.NoError(t, err)
			require.Equal(t, test.order, calls)
			require.Equal(t, test.delay, result.RequeueAfter)
		})
	}
	o.Backup = trackOperation(&calls, "backup", time.Second)
	result, err := o.Reconcile(t.Context(), logr.Discard(), c, DefaultWorkloadResultPolicy(), nil)
	require.NoError(t, err)
	require.Equal(t, time.Second, result.RequeueAfter)
	require.Nil(t, c.Status.AdminOps, "a successful pass must not initialize an empty diagnostic")
}

func TestLifecycleReobservesReservationChanges(t *testing.T) {
	for _, release := range []bool{false, true} {
		c := &api.OpenBaoCluster{}
		lock := &api.OperationLockStatus{Operation: api.ClusterOperationUpgrade}
		if release {
			c.Status.OperationLock = lock
		}
		var calls []string
		o := Operations{Upgrade: func(context.Context, logr.Logger, *api.OpenBaoCluster) (recon.Result, error) {
			if release {
				c.Status.OperationLock = nil
			} else {
				c.Status.OperationLock = lock
			}
			return recon.Result{}, nil
		}, Backup: trackOperation(&calls, "backup", 0)}
		result, err := o.Reconcile(t.Context(), logr.Discard(), c, DefaultWorkloadResultPolicy(), nil)
		require.NoError(t, err)
		require.Empty(t, calls)
		require.Equal(t, constants.RequeueShort, result.RequeueAfter)
	}
}

func TestLifecycleReobservesTransferredReservation(t *testing.T) {
	c := &api.OpenBaoCluster{}
	c.Status.OperationLock = &api.OperationLockStatus{Operation: api.ClusterOperationUpgrade, RequestUID: "old"}
	var calls []string
	ops := Operations{Upgrade: func(context.Context, logr.Logger, *api.OpenBaoCluster) (recon.Result, error) {
		c.Status.OperationLock.RequestUID = "new-owner"
		return recon.Result{}, nil
	}, Backup: trackOperation(&calls, "backup", 0)}
	result, err := ops.Reconcile(t.Context(), logr.Discard(), c, DefaultWorkloadResultPolicy(), nil)
	require.NoError(t, err)
	require.Empty(t, calls)
	require.Equal(t, constants.RequeueShort, result.RequeueAfter)
}

func TestOperationErrorsAndRetry(t *testing.T) {
	tests := []struct {
		name             string
		reconcilerErr    error
		patchErr         error
		wantErrContains  string
		wantRequeueAfter time.Duration
	}{
		{
			name:             "transient connection error requeues with delay",
			reconcilerErr:    operatorerrors.WrapTransientConnection(errors.New("dial tcp: connection refused")),
			wantRequeueAfter: 5 * time.Second,
		},
		{
			name:             "transient overloaded error requeues with longer delay",
			reconcilerErr:    operatorerrors.WrapTransientRemoteOverloaded(errors.New("http 429")),
			wantRequeueAfter: 15 * time.Second,
		},
		{
			name:             "transient cluster state error requeues with delay",
			reconcilerErr:    operatorerrors.WrapTransientClusterState(errors.New("no leader found in cluster")),
			wantRequeueAfter: 5 * time.Second,
		},
		{
			name:            "preserve both operation and diagnostic errors",
			reconcilerErr:   operatorerrors.WithReason(constants.ReasonInvalidVersion, operatorerrors.WrapPermanentConfig(errors.New("bad config"))),
			patchErr:        errors.New("status patch failed"),
			wantErrContains: "status patch failed",
		},
		{
			name:            "unknown errors reach controller backoff",
			reconcilerErr:   errors.New("unknown failure"),
			wantErrContains: "unknown failure",
		},
		{
			name:            "permanent error returns original error",
			reconcilerErr:   operatorerrors.WrapPermanentConfig(errors.New("invalid setting")),
			wantErrContains: "invalid setting",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &api.OpenBaoCluster{}
			var reported error
			writes := 0
			ops := Operations{
				Upgrade: func(context.Context, logr.Logger, *api.OpenBaoCluster) (recon.Result, error) {
					return recon.Result{}, tt.reconcilerErr
				},
				Mutate: func(ctx context.Context, obj *api.OpenBaoCluster, mutate func(*api.OpenBaoCluster) error, mode adminops.OwnershipPolicy) error {
					writes++
					if tt.patchErr != nil {
						return tt.patchErr
					}
					return saveDiagnostic(ctx, obj, mutate, mode)
				},
			}
			result, err := ops.Reconcile(t.Context(), logr.Discard(), c, DefaultWorkloadResultPolicy(), func(err error) { reported = err })
			require.ErrorIs(t, reported, tt.reconcilerErr)
			require.Equal(t, 1, writes)
			if tt.wantErrContains != "" {
				require.ErrorContains(t, err, tt.wantErrContains)
				require.ErrorIs(t, err, tt.reconcilerErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tt.wantRequeueAfter, result.RequeueAfter)
			if tt.patchErr != nil {
				return
			}
			require.NotNil(t, c.Status.AdminOps.LastError)
			require.Equal(t, tt.reconcilerErr.Error(), c.Status.AdminOps.LastError.Message)
			_, again := ops.Reconcile(t.Context(), logr.Discard(), c, DefaultWorkloadResultPolicy(), nil)
			if err == nil {
				require.NoError(t, again)
			} else {
				require.ErrorIs(t, again, tt.reconcilerErr)
			}
			require.Equal(t, 1, writes, "repeated errors preserve the original timestamp")
			ops.Upgrade = func(context.Context, logr.Logger, *api.OpenBaoCluster) (recon.Result, error) {
				return recon.Result{RequeueAfter: time.Minute}, nil
			}
			_, err = ops.Reconcile(t.Context(), logr.Discard(), c, DefaultWorkloadResultPolicy(), nil)
			require.NoError(t, err)
			require.Nil(t, c.Status.AdminOps.LastError)
			require.Equal(t, 2, writes)
		})
	}
}

func TestPolicyGateBeforeNewOperations(t *testing.T) {
	cluster := &api.OpenBaoCluster{}
	cluster.Spec.ReconcilePolicies = true
	cluster.Spec.SelfInit = &api.SelfInitConfig{Enabled: true, OIDC: &api.SelfInitOIDCConfig{Enabled: true}}
	op := scheduledOperation{policy: portauth.PolicyNameOperator}
	err := op.checkPolicy(cluster)
	require.NoError(t, err, "incomplete enrollment must preserve existing operation behavior")
	cluster.Status.Workload = &api.WorkloadControllerStatus{
		PolicyReconciliation: &api.PolicyReconciliationStatus{Revisions: map[string]string{}},
	}
	for _, policy := range configbuilder.OperatorPolicies(cluster) {
		cluster.Status.Workload.PolicyReconciliation.Revisions[policy.Name] = fmt.Sprintf("%x", sha256.Sum256([]byte(policy.Policy)))
	}
	err = op.checkPolicy(cluster)
	require.NoError(t, err)
	cluster.Status.Workload.PolicyReconciliation.Revisions[portauth.PolicyNameOperator] = ""
	cluster.Status.OperationLock = &api.OperationLockStatus{Operation: api.ClusterOperationUpgrade}
	err = op.checkPolicy(cluster)
	require.NoError(t, err, "running operations must observe completion and release their lock")
	cluster.Status.OperationLock.Operation = api.ClusterOperationBackup
	require.Error(t, op.checkPolicy(cluster), "an unrelated reservation cannot waive upgrade policy")
	cluster.Status.OperationLock = nil
	err = op.checkPolicy(cluster)
	require.Error(t, err, "a new operation cannot start after the previous operation releases its lock")
}

func TestUnapprovedUpgradeDoesNotBlockBackup(t *testing.T) {
	for _, blocked := range []string{portauth.PolicyNameOperator, portauth.PolicyNameBackup} {
		t.Run(blocked, func(t *testing.T) {
			cluster := &api.OpenBaoCluster{}
			cluster.Spec.ReconcilePolicies = true
			cluster.Spec.Backup = &api.BackupSchedule{}
			cluster.Status.Workload = &api.WorkloadControllerStatus{
				PolicyReconciliation: &api.PolicyReconciliationStatus{Revisions: map[string]string{}},
			}
			for _, policy := range configbuilder.OperatorPolicies(cluster) {
				if policy.Name != blocked {
					cluster.Status.Workload.PolicyReconciliation.Revisions[policy.Name] = fmt.Sprintf("%x", sha256.Sum256([]byte(policy.Policy)))
				}
			}
			cluster.Status.Workload.PolicyReconciliation.Revisions[blocked] = ""
			var calls []string
			app := Operations{Upgrade: trackOperation(&calls, portauth.PolicyNameOperator, 0), Backup: trackOperation(&calls, portauth.PolicyNameBackup, 0), Mutate: saveDiagnostic}
			result, err := app.Reconcile(t.Context(), logr.Discard(), cluster, DefaultWorkloadResultPolicy(), nil)
			require.NoError(t, err)
			require.Len(t, calls, 1)
			require.NotContains(t, calls, blocked)
			require.Positive(t, result.RequeueAfter)
			require.Equal(t, "PoliciesNotReady", cluster.Status.AdminOps.LastError.Reason)
		})
	}
}

func TestActiveRetentionObservesWithoutOpenBaoPolicyOrOperationLock(t *testing.T) {
	cluster := &api.OpenBaoCluster{}
	cluster.Spec.ReconcilePolicies = true
	cluster.Spec.Backup = &api.BackupSchedule{}
	cluster.Status.Workload = &api.WorkloadControllerStatus{
		PolicyReconciliation: &api.PolicyReconciliationStatus{Revisions: map[string]string{portauth.PolicyNameBackup: "stale"}},
	}
	cluster.Status.Backup = &api.BackupStatus{Retention: &api.BackupRetentionStatus{
		Active: &api.BackupRetentionRun{Name: "retention"},
	}}
	ops := Operations{}
	first := ops.ordered(cluster)[0]
	require.Equal(t, portauth.PolicyNameBackup, first.policy)
	require.NoError(t, first.checkPolicy(cluster))
	cluster.Status.Backup.Retention.Active = nil
	require.Error(t, first.checkPolicy(cluster), "ordinary backup remains gated by its stale policy")
}
