package journey

import (
	"fmt"
	"maps"
	"net"
	"regexp"
	"slices"
	"strings"

	apps "k8s.io/api/apps/v1"
	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
)

// Submit checks the live source and the actual restore request together.
// The Kubernetes Create remains a separate operation.
func (s *BackupStep) Submit(c *api.OpenBaoCluster, request *api.OpenBaoRestore) error {
	if err := s.input.CheckCurrent(c); err != nil {
		return err
	}
	if s.population == nil || s.population.generation != c.Generation {
		return fmt.Errorf("missing original Pods for the current restore target")
	}
	source := request.Spec.Source
	if c.Namespace != request.Namespace || c.Name != request.Spec.Cluster || source.Key != s.input.Key ||
		destination(source.Target) != s.input.store || request.UID != "" || s.attempts[SubmitRestore] != 0 {
		return fmt.Errorf("restore does not refer to the selected source or is a duplicate")
	}
	return s.Permit(SubmitRestore, string(c.UID))
}

// RestoreStart consumes the request watch from Create until the hold.
// Ready on a later read cannot establish readiness at preparation.
type RestoreStart struct {
	Target     types.UID
	Generation int64
	job        string
	uid        types.UID
	claim      *api.RestoreSubmissionClaim
	acquired   *metav1.Time
	holdSeen   bool
}

func (s *RestoreStart) Prepared() bool { return s.job != "" }

func checkPreparation(status api.OpenBaoRestoreStatus, generation int64) error {
	e := status.Execution
	c := meta.FindStatusCondition(status.Conditions, "RestoreConfigurationReady")
	if status.Phase != api.RestorePhaseRunning || e == nil || e.Stage != api.RestoreExecutionStagePrepared || e.JobName == "" ||
		c == nil || c.ObservedGeneration != generation || c.Status != metav1.ConditionTrue || c.Reason != "Ready" {
		return fmt.Errorf("expected current configuration readiness at restore preparation")
	}
	return nil
}

func (s *RestoreStart) Observe(r *api.OpenBaoRestore) error {
	status := r.Status
	e := status.Execution
	if r.Generation != s.Generation || status.Phase == "Failed" || status.AdministratorDisposition != "" || status.Restart != nil {
		return fmt.Errorf("unexpected restore generation, failure or release before acknowledgement")
	}
	if !s.Prepared() {
		if e == nil && status.Phase != api.RestorePhaseRunning && status.Phase != "Unknown" && status.SubmissionClaim == nil {
			return nil
		}
		if err := checkPreparation(status, s.Generation); err != nil {
			return err
		}
		s.job = e.JobName
	}
	if e == nil || e.TargetUID != s.Target || e.OperationID != string(r.UID) || e.JobName != s.job || (s.uid != "" && s.uid != e.JobUID) ||
		(s.claim != nil && !equality.Semantic.DeepEqual(s.claim, status.SubmissionClaim)) {
		return fmt.Errorf("restore target, Job or claim changed before recovery")
	}
	if e.Stage == "Prepared" && (e.TerminalResult != "" || e.TerminalObservedAt != nil || e.JobUID != "") {
		return fmt.Errorf("restore already has a Job or terminal result at preparation")
	}
	if s.claim == nil && status.SubmissionClaim != nil {
		if status.Phase != api.RestorePhaseRunning || e.Stage != api.RestoreExecutionStageCreated || e.JobUID == "" {
			return fmt.Errorf("first restore claim lacks a running, created Job")
		}
		s.claim = status.SubmissionClaim.DeepCopy()
	}
	s.uid = e.JobUID
	return nil
}

// ObserveReservation follows one target from preparation to
// recovery. Preparation can precede the hold. Once installed, the hold must
// remain in place even if the request watch is further ahead.
func (s *RestoreStart) ObserveReservation(c *api.OpenBaoCluster, request *api.OpenBaoRestore) error {
	if c.UID != s.Target || c.DeletionTimestamp != nil || c.Name != request.Spec.Cluster || c.Namespace != request.Namespace ||
		!restoreLock(c.Status.OperationLock, request, s.acquired) {
		return fmt.Errorf("lost restore reservation on %s before recovery", c.Name)
	}
	if s.acquired == nil {
		s.acquired = c.Status.OperationLock.AcquiredAt.DeepCopy()
	}
	hold := c.Annotations["openbao.org/restore-hold"]
	if hold == "" && !s.holdSeen {
		return nil
	}
	if hold != string(request.UID) {
		return fmt.Errorf("lost or changed restore hold on %s before recovery", c.Name)
	}
	s.holdSeen = true
	return nil
}

