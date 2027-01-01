package openbaocluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
)

type scaleDownResumeClusterChange struct {
	name     string
	setup    func(*scaleDownResumeFixture)
	mutate   func(*openbaov1alpha1.OpenBaoCluster)
	metadata bool
	allowed  bool
}

func scaleDownResumeClusterChanges() []scaleDownResumeClusterChange {
	withLock := func(f *scaleDownResumeFixture) {
		acquired := metav1.NewTime(time.Unix(100, 0))
		f.cluster.Status.OperationLock = &openbaov1alpha1.OperationLockStatus{
			Operation: openbaov1alpha1.ClusterOperationUpgrade, Holder: "upgrade", AcquiredAt: &acquired,
		}
	}
	withBlueGreen := func(f *scaleDownResumeFixture) {
		f.cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyBlueGreen
		f.cluster.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{
			Phase: openbaov1alpha1.PhaseIdle, OperationID: "operation-1", BlueReplicas: f.cluster.Spec.Replicas,
		}
	}
	return []scaleDownResumeClusterChange{
		{name: "status observations", allowed: true, mutate: func(c *openbaov1alpha1.OpenBaoCluster) { c.Status.ReadyReplicas++ }},
		{name: "current version observation", allowed: true, mutate: func(c *openbaov1alpha1.OpenBaoCluster) { c.Status.CurrentVersion = c.Spec.Version }},
		{name: "lock renewal", setup: withLock, allowed: true, mutate: func(c *openbaov1alpha1.OpenBaoCluster) {
			c.Status.OperationLock.Message = "progress"
			renewed := metav1.Now()
			c.Status.OperationLock.RenewedAt = &renewed
		}},
		{name: "initialized reset", mutate: func(c *openbaov1alpha1.OpenBaoCluster) { c.Status.Initialized = false }},
		{name: "active voter revision", setup: withBlueGreen, mutate: func(c *openbaov1alpha1.OpenBaoCluster) { c.Status.BlueGreen.BlueRevision = "other" }},
		{name: "blue-green phase", setup: withBlueGreen, mutate: func(c *openbaov1alpha1.OpenBaoCluster) { c.Status.BlueGreen.Phase = openbaov1alpha1.PhaseSyncing }},
		{name: "blue-green attempt", setup: withBlueGreen, mutate: func(c *openbaov1alpha1.OpenBaoCluster) { c.Status.BlueGreen.OperationID = "operation-2" }},
		{name: "reader drain cancelled", setup: func(f *scaleDownResumeFixture) {
			withBlueGreen(f)
			f.cluster.Status.BlueGreen.Phase = openbaov1alpha1.PhaseSyncing
			if f.readReplica {
				f.cluster.Spec.ReadReplicas.Replicas = 1
			}
		}, mutate: func(c *openbaov1alpha1.OpenBaoCluster) {
			c.Status.BlueGreen.Phase = openbaov1alpha1.PhaseRestoringReadReplicas
		}},
		{name: "lock holder", setup: withLock, mutate: func(c *openbaov1alpha1.OpenBaoCluster) { c.Status.OperationLock.Holder = "other-controller" }},
		{name: "lock acquisition", setup: withLock, mutate: func(c *openbaov1alpha1.OpenBaoCluster) {
			acquired := metav1.NewTime(time.Unix(200, 0))
			c.Status.OperationLock.AcquiredAt = &acquired
		}},
		{name: "restore lock", mutate: func(c *openbaov1alpha1.OpenBaoCluster) {
			c.Status.OperationLock = &openbaov1alpha1.OperationLockStatus{Operation: openbaov1alpha1.ClusterOperationRestore, Holder: "restore"}
		}},
		{name: "rolling attempt", mutate: func(c *openbaov1alpha1.OpenBaoCluster) {
			c.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{FromVersion: "2.5.5", TargetVersion: c.Spec.Version, CurrentPartition: 3}
		}},
		{name: "rolling execution ID", setup: func(f *scaleDownResumeFixture) {
			started := metav1.NewTime(time.Unix(100, 0))
			f.cluster.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{
				ExecutionID: "attempt-1", FromVersion: "2.5.5", TargetVersion: f.cluster.Spec.Version,
				CurrentPartition: 3, StartedAt: &started,
			}
		}, mutate: func(c *openbaov1alpha1.OpenBaoCluster) {
			c.Status.Upgrade.ExecutionID = "attempt-2"
		}},
		{name: "break glass", mutate: func(c *openbaov1alpha1.OpenBaoCluster) {
			c.Status.BreakGlass = &openbaov1alpha1.BreakGlassStatus{Active: true}
		}},
		{name: "restore hold", metadata: true, mutate: func(c *openbaov1alpha1.OpenBaoCluster) {
			c.Annotations = map[string]string{constants.AnnotationRestoreHold: "held"}
		}},
		{name: "restore origin", metadata: true, mutate: func(c *openbaov1alpha1.OpenBaoCluster) {
			c.Annotations = map[string]string{constants.AnnotationRestoreOrigin: "restore"}
		}},
		{name: "spec retarget", metadata: true, mutate: func(c *openbaov1alpha1.OpenBaoCluster) { c.Spec.Replicas++; c.Generation++ }},
		{name: "maintenance edit", metadata: true, mutate: func(c *openbaov1alpha1.OpenBaoCluster) {
			c.Spec.Maintenance = &openbaov1alpha1.MaintenanceConfig{Enabled: true}
			c.Generation++
		}},
		{name: "pause", metadata: true, mutate: func(c *openbaov1alpha1.OpenBaoCluster) { c.Spec.Paused = true; c.Generation++ }},
		{name: "downgrade", mutate: func(c *openbaov1alpha1.OpenBaoCluster) { c.Status.CurrentVersion = "2.7.0" }},
	}
}

