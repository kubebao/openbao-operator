package rolling

import (
	"context"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	openbaoapi "github.com/kubebao/openbao-operator/internal/platform/testutil/openbao"
	portbackup "github.com/kubebao/openbao-operator/internal/port/backup"
	"github.com/kubebao/openbao-operator/internal/port/imageverify"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"github.com/kubebao/openbao-operator/internal/service/backup"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/raftops"
)

func newScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	utilruntime.Must(openbaov1alpha1.AddToScheme(scheme))
	utilruntime.Must(appsv1.AddToScheme(scheme))
	utilruntime.Must(batchv1.AddToScheme(scheme))
	utilruntime.Must(corev1.AddToScheme(scheme))
	return scheme
}

func newSchemeWithRBAC() *runtime.Scheme {
	scheme := newScheme()
	utilruntime.Must(rbacv1.AddToScheme(scheme))
	return scheme
}

func snapshotBackups(c client.Client) *backup.Manager {
	return backup.NewManager(c, c.Scheme(), portopenbao.ClientConfig{}, nil, "")
}

func newManagerWithClientFactory(
	c client.Client,
	scheme *runtime.Scheme,
	backupRuntime portbackup.PreUpgradeSnapshotRuntime,
	factory raftops.OpenBaoClientFactory,
	operatorImageVerifier imageverify.Verifier,
) *Manager {
	manager := NewManager(c, scheme, backupRuntime, portopenbao.ClientConfig{}, operatorImageVerifier, "")
	if factory != nil {
		manager.clientFactory = factory
	}
	return manager
}

func rollingTestClientFactory() raftops.OpenBaoClientFactory {
	return func(config portopenbao.ClientConfig) (portopenbao.ClusterActions, error) {
		return &openbaoapi.MockClusterActions{
			IsHealthyFunc: func(context.Context) (bool, error) { return true, nil },
			IsLeaderFunc:  func(context.Context) (bool, error) { return strings.Contains(config.BaseURL, "-0."), nil },
		}, nil
	}
}

func pendingRollingTestPod(cluster *openbaov1alpha1.OpenBaoCluster, ordinal int) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cluster.Name + "-" + strconv.Itoa(ordinal),
			Namespace: cluster.Namespace,
			Labels: map[string]string{
				constants.LabelAppInstance:    cluster.Name,
				constants.LabelAppName:        constants.LabelValueAppNameOpenBao,
				constants.LabelAppManagedBy:   constants.LabelValueAppManagedByOpenBaoOperator,
				constants.LabelOpenBaoCluster: cluster.Name,
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodPending,
		},
	}
}

func readyRollingTestPod(cluster *openbaov1alpha1.OpenBaoCluster, ordinal int, leader bool) *corev1.Pod {
	pod := pendingRollingTestPod(cluster, ordinal)
	pod.Labels[portopenbao.LabelActive] = strconv.FormatBool(leader)
	pod.Labels[appsv1.StatefulSetRevisionLabel] = "rev-a"
	pod.Labels["statefulset.kubernetes.io/pod-name"] = pod.Name
	pod.Status.Phase = corev1.PodRunning
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	return pod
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

func managedRollingJob(
	job *batchv1.Job,
	cluster *openbaov1alpha1.OpenBaoCluster,
) *batchv1.Job {
	if cluster.UID == "" {
		cluster.UID = types.UID(cluster.Name + "-uid")
	}
	controller := true
	job.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: openbaov1alpha1.GroupVersion.String(),
		Kind:       "OpenBaoCluster",
		Name:       cluster.Name,
		UID:        cluster.UID,
		Controller: &controller,
	}}
	if job.Annotations == nil {
		job.Annotations = map[string]string{}
	}
	job.Annotations[constants.AnnotationOpenBaoOwnerUID] = string(cluster.UID)
	return job
}
