package openbaocluster

import (
	"context"
	"errors"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	bootstrapmanager "github.com/kubebao/openbao-operator/internal/service/bootstrap"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
)

// poolPublication keeps one observation, including the verified images and
// rendered configuration, for the duration of a single Lifecycle pass.
type poolPublication struct {
	infra                 *infraReconciler
	bootstrap             *bootstrapmanager.Manager
	workload              *workloadsvc.Manager
	voters, reads         guardedStatefulSet
	change                poolChange
	plan                  workloadsvc.VoterChange
	stagedRestartOrdering bool
	configContent         string
}

func (p *poolPublication) reconcile(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
) (recon.Result, error) {
	r, voters, reads := p.infra, p.voters, p.reads
	if p.change != refreshVoters && reads.shrinking() &&
		r.handleInterruptedScaleDown(ctx, logger, cluster, reads.sts, reads.spec.Replicas, true) {
		return recon.Result{RequeueAfter: infraRequeueShort}, nil
	}
	// Normal publication verifies replacements. These paths bypass it and
	// can change the claim inventory or take the upgrade lock first.
	if p.change == reduceVoters || p.change == reduceReaders || p.plan.PreparingUpgrade() {
		for _, pool := range []guardedStatefulSet{voters, reads} {
			if err := pool.spec.RequireBoundPool(cluster, pool.sts); err != nil {
				return recon.Result{}, r.mapManagerReconcileError(err)
			}
		}
	}
	// An interrupted removal in either pool takes precedence over repair.
	if p.plan.PreparingUpgrade() {
		if err := r.repairVoterMount(ctx, cluster, voters.sts); err != nil || p.plan.Action == workloadsvc.CheckVoterImages {
			return recon.Result{RequeueAfter: infraRequeueShort}, err
		}
	}
	if err := r.guardAuditFileStorageScaleDown(cluster, voters, reads); err != nil {
		return recon.Result{}, r.mapManagerReconcileError(err)
	}
	if err := r.recordLegacyReadOwner(ctx, cluster, voters, reads); err != nil {
		return recon.Result{}, r.mapManagerReconcileError(err)
	}
	switch p.change {
	case reduceVoters:
		// Completion records the installed version before the last step-down
		// executor retires. Only a previous removal can finish in that window.
		lock := cluster.Status.OperationLock
		if cluster.Status.Upgrade != nil || lock != nil && lock.Operation == openbaov1alpha1.ClusterOperationUpgrade {
			return recon.Result{RequeueAfter: infraRequeueShort}, nil
		}
		return r.reducePool(ctx, logger, cluster, voters)
	case reduceReaders:
		return r.reducePool(ctx, logger, cluster, reads)
	case publishPools, refreshVoters, observeVoterDecrement:
		// Reconcile the voter template before any reader publication.
	}
	return p.prepare(ctx, logger, cluster)
}

func (p *poolPublication) prepare(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
) (recon.Result, error) {
	r := p.infra
	p.stagedRestartOrdering = applyReadFirstRestartOrdering(cluster, &p.voters, &p.reads)
	if err := r.guardAzureWorkloadIdentityStatefulSets(ctx, logger, cluster, p.voters, p.reads); err != nil {
		return recon.Result{}, r.mapManagerReconcileError(err)
	}

	effectiveOIDC, published, err := r.resolveOIDC(ctx, cluster)
	if err != nil {
		return r.handleOIDCFailure(ctx, logger, cluster, p.voters.sts, published, err)
	}

	p.bootstrap = r.newBootstrapManager(effectiveOIDC)
	p.configContent, err = p.bootstrap.PrepareWorkload(ctx, logger, cluster)
	if err != nil {
		return recon.Result{}, r.mapManagerReconcileError(err)
	}
	if err := r.newNetworkingManager().Reconcile(ctx, logger, cluster); err != nil {
		return recon.Result{}, r.mapManagerReconcileError(err)
	}
	voters := p.voters.spec.Replicas
	if live := p.voters.sts; portworkload.InstalledPool(cluster, live, constants.LabelValueOpenBaoWorkloadPoolVoter) {
		voters = max(voters, *live.Spec.Replicas, live.Status.Replicas)
	}
	readers := portworkload.ObservedReaders(cluster, p.reads.sts)
	if err := r.newIdentityManager().Reconcile(ctx, logger, cluster, voters, readers); err != nil {
		return recon.Result{}, r.mapManagerReconcileError(err)
	}
	// Only the workload pass can retire an installed reader identity.
	// An upgrade publishes later against a separate cluster read.
	if p.change == publishPools && p.reads.spec.Replicas == 0 {
		wait, err := r.reconcileDrainedReaders(ctx, logger, cluster, p.reads)
		if err != nil {
			return recon.Result{}, r.mapManagerReconcileError(err)
		}
		if wait {
			return recon.Result{RequeueAfter: infraRequeueShort}, nil
		}
	}
	return p.publishOrDefer(ctx, logger, cluster)
}

