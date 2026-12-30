package bluegreen

import (
	"context"
	"errors"
	"time"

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

func requeueAfter(duration time.Duration) recon.Result {
	if duration <= 0 {
		return recon.Result{}
	}
	return recon.Result{RequeueAfter: duration}
}

// Reconcile manages the blue/green upgrade state machine.
// This implements the controller workload sub-reconciler contract.
// Returns (result, error) where result indicates whether (and when) reconciliation should be requeued.
//
// Note: Image verification for the Blue StatefulSet is handled by the infra reconciler which runs before this.
// For Green resources (StatefulSet and snapshot Jobs), we verify and pin digests here to ensure the
// target images are validated when ImageVerification is enabled.
func (m *Manager) Reconcile(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (outcome upgrade.ReconcileResult, err error) {
	outcome.BlueGreen = &upgrade.BlueGreenObservation{}
	bg := cluster.Status.BlueGreen
	// A legacy manual request may stay pending throughout Syncing. New
	// offers always reject early answers, including during validation.
	if bg == nil || bg.Commitment != nil || bg.Phase != openbaov1alpha1.PhaseSyncing || !bg.ManualPromotionRequired {
		outcome.Acknowledgements.Promote = upgrade.PendingRequests(cluster).Promote
	}
	outcome.Result, err = m.reconcile(ctx, logger, cluster, &outcome)
	if !outcome.BlueGreen.AwaitingPromotion {
		withdrawOffer(cluster.Status.BlueGreen)
	}
	return outcome, err
}

func (m *Manager) reconcile(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, report *upgrade.ReconcileResult) (recon.Result, error) {
	bg := cluster.Status.BlueGreen
	phase := "nil"
	if bg != nil {
		phase = string(bg.Phase)
	}
	logger.Info("Manager reconciling",
		"updateStrategy", string(portworkload.EffectiveStrategy(cluster)),
		"currentVersion", cluster.Status.CurrentVersion,
		"specVersion", cluster.Spec.Version,
		"initialized", cluster.Status.Initialized,
		"blueGreenPhase", phase)

	handled, result := m.handleBreakGlassAck(logger, cluster)
	if handled {
		return result, nil
	}

	recoveringCleanup := bg != nil && bg.Phase == openbaov1alpha1.PhaseRollbackCleanup && bg.GreenReplicas <= 0
	if err := m.ensureExecutionState(ctx, cluster); err != nil {
		return recon.Result{}, err
	}
	if recoveringCleanup {
		// Commit the recovered bound before removing the only StatefulSet
		// that can supply it. A failed status write must be safe to repeat.
		if bg.GreenReplicas <= 0 {
			return recon.Result{}, errors.New("cannot recover Green membership without a revision")
		}
		return requeueShort(), nil
	}

	if handled, result, err := m.handleManualRollbackRequest(logger, cluster, &report.Acknowledgements); handled || err != nil {
		return result, err
	}
	if err := portopenbao.ValidateSealPlugins(cluster); err != nil {
		return recon.Result{}, operatorerrors.WrapPermanentConfig(err)
	}

	return m.reconcileBlueGreen(ctx, logger, cluster, report)
}