func restoreLock(lock *api.OperationLockStatus, request *api.OpenBaoRestore, acquired *metav1.Time) bool {
	return lock != nil && lock.Operation == "Restore" && request.UID != "" && lock.RequestUID == request.UID &&
		lock.Holder == "openbaorestore/"+request.Name && !lock.AcquiredAt.IsZero() &&
		(acquired == nil || acquired.Equal(lock.AcquiredAt))
}

// CheckRestoreExecutor binds the held restore to the uploaded bytes and the
// original target process. Pass the namespace Pod list and the pre-restore
// target Pod. A successful executor does not prove snapshot application.
func (a Artifact) CheckRestoreExecutor(request *api.OpenBaoRestore, job *batch.Job, pods []core.Pod, target *core.Pod) error {
	if request == nil || job == nil || target == nil || !a.complete() {
		return fmt.Errorf("missing restore request, Job, target Pod or backup evidence")
	}
	if err := a.checkRestoreJob(request, job); err != nil {
		return err
	}
	e := request.Status.Execution
	if request.Status.Phase != api.RestorePhaseUnknown || e.Stage != api.RestoreExecutionStageUnknown ||
		e.TerminalResult != api.RestoreExecutionResultSucceeded || e.TerminalObservedAt.IsZero() {
		return fmt.Errorf("restore %s lacks a successful terminal receipt at Unknown", request.Name)
	}
	claim := request.Status.SubmissionClaim
	if claim == nil || claim.ClaimedAt.IsZero() || claim.PodUID == "" || claim.PodUID == target.UID {
		return fmt.Errorf("restore %s lacks a distinct executor claim", request.Name)
	}
	source, summary := request.Spec.Source, a.Summary
	if source.Key != a.Key || request.Status.SnapshotKey != a.Key || destination(source.Target) != a.store ||
		claim.Digest != summary.Digest || claim.Size != summary.Size {
		return fmt.Errorf("restore %s did not stage the recorded backup object", request.Name)
	}
	if (source.ExpectedDigest != "" && source.ExpectedDigest != summary.Digest) ||
		(source.ExpectedSize != 0 && source.ExpectedSize != summary.Size) ||
		(source.ExpectedClusterID != "" && source.ExpectedClusterID != summary.ClusterID) ||
		(source.ExpectedVersion != "" && source.ExpectedVersion != summary.Version) {
		return fmt.Errorf("restore %s source expectations differ from the backup", request.Name)
	}
	if err := checkRestoreTarget(request.Namespace, claim, target); err != nil {
		return err
	}
	return a.checkClaimant(job, pods, claim.PodUID)
}

func (a Artifact) checkRestoreJob(request *api.OpenBaoRestore, job *batch.Job) error {
	e := request.Status.Execution
	if request.UID == "" || request.Name == "" || request.Namespace == "" || request.Spec.Cluster == "" ||
		e == nil || e.TargetUID != a.ClusterUID || e.OperationID != string(request.UID) ||
		job.UID == "" || job.UID != e.JobUID || job.Name == "" || job.Name != e.JobName || job.Namespace != request.Namespace {
		return fmt.Errorf("restore %s does not identify this cluster and Job", request.Name)
	}
	owner := metav1.GetControllerOfNoCopy(job)
	if owner == nil || owner.APIVersion != api.GroupVersion.String() || owner.Kind != "OpenBaoRestore" ||
		owner.Name != request.Name || owner.UID != request.UID || job.Annotations["openbao.org/owner-uid"] != string(request.UID) ||
		job.Annotations["openbao.org/restore-execution-id"] != e.OperationID ||
		job.Labels["openbao.org/component"] != restoreContainer || job.Labels["openbao.org/cluster"] != request.Spec.Cluster {
		return fmt.Errorf("job %s does not belong to restore %s", job.Name, request.Name)
	}
	if !singleSuccess(job) {
		return fmt.Errorf("expected a single successful execution of restore Job %s", job.Name)
	}
	return nil
}

