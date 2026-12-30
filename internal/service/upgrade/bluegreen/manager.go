package bluegreen

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	portbackup "github.com/kubebao/openbao-operator/internal/port/backup"
	"github.com/kubebao/openbao-operator/internal/port/imageverify"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/raftops"
)

var (
	// ErrBlueGreenNotConfigured indicates that blue/green upgrade strategy is not configured.
	ErrBlueGreenNotConfigured = errors.New("blue/green upgrade strategy not configured")
	// ErrRevisionCalculationFailed indicates that revision calculation failed.
	ErrRevisionCalculationFailed = errors.New("revision calculation failed")
)

// Manager manages blue/green upgrade operations for OpenBaoCluster.
type Manager struct {
	client                client.Client
	reader                client.Reader
	scheme                *runtime.Scheme
	workloadRuntime       portworkload.BlueGreenRuntime
	backupRuntime         portbackup.PreUpgradeSnapshotRuntime
	recorder              events.EventRecorder
	clientFactory         raftops.OpenBaoClientFactory
	clusterOps            ClusterOps
	clientConfig          portopenbao.ClientConfig
	imageVerifier         imageverify.Verifier
	operatorImageVerifier imageverify.Verifier
	adminOpsMutator       adminops.StatusMutator
	Platform              string
}

// NewManager constructs a Manager.
func NewManager(
	c client.Client,
	scheme *runtime.Scheme,
	workloadRuntime portworkload.BlueGreenRuntime,
	backupRuntime portbackup.PreUpgradeSnapshotRuntime,
	clientConfig portopenbao.ClientConfig,
	imageVerifier imageverify.Verifier,
	operatorImageVerifier imageverify.Verifier,
	platform string,
	recorder ...events.EventRecorder,
) *Manager {
	var eventRecorder events.EventRecorder
	if len(recorder) > 0 {
		eventRecorder = recorder[0]
	}
	mgr := &Manager{
		client:                c,
		reader:                c,
		scheme:                scheme,
		workloadRuntime:       workloadRuntime,
		backupRuntime:         backupRuntime,
		recorder:              eventRecorder,
		clientFactory:         raftops.DefaultOpenBaoClientFactory,
		clientConfig:          clientConfig,
		imageVerifier:         imageVerifier,
		operatorImageVerifier: operatorImageVerifier,
		Platform:              platform,
	}
	mgr.clusterOps = newOpenBaoClusterOps(c, mgr.clientFactory)
	return mgr
}

// WithReader configures a live reader for lock/status read-before-write flows.
func (m *Manager) WithReader(reader client.Reader) *Manager {
	if reader != nil {
		m.reader = reader
	}
	return m
}

// WithAdminOpsStatusMutator configures the adminops-plane status persistence hook.
func (m *Manager) WithAdminOpsStatusMutator(mutator adminops.StatusMutator) *Manager {
	if mutator != nil {
		m.adminOpsMutator = mutator
	}
	return m
}

func requeueShort() recon.Result {
	return recon.Result{RequeueAfter: constants.RequeueShort}
}

func requeueStandard() recon.Result {
	return recon.Result{RequeueAfter: constants.RequeueStandard}
}

// Reconcile runs at most one persisted BlueGreen phase. Earlier requests
// and the phase can both contribute receipts to the same status write.
func (m *Manager) Reconcile(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
) (upgrade.ReconcileResult, error) {
	report := upgrade.ReconcileResult{BlueGreen: &upgrade.BlueGreenObservation{}}
	bg := cluster.Status.BlueGreen
	// A legacy manual request may stay pending throughout Syncing. New
	// offers always reject early answers, including during validation.
	if bg == nil || bg.Commitment != nil || bg.Phase != openbaov1alpha1.PhaseSyncing || !bg.ManualPromotionRequired {
		report.Acknowledgements.Promote = upgrade.PendingRequests(cluster).Promote
	}
	// A hold, error or early return must not leave a stale offer actionable.
	defer func() {
		if !report.BlueGreen.AwaitingPromotion {
			withdrawOffer(cluster.Status.BlueGreen)
		}
	}()

	stop, result, err := m.prepareExecution(ctx, logger, cluster, &report.Acknowledgements)
	if stop || err != nil {
		report.Result = result
		return report, err
	}
	logger = logger.WithValues("phase", cluster.Status.BlueGreen.Phase)
	outcome, err := m.reconcilePhase(ctx, logger, cluster)
	if err != nil {
		return report, err
	}
	report.Result, err = m.applyOutcome(logger, cluster, outcome)
	if err == nil {
		report.Acknowledgements.Merge(outcome.acknowledgements)
		*report.BlueGreen = outcome.observation
	}
	return report, err
}

