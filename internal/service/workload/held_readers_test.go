package workload

import (
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func TestHeldReadersDuringRetarget(t *testing.T) {
	const (
		initialRevision  = "reader-original"
		original         = "example.test/bao:v2.7.2"
		target           = "example.test/b:2.7.2"
		earlier          = "example.test/a:2.7.2"
		version          = "2.7.2"
		differentVersion = "2.7.99"
	)
	for _, tt := range []struct {
		name  string
		allow bool
	}{
		{"failed pull after retarget", true},
		{"failed server launch", true},
		{"failed with conflicting registration", false},
		{"running without registration", false},
		{"restarted without evidence of failure", false},
		{"earlier unready", false},
		{"earlier unregistered", false},
		{"earlier conflicting version", false},
		{"earlier wrong owner", false},
		{"intermediate revision after retarget", true},
		{"intermediate revision without original readers", true},
		{"intermediate revision during rollback", true},
		{"no room for an intermediate revision", false},
		{"missing revision label", false},
		{"earlier image on the update revision", false},
		{"earlier has no image", false},
		{"no distinct revisions", false},
		{"stale revision observation", false},
		{"no observed current replicas", false},
		{"backoff with no exit status", false},
		{"prior successful exit", false},
		{"ready during backoff", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reads := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: "cluster-read", Namespace: "test", UID: "read-set", Generation: 3, Annotations: map[string]string{constants.AnnotationResolvedMainImage: target}},
				Spec:       appsv1.StatefulSetSpec{Replicas: ptr.To(int32(2))},
				Status:     appsv1.StatefulSetStatus{ObservedGeneration: 3, CurrentRevision: "reader-a", UpdateRevision: "reader-b", Replicas: 2, ReadyReplicas: 1, CurrentReplicas: 1, UpdatedReplicas: 1},
			}
			first := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: reads.Name + "-0", Namespace: reads.Namespace, UID: "first",
					Labels:          map[string]string{appsv1.StatefulSetRevisionLabel: reads.Status.CurrentRevision, portopenbao.LabelVersion: version},
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(reads, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}},
				Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: constants.ContainerBao, Image: earlier}}},
				Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
			}
			last := first.DeepCopy()
			last.Name, last.UID = reads.Name+"-1", "last"
			last.Spec.Containers[0].Image = target
			last.Labels = map[string]string{appsv1.StatefulSetRevisionLabel: reads.Status.UpdateRevision}
			last.Status = corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: constants.ContainerBao, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}}}}
			status := &last.Status.ContainerStatuses[0]
			switch tt.name {
			case "failed server launch", "failed with conflicting registration", "backoff with no exit status", "prior successful exit", "ready during backoff":
				// The wrapper starts, but the specified image has no bao executable.
				first.Spec.Containers[0].Image = original
				status.State.Waiting.Reason = "CrashLoopBackOff"
				status.LastTerminationState.Terminated = &corev1.ContainerStateTerminated{ExitCode: 1}
				status.RestartCount = 1
				switch tt.name {
				case "backoff with no exit status":
					status.LastTerminationState.Terminated = nil
				case "prior successful exit":
					status.LastTerminationState.Terminated.ExitCode = 0
				case "ready during backoff":
					last.Status.Conditions = first.Status.Conditions
				case "failed with conflicting registration":
					last.Labels[portopenbao.LabelVersion] = differentVersion
				}
			case "running without registration":
				first.Spec.Containers[0].Image = original
				status.State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
			case "restarted without evidence of failure":
				first.Spec.Containers[0].Image = original
				status.RestartCount = 1
			case "earlier unready":
				first.Status.Conditions = nil
			case "earlier unregistered":
				delete(first.Labels, portopenbao.LabelVersion)
			case "earlier conflicting version":
				first.Labels[portopenbao.LabelVersion] = differentVersion
			case "earlier wrong owner":
				first.OwnerReferences[0].UID = otherVoterOwner
			case "intermediate revision after retarget":
				// Reader 0 still runs the original image, reader 1 runs A and reader 2 cannot pull B.
				reads.Spec.Replicas = ptr.To(int32(3))
				reads.Status.Replicas, reads.Status.ReadyReplicas = 3, 2
				reads.Status.CurrentRevision = initialRevision
				first.Name, last.Name = reads.Name+"-1", reads.Name+"-2"
			case "intermediate revision without original readers":
				reads.Status.CurrentRevision, reads.Status.CurrentReplicas = initialRevision, 0
			case "intermediate revision during rollback":
				reads.Status.CurrentRevision = reads.Status.UpdateRevision
			case "no room for an intermediate revision":
				first.Labels[appsv1.StatefulSetRevisionLabel] = "older-reader-revision"
			case "missing revision label":
				delete(first.Labels, appsv1.StatefulSetRevisionLabel)
			case "earlier image on the update revision":
				first.Labels[appsv1.StatefulSetRevisionLabel] = reads.Status.UpdateRevision
			case "earlier has no image":
				first.Spec.Containers[0].Image = ""
			case "no distinct revisions":
				reads.Status.UpdateRevision = reads.Status.CurrentRevision
			case "no observed current replicas":
				reads.Status.CurrentReplicas = 0
			case "stale revision observation":
				reads.Status.ObservedGeneration--
			}
			builder := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(first, last)
			if *reads.Spec.Replicas == 3 {
				current := first.DeepCopy()
				current.Name, current.UID = reads.Name+"-0", "original-reader-uid"
				current.Spec.Containers[0].Image = original
				current.Labels[appsv1.StatefulSetRevisionLabel] = reads.Status.CurrentRevision
				builder.WithObjects(current)
			}
			c := builder.Build()
			m := NewManager(c, testScheme, "").WithReader(c)
			_, err := m.checkHeldReaders(t.Context(), reads, original, version)
			if tt.allow {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, portworkload.ErrVoterTemplateRolloutPending)
			}
		})
	}
}

func TestHeldReaderRegistrationBeforePodReadiness(t *testing.T) {
	const target = "example.test/bao:2.7.2"
	const version = "2.7.2"
	reads := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "bao-read", Namespace: "test", UID: "read-set", Annotations: map[string]string{constants.AnnotationResolvedMainImage: target}},
		Spec:       appsv1.StatefulSetSpec{Replicas: ptr.To(int32(1))},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: reads.Name + "-0", Namespace: reads.Namespace, UID: "reader",
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(reads, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: constants.ContainerBao, Image: target}}},
	}
	check := func() error {
		c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(pod).Build()
		_, err := NewManager(c, testScheme, "").WithReader(c).checkHeldReaders(t.Context(), reads, "original", version)
		return err
	}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: constants.ContainerBao, Ready: true,
		State:                corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
		LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}},
	}}
	require.ErrorIs(t, check(), portworkload.ErrVoterTemplateRolloutPending, "a ready container contradicts a failed launch")
	pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	pod.Labels = map[string]string{portopenbao.LabelVersion: version}
	require.NoError(t, check(), "a matching registration can precede Pod readiness")
}