func (a Artifact) checkClaimant(job *batch.Job, pods []core.Pod, uid types.UID) error {
	pod, _, err := finishedExecutor(job, pods, restoreContainer, 0)
	if err != nil {
		return err
	}
	if pod.UID != uid {
		return fmt.Errorf("restore Job %s ran on a different Pod from its claimant", job.Name)
	}
	return a.store.checkExecutor(job, pod, restoreContainer, a.Key)
}

var runtimeContainerID = regexp.MustCompile(`^[a-zA-Z0-9._-]+://[^[:space:]/]+$`)

func checkRestoreTarget(namespace string, claim *api.RestoreSubmissionClaim, target *core.Pod) error {
	if target.Namespace != namespace || target.Name == "" || target.Name != claim.TargetPodName ||
		target.UID == "" || target.UID != claim.TargetPodUID || target.DeletionTimestamp != nil ||
		target.Status.Phase != core.PodRunning || net.ParseIP(target.Status.PodIP) == nil || target.Status.PodIP != claim.TargetPodIP {
		return fmt.Errorf("restore claim does not identify the original target Pod %s", target.Name)
	}
	status := singleContainerStatus(target, "openbao")
	if status == nil || status.State.Running == nil || status.State.Terminated != nil || status.State.Waiting != nil ||
		status.ContainerID != claim.TargetContainerID || !runtimeContainerID.MatchString(status.ContainerID) {
		return fmt.Errorf("restore claim does not identify the original openbao container on Pod %s", target.Name)
	}
	return nil
}

// Recovery verifies the two independent histories of an existing target.
// Resource versions order observations of one object only. The caller takes
// live reads at the boundaries between authorization, restart and release.
type Recovery struct {
	population                 *RestartPods
	held                       *api.OpenBaoRestore
	acquired                   *metav1.Time
	generation                 int64
	acknowledged, intent       bool
	complete                   *metav1.Time
	resumed, cleared, unlocked bool
}

// Hold pins the successful executor and the original population. Check the
// voter and reader identities before Create, again while held and at Resume.
func (s *BackupStep) Hold(request *api.OpenBaoRestore, c *api.OpenBaoCluster, job *batch.Job, pods []core.Pod) (*Recovery, error) {
	population := s.population
	if s.recovery != nil || s.attempts[SubmitRestore] != 1 || population == nil || request == nil || request.Status.SubmissionClaim == nil {
		return nil, fmt.Errorf("expected a single submitted restore and its original Pods")
	}
	target := population.voters[request.Status.SubmissionClaim.TargetPodName]
	if target == nil {
		return nil, fmt.Errorf("restore claim does not identify an original voter")
	}
	if err := s.input.CheckRestoreExecutor(request, job, pods, target); err != nil {
		return nil, err
	}
	if err := s.input.CheckCurrent(c); err != nil {
		return nil, err
	}
	if c.Status.OperationLock == nil || c.Status.OperationLock.AcquiredAt.IsZero() {
		return nil, fmt.Errorf("missing restore reservation")
	}
	r := &Recovery{held: request.DeepCopy(), generation: c.Generation, population: population, acquired: c.Status.OperationLock.AcquiredAt.DeepCopy()}
	if err := r.ObserveRequest(request); err != nil {
		return nil, err
	}
	if err := r.ObserveCluster(c); err != nil {
		return nil, err
	}
	s.recovery = r
	return r, nil
}

// ObserveCluster accepts the operator's two-step release. It removes the
// hold in a metadata write. A subsequent status write releases the lock.
func (r *Recovery) ObserveCluster(c *api.OpenBaoCluster) error {
	if c.Generation != r.generation || c.UID != r.held.Status.Execution.TargetUID || c.DeletionTimestamp != nil || c.Name != r.held.Spec.Cluster || c.Namespace != r.held.Namespace {
		return fmt.Errorf("lost restore target identity")
	}
	hold := c.Annotations["openbao.org/restore-hold"]
	if hold == "" && r.complete != nil {
		if !r.cleared && c.Status.OperationLock == nil {
			return fmt.Errorf("missing hold removal under the original lock")
		}
		r.cleared = true
	}
	if !r.cleared && hold != string(r.held.UID) || r.cleared && hold != "" {
		return fmt.Errorf("restore hold lost, changed or reacquired on %s", c.Name)
	}
	lock := c.Status.OperationLock
	if r.cleared && lock == nil {
		r.unlocked = true
		return nil
	}
	if r.unlocked || !restoreLock(lock, r.held, r.acquired) {
		return fmt.Errorf("restore reservation lost or changed on %s", c.Name)
	}
	return nil
}

