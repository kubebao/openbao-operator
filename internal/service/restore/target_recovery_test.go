package restore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

func TestDecideTargetRecovery(t *testing.T) {
	now := time.Date(2026, time.October, 16, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name        string
		edit        func(*api.OpenBaoRestore)
		application targetApplicationState
		want        targetRecoveryAction
	}{
		{name: "fresh target needs observation", want: targetRecoveryObserve},
		{name: "existing target needs acknowledgement", edit: func(r *api.OpenBaoRestore) {
			r.Status.Target = nil
		}, want: targetRecoveryAcknowledge},
		{name: "unbootstrapped target needs acknowledgement", edit: func(r *api.OpenBaoRestore) {
			r.Status.Target.BootstrapClusterID = ""
		}, want: targetRecoveryAcknowledge},
		{name: "restart resumes acknowledgement", edit: func(r *api.OpenBaoRestore) {
			r.Status.Restart = &api.RestoreRestartStatus{}
		}, want: targetRecoveryAcknowledge},
		{name: "cleanup precedes restart and observation", edit: func(r *api.OpenBaoRestore) {
			r.Status.Target.Cleanup = api.RestoreTargetCleanupPending
			r.Status.Restart = &api.RestoreRestartStatus{}
		}, application: targetApplicationConfirmed, want: targetRecoveryCleanup},
		{name: "failed cleanup keeps acknowledgement in cleanup handler", edit: func(r *api.OpenBaoRestore) {
			r.Status.Target.Cleanup = api.RestoreTargetCleanupFailed
		}, want: targetRecoveryCleanup},
		{name: "completed cleanup finishes status", edit: func(r *api.OpenBaoRestore) {
			r.Status.Target.Cleanup = api.RestoreTargetCleanupComplete
			r.Status.Target.BootstrapClusterID = ""
		}, want: targetRecoveryCleanup},
		{name: "identity matches before deadline", application: targetApplicationConfirmed, want: targetRecoveryRecordApplication},
		{name: "identity matches at deadline", edit: func(r *api.OpenBaoRestore) {
			r.Status.SubmissionClaim.ClaimedAt = metav1.NewTime(now.Add(-targetApplicationTimeout))
		}, application: targetApplicationConfirmed, want: targetRecoveryRecordApplication},
		{name: "identity matches after deadline", edit: func(r *api.OpenBaoRestore) {
			r.Status.SubmissionClaim.ClaimedAt = metav1.NewTime(now.Add(-2 * targetApplicationTimeout))
		}, application: targetApplicationConfirmed, want: targetRecoveryRecordApplication},
		{name: "pending before deadline", application: targetApplicationPending, want: targetRecoveryWait},
		{name: "pending at deadline", edit: func(r *api.OpenBaoRestore) {
			r.Status.SubmissionClaim.ClaimedAt = metav1.NewTime(now.Add(-targetApplicationTimeout))
		}, application: targetApplicationPending, want: targetRecoveryCleanup},
		{name: "pending after deadline", edit: func(r *api.OpenBaoRestore) {
			r.Status.SubmissionClaim.ClaimedAt = metav1.NewTime(now.Add(-2 * targetApplicationTimeout))
		}, application: targetApplicationPending, want: targetRecoveryCleanup},
		{name: "retained target waits for acknowledgement after deadline", edit: func(r *api.OpenBaoRestore) {
			r.Spec.TargetLifecycle = api.RestoreTargetLifecycleRetain
			r.Status.SubmissionClaim.ClaimedAt = metav1.NewTime(now.Add(-targetApplicationTimeout))
		}, application: targetApplicationPending, want: targetRecoveryAcknowledge},
		{name: "unavailable disposable target ends observation", application: targetApplicationUnavailable, want: targetRecoveryCleanup},
		{name: "unavailable retained target needs acknowledgement", edit: func(r *api.OpenBaoRestore) {
			r.Spec.TargetLifecycle = api.RestoreTargetLifecycleRetain
		}, application: targetApplicationUnavailable, want: targetRecoveryAcknowledge},
		{name: "no claim cannot confirm application", edit: func(r *api.OpenBaoRestore) {
			r.Status.SubmissionClaim = nil
		}, application: targetApplicationConfirmed, want: targetRecoveryCleanup},
		{name: "applied retained target still needs acknowledgement", edit: func(r *api.OpenBaoRestore) {
			r.Spec.TargetLifecycle = api.RestoreTargetLifecycleRetain
			r.Status.Target.AppliedAt = &metav1.Time{Time: now}
		}, want: targetRecoveryAcknowledge},
		{name: "applied target before cleanup deadline", edit: func(r *api.OpenBaoRestore) {
			r.Spec.CleanupAfterSeconds = 60
			r.Status.Target.AppliedAt = &metav1.Time{Time: now.Add(-time.Minute + time.Nanosecond)}
		}, want: targetRecoveryWait},
		{name: "applied target at cleanup deadline", edit: func(r *api.OpenBaoRestore) {
			r.Spec.CleanupAfterSeconds = 60
			r.Status.Target.AppliedAt = &metav1.Time{Time: now.Add(-time.Minute)}
		}, want: targetRecoveryCleanup},
		{name: "applied target after cleanup deadline", edit: func(r *api.OpenBaoRestore) {
			r.Spec.CleanupAfterSeconds = 60
			r.Status.Target.AppliedAt = &metav1.Time{Time: now.Add(-time.Minute - time.Nanosecond)}
		}, want: targetRecoveryCleanup},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := &api.OpenBaoRestore{
				Spec: api.OpenBaoRestoreSpec{TargetLifecycle: api.RestoreTargetLifecycleDisposable},
				Status: api.OpenBaoRestoreStatus{
					Target: &api.RestoreTargetStatus{BootstrapClusterID: "bootstrap"},
					SubmissionClaim: &api.RestoreSubmissionClaim{
						ClaimedAt: metav1.NewTime(now.Add(-targetApplicationTimeout + time.Nanosecond)),
					},
				},
			}
			if tc.edit != nil {
				tc.edit(request)
			}
			before := request.DeepCopy()
			require.Equal(t, tc.want, decideTargetRecovery(request, tc.application, now))
			require.Equal(t, before, request, "decisions must not change durable receipts")
		})
	}
}

