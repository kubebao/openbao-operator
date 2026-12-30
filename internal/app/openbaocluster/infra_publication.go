package openbaocluster

import (
	"context"
	"errors"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	bootstrapmanager "github.com/kubebao/openbao-operator/internal/service/bootstrap"
	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
)

// poolPublication keeps one observation, including the verified images and
// rendered configuration, for the duration of a single Lifecycle pass.
type poolPublication struct {
	infra                 *infraReconciler
	manager               *bootstrapmanager.Manager
	voters, reads         guardedStatefulSet
	change                poolChange
	stagedRestartOrdering bool
	configContent         string
}

func (p poolPublication) reconcile(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, plan workloadsvc.VoterChange) (recon.Result, error) {
	if !plan.Upgrade() && plan.Action != workloadsvc.GrowServingVoters {
		return p.publish(ctx, logger, cluster)
	}
	if p.infra.next != nil {
		p.infra.next.Voters = p.voters.sts
	}
	ready, err := p.infra.upgradeStorageReady(ctx, cluster, p.voters, p.reads)
	if err != nil || !ready {
		// Let storage reconcile before the upgrade takes the reservation.
		logger.Info("Waiting for storage before the version change")
		return recon.Result{}, err
	}
	if plan.Action == workloadsvc.GrowServingVoters {
		err := p.infra.newWorkloadManager().GrowServingVoters(ctx, logger, cluster, p.voters.sts, p.voters.spec, p.configContent)
		if errors.Is(err, portworkload.ErrVoterRolloutWaiting) {
			logger.Info("Waiting to grow the serving workload", "reason", err.Error())
			err = nil
		}
		return recon.Result{RequeueAfter: infraRequeueShort}, err
	}

	// A separate operation must finish preparation before either pool can change.
	if p.infra.next == nil {
		return recon.Result{RequeueAfter: infraRequeueShort}, nil
	}
	uid, generation, decision := cluster.UID, cluster.Generation, p.infra.scaleDownDecision(cluster)
	p.infra.next.Publish = func(ctx context.Context, logger logr.Logger, current *openbaov1alpha1.OpenBaoCluster) (recon.Result, error) {
		if current.UID != uid || current.Generation != generation || p.infra.scaleDownDecision(current) != decision {
			return recon.Result{RequeueAfter: infraRequeueShort}, nil
		}
		return p.publishUpgrade(ctx, logger, current)
	}
	return recon.Result{}, nil
}

func (p poolPublication) publishUpgrade(ctx context.Context, logger logr.Logger, current *openbaov1alpha1.OpenBaoCluster) (recon.Result, error) {
	for _, pool := range []guardedStatefulSet{p.voters, p.reads} {
		observed, err := p.infra.observeStatefulSet(ctx, current.Namespace, pool.spec)
		if err != nil {
			return recon.Result{}, err
		}
		if !samePoolSnapshot(pool.sts, observed.sts) {
			return recon.Result{RequeueAfter: infraRequeueShort}, nil
		}
	}
	ready, err := p.infra.upgradeStorageReady(ctx, current, p.voters, p.reads)
	if err != nil || !ready {
		return recon.Result{RequeueAfter: infraRequeueShort}, err
	}
	return p.publish(ctx, logger, current)
}

func (p poolPublication) publish(ctx context.Context, logger logr.Logger, current *openbaov1alpha1.OpenBaoCluster) (recon.Result, error) {
	workload := p.infra.newWorkloadManager()
	if err := workload.Reconcile(ctx, logger, current, p.configContent, p.voters.spec); err != nil {
		if err := p.infra.handleVoterWorkloadError(ctx, logger, current, err); err != nil || p.change != publishPools {
			return recon.Result{}, err
		}
		resume, err := p.infra.resumeReaderPublication(ctx, current, workload, p.reads)
		if err != nil || resume == nil {
			return recon.Result{}, err
		}
		current = resume
	}
	if p.change != publishPools {
		// Observe the voter publication before preparing a read removal.
		return recon.Result{RequeueAfter: infraRequeueShort}, nil
	}
	return p.infra.reconcileReadPool(ctx, logger, current, p.manager, p.voters, p.reads, p.stagedRestartOrdering)
}

func samePoolSnapshot(a, b *appsv1.StatefulSet) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.UID == b.UID && a.ResourceVersion == b.ResourceVersion && b.DeletionTimestamp == nil
}