// ObserveRequest keeps the unconfirmed application outcome separate from
// the operator's permission to manage the target again.
func (r *Recovery) ObserveRequest(current *api.OpenBaoRestore) error {
	prior, status := r.held, current.Status
	if current.UID != prior.UID || current.Generation != prior.Generation || current.DeletionTimestamp != nil ||
		status.Phase != "Unknown" || status.SnapshotKey != prior.Status.SnapshotKey ||
		!equality.Semantic.DeepEqual(status.Execution, prior.Status.Execution) ||
		!equality.Semantic.DeepEqual(status.SubmissionClaim, prior.Status.SubmissionClaim) {
		return fmt.Errorf("restore request, executor or staged claim changed during recovery")
	}
	outcome := meta.FindStatusCondition(status.Conditions, "RestoreComplete")
	release := meta.FindStatusCondition(status.Conditions, "RecoveryReleased")
	if outcome == nil || outcome.Status != metav1.ConditionUnknown || outcome.ObservedGeneration != current.Generation ||
		release == nil || release.ObservedGeneration != current.Generation {
		return fmt.Errorf("missing current Unknown outcome or release condition")
	}
	completedBefore := r.RestartComplete()
	if err := r.observeRestart(current); err != nil {
		return err
	}
	if status.AdministratorDisposition == "" && !r.resumed && release.Status == metav1.ConditionFalse {
		return nil
	}
	if !completedBefore || status.AdministratorDisposition != "Resume" || release.Status != metav1.ConditionTrue ||
		release.Reason != "Resumed" || status.CompletionTime.IsZero() {
		return fmt.Errorf("missing or premature recovery disposition")
	}
	r.resumed = true
	return nil
}

func (r *Recovery) observeRestart(current *api.OpenBaoRestore) error {
	ack := current.Annotations["openbao.org/restore-acknowledge"]
	restart := current.Status.Restart
	if !r.acknowledged {
		if ack != "" || restart != nil {
			return fmt.Errorf("managed restart before acknowledgement")
		}
		return nil
	}
	if ack != string(r.held.UID)+"/Resume" && (!r.intent || ack != "") {
		return fmt.Errorf("lost operation-bound Resume before restart authorization")
	}
	if restart == nil {
		if r.intent {
			return fmt.Errorf("restart intent disappeared")
		}
		return nil
	}
	expected := maps.Clone(r.population.original)
	for _, pod := range restart.Pods {
		if pod.Name == "" || expected[pod.Name] != pod {
			return fmt.Errorf("unexpected restart identity %q", pod.Name)
		}
		delete(expected, pod.Name)
	}
	if len(expected) != 0 {
		return fmt.Errorf("restart intent omitted %d original Pods", len(expected))
	}
	if !r.intent && restart.CompletedAt != nil {
		return fmt.Errorf("missing restart intent before completion")
	}
	r.intent = true
	if r.complete != nil && !r.complete.Equal(restart.CompletedAt) {
		return fmt.Errorf("restart completion disappeared or changed")
	}
	if restart.CompletedAt != nil {
		if restart.CompletedAt.IsZero() {
			return fmt.Errorf("missing restart completion time")
		}
		r.complete = restart.CompletedAt.DeepCopy()
	}
	return nil
}

// CheckReleaseOrder runs after a live target read following a request read.
// Intermediate watch events can still show the original lock.
func (r *Recovery) CheckReleaseOrder() error {
	if r.resumed && !r.unlocked {
		return fmt.Errorf("restore reported Resume before releasing the target")
	}
	return nil
}

// ResumeSent follows the single UID- and version-guarded acknowledgement.
func (r *Recovery) ResumeSent()           { r.acknowledged = true }
func (r *Recovery) RestartRecorded() bool { return r.intent }
func (r *Recovery) RestartComplete() bool { return r.complete != nil }
func (r *Recovery) StillHeld() bool       { return !r.cleared }
func (r *Recovery) Released() bool        { return r.unlocked && r.resumed }

