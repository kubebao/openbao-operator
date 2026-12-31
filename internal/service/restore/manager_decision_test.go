package restore

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/kube"
)

func TestDecideRestore(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		state       restoreState
		want        restoreDecisionKind
		wantMessage string
	}{
		{
			name:        "reports failures before committing the Job",
			state:       restoreState{executionStage: openbaov1alpha1.RestoreExecutionStagePrepared, failureMessage: "target disappeared"},
			want:        restoreDecisionFailRestore,
			wantMessage: "target disappeared",
		},
		{
			name: "marks unknown on observed safety issue before stage routing",
			state: restoreState{
				executionStage: openbaov1alpha1.RestoreExecutionStagePrepared,
				unknownMessage: "identity mismatch",
			},
			want:        restoreDecisionMarkUnknown,
			wantMessage: "identity mismatch",
		},
		{
			name:  "adopts legacy job before stage routing",
			state: restoreState{legacy: true},
			want:  restoreDecisionAdoptLegacyJob,
		},
		{
			name:  "creates prepared execution",
			state: restoreState{executionStage: openbaov1alpha1.RestoreExecutionStagePrepared},
			want:  restoreDecisionCreateJob,
		},
		{
			name: "records committed job before terminal handling",
			state: restoreState{
				executionStage: openbaov1alpha1.RestoreExecutionStageCommitted,
				jobTerminal:    batchv1.JobComplete,
			},
			want: restoreDecisionRecordCreatedReceipt,
		},
		{
			name: "polls running created job",
			state: restoreState{
				executionStage: openbaov1alpha1.RestoreExecutionStageCreated,
				jobTerminal:    "",
			},
			want: restoreDecisionPollJob,
		},
		{
			name: "records successful created job",
			state: restoreState{
				executionStage: openbaov1alpha1.RestoreExecutionStageCreated,
				jobTerminal:    batchv1.JobComplete,
			},
			want: restoreDecisionRecordSucceededJob,
		},
		{
			name: "records failed created job",
			state: restoreState{
				executionStage: openbaov1alpha1.RestoreExecutionStageCreated,
				jobTerminal:    batchv1.JobFailed,
			},
			want: restoreDecisionRecordFailedJob,
		},
		{
			name: "uses the successful terminal receipt",
			state: restoreState{
				executionStage: openbaov1alpha1.RestoreExecutionStageTerminalObserved,
				terminalResult: openbaov1alpha1.RestoreExecutionResultSucceeded,
			},
			want: restoreDecisionFinishTerminal,
		},
		{
			name: "uses the failed terminal receipt",
			state: restoreState{
				executionStage: openbaov1alpha1.RestoreExecutionStageTerminalObserved,
				terminalResult: openbaov1alpha1.RestoreExecutionResultFailed,
			},
			want: restoreDecisionFinishTerminal,
		},
		{
			name:        "marks unknown for missing terminal result",
			state:       restoreState{executionStage: openbaov1alpha1.RestoreExecutionStageTerminalObserved},
			want:        restoreDecisionMarkUnknown,
			wantMessage: "unsupported result",
		},
		{
			name: "marks unknown for unsupported terminal result",
			state: restoreState{
				executionStage: openbaov1alpha1.RestoreExecutionStageTerminalObserved,
				terminalResult: "Other",
			},
			want:        restoreDecisionMarkUnknown,
			wantMessage: "unsupported result",
		},
		{
			name: "completes restore after follow through",
			state: restoreState{
				executionStage: openbaov1alpha1.RestoreExecutionStageFollowThroughComplete,
			},
			want: restoreDecisionCompleteRestore,
		},
		{
			name: "idles for unknown execution",
			state: restoreState{
				executionStage: openbaov1alpha1.RestoreExecutionStageUnknown,
			},
			want: restoreDecisionIdle,
		},
		{
			name: "marks unknown for unsupported stage",
			state: restoreState{
				executionStage: "Other",
			},
			want:        restoreDecisionMarkUnknown,
			wantMessage: "unsupported stage",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			decision := decideRestore(test.state)
			if decision.kind != test.want {
				t.Fatalf("decision kind = %d, want %d", decision.kind, test.want)
			}
			if test.wantMessage != "" && !strings.Contains(decision.message, test.wantMessage) {
				t.Fatalf("decision message = %q, want substring %q", decision.message, test.wantMessage)
			}
		})
	}
}

func newRestoreTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()

	scheme := runtime.NewScheme()
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, batchv1.AddToScheme(scheme))
	return scheme
}

func newRunningRestoreForObservation() *openbaov1alpha1.OpenBaoRestore {
	return &openbaov1alpha1.OpenBaoRestore{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "observation-restore",
			Namespace: "default",
			UID:       types.UID("observation-restore-uid"),
		},
		Spec: openbaov1alpha1.OpenBaoRestoreSpec{Cluster: "observation-cluster"},
		Status: openbaov1alpha1.OpenBaoRestoreStatus{
			Phase: openbaov1alpha1.RestorePhaseRunning,
		},
	}
}

func newRestoreObservationCluster(restore *openbaov1alpha1.OpenBaoRestore) *openbaov1alpha1.OpenBaoCluster {
	return &openbaov1alpha1.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{
		Name:      restore.Spec.Cluster,
		Namespace: restore.Namespace,
		UID:       types.UID("observation-cluster-uid"),
	}}
}

func restoreWithCreatedJob() (*openbaov1alpha1.OpenBaoRestore, *batchv1.Job) {
	restore := newRunningRestoreForObservation()
	restore.Status.Execution = newRestoreExecutionStatus(restore)
	restore.Status.Execution.Stage = openbaov1alpha1.RestoreExecutionStageCreated
	job := managedRestoreJobForRestore(&batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name:      restore.Status.Execution.JobName,
		Namespace: restore.Namespace,
		UID:       types.UID("restore-job-uid"),
	}}, restore)
	job.Annotations[restoreExecutionIDAnnotation] = restore.Status.Execution.OperationID
	restore.Status.Execution.JobUID = job.UID
	return restore, job
}

func observeForDecision(t *testing.T, request *openbaov1alpha1.OpenBaoRestore, objects ...client.Object) restoreObservation {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(newRestoreTestScheme(t)).
		WithObjects(newRestoreObservationCluster(request), request).WithObjects(objects...).Build()
	manager := &Manager{reader: c}
	before := request.DeepCopy()
	observed, err := manager.observeRestore(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, before, request, "observing must not mutate the restore request")
	return observed
}

func TestObserveRestore_DoesNotMutateRestore(t *testing.T) {
	t.Parallel()
	request, job := restoreWithCreatedJob()
	observed := observeForDecision(t, request, job)
	require.NotNil(t, observed.job)
	require.Equal(t, job.Name, observed.job.Name)
	require.Empty(t, observed.state.jobTerminal)
	require.Equal(t, restoreDecisionPollJob, decideRestore(observed.state).kind)
}

func TestObserveRestore_LegacyJobDefersAdoption(t *testing.T) {
	t.Parallel()
	restore := newRunningRestoreForObservation()
	job := managedRestoreJobForRestore(&batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name:      restoreJobName(restore),
		Namespace: restore.Namespace,
		UID:       types.UID("legacy-restore-job-uid"),
	}}, restore)
	observed := observeForDecision(t, restore, job)
	require.Nil(t, restore.Status.Execution)
	require.True(t, observed.state.legacy)
	require.Equal(t, restoreDecisionAdoptLegacyJob, decideRestore(observed.state).kind)
}

func TestObserveRestore_MissingCommittedJobBlocksRecreation(t *testing.T) {
	t.Parallel()
	request := newRunningRestoreForObservation()
	request.Status.Execution = newRestoreExecutionStatus(request)
	request.Status.Execution.Stage = openbaov1alpha1.RestoreExecutionStageCommitted
	decision := decideRestore(observeForDecision(t, request).state)
	require.Equal(t, restoreDecisionMarkUnknown, decision.kind)
	require.Contains(t, decision.message, "operator will not recreate it")
}