func TestTargetApplicationIdentityAndDeadlineSurviveManagerReplacement(t *testing.T) {
	require.Equal(t, 10*time.Minute, targetApplicationTimeout, "the live identity scenario retains the production deadline")
	for _, identity := range []string{"matching", "wrong cluster", "wrong version", "health error"} {
		for _, expired := range []bool{false, true} {
			t.Run(identity+map[bool]string{false: "/before deadline", true: "/after deadline"}[expired], func(t *testing.T) {
				c, request := freshTargetFixture(t)
				age := targetApplicationTimeout - time.Minute
				if expired {
					age = targetApplicationTimeout + time.Minute
				}
				claimedAt := metav1.NewTime(time.Now().Add(-age).Truncate(time.Second))
				request.Status.Phase = api.RestorePhaseUnknown
				request.Status.SubmissionClaim = &api.RestoreSubmissionClaim{ClaimedAt: claimedAt}
				request.Status.Target = &api.RestoreTargetStatus{
					UID: "target", DataPVCUID: "data", BootstrapClusterID: "bootstrap", ReservedAt: metav1.Now(),
				}
				cluster, pvc := freshTargetObjects(request)
				require.NoError(t, c.Create(t.Context(), cluster))
				require.NoError(t, c.Create(t.Context(), pvc))
				require.NoError(t, c.Status().Update(t.Context(), request))
				health := portopenbao.HealthStatus{
					Initialized: true, ClusterID: request.Spec.Source.ExpectedClusterID, Version: request.Spec.Source.ExpectedVersion,
				}
				var healthError error
				switch identity {
				case "wrong cluster":
					health.ClusterID = "another-source"
				case "wrong version":
					health.Version = "another-version"
				case "health error":
					healthError = errors.New("health temporarily unavailable")
				}
				for range 8 {
					// Recreate the manager and reload the durable request for each observation.
					require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(request), request))
					manager := NewManager(c, c.Scheme(), nil, nil, "")
					manager.readHealth = func(context.Context, portopenbao.ClientConfig) (*portopenbao.HealthStatus, error) {
						return &health, healthError
					}
					_, err := manager.reconcileTargetRecovery(t.Context(), logr.Discard(), request)
					require.NoError(t, err)
					require.True(t, claimedAt.Equal(&request.Status.SubmissionClaim.ClaimedAt), "retries must not renew the deadline")
					if identity == "matching" {
						require.NotNil(t, request.Status.Target.AppliedAt)
						return
					}
					require.Nil(t, request.Status.Target.AppliedAt)
				}
				if expired {
					require.Equal(t, api.RestoreTargetCleanupComplete, request.Status.Target.Cleanup)
					require.Equal(t, api.RestorePhaseFailed, request.Status.Phase)
					require.True(t, apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster)))
					require.True(t, apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKeyFromObject(pvc), pvc)))
					return
				}
				require.Empty(t, request.Status.Target.Cleanup, "identity mismatch must not delete the target before its deadline")
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(pvc), pvc))
			})
		}
	}
}
