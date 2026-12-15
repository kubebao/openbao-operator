package workload

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

var testScheme = func() *runtime.Scheme {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = gatewayv1.Install(scheme)
	_ = openbaov1alpha1.AddToScheme(scheme)
	return scheme
}()

func newTestClient(t *testing.T) client.Client {
	t.Helper()
	kubernetesService := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "kubernetes", Namespace: "default"},
		Spec: corev1.ServiceSpec{
			ClusterIP: "10.43.0.1",
			Ports:     []corev1.ServicePort{{Name: "https", Port: 443}},
		},
	}
	return fake.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(kubernetesService).
		WithReturnManagedFields().
		Build()
}

func newMinimalCluster(name, namespace string) *openbaov1alpha1.OpenBaoCluster {
	return &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, UID: types.UID(name + "-uid")},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Version:       "2.4.4",
			Image:         "openbao/openbao:2.4.4",
			Replicas:      3,
			TLS:           openbaov1alpha1.TLSConfig{Enabled: true, RotationPeriod: "720h"},
			Storage:       openbaov1alpha1.StorageConfig{Size: "10Gi"},
			InitContainer: &openbaov1alpha1.InitContainerConfig{Image: "openbao/openbao-init:latest"},
		},
	}
}

//nolint:unparam // test helpers vary these inputs across workload builder tests.
func buildStatefulSet(cluster *openbaov1alpha1.OpenBaoCluster, configContent string, initialized bool, verifiedImageDigest string, verifiedInitContainerDigest string, platform string) (*appsv1.StatefulSet, error) {
	return buildStatefulSetWithRevision(cluster, configContent, initialized, verifiedImageDigest, verifiedInitContainerDigest, "", platform)
}

func buildStatefulSetWithRevision(cluster *openbaov1alpha1.OpenBaoCluster, configContent string, initialized bool, verifiedImageDigest string, verifiedInitContainerDigest string, revision string, platform string) (*appsv1.StatefulSet, error) {
	return buildStatefulSetForSpec(cluster, configContent, initialized, StatefulSetSpec{
		Name:               resourceidentity.VoterStatefulSetName(cluster, revision),
		Pool:               constants.LabelValueOpenBaoWorkloadPoolVoter,
		Revision:           revision,
		Image:              verifiedImageDigest,
		InitContainerImage: verifiedInitContainerDigest,
		Replicas:           cluster.Spec.Replicas,
		DisableSelfInit:    false,
	}, platform)
}