func TestScaleDownDetectsRollingFailureChanges(t *testing.T) {
	r := &infraReconciler{}
	c := &openbaov1alpha1.OpenBaoCluster{}
	c.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{}
	before := r.scaleDownDecision(c)
	c.Status.Upgrade.Failure = &openbaov1alpha1.ControllerErrorStatus{}
	empty := r.scaleDownDecision(c)
	require.NotEqual(t, before, empty)
	c.Status.Upgrade.Failure.Reason = "PodNotReady"
	require.NotEqual(t, empty, r.scaleDownDecision(c))
}

func TestScaleDownResumeClusterDecision(t *testing.T) {
	for _, readReplica := range []bool{false, true} {
		for _, during := range []bool{false, true} {
			for _, change := range scaleDownResumeClusterChanges() {
				name := change.name + "/before"
				if during {
					name = change.name + "/during"
				}
				if readReplica {
					name += "/reader"
				}
				t.Run(name, func(t *testing.T) {
					readers := int32(-1)
					if readReplica {
						readers = 1
					}
					f := newScaleDownResumeFixture(t, readReplica, readers)
					if change.setup != nil {
						change.setup(f)
					}
					c := f.client(t, interceptor.Funcs{})
					update := func() {
						current := &openbaov1alpha1.OpenBaoCluster{}
						require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(f.cluster), current))
						change.mutate(current)
						if change.metadata {
							require.NoError(t, c.Update(t.Context(), current))
						} else {
							require.NoError(t, c.Status().Update(t.Context(), current))
						}
					}
					if during {
						f.membership.read = func(call int) (*portopenbao.RaftConfigurationResponse, error) {
							if call == 2 {
								update()
								change.mutate(f.cluster) // Test that the first live read remains an independent checkpoint.
							}
							return f.membership.config, nil
						}
					} else {
						update()
					}
					r := &infraReconciler{deps: InfraDependencies{Kubernetes: InfraKubernetesRuntime{Client: c, APIReader: c}, ScaleDown: InfraScaleDownRuntime{Membership: f.membership}}}
					resumed, err := r.resumeRemovedPeerScaleDown(t.Context(), logr.Discard(), f.cluster, f.sts, f.desired, readReplica)
					if change.allowed {
						require.NoError(t, err)
						require.True(t, resumed)
					} else {
						require.Error(t, err)
						require.False(t, resumed)
					}
					stored := &appsv1.StatefulSet{}
					require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(f.sts), stored))
					want := *f.sts.Spec.Replicas
					if change.allowed {
						want--
					}
					require.Equal(t, want, *stored.Spec.Replicas)
					require.Equal(t, f.sts.Spec.Template, stored.Spec.Template)
				})
			}
		}
	}
}