// RestartPods follows one continuous namespace watch. The operator can
// choose any ordinal. It must finish one replacement before deleting another.
type RestartPods struct {
	verified     bool
	generation   int64
	original     map[string]api.RestoreRestartPod
	voters       map[string]*core.Pod
	voterSet     types.UID
	namespace    string
	changing     string
	removed      bool
	replacements map[string]types.UID
	unready      map[string]bool
}

// ObserveOriginal pins the population before Create. A later LIST can check
// ownership and readiness but cannot supply the process named by the claim.
func (s *BackupStep) ObserveOriginal(source *api.OpenBaoCluster, sets []apps.StatefulSet, pods []core.Pod) (*RestartPods, error) {
	current, err := captureRestartPods(source, sets, pods)
	if err != nil {
		return nil, err
	}
	if original := s.population; original != nil {
		if current.generation != original.generation || !maps.Equal(current.original, original.original) {
			return nil, fmt.Errorf("restore target generation or original Pods changed")
		}
		return original, nil
	}
	if s.attempts[SubmitRestore] != 0 {
		return nil, fmt.Errorf("missing restore population before Create")
	}
	current.voters = make(map[string]*core.Pod)
	for i := range pods {
		pod := &pods[i]
		if member, ok := current.original[pod.Name]; ok && member.StatefulSetUID == current.voterSet && member.UID == pod.UID {
			current.voters[pod.Name] = pod.DeepCopy()
		}
	}
	if s.contract.id == S3Restore {
		if err := current.checkS3Voters(source, pods); err != nil {
			return nil, err
		}
	}
	s.population = current
	return current, nil
}

// The S3 fixture also checks the voter selector. Owner references alone
// cannot detect a reader or another Pod that advertises the voter labels.
func (p *RestartPods) checkS3Voters(source *api.OpenBaoCluster, pods []core.Pod) error {
	if source.Spec.Replicas != 3 || source.Spec.ReadReplicas == nil || source.Spec.ReadReplicas.Replicas != 1 {
		return fmt.Errorf("expected three voters and one reader before the S3 restore")
	}
	missing := maps.Clone(p.voters)
	for i := range pods {
		pod := &pods[i]
		if pod.Labels["openbao.org/cluster"] != source.Name || pod.Labels["openbao.org/workload-pool"] != "voter" {
			continue
		}
		original := missing[pod.Name]
		if original == nil || original.UID != pod.UID || pod.DeletionTimestamp != nil {
			return fmt.Errorf("unexpected voter label on Pod %s", pod.Name)
		}
		delete(missing, pod.Name)
	}
	if len(missing) != 0 {
		return fmt.Errorf("missing voter labels on %d original Pods", len(missing))
	}
	return nil
}

func captureRestartPods(source *api.OpenBaoCluster, sets []apps.StatefulSet, pods []core.Pod) (*RestartPods, error) {
	pools := map[string]int32{source.Name: source.Spec.Replicas}
	if read := source.Spec.ReadReplicas; read != nil && read.Replicas > 0 {
		pools[source.Name+"-read"] = read.Replicas
	}
	p := &RestartPods{namespace: source.Namespace, generation: source.Generation, original: map[string]api.RestoreRestartPod{}, replacements: map[string]types.UID{}, unready: map[string]bool{}}
	expected := map[string]types.UID{}
	for i := range sets {
		set := &sets[i]
		count, ok := pools[set.Name]
		if !ok {
			continue
		}
		owner := metav1.GetControllerOfNoCopy(set)
		if source.UID == "" || set.UID == "" || set.Namespace != source.Namespace || set.DeletionTimestamp != nil || owner == nil ||
			owner.UID != source.UID || owner.Kind != "OpenBaoCluster" || owner.Name != source.Name || set.Spec.Replicas == nil || *set.Spec.Replicas != count {
			return nil, fmt.Errorf("unverified restore pool %s", set.Name)
		}
		if set.Name == source.Name {
			p.voterSet = set.UID
		}
		for n := int32(0); n < count; n++ {
			expected[fmt.Sprintf("%s-%d", set.Name, n)] = set.UID
		}
		delete(pools, set.Name)
	}
	for i := range pods {
		pod := &pods[i]
		uid, ok := expected[pod.Name]
		if !ok {
			continue
		}
		if !p.owned(pod, uid) || pod.DeletionTimestamp != nil {
			return nil, fmt.Errorf("lost original restore Pod %s", pod.Name)
		}
		p.original[pod.Name] = api.RestoreRestartPod{Name: pod.Name, UID: pod.UID, StatefulSetUID: uid}
		delete(expected, pod.Name)
	}
	if len(pools) != 0 || len(expected) != 0 || len(p.original) == 0 {
		return nil, fmt.Errorf("incomplete restore population on %s", source.Name)
	}
	return p, nil
}

