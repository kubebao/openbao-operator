package openbaocluster

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/go-logr/logr"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/app/openbaocluster/adminopsstatus"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	portauth "github.com/kubebao/openbao-operator/internal/port/auth"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/backup"
	"github.com/kubebao/openbao-operator/internal/service/configuration"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/bluegreen"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/rolling"
	"github.com/kubebao/openbao-operator/internal/service/workload"
)

// Operation reconciles one domain, including its durable decisions.
type Operation func(context.Context, logr.Logger, *api.OpenBaoCluster) (recon.Result, error)

// Operations selects the order of work for one Lifecycle pass. Only the
// diagnostic is shared. Each domain commits its own progress before returning.
type Operations struct {
	Upgrade, Backup Operation
	Mutate          adminops.StatusMutator
}

// NewOperationFactory wires the rolling and BlueGreen managers once.
// Only a candidate from this pass can start a rolling upgrade. An accepted
// attempt can resume from its checkpoint without a candidate.
func NewOperationFactory(config RuntimeApplicationsConfig) func(*portworkload.UpgradeCandidate) *Operations {
	k, bao, images := config.Kubernetes, config.OpenBao, config.ImageVerification
	reader := k.APIReader
	if reader == nil {
		reader = k.Client
	}
	mutate := adminopsstatus.NewMutator(reader, k.Client)
	voters := workload.NewManager(k.Client, k.Scheme, k.Platform).WithReader(reader).WithRaftMembershipReader(bao.Raft)
	snapshots := backup.NewUpgradeStrategyRuntime(k.Client, k.Scheme).WithReader(reader)
	manager := rolling.NewManager(k.Client, k.Scheme, snapshots, bao.SmartClientConfig, images.OperatorImageVerifier, k.Platform, k.Recorder).
		WithReader(reader).WithAdminOpsStatusMutator(mutate).WithVoterRolloutGuard(voters)
	upgrades := upgrade.Runner{
		Strategy: upgrade.NewStrategyTransitionManager(reader),
		BlueGreen: bluegreen.NewManager(k.Client, k.Scheme, voters, snapshots, bao.SmartClientConfig, images.ImageVerifier,
			images.OperatorImageVerifier, k.Platform, k.Recorder).WithReader(reader).WithAdminOpsStatusMutator(mutate).Reconcile,
		CollectSnapshots: manager.ScheduleSnapshotCleanup,
		Mutate:           mutate,
	}
	backups := backup.NewManager(k.Client, k.Scheme, bao.SmartClientConfig, images.OperatorImageVerifier, k.Platform, k.Recorder).
		WithReader(reader).WithAdminOpsStatusMutator(mutate)
	return func(next *portworkload.UpgradeCandidate) *Operations {
		run := upgrades
		run.Rolling = manager.WithCandidate(next).Reconcile
		return &Operations{Upgrade: run.Reconcile, Backup: backups.Reconcile, Mutate: mutate}
	}
}

// Reconcile gives admitted work priority. An idle poll, including a retry
// for snapshot cleanup, can run alongside an independently approved backup.
func (o *Operations) Reconcile(ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster, policy WorkloadResultPolicy, recordError ErrorRecorder) (recon.Result, error) {
	original := cluster.DeepCopy()
	pass, err := o.run(ctx, logger, cluster)
	if err != nil && recordError != nil {
		recordError(err)
	}
	diagnostic := pass.blocked
	if err != nil {
		diagnostic = err
	}
	if writeErr := RecordOperationError(ctx, o.Mutate, original, cluster, controllerErrorStatus(diagnostic)); writeErr != nil {
		return recon.Result{}, errors.Join(err, writeErr)
	}
	// Suppress configuration errors only after the diagnostic was persisted.
	if operatorerrors.IsPermanent(err) {
		reason, _ := operatorerrors.Reason(err)
		if _, wait := policy.PermanentConfigurationReason[reason]; wait {
			return pass.next, nil
		}
	}
	if operatorerrors.IsTransient(err) {
		if retry, delay := operatorerrors.ShouldRequeue(err); retry {
			if delay <= 0 {
				delay = constants.RequeueShort
			}
			return recon.Result{RequeueAfter: delay}, nil
		}
	}
	return pass.next, err
}