func TestTopologyDuringRollingReduction(t *testing.T) {
	f := newScaleDownResumeFixture(t, false, -1)
	f.cluster.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{
		ExecutionID: "attempt", TargetVersion: f.cluster.Spec.Version, CurrentPartition: 3,
		Inputs: &openbaov1alpha1.RollingUpgradeInputs{Replicas: 3, Image: f.cluster.Spec.Image},
	}
	c := f.client(t, interceptor.Funcs{})
	r := NewInfraReconciler(InfraDependencies{Kubernetes: InfraKubernetesRuntime{Client: c, APIReader: c}})
	observed := f.cluster
	require.EqualValues(t, 3, r.scaleDownDecision(observed).voter.replicas)
	require.NoError(t, r.checkTopology(t.Context(), observed))
	current := &openbaov1alpha1.OpenBaoCluster{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(f.cluster), current))
	require.EqualValues(t, 1, current.Spec.Replicas)
	current.Status.Upgrade.Inputs.Image = "different"
	require.NoError(t, c.Status().Update(t.Context(), current))
	require.ErrorIs(t, r.checkTopology(t.Context(), observed), errScaleDownChanged)
}

func TestWaitForUncertainVotersBeforeUpgrade(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*portopenbao.RaftConfiguration)
		wait   bool
	}{
		{name: "present"},
		{name: "custom node ID", change: func(c *portopenbao.RaftConfiguration) { c.Servers[2].NodeID = "random-id" }},
		{name: "nonvoter", wait: true, change: func(c *portopenbao.RaftConfiguration) { c.Servers[2].Voter = false }},
		{name: "foreign service", wait: true, change: func(c *portopenbao.RaftConfiguration) { c.Servers[2].Address = "resume-2.other.default.svc:8201" }},
		{name: "duplicate", wait: true, change: func(c *portopenbao.RaftConfiguration) { c.Servers = append(c.Servers, c.Servers[2]) }},
		{name: "other voter missing", wait: true, change: func(c *portopenbao.RaftConfiguration) { c.Servers = c.Servers[1:] }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newScaleDownResumeFixture(t, false, -1)
			cfg := &f.membership.config.Config
			cfg.Servers = append(cfg.Servers, portopenbao.RaftServer{NodeID: "resume-2", Address: "resume-2.resume.default.svc:8201", Voter: true})
			if tt.change != nil {
				tt.change(cfg)
			}
			r := NewInfraReconciler(InfraDependencies{ScaleDown: InfraScaleDownRuntime{Membership: f.membership}})
			wait, err := r.recoverBeforeUpgrade(t.Context(), logr.Discard(), f.cluster, f.voters)
			require.NoError(t, err)
			require.Equal(t, tt.wait, wait)
		})
	}
}