func (p *RestartPods) owned(pod *core.Pod, set types.UID) bool {
	owner := metav1.GetControllerOfNoCopy(pod)
	return pod.UID != "" && pod.Namespace == p.namespace && owner != nil && owner.Kind == "StatefulSet" && owner.UID == set &&
		owner.Name != "" && strings.LastIndexByte(pod.Name, '-') == len(owner.Name) && strings.HasPrefix(pod.Name, owner.Name+"-")
}

// A peer may temporarily lose readiness while the controller waits.
// Check availability when the next deletion starts and again at release.
func (p *RestartPods) recordReadiness(pod *core.Pod) {
	ready := pod.Status.Phase == core.PodRunning && slices.ContainsFunc(pod.Status.Conditions, func(c core.PodCondition) bool {
		return c.Type == core.PodReady && c.Status == core.ConditionTrue
	})
	if ready {
		delete(p.unready, pod.Name)
	} else {
		p.unready[pod.Name] = true
	}
}

func (p *RestartPods) Observe(pod *core.Pod, deleted bool) error {
	original, tracked := p.original[pod.Name]
	if !tracked {
		return nil
	}
	if !p.owned(pod, original.StatefulSetUID) {
		return fmt.Errorf("changed owner of restore Pod %s", pod.Name)
	}
	replacement := p.replacements[pod.Name]
	if pod.UID == original.UID {
		if replacement != "" || (p.changing == pod.Name && p.removed) {
			return fmt.Errorf("original Pod %s reappeared", pod.Name)
		}
		if pod.DeletionTimestamp == nil && !deleted {
			p.recordReadiness(pod)
			return nil
		}
		if p.changing == "" && len(p.unready) != 0 {
			return fmt.Errorf("deletion of %s began with an unready restore population", pod.Name)
		}
		if pod.Annotations["openbao.org/maintenance"] != "true" || (p.changing != "" && p.changing != pod.Name) {
			return fmt.Errorf("unmarked or concurrent deletion of restore Pod %s", pod.Name)
		}
		p.changing, p.removed = pod.Name, deleted
		return nil
	}
	if deleted || pod.DeletionTimestamp != nil || (replacement != "" && replacement != pod.UID) {
		return fmt.Errorf("lost replacement Pod %s", pod.Name)
	}

	if replacement == "" {
		if p.changing != pod.Name || !p.removed {
			return fmt.Errorf("missing original deletion for %s", pod.Name)
		}
		p.replacements[pod.Name] = pod.UID
	}
	p.recordReadiness(pod)
	if !p.unready[pod.Name] && p.changing == pod.Name {
		p.changing, p.removed = "", false
	}
	return nil
}

func (p *RestartPods) Ready() bool {
	return p.changing == "" && len(p.unready) == 0 && len(p.original) > 0 && len(p.replacements) == len(p.original)
}

// CheckReady pins the same replacement UIDs through the release read.
func (p *RestartPods) CheckReady(pods []core.Pod) error {
	if !p.Ready() {
		return fmt.Errorf("replacement watch incomplete")
	}
	remaining := maps.Clone(p.replacements)
	for i := range pods {
		pod := &pods[i]
		if _, ok := remaining[pod.Name]; ok {
			if err := p.Observe(pod, false); err != nil {
				return err
			}
			delete(remaining, pod.Name)
		}
	}
	if len(remaining) != 0 || !p.Ready() {
		return fmt.Errorf("restore population changed or lost readiness during release")
	}
	p.verified = true
	return nil
}
