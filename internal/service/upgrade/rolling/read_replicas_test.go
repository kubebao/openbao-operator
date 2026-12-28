package rolling

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/go-logr/logr/testr"
	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	openbaoapi "github.com/kubebao/openbao-operator/internal/platform/testutil/openbao"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"github.com/kubebao/openbao-operator/internal/service/backup"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/raftops"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	readReplicaTargetRevision = "rev-read-new"
	staleReaderImage          = "openbao:stale"
	readReplicaOldRevision    = "rev-read-old"
)

func TestEnsureReadReplicaPoolReadyForRollingUpgrade_SkipsWhenReadReplicasAreNotConfigured(t *testing.T) {
	scheme := newScheme()
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "upgrade-cluster", Namespace: "ns1"},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Replicas: 3,
		},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	mgr := newManagerWithClientFactory(c, scheme, backup.NewUpgradeStrategyRuntime(c, scheme), rollingTestClientFactory(), nil)

	result, waiting, err := mgr.ensureReadReplicaPoolReadyForRollingUpgrade(context.Background(), testr.New(t), cluster)
	if err != nil {
		t.Fatalf("ensureReadReplicaPoolReadyForRollingUpgrade() error = %v", err)
	}
	if waiting {
		t.Fatalf("waiting = true, want false")
	}
	if result.RequeueAfter != 0 {
		t.Fatalf("RequeueAfter = %v, want 0", result.RequeueAfter)
	}
}

func TestEnsureReadReplicaPoolReadyForRollingUpgrade_WaitsForStatefulSetConvergence(t *testing.T) {
	scheme := newScheme()
	cluster := readReplicaRollingTestCluster(2)
	readSTS := convergedReadReplicaStatefulSet(cluster)
	readSTS.Status.UpdatedReplicas = 1
	readSTS.Status.CurrentRevision = readReplicaOldRevision

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(publishedVoters(cluster), readSTS).Build()
	mgr := newManagerWithClientFactory(c, scheme, backup.NewUpgradeStrategyRuntime(c, scheme), rollingTestClientFactory(), nil)

	result, waiting, err := mgr.ensureReadReplicaPoolReadyForRollingUpgrade(context.Background(), testr.New(t), cluster)
	if err != nil {
		t.Fatalf("ensureReadReplicaPoolReadyForRollingUpgrade() error = %v", err)
	}
	if !waiting {
		t.Fatalf("waiting = false, want true")
	}
	if result.RequeueAfter != constants.RequeueShort {
		t.Fatalf("RequeueAfter = %v, want %v", result.RequeueAfter, constants.RequeueShort)
	}
}

func TestEnsureReadReplicaPoolReadyForRollingUpgrade_WaitsForPodHealth(t *testing.T) {
	scheme := newScheme()
	cluster := readReplicaRollingTestCluster(2)
	readSTS := convergedReadReplicaStatefulSet(cluster)
	pod0 := readyReadReplicaTestPod(cluster, 0)
	pod1 := readyReadReplicaTestPod(cluster, 1)
	caSecret := testClusterCASecret(cluster)

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(publishedVoters(cluster), readSTS, pod0, pod1, caSecret).Build()
	mgr := newManagerWithClientFactory(c, scheme, backup.NewUpgradeStrategyRuntime(c, scheme), unhealthyReadReplicaClientFactory(), nil)

	result, waiting, err := mgr.ensureReadReplicaPoolReadyForRollingUpgrade(context.Background(), testr.New(t), cluster)
	if err != nil {
		t.Fatalf("ensureReadReplicaPoolReadyForRollingUpgrade() error = %v", err)
	}
	if !waiting {
		t.Fatalf("waiting = false, want true")
	}
	if result.RequeueAfter != constants.RequeueShort {
		t.Fatalf("RequeueAfter = %v, want %v", result.RequeueAfter, constants.RequeueShort)
	}
}

func TestEnsureReadReplicaPoolReadyForRollingUpgrade_SucceedsWhenReadPoolConverged(t *testing.T) {
	scheme := newScheme()
	cluster := readReplicaRollingTestCluster(2)
	readSTS := convergedReadReplicaStatefulSet(cluster)
	pod0 := readyReadReplicaTestPod(cluster, 0)
	pod1 := readyReadReplicaTestPod(cluster, 1)
	caSecret := testClusterCASecret(cluster)

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(publishedVoters(cluster), readSTS, pod0, pod1, caSecret).Build()
	mgr := newManagerWithClientFactory(c, scheme, backup.NewUpgradeStrategyRuntime(c, scheme), rollingTestClientFactory(), nil)

	result, waiting, err := mgr.ensureReadReplicaPoolReadyForRollingUpgrade(context.Background(), testr.New(t), cluster)
	if err != nil {
		t.Fatalf("ensureReadReplicaPoolReadyForRollingUpgrade() error = %v", err)
	}
	if waiting {
		t.Fatalf("waiting = true, want false")
	}
	if result.RequeueAfter != 0 {
		t.Fatalf("RequeueAfter = %v, want 0", result.RequeueAfter)
	}
}

func readReplicaRollingTestCluster(replicas int32) *openbaov1alpha1.OpenBaoCluster {
	return &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "upgrade-cluster",
			Namespace: "ns1",
			UID:       "upgrade-cluster-uid",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Replicas: 3,
			ReadReplicas: &openbaov1alpha1.ReadReplicaConfig{
				Replicas: replicas,
			},
		},
	}
}