func TestScaleDownRequiresCurrentCluster(t *testing.T) {
	f := newScaleDownResumeFixture(t, false, -1)
	cached := f.client(t, interceptor.Funcs{})
	observed := f.cluster.DeepCopy()
	// A lock renewal does not invalidate a decision, but an unchanged
	// restore lock still blocks the first decrement.
	f.cluster.Status.OperationLock = &openbaov1alpha1.OperationLockStatus{
		Operation: openbaov1alpha1.ClusterOperationRestore, Holder: "restore",
	}
	r := &infraReconciler{deps: InfraDependencies{Kubernetes: InfraKubernetesRuntime{
		Client: cached, APIReader: f.client(t, interceptor.Funcs{}),
	}}}
	require.ErrorIs(t, r.checkTopology(t.Context(), observed), errScaleDownChanged)
	require.ErrorIs(t, r.checkTopology(t.Context(), f.cluster), errScaleDownChanged)
	_, err := r.currentScaleDownCluster(t.Context(), observed, finishTwoToOne)
	require.NoError(t, err)
	_, err = r.currentScaleDownCluster(t.Context(), f.cluster, finishTwoToOne)
	require.ErrorIs(t, err, errScaleDownChanged)

	readErr := errors.New("cluster read failed")
	r.deps.Kubernetes.APIReader = f.client(t, interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return readErr
		},
	})
	err = r.checkTopology(t.Context(), observed)
	require.ErrorIs(t, err, readErr)
	require.True(t, operatorerrors.IsTransientKubernetesAPI(err))
	readErr = apierrors.NewNotFound(openbaov1alpha1.GroupVersion.WithResource("openbaoclusters").GroupResource(), observed.Name)
	require.ErrorIs(t, r.checkTopology(t.Context(), observed), errScaleDownChanged)
}

func TestScaleDownPreparedReadRetries(t *testing.T) {
	timeout := apierrors.NewTimeoutError("temporary read failure", 0)
	reset := fmt.Errorf("read response body: %w", http2.StreamError{StreamID: 1, Code: http2.ErrCodeInternal})
	closed := errors.New("http2: server sent GOAWAY and closed the connection")
	lost := errors.New("http2: client connection lost")
	for _, tc := range []struct {
		name   string
		action scaleDownAction
		err    error
		reads  int
	}{
		{"API timeout", finishTwoToOne, timeout, retry.DefaultRetry.Steps},
		{"connection lost", finishTwoToOne, io.ErrUnexpectedEOF, retry.DefaultRetry.Steps},
		{"HTTP/2 stream reset", finishTwoToOne, reset, retry.DefaultRetry.Steps},
		{"HTTP/2 shutdown", finishTwoToOne, fmt.Errorf("read response body: %w", closed), retry.DefaultRetry.Steps},
		{"HTTP/2 connection lost", finishTwoToOne, lost, retry.DefaultRetry.Steps},
		{"permanent failure", finishTwoToOne, apierrors.NewUnauthorized("denied"), 1},
		{"status quotes transport error", finishTwoToOne, apierrors.NewUnauthorized(lost.Error()), 1},
		{"unknown failure", finishTwoToOne, errors.New("unexpected read failure"), 1},
		{"no removal confirmation", requireSameOperation, timeout, 1},
		{"reset without confirmation", requireSameOperation, reset, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newScaleDownResumeFixture(t, false, -1)
			*f.sts.Spec.Replicas = 2
			reads := 0
			c := f.client(t, interceptor.Funcs{
				Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					reads++
					return tc.err
				},
			})
			r := &infraReconciler{deps: InfraDependencies{Kubernetes: InfraKubernetesRuntime{Client: c, APIReader: c}}}
			target := guardedStatefulSet{sts: f.sts, spec: r.computeStatefulSetSpec(f.cluster, "", "")}
			err := r.patchPreparedDecrement(t.Context(), f.cluster, target, tc.action)
			require.ErrorIs(t, err, tc.err)
			require.Equal(t, tc.reads, reads)
		})
	}
}