func TestClassifyRestoreJob_RequiresTerminalConditions(t *testing.T) {
	t.Parallel()
	one, zero := int32(1), int32(0)
	complete := batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}
	failed := batchv1.JobCondition{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}
	criteriaMet := batchv1.JobCondition{Type: batchv1.JobSuccessCriteriaMet, Status: corev1.ConditionTrue}
	failureTarget := batchv1.JobCondition{Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue}
	notComplete := batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionFalse}
	uncertain := batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionUnknown}
	conditions := func(items ...batchv1.JobCondition) batchv1.JobStatus { return batchv1.JobStatus{Conditions: items} }
	for _, tt := range []struct {
		name      string
		status    batchv1.JobStatus
		condition batchv1.JobConditionType
		want      restoreDecisionKind
	}{
		{"empty", batchv1.JobStatus{}, "", restoreDecisionPollJob},
		{"succeeded counter", batchv1.JobStatus{Succeeded: 1}, "", restoreDecisionPollJob},
		{"failed counter", batchv1.JobStatus{Failed: 1}, "", restoreDecisionPollJob},
		{"failed pod and active replacement", batchv1.JobStatus{Failed: 1, Active: 1}, "", restoreDecisionPollJob},
		{"success criteria met", conditions(criteriaMet), "", restoreDecisionPollJob},
		{"failure target", conditions(failureTarget), "", restoreDecisionPollJob},
		{"false condition", conditions(notComplete), "", restoreDecisionPollJob},
		{"complete", batchv1.JobStatus{Succeeded: 1, Failed: 1, Conditions: []batchv1.JobCondition{complete}}, batchv1.JobComplete, restoreDecisionRecordSucceededJob},
		{"failed", conditions(failed), batchv1.JobFailed, restoreDecisionRecordFailedJob},
		{"conflicting terminal conditions", conditions(complete, failed), "", restoreDecisionPollJob},
		{"complete with active pod", batchv1.JobStatus{Active: 1, Conditions: []batchv1.JobCondition{complete}}, "", restoreDecisionPollJob},
		{"failed with terminating pod", batchv1.JobStatus{Terminating: &one, Conditions: []batchv1.JobCondition{failed}}, "", restoreDecisionPollJob},
		{"duplicate completion", conditions(complete, complete), batchv1.JobComplete, restoreDecisionRecordSucceededJob},
		{"duplicate failure", conditions(failed, failed), batchv1.JobFailed, restoreDecisionRecordFailedJob},
		{"failure then completion", conditions(failed, complete), "", restoreDecisionPollJob},
		{"unknown condition", conditions(uncertain), "", restoreDecisionPollJob},
		{"no terminating Pods", batchv1.JobStatus{Terminating: &zero, Conditions: []batchv1.JobCondition{complete}}, batchv1.JobComplete, restoreDecisionRecordSucceededJob},
		{"complete with failure target", conditions(complete, failureTarget), batchv1.JobComplete, restoreDecisionRecordSucceededJob},
		{"failed with success criteria", conditions(failed, criteriaMet), batchv1.JobFailed, restoreDecisionRecordFailedJob},
	} {
		t.Run(tt.name, func(t *testing.T) {
			request, job := restoreWithCreatedJob()
			job.Status = tt.status
			observed := observeForDecision(t, request, job)
			require.NotNil(t, observed.job)
			require.Equal(t, job.UID, observed.job.UID)
			require.Empty(t, observed.state.failureMessage)
			require.Empty(t, observed.state.unknownMessage)
			require.Equal(t, tt.condition, observed.state.jobTerminal)
			require.Equal(t, tt.want, decideRestore(observed.state).kind)
		})
	}
	require.Empty(t, kube.JobTerminalCondition(nil))
}

func TestObserveRestoreWaitsForExecutor(t *testing.T) {
	t.Parallel()
	request, job := restoreWithCreatedJob()
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	pod := stoppedRestoreExecutor()
	pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))}
	stopped := pod.DeepCopy()
	pod.Status.Phase = corev1.PodRunning
	pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	wait := observeForDecision(t, request, job, pod)
	require.Empty(t, wait.state.jobTerminal)
	require.Contains(t, wait.state.waitMessage, "Waiting for restore executor Pod "+pod.Name)
	require.Equal(t, restoreDecisionPollJob, decideRestore(wait.state).kind)
	done := observeForDecision(t, request, job, stopped)
	require.Equal(t, batchv1.JobComplete, done.state.jobTerminal)
	require.Equal(t, restoreDecisionRecordSucceededJob, decideRestore(done.state).kind)
}
