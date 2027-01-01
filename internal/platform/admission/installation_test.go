package admission

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
	sigsyaml "sigs.k8s.io/yaml"
)

func installerTool(t *testing.T, name string) string {
	t.Helper()
	// Prefer the pinned tool. Newer versions of kustomize fail on config/default.
	for _, candidate := range []string{filepath.Join("..", "..", "..", "bin", name), name} {
		if tool, err := exec.LookPath(candidate); err == nil {
			return tool
		}
	}
	t.Skipf("%s binary not available", name)
	return ""
}

func TestHelmInstallationsMatchReleaseContracts(t *testing.T) {
	storageAccounts := `admissionPolicies.storageProvisioners.allowedServiceAccounts=[{"namespace":"storage-system","name":"driver-z"},{"namespace":"storage-system","name":"driver-a"}]`
	pvcCallers := `admissionPolicies.pvcBindingSync.allowedCallers=[{"username":"syncer","namespaces":["tenant-a","tenant-b"]}]`
	podCallers := `admissionPolicies.podMetadataSync.allowedCallers=[{"username":"syncer","namespaces":["tenant-a"],"annotationKeys":["example.com/host-id"]},{"username":"syncer","namespaces":["tenant-b"],"annotationKeys":["example.com/zone"]}]`
	for _, tt := range []struct {
		name string
		args []string
	}{
		{name: "default"},
		{name: "custom-fullname", args: []string{"--set", "fullnameOverride=security-control"}},
		{name: "single-tenant", args: []string{"--set", "tenancy.mode=single", "--set", "tenancy.targetNamespace=tenant"}},
		{name: "external-pod-security", args: []string{"--set", "tenancy.namespacePodSecurityLabels.mode=external", "--set", "fullnameOverride=external-security"}},
		{name: "pvc-sync", args: []string{"--set-json", pvcCallers}},
		{name: "pod-sync", args: []string{"--set-json", podCallers}},
		{name: "both-sync", args: []string{"--set-json", pvcCallers, "--set-json", podCallers}},
		{name: "storage-provisioners", args: []string{"--set-json", storageAccounts}},
		{name: "literal-usernames", args: []string{"--set-json",
			`admissionPolicies.pvcBindingSync.allowedCallers=[{"username":"syncer$(POD_NAMESPACE)","namespaces":["tenant-a"]}]`,
		}},
		{name: "sync-custom-installation", args: []string{
			"--set-json", pvcCallers, "--set-json", podCallers,
			"--set", "fullnameOverride=sync-security", "--set", "tenancy.namespacePodSecurityLabels.mode=external",
			"--set", "tenancy.mode=single", "--set", "tenancy.targetNamespace=tenant-a",
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			args := append([]string{"template", "sample", filepath.Join("..", "..", "..", "charts", "openbao-operator"), "--namespace", "custom-operator-system"}, tt.args...)
			rendered, err := exec.Command(installerTool(t, "helm"), args...).CombinedOutput()
			require.NoError(t, err, "%s", rendered)
			checkRenderedInstallation(t, rendered)
		})
	}
}

func TestHelmRejectsInvalidStorageProvisionerServiceAccounts(t *testing.T) {
	for _, accounts := range []string{
		`[{"namespace":"*","name":"driver"}]`,
		`[{"namespace":"storage-system","name":"driver*"}]`,
		`[{"namespace":"storage-system","name":"driver","group":"system:masters"}]`,
	} {
		t.Run(accounts, func(t *testing.T) {
			out, err := exec.Command(installerTool(t, "helm"), "template", "sample",
				filepath.Join("..", "..", "..", "charts", "openbao-operator"), "--set-json",
				"admissionPolicies.storageProvisioners.allowedServiceAccounts="+accounts).CombinedOutput()
			require.Error(t, err)
			require.Contains(t, string(out), "allowedServiceAccounts")
		})
	}
}

func TestKustomizeInstallationMatchesReleaseContracts(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	require.NoError(t, err)
	rendered, err := exec.Command(installerTool(t, "kustomize"), "build", "--load-restrictor", "LoadRestrictionsNone", filepath.Join(root, "config", "default")).Output()
	require.NoError(t, err)
	checkRenderedInstallation(t, rendered)
}

