package openbaocluster

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"

	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
)

func TestApplyReadFirstRestartOrdering_StagesVoterRestartUntilReadPoolConverges(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Replicas: 3,
			Runtime: &openbaov1alpha1.RuntimeConfig{
				RestartAt: "2026-04-19T12:00:00Z",
			},
			ReadReplicas: &openbaov1alpha1.ReadReplicaConfig{
				Replicas: 2,
			},
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			Initialized: true,
		},
	}

	voterSpec := workloadsvc.StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: 3}
	readSpec := workloadsvc.StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolReadReplica, Replicas: 2}

	currentVoter := &appsv1.StatefulSet{
		Spec: appsv1.StatefulSetSpec{
			Template: restartTemplate("2026-04-18T00:00:00Z"),
		},
	}
	currentRead := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Generation: 2},
		Spec: appsv1.StatefulSetSpec{
			Template: restartTemplate("2026-04-19T12:00:00Z"),
		},
		Status: appsv1.StatefulSetStatus{
			ObservedGeneration: 2,
			ReadyReplicas:      1,
			UpdatedReplicas:    1,
			CurrentReplicas:    1,
			CurrentRevision:    "rev-a",
			UpdateRevision:     "rev-b",
		},
	}

	voters := guardedStatefulSet{sts: currentVoter, spec: voterSpec}
	reads := guardedStatefulSet{sts: currentRead, spec: readSpec}
	staged := applyReadFirstRestartOrdering(cluster, &voters, &reads)
	if !staged {
		t.Fatal("expected voter restart to be staged behind read-pool convergence")
	}
	if voters.spec.RestartAt == nil || *voters.spec.RestartAt != "2026-04-18T00:00:00Z" {
		t.Fatalf("voter restartAt = %v, want preserved current value", voters.spec.RestartAt)
	}
	if reads.spec.RestartAt == nil || *reads.spec.RestartAt != "2026-04-19T12:00:00Z" {
		t.Fatalf("read restartAt = %v, want desired value", reads.spec.RestartAt)
	}
}

func TestApplyReadFirstRestartOrdering_AllowsVoterRestartAfterReadPoolConverges(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Replicas: 3,
			Runtime: &openbaov1alpha1.RuntimeConfig{
				RestartAt: "2026-04-19T12:00:00Z",
			},
			ReadReplicas: &openbaov1alpha1.ReadReplicaConfig{
				Replicas: 2,
			},
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			Initialized: true,
		},
	}

	voterSpec := workloadsvc.StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: 3}
	readSpec := workloadsvc.StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolReadReplica, Replicas: 2}

	currentVoter := &appsv1.StatefulSet{
		Spec: appsv1.StatefulSetSpec{
			Template: restartTemplate("2026-04-18T00:00:00Z"),
		},
	}
	currentRead := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Generation: 2},
		Spec: appsv1.StatefulSetSpec{
			Template: restartTemplate("2026-04-19T12:00:00Z"),
		},
		Status: appsv1.StatefulSetStatus{
			ObservedGeneration: 2,
			ReadyReplicas:      2,
			UpdatedReplicas:    2,
			CurrentReplicas:    2,
			CurrentRevision:    "rev-b",
			UpdateRevision:     "rev-b",
		},
	}

	voters := guardedStatefulSet{sts: currentVoter, spec: voterSpec}
	reads := guardedStatefulSet{sts: currentRead, spec: readSpec}
	staged := applyReadFirstRestartOrdering(cluster, &voters, &reads)
	if staged {
		t.Fatal("expected voter restart ordering to be complete once read pool converges")
	}
	if voters.spec.RestartAt == nil || *voters.spec.RestartAt != "2026-04-19T12:00:00Z" {
		t.Fatalf("voter restartAt = %v, want desired value", voters.spec.RestartAt)
	}
}

func TestPVCResizeOrder(t *testing.T) {
	claim := func(name string, reader bool, n int64) workloadsvc.DataClaim {
		return workloadsvc.DataClaim{PVC: &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: name}}, Reader: reader, Ordinal: n}
	}
	reader := claim("data-test-read-12", true, 12)
	first := claim("data-test-2", false, 2)
	other := claim("data-test-11", false, 11)
	if compareResizeOrder(reader, first) >= 0 || compareResizeOrder(first, reader) <= 0 || compareResizeOrder(first, other) >= 0 || compareResizeOrder(first, first) != 0 {
		t.Fatal("resize readers first, then voters by ascending numeric ordinal")
	}
}

func restartTemplate(restartAt string) corev1.PodTemplateSpec {
	annotations := map[string]string{}
	if restartAt != "" {
		annotations[constants.AnnotationRestartAt] = restartAt
	}
	return corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: annotations,
		},
	}
}