func TestScaleDownStartupErrorDuringHeldPublication(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		requested    int32
		cleared      bool
	}{
		{"reduction held", constants.ReasonVoterStartupInputsMissing, 2, false},
		{"reduction withdrawn", constants.ReasonVoterStartupInputsMissing, 3, true},
		{"scale up instead", constants.ReasonVoterStartupInputsMissing, 4, true},
		{"another error", constants.ReasonVoterScaleDownCheckFailed, 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var c openbaov1alpha1.OpenBaoCluster
			c.Spec.Replicas = tc.requested
			previous := &openbaov1alpha1.ControllerErrorStatus{Reason: tc.reason}
			c.Status.Workload = &openbaov1alpha1.WorkloadControllerStatus{LastError: previous}
			voters := guardedStatefulSet{sts: &appsv1.StatefulSet{}}
			// An active rollout can temporarily keep the live count even
			// when the user has requested fewer voters.
			voters.spec.Replicas = 3
			voters.sts.Spec.Replicas = &voters.spec.Replicas
			wait, err := (&infraReconciler{}).prepareVoters(t.Context(), logr.Discard(), &c, voters,
				workloadsvc.VoterChange{Replicas: 3, Action: workloadsvc.ReconcileVoters})
			require.NoError(t, err)
			require.False(t, wait)
			if tc.cleared {
				require.Nil(t, c.Status.Workload.LastError)
			} else {
				require.Same(t, previous, c.Status.Workload.LastError)
			}
		})
	}
}

func TestScaleDownOwnerCheckSkipsMaintenance(t *testing.T) {
	for _, tc := range []struct {
		name    string
		paused  bool
		rollout bool
		wantErr error
	}{
		{name: "stale ownership check", paused: true, wantErr: errScaleDownChanged},
		{name: "record owner UID"},
		{name: "wait for publication", rollout: true},
		{name: "publication wait after pause", rollout: true, paused: true, wantErr: errScaleDownChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newScaleDownResumeFixture(t, false, -1)
			f.cluster.Spec.ReadReplicas = &openbaov1alpha1.ReadReplicaConfig{Replicas: 1}
			reader := f.addWorkload(t, resourceidentity.ReadReplicaStatefulSetName(f.cluster), 1, false, false)
			reader.Labels = resourceidentity.Labels(f.cluster)
			f.cluster.Spec.Maintenance = &openbaov1alpha1.MaintenanceConfig{Enabled: true}
			observed := f.cluster.DeepCopy()
			if tc.paused {
				f.cluster.Spec.Maintenance.Enabled = false
				f.cluster.Spec.Paused = true
				f.cluster.Generation++
			}
			*f.sts.Spec.Replicas = 2
			f.sts.Status.Replicas, f.sts.Status.CurrentReplicas = 2, 2
			f.sts.Labels = resourceidentity.Labels(f.cluster)
			if tc.rollout {
				f.sts.Status.UpdateRevision = "new"
			} else {
				delete(f.sts.Annotations, constants.AnnotationOpenBaoOwnerUID)
			}
			c := f.client(t, interceptor.Funcs{})
			r := &infraReconciler{deps: InfraDependencies{Kubernetes: InfraKubernetesRuntime{Client: c, APIReader: c}}}
			voters := guardedStatefulSet{sts: f.sts, spec: r.computeStatefulSetSpec(observed, "", "")}
			wait, err := r.prepareVoters(t.Context(), logr.Discard(), observed, voters,
				workloadsvc.VoterChange{Replicas: voters.spec.Replicas})
			require.ErrorIs(t, err, tc.wantErr)
			require.True(t, wait)
			stored := &appsv1.StatefulSet{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(reader), stored))
			if tc.rollout && !tc.paused {
				require.Equal(t, "true", stored.Annotations[constants.AnnotationMaintenance])
			} else {
				require.Equal(t, reader.ResourceVersion, stored.ResourceVersion, "ownership checks must leave readers unchanged")
			}
		})
	}
}

func TestScaleDownGenerationChangeRequiresConfirmedRemoval(t *testing.T) {
	f := newScaleDownResumeFixture(t, false, -1)
	observed := f.cluster.DeepCopy()
	f.cluster.Generation++
	f.cluster.Spec.Maintenance = &openbaov1alpha1.MaintenanceConfig{Enabled: true}
	r := &infraReconciler{}
	r.deps.Kubernetes.APIReader = f.client(t, interceptor.Funcs{})
	require.ErrorIs(t, r.checkTopology(t.Context(), observed), errScaleDownChanged)
	_, err := r.currentScaleDownCluster(t.Context(), observed, finishTwoToOne)
	require.NoError(t, err)
}