func checkRenderedInstallation(t *testing.T, rendered []byte) {
	t.Helper()
	var objects []client.Object
	var deployments []appsv1.Deployment
	configMaps := map[string]map[string]string{}
	decoder := yaml.NewYAMLToJSONDecoder(bytes.NewReader(rendered))
	for {
		var document map[string]any
		err := decoder.Decode(&document)
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		data, err := sigsyaml.Marshal(document)
		require.NoError(t, err)
		switch document["kind"] {
		case "ConfigMap":
			var object corev1.ConfigMap
			require.NoError(t, sigsyaml.UnmarshalStrict(data, &object))
			configMaps[object.Name] = object.Data
		case "ValidatingAdmissionPolicy":
			object := &admissionv1.ValidatingAdmissionPolicy{}
			require.NoError(t, sigsyaml.UnmarshalStrict(data, object))
			require.Empty(t, object.Namespace, "admission objects must remain cluster-scoped")
			objects = append(objects, object)
		case "ValidatingAdmissionPolicyBinding":
			object := &admissionv1.ValidatingAdmissionPolicyBinding{}
			require.NoError(t, sigsyaml.UnmarshalStrict(data, object))
			require.Empty(t, object.Namespace, "admission objects must remain cluster-scoped")
			objects = append(objects, object)
		case "Deployment":
			var object appsv1.Deployment
			require.NoError(t, sigsyaml.UnmarshalStrict(data, &object))
			deployments = append(deployments, object)
		}
	}
	require.Len(t, objects, 2*len(DefaultDependencies()))
	require.NotEmpty(t, deployments)
	for _, deployment := range deployments {
		t.Run(deployment.Name, func(t *testing.T) {
			for _, key := range []string{
				"POD_NAMESPACE", "OPERATOR_NAMESPACE", "WATCH_NAMESPACE", "OPERATOR_NAME_PREFIX", "OPERATOR_SERVICE_ACCOUNT_NAME",
				"OPERATOR_PROVISIONER_SERVICE_ACCOUNT_NAME", "OPENBAO_TENANT_NAMESPACE_POD_SECURITY_LABELS_MODE",
				"OPENBAO_ADMISSION_PVC_BINDING_SYNC_CALLERS", "OPENBAO_ADMISSION_POD_METADATA_SYNC_CALLERS",
				storageProvisionerServiceAccountsEnv,
			} {
				t.Setenv(key, "")
			}
			t.Setenv("POD_NAMESPACE", deployment.Namespace)
			for _, env := range deployment.Spec.Template.Spec.Containers[0].Env {
				switch env.Name {
				case "WATCH_NAMESPACE", "OPERATOR_NAME_PREFIX", "OPERATOR_SERVICE_ACCOUNT_NAME", "OPERATOR_PROVISIONER_SERVICE_ACCOUNT_NAME", "OPENBAO_TENANT_NAMESPACE_POD_SECURITY_LABELS_MODE",
					"OPENBAO_ADMISSION_PVC_BINDING_SYNC_CALLERS", "OPENBAO_ADMISSION_POD_METADATA_SYNC_CALLERS",
					storageProvisionerServiceAccountsEnv:
					value := env.Value
					if env.ValueFrom != nil {
						ref := env.ValueFrom.ConfigMapKeyRef
						require.NotNil(t, ref)
						var found bool
						value, found = configMaps[ref.Name][ref.Key]
						require.True(t, found, "trusted setting must reference a rendered ConfigMap key")
					} else if env.Name == pvcBindingSyncCallersEnv || env.Name == podMetadataSyncCallersEnv {
						require.NotContains(t, value, "$", "inline JSON must escape environment expansion")
					}
					t.Setenv(env.Name, value)
				}
			}
			require.NotEmpty(t, os.Getenv("OPERATOR_SERVICE_ACCOUNT_NAME"))
			require.NotEmpty(t, os.Getenv("OPERATOR_PROVISIONER_SERVICE_ACCOUNT_NAME"))
			status, err := CheckDependencies(context.Background(), newAdmissionClient(t, objects...), DefaultDependencies(), DefaultNamePrefixes())
			require.NoError(t, err)
			require.True(t, status.OverallReady, status.SummaryMessage())
		})
	}
}