func convergedReadReplicaStatefulSet(cluster *openbaov1alpha1.OpenBaoCluster) *appsv1.StatefulSet {
	replicas := cluster.Spec.ReadReplicas.Replicas
	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			UID:             "read-set",
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))},
			Name:            resourceidentity.ReadReplicaStatefulSetName(cluster),
			Namespace:       cluster.Namespace,
			Generation:      2,
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas: &replicas,
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: constants.ContainerBao, Image: "desired"}},
			}},
		},
		Status: appsv1.StatefulSetStatus{
			ObservedGeneration: 2,
			ReadyReplicas:      replicas,
			UpdatedReplicas:    replicas,
			CurrentRevision:    readReplicaTargetRevision,
			UpdateRevision:     readReplicaTargetRevision,
		},
	}
}

func publishedVoters(cluster *openbaov1alpha1.OpenBaoCluster) *appsv1.StatefulSet {
	voters := convergedReadReplicaStatefulSet(cluster)
	voters.Name = cluster.Name
	voters.UID = "voter-set"
	voters.Spec.Replicas = &cluster.Spec.Replicas
	voters.Annotations = map[string]string{constants.AnnotationClusterGeneration: strconv.FormatInt(cluster.Generation, 10)}
	return voters
}

func readyReadReplicaTestPod(cluster *openbaov1alpha1.OpenBaoCluster, ordinal int) *corev1.Pod {
	labels := resourceidentity.ReadReplicaPodSelectorLabels(cluster)
	labels[appsv1.StatefulSetRevisionLabel] = readReplicaTargetRevision
	labels["statefulset.kubernetes.io/pod-name"] = readReplicaPodName(cluster, ordinal)

	sts := convergedReadReplicaStatefulSet(cluster)
	return &corev1.Pod{
		Spec: sts.Spec.Template.Spec,
		ObjectMeta: metav1.ObjectMeta{
			UID:             "read-instance",
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
			Name:            readReplicaPodName(cluster, ordinal),
			Namespace:       cluster.Namespace,
			Labels:          labels,
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{
					Type:   corev1.PodReady,
					Status: corev1.ConditionTrue,
				},
			},
		},
	}
}

func readReplicaPodName(cluster *openbaov1alpha1.OpenBaoCluster, ordinal int) string {
	return resourceidentity.ReadReplicaStatefulSetName(cluster) + "-" + strconv.Itoa(ordinal)
}

func testClusterCASecret(cluster *openbaov1alpha1.OpenBaoCluster) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cluster.Name + constants.SuffixTLSCA,
			Namespace: cluster.Namespace,
		},
		Data: map[string][]byte{
			"ca.crt": []byte("fake-ca"),
		},
	}
}

func unhealthyReadReplicaClientFactory() raftops.OpenBaoClientFactory {
	return func(config portopenbao.ClientConfig) (portopenbao.ClusterActions, error) {
		return &openbaoapi.MockClusterActions{
			IsHealthyFunc: func(ctx context.Context) (bool, error) {
				return !strings.Contains(config.BaseURL, "-read-1."), nil
			},
		}, nil
	}
}

func TestReadReplicaConvergenceBeforeVoterRelease(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*appsv1.StatefulSet, *corev1.Pod)
	}{
		{"previous startup budget on matching image", func(sts *appsv1.StatefulSet, pod *corev1.Pod) {
			sts.Spec.Template.Spec.Containers[0].StartupProbe = &corev1.Probe{FailureThreshold: 140}
			pod.Spec.Containers[0].StartupProbe = sts.Spec.Template.Spec.Containers[0].StartupProbe
		}},
		{"wrong image on expected revision", func(_ *appsv1.StatefulSet, pod *corev1.Pod) { pod.Spec.Containers[0].Image = staleReaderImage }},
		{"healthy reader on previous publication", func(sts *appsv1.StatefulSet, pod *corev1.Pod) {
			sts.Spec.Template.Spec.Containers[0].Image = staleReaderImage
			pod.Spec.Containers[0].Image = staleReaderImage
		}},
		{"previous cluster owner", func(sts *appsv1.StatefulSet, _ *corev1.Pod) { sts.OwnerReferences[0].UID = "other-cluster" }},
		{"missing reader UID", func(_ *appsv1.StatefulSet, pod *corev1.Pod) { pod.UID = "" }},
		{"terminating reader", func(_ *appsv1.StatefulSet, pod *corev1.Pod) {
			ts := metav1.Now()
			pod.DeletionTimestamp = &ts
			pod.Finalizers = []string{"example.org/hold"}
		}},
		{"recreated reader pool", func(sts *appsv1.StatefulSet, _ *corev1.Pod) { sts.UID = "recreated" }},
		{"unrelated ready pod", func(_ *appsv1.StatefulSet, pod *corev1.Pod) { pod.Name += "-other" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := newScheme()
			cluster := readReplicaRollingTestCluster(1)
			sts := convergedReadReplicaStatefulSet(cluster)
			pod := readyReadReplicaTestPod(cluster, 0)
			tc.change(sts, pod)
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(publishedVoters(cluster), sts, pod, testClusterCASecret(cluster)).Build()
			mgr := newManagerWithClientFactory(c, scheme, backup.NewUpgradeStrategyRuntime(c, scheme), rollingTestClientFactory(), nil)
			result, waiting, err := mgr.ensureReadReplicaPoolReadyForRollingUpgrade(t.Context(), testr.New(t), cluster)
			if err != nil || !waiting || result.RequeueAfter <= 0 {
				t.Fatalf("expected to hold voters, got result %+v waiting %v error %v", result, waiting, err)
			}
		})
	}
}
