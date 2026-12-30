//go:build integration

package integration

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/service/identity"
	"github.com/kubebao/openbao-operator/internal/service/provisioner"
)

func TestVAP_WorkloadPodRegistration(t *testing.T) {
	ensureDefaultAdmissionPoliciesApplied(t)
	t.Run("default ServiceAccount", func(t *testing.T) { testWorkloadPodRegistration(t, "") })
	t.Run("custom ServiceAccount", func(t *testing.T) { testWorkloadPodRegistration(t, "custom-server") })
}

func testWorkloadPodRegistration(t *testing.T, customAccount string) {
	t.Helper()
	namespace := newTestNamespace(t)
	cluster := newMinimalClusterObj(namespace, "registration")
	if customAccount != "" {
		cluster.Spec.ServiceAccount = &openbaov1alpha1.ServiceAccountConfig{Name: customAccount}
	}
	require.NoError(t, k8sClient.Create(ctx, cluster))
	controller := newControllerClient(t)
	provisionerClient := newPrivilegedImpersonatedClient(t, provisionerUsername)
	require.NoError(t, provisionerClient.Create(ctx, provisioner.GenerateTenantRole(namespace)))
	require.NoError(t, provisionerClient.Create(ctx, provisioner.GenerateTenantRoleBinding(namespace, provisioner.OperatorServiceAccount{
		Name: "openbao-operator-controller", Namespace: "openbao-operator-system",
	})))
	tenantController := newImpersonatedClient(t, controllerUsername)
	require.Eventually(t, func() bool {
		return identity.NewManager(tenantController, k8sScheme).Reconcile(ctx, logr.Discard(), cluster, cluster.Spec.Replicas, 0) == nil
	}, 5*time.Second, 50*time.Millisecond, "the tenant Role must let the controller delegate the registration marker")
	saName := resourceidentity.ServiceAccountName(cluster)
	admin, err := kubernetes.NewForConfig(cfg)
	require.NoError(t, err)

	newPod := func(name string) *corev1.Pod {
		pod := newMetadataSyncPod(namespace, name)
		pod.Finalizers = nil
		pod.Labels["openbao.org/cluster"] = cluster.Name
		pod.OwnerReferences[0].Name = cluster.Name
		pod.Spec.ServiceAccountName = saName
		return pod
	}
	credential := func(pod *corev1.Pod) client.Client {
		t.Helper()
		tokenRequest := &authenticationv1.TokenRequest{}
		if pod != nil {
			tokenRequest.Spec.BoundObjectRef = &authenticationv1.BoundObjectReference{
				APIVersion: "v1", Kind: "Pod", Name: pod.Name, UID: pod.UID,
			}
		}
		token, err := admin.CoreV1().ServiceAccounts(namespace).CreateToken(ctx, saName, tokenRequest, metav1.CreateOptions{})
		require.NoError(t, err)
		config := rest.AnonymousClientConfig(cfg)
		config.BearerToken = token.Status.Token
		c, err := client.New(config, client.Options{Scheme: k8sScheme})
		require.NoError(t, err)
		return c
	}
	patchLabel := func(c client.Client, pod *corev1.Pod, key string) error {
		desired := pod.DeepCopy()
		if desired.Labels == nil {
			desired.Labels = map[string]string{}
		}
		desired.Labels[key] = "true"
		return c.Patch(ctx, desired, client.MergeFrom(pod), client.DryRunAll)
	}

	first := newPod(cluster.Name + "-0")
	second := newPod(cluster.Name + "-1")
	require.NoError(t, controller.Create(ctx, first))
	require.NoError(t, controller.Create(ctx, second))
	firstClient := credential(first)
	// A valid patch can succeed before admission is ready. Use an unmanaged Pod
	// so the managed-resource lock cannot supply the denial instead.
	control := newPod(cluster.Name + "-2")
	control.OwnerReferences, control.Labels = nil, nil
	require.NoError(t, controller.Create(ctx, control))
	require.EventuallyWithT(t, func(capture *assert.CollectT) {
		err := patchLabel(firstClient, control, "example.com/admission-control")
		require.ErrorContains(capture, err, "An OpenBao workload identity may only change service registration labels")
	}, 5*time.Second, 50*time.Millisecond, "wait for the registration policy to deny the control patch")

	require.Eventually(t, func() bool {
		return patchLabel(firstClient, first, "openbao-active") == nil
	}, 5*time.Second, 50*time.Millisecond, "a Pod-bound token must support registration on its Pod")
	require.ErrorContains(t, patchLabel(firstClient, first, "example.com/other"), "denied request:")
	require.ErrorContains(t, patchLabel(firstClient, second, "openbao-active"), "denied request:")
	require.ErrorContains(t, patchLabel(credential(nil), first, "openbao-active"), "denied request:")

	require.NoError(t, controller.Delete(ctx, second, client.GracePeriodSeconds(0)))
	replacement := newPod(second.Name)
	require.NoError(t, controller.Create(ctx, replacement))
	require.NotEqual(t, second.UID, replacement.UID)
	require.NoError(t, patchLabel(credential(replacement), replacement, "openbao-active"))

	require.NoError(t, controller.Delete(ctx, replacement, client.GracePeriodSeconds(0)))
	unrelated := newPod(second.Name)
	unrelated.OwnerReferences, unrelated.Labels = nil, nil
	require.NoError(t, controller.Create(ctx, unrelated))
	require.ErrorContains(t, patchLabel(firstClient, unrelated, "openbao-active"), "only change service registration labels")
	require.ErrorContains(t, patchLabel(credential(unrelated), unrelated, "openbao-active"), "only change service registration labels")
}