// Recovery and manual rollback take precedence over a new request, even
// when the cluster has no accepted strategy yet. A stop with zero delay
// waits for an external change, such as a new request.
func (m *Manager) prepareExecution(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, ack *upgrade.RequestAcknowledgements,
) (bool, recon.Result, error) {
	strategy := portworkload.EffectiveStrategy(cluster)
	bg := cluster.Status.BlueGreen
	phase := "nil"
	if bg != nil {
		phase = string(bg.Phase)
	}
	logger.Info("Manager reconciling", "updateStrategy", strategy, "blueGreenPhase", phase,
		"currentVersion", cluster.Status.CurrentVersion, "specVersion", cluster.Spec.Version,
		"initialized", cluster.Status.Initialized)
	if handled, result := m.handleBreakGlassAck(logger, cluster); handled {
		return true, result, nil
	}

	recoveringCleanup := bg != nil && bg.Phase == openbaov1alpha1.PhaseRollbackCleanup && bg.GreenReplicas <= 0
	if err := m.ensureExecutionState(ctx, cluster); err != nil {
		return true, recon.Result{}, err
	}
	if recoveringCleanup {
		// Commit the recovered bound before removing the only StatefulSet
		// that can supply it. A failed status write must be safe to repeat.
		if bg.GreenReplicas <= 0 {
			return true, recon.Result{}, errors.New("cannot recover Green membership without a revision")
		}
		return true, requeueShort(), nil
	}
	if handled, result, err := m.handleManualRollbackRequest(logger, cluster, ack); handled || err != nil {
		return true, result, err
	}
	if err := portopenbao.ValidateSealPlugins(cluster); err != nil {
		return true, recon.Result{}, operatorerrors.WrapPermanentConfig(err)
	}
	// Runner normally selects the strategy. A standalone call must still
	// respect the accepted strategy before it can touch the workloads.
	if strategy != openbaov1alpha1.UpdateStrategyBlueGreen {
		logger.V(1).Info("Skipping blue/green reconciliation", "requestedStrategy", portworkload.DesiredStrategy(cluster),
			"acceptedStrategy", cluster.Status.AcceptedUpgradeStrategy)
		return true, recon.Result{}, nil
	}
	if !cluster.Status.Initialized {
		logger.Info("Waiting for cluster initialization")
		return true, requeueStandard(), nil
	}
	return m.prepareWorkloads(ctx, logger, cluster, ack)
}

// reconcilePhase runs only the phase from the last persisted checkpoint.
// A transition must be observed again before the next phase can act.
func (m *Manager) reconcilePhase(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (phaseOutcome, error) {
	switch phase := cluster.Status.BlueGreen.Phase; phase {
	case openbaov1alpha1.PhaseIdle:
		return m.handlePhaseIdle(ctx, logger, cluster)
	case openbaov1alpha1.PhaseDeployingGreen:
		return m.handlePhaseDeployingGreen(ctx, logger, cluster)
	case openbaov1alpha1.PhaseJoiningMesh:
		return m.handlePhaseJoiningMesh(ctx, logger, cluster)
	case openbaov1alpha1.PhaseSyncing:
		return m.handlePhaseSyncing(ctx, logger, cluster)
	case openbaov1alpha1.PhasePromoting:
		return m.handlePhasePromoting(ctx, logger, cluster)
	case openbaov1alpha1.PhaseDemotingBlue:
		return m.handlePhaseDemotingBlue(ctx, logger, cluster)
	case openbaov1alpha1.PhaseCleanup:
		return m.handlePhaseCleanup(ctx, logger, cluster)
	case openbaov1alpha1.PhaseRestoringReadReplicas:
		return m.handlePhaseRestoringReadReplicas(ctx, logger, cluster)
	case openbaov1alpha1.PhaseRollingBack:
		return m.handlePhaseRollingBack(ctx, logger, cluster)
	case openbaov1alpha1.PhaseRollbackCleanup:
		return m.handlePhaseRollbackCleanup(ctx, logger, cluster)
	default:
		return phaseOutcome{}, fmt.Errorf("unknown blue/green phase: %s", phase)
	}
}