func (p *poolPublication) publishOrDefer(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
) (recon.Result, error) {
	if !p.plan.PreparingUpgrade() {
		if p.infra.next != nil && (p.plan.Action == workloadsvc.WithdrawVoterUpgrade || p.plan.Action == workloadsvc.ReconcileVoters) {
			p.infra.next.Serving = true
		}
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
	if p.plan.Action == workloadsvc.GrowServingVoters {
		err := p.workload.GrowServingVoters(ctx, logger, cluster, p.voters.sts, p.voters.spec, p.configContent)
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
	target, err := p.workload.RollingTarget(ctx, logger, cluster, p.voters.sts, p.voters.spec, p.configContent)
	if err != nil {
		return recon.Result{}, err
	}
	p.infra.next.TargetHash = target
	uid, generation, decision := cluster.UID, cluster.Generation, p.infra.scaleDownDecision(cluster)
	p.infra.next.Publish = func(ctx context.Context, logger logr.Logger, current *openbaov1alpha1.OpenBaoCluster) (recon.Result, error) {
		if current.UID != uid || current.Generation != generation || p.infra.scaleDownDecision(current) != decision {
			return recon.Result{RequeueAfter: infraRequeueShort}, nil
		}
		proposal := *p
		proposal.voters.spec.RollingTarget = target
		return proposal.publishUpgrade(ctx, logger, current)
	}
	return recon.Result{}, nil
}

func (p *poolPublication) publishUpgrade(
	ctx context.Context, logger logr.Logger, current *openbaov1alpha1.OpenBaoCluster,
) (recon.Result, error) {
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

func (p *poolPublication) publish(
	ctx context.Context, logger logr.Logger, current *openbaov1alpha1.OpenBaoCluster,
) (recon.Result, error) {
	if err := p.workload.Reconcile(ctx, logger, current, p.configContent, p.voters.spec); err != nil {
		if err := p.infra.handleVoterWorkloadError(ctx, logger, current, err); err != nil || p.change != publishPools {
			return recon.Result{}, err
		}
		resume, err := p.resumeReaderPublication(ctx, current)
		if err != nil || resume == nil {
			return recon.Result{}, err
		}
		current = resume
	}
	if p.change != publishPools {
		// Observe the voter publication before preparing a read removal.
		return recon.Result{RequeueAfter: infraRequeueShort}, nil
	}
	return p.reconcileReadPool(ctx, logger, current)
}

// AdminOps can accept a voter publication before the readers receive it.
// Finish that publication while the voter template holds a later edit.
func (p *poolPublication) resumeReaderPublication(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster,
) (*openbaov1alpha1.OpenBaoCluster, error) {
	r, reads := p.infra, p.reads
	if reads.spec.Replicas < 1 || reads.spec.SkipReconciliation || !upgrade.RollingPublicationBound(cluster.Status.Upgrade) {
		return nil, nil
	}
	live, err := r.currentScaleDownCluster(ctx, cluster, requireSameOperation)
	if err != nil {
		return nil, err
	}
	voters := &appsv1.StatefulSet{}
	key := client.ObjectKey{Namespace: live.Namespace, Name: portworkload.StableVoterStatefulSetName(live)}
	if err := r.infraReader().Get(ctx, key, voters); err != nil {
		return nil, infraReadError(err)
	}
	pub, ok := p.workload.ObserveVoterUpgrade(live, voters)
	if !ok || pub.Image != reads.spec.Image || !upgrade.MatchesRollingPublication(live, voters, pub) {
		return nil, nil
	}
	if reads.sts != nil && reads.sts.Spec.Replicas != nil && *reads.sts.Spec.Replicas == reads.spec.Replicas &&
		portworkload.ReadersMatchVoters(reads.sts, voters) {
		return nil, nil
	}
	live.Spec.Probes = portworkload.PublishedProbes(voters)
	return live, nil
}

func (p *poolPublication) reconcileReadPool(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
) (recon.Result, error) {
	r, reads := p.infra, p.reads
	retry := recon.Result{RequeueAfter: infraRequeueShort}
	if !reads.spec.SkipReconciliation {
		content, err := p.bootstrap.RenderConfig(cluster, bootstrapReadReplicaRenderOptions(cluster, p.voters.spec))
		if err != nil {
			return recon.Result{}, err
		}
		if err := p.workload.Reconcile(ctx, logger, cluster, content, reads.spec); err != nil {
			return recon.Result{}, r.mapManagerReconcileError(err)
		}
	}
	if cluster.Status.Upgrade != nil && p.voters.spec.Replicas > portworkload.RollingInputsFor(cluster).Replicas {
		// A retry can retain the published count across a reduction request.
		return retry, nil
	}
	if p.stagedRestartOrdering {
		logger.Info("Waiting for the read pool before restarting voters")
		return retry, nil
	}
	return recon.Result{}, nil
}

func samePoolSnapshot(a, b *appsv1.StatefulSet) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.UID == b.UID && a.ResourceVersion == b.ResourceVersion && b.DeletionTimestamp == nil
}