func retentionActive(c *api.OpenBaoCluster) bool {
	b := c.Status.Backup
	return b != nil && b.Retention != nil && b.Retention.Active != nil
}

type scheduledOperation struct {
	policy string
	run    Operation
}

func (o *Operations) ordered(c *api.OpenBaoCluster) [2]scheduledOperation {
	b := scheduledOperation{portauth.PolicyNameBackup, o.Backup}
	u := scheduledOperation{portauth.PolicyNameUpgrade, o.Upgrade}
	if awaitingVersion(c) {
		u.run = nil
	}
	if retentionActive(c) || (c.Status.OperationLock != nil && c.Status.OperationLock.Operation == api.ClusterOperationBackup) {
		return [2]scheduledOperation{b, u}
	}
	return [2]scheduledOperation{u, b}
}

func (op scheduledOperation) checkPolicy(cluster *api.OpenBaoCluster) error {
	lock := cluster.Status.OperationLock
	if !portauth.PolicyReconciliationEnabled(cluster) {
		return nil
	}
	if op.policy == portauth.PolicyNameBackup && (retentionActive(cluster) || (lock != nil && lock.Operation == api.ClusterOperationBackup)) {
		return nil
	}
	if op.policy == portauth.PolicyNameUpgrade && lock != nil && lock.Operation == api.ClusterOperationUpgrade {
		return nil
	}
	return configuration.RequirePolicyReady(cluster, op.policy)
}

type operationPass struct {
	next    recon.Result
	blocked error
}

func (o *Operations) run(ctx context.Context, logger logr.Logger, c *api.OpenBaoCluster) (operationPass, error) {
	var pass operationPass
	for _, op := range o.ordered(c) {
		if op.run == nil {
			continue
		}
		if err := op.checkPolicy(c); err != nil {
			if pass.blocked == nil {
				pass.blocked = err
			}
			pass.next = earlierRetry(pass.next, recon.Result{RequeueAfter: time.Minute})
			continue
		}
		reserved := c.Status.OperationLock.DeepCopy()
		result, err := op.run(ctx, logger, c)
		if err != nil {
			return operationPass{}, err
		}
		pass.next = earlierRetry(pass.next, result)
		// Reobserve the request and its policy after an ownership change.
		if !reserved.SameReservation(c.Status.OperationLock) {
			pass.next = earlierRetry(pass.next, recon.Result{RequeueAfter: constants.RequeueShort})
			break
		}
		if result.RequeueAfter > 0 && (reserved != nil || retentionActive(c)) {
			break
		}
	}
	return pass, nil
}

// RecordOperationError preserves a diagnostic recorded by a later pass.
// An identical error retains its original timestamp.
func RecordOperationError(ctx context.Context, mutate adminops.StatusMutator, original, cluster *api.OpenBaoCluster, diagnostic *api.ControllerErrorStatus) error {
	if original.UID != cluster.UID {
		return fmt.Errorf("cluster UID changed during operation")
	}
	before := original.Status.AdminOps
	if before == nil && diagnostic == nil {
		return nil
	}
	if before != nil && sameDiagnostic(before.LastError, diagnostic) {
		return nil
	}
	if mutate == nil {
		return fmt.Errorf("operation diagnostic requires a status writer")
	}
	return mutate(ctx, cluster, func(live *api.OpenBaoCluster) error {
		if reflect.DeepEqual(live.Status.AdminOps, before) {
			live.Status.AdminOps = &api.AdminOpsControllerStatus{LastError: diagnostic}
		}
		return nil
	}, adminops.ForceOwnershipOnConflict)
}

func sameDiagnostic(a, b *api.ControllerErrorStatus) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Reason == b.Reason && a.Message == b.Message
}