func TestScaleDownBackupLockChanges(t *testing.T) {
	backup := &openbaov1alpha1.OperationLockStatus{
		Operation: openbaov1alpha1.ClusterOperationBackup, Holder: "backup", AcquiredAt: &metav1.Time{Time: time.Unix(50, 0)},
	}
	reacquired := backup.DeepCopy()
	reacquired.AcquiredAt = &metav1.Time{Time: time.Unix(100, 0)}
	other := backup.DeepCopy()
	other.Holder = "replacement-backup"
	restore := &openbaov1alpha1.OperationLockStatus{Operation: openbaov1alpha1.ClusterOperationRestore, Holder: "restore"}
	upgrade := &openbaov1alpha1.OperationLockStatus{Operation: openbaov1alpha1.ClusterOperationUpgrade, Holder: "upgrade"}
	for _, tc := range []struct {
		name         string
		before, live *openbaov1alpha1.OperationLockStatus
		canFinish    bool
	}{
		{"backup starts", nil, backup, true},
		{"backup ends", backup, nil, true},
		{"backup reacquired", backup, reacquired, true},
		{"different backup holder", backup, other, true},
		{"upgrade replaces backup", backup, upgrade, false},
		{"backup replaces upgrade", upgrade, backup, false},
		{"restore reserved after backup", backup, restore, true},
		{"backup replaces restore", restore, backup, false},
		{"restore already reserved", restore, restore, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observed := newScaleDownResumeFixture(t, false, -1).cluster
			observed.Status.OperationLock = tc.before
			current := observed.DeepCopy()
			current.Status.OperationLock = tc.live
			require.False(t, requireSameOperation.permitsDecrement(observed, current))
			require.Equal(t, tc.canFinish, finishTwoToOne.permitsDecrement(observed, current))
			current.Generation++
			require.Equal(t, tc.canFinish, finishTwoToOne.permitsDecrement(observed, current))
			current.Spec.Replicas++
			require.False(t, finishTwoToOne.permitsDecrement(observed, current))
		})
	}
}

func TestScaleDownTwoToOneStillChecksTarget(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*openbaov1alpha1.OpenBaoCluster)
	}{
		{"restore hold", func(c *openbaov1alpha1.OpenBaoCluster) {
			c.Annotations = map[string]string{constants.AnnotationRestoreHold: "held"}
		}},
		{"replacement", func(c *openbaov1alpha1.OpenBaoCluster) { c.UID = "replacement-voter-cluster" }},
		{"withdrawn reduction", func(c *openbaov1alpha1.OpenBaoCluster) {
			c.Spec.Replicas = 2
			c.Generation++
		}},
		{"new read pool", func(c *openbaov1alpha1.OpenBaoCluster) {
			c.Spec.ReadReplicas = &openbaov1alpha1.ReadReplicaConfig{Replicas: 1}
			c.Generation++
		}},
		{"paused", func(c *openbaov1alpha1.OpenBaoCluster) { c.Spec.Paused = true }},
		{"upgrade starts", func(c *openbaov1alpha1.OpenBaoCluster) {
			c.Status.OperationLock = &openbaov1alpha1.OperationLockStatus{
				Operation: openbaov1alpha1.ClusterOperationUpgrade, Holder: "upgrade",
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newScaleDownResumeFixture(t, false, -1)
			observed := f.cluster.DeepCopy()
			f.cluster.Status.OperationLock = &openbaov1alpha1.OperationLockStatus{
				Operation: openbaov1alpha1.ClusterOperationRestore, Holder: "restore",
			}
			tc.change(f.cluster)
			r := &infraReconciler{}
			r.deps.Kubernetes.APIReader = f.client(t, interceptor.Funcs{})
			_, err := r.currentScaleDownCluster(t.Context(), observed, finishTwoToOne)
			require.ErrorIs(t, err, errScaleDownChanged)
		})
	}
}