func TestVAP_WorkloadPodRegistrationLeavesOtherServiceAccountsUnchanged(t *testing.T) {
	ensureDefaultAdmissionPoliciesApplied(t)
	namespace := newTestNamespace(t)
	name := "application-serviceaccount"
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
	require.NoError(t, k8sClient.Create(ctx, sa))
	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"update"}}},
	}
	require.NoError(t, k8sClient.Create(ctx, role))
	binding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Namespace: namespace, Name: name}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name},
	}
	require.NoError(t, k8sClient.Create(ctx, binding))

	// OpenBaoCluster administration must not enroll a ServiceAccount in Pod registration.
	adminManifest, err := os.ReadFile(filepath.Join("..", "..", "config", "rbac", "openbaocluster_admin_role.yaml"))
	require.NoError(t, err)
	adminRole := &rbacv1.ClusterRole{}
	require.NoError(t, yaml.Unmarshal(adminManifest, adminRole))
	require.NoError(t, client.IgnoreAlreadyExists(k8sClient.Create(ctx, adminRole)))
	adminBinding := binding.DeepCopy()
	adminBinding.ObjectMeta = metav1.ObjectMeta{Name: name + "-cluster-admin", Namespace: namespace}
	adminBinding.RoleRef = rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: adminRole.Name}
	require.NoError(t, k8sClient.Create(ctx, adminBinding))

	pod := newMetadataSyncPod(namespace, "application-0")
	pod.Labels, pod.OwnerReferences = nil, nil
	pod.Spec.ServiceAccountName = name
	require.NoError(t, k8sClient.Create(ctx, pod))
	c := newImpersonatedClient(t, "system:serviceaccount:"+namespace+":"+name)
	require.Eventually(t, func() bool {
		review := &authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Group: "kubebao.org", Resource: "openbaoclusters", Namespace: namespace, Name: name, Verb: "register-pod",
			},
		}}
		return c.Create(ctx, review) == nil && review.Status.Allowed
	}, 5*time.Second, 50*time.Millisecond, "wait for the OpenBaoCluster wildcard grant")

	// Verify the registration policy is active by temporarily enrolling this test account.
	enrolled := role.DeepCopy()
	enrolled.Rules = append(enrolled.Rules, rbacv1.PolicyRule{
		APIGroups: []string{constants.PodRegistrationAPIGroup}, Resources: []string{constants.PodRegistrationResource},
		Verbs: []string{constants.VerbRegisterPod}, ResourceNames: []string{name},
	})
	require.NoError(t, k8sClient.Update(ctx, enrolled))
	pod.Labels = map[string]string{"example.com/status": "ready"}
	require.EventuallyWithT(t, func(capture *assert.CollectT) {
		require.ErrorContains(capture, c.Update(ctx, pod.DeepCopy(), client.DryRunAll), "only change service registration labels")
	}, 5*time.Second, 50*time.Millisecond, "wait for the registration policy to deny the control update")

	role.ResourceVersion = enrolled.ResourceVersion
	require.NoError(t, k8sClient.Update(ctx, role))
	require.Eventually(t, func() bool {
		return c.Update(ctx, pod.DeepCopy(), client.DryRunAll) == nil
	}, 5*time.Second, 50*time.Millisecond, "the OpenBaoCluster admin Role must not enroll a ServiceAccount")
}
