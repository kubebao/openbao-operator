package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
)

func TestRenderHCLWithAuditFileStorageAllowsPathUnderMount(t *testing.T) {
	cluster := newMinimalCluster("audit-storage", "default")
	cluster.Spec.AuditFileStorage = &openbaov1alpha1.AuditFileStorageConfig{
		Mode: openbaov1alpha1.AuditFileStorageModeManagedPVC,
		Size: "5Gi",
	}
	cluster.Spec.Audit = []openbaov1alpha1.AuditDevice{{
		Type: auditTypeFile,
		Path: "file",
		FileOptions: &openbaov1alpha1.FileAuditOptions{
			FilePath: "/openbao/audit/audit.jsonl",
		},
	}}

	if _, err := RenderHCL(cluster, testInfrastructureDetails(cluster)); err != nil {
		t.Fatalf("RenderHCL() error = %v", err)
	}
}

func TestRenderHCLWithAuditFileStorageRejectsPathOutsideMount(t *testing.T) {
	tests := []struct {
		name     string
		device   openbaov1alpha1.AuditDevice
		wantText string
	}{
		{
			name: "structured file options",
			device: openbaov1alpha1.AuditDevice{
				Type: auditTypeFile,
				Path: "file",
				FileOptions: &openbaov1alpha1.FileAuditOptions{
					FilePath: "/tmp/audit.jsonl",
				},
			},
			wantText: `file audit path "/tmp/audit.jsonl" must be under auditFileStorage.mountPath "/openbao/audit"`,
		},
		{
			name: "raw options",
			device: openbaov1alpha1.AuditDevice{
				Type:    auditTypeFile,
				Path:    "file",
				Options: &apiextensionsv1.JSON{Raw: []byte(`{"file_path":"/bao/data/audit.jsonl"}`)},
			},
			wantText: `file audit path "/bao/data/audit.jsonl" must be under auditFileStorage.mountPath "/openbao/audit"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster := newMinimalCluster("audit-storage", "default")
			cluster.Spec.AuditFileStorage = &openbaov1alpha1.AuditFileStorageConfig{
				Mode: openbaov1alpha1.AuditFileStorageModeManagedPVC,
				Size: "5Gi",
			}
			cluster.Spec.Audit = []openbaov1alpha1.AuditDevice{tt.device}

			_, err := RenderHCL(cluster, testInfrastructureDetails(cluster))
			if err == nil {
				t.Fatal("RenderHCL() expected error, got nil")
			}
			if !strings.Contains(err.Error(), tt.wantText) {
				t.Fatalf("RenderHCL() error = %q, want containing %q", err.Error(), tt.wantText)
			}
		})
	}
}

func TestRenderHCLWithAuditFileStorageRejectsForbiddenMountPath(t *testing.T) {
	cluster := newMinimalCluster("audit-storage", "default")
	cluster.Spec.AuditFileStorage = &openbaov1alpha1.AuditFileStorageConfig{
		Mode:      openbaov1alpha1.AuditFileStorageModeManagedPVC,
		Size:      "5Gi",
		MountPath: "/bao/data/audit",
	}

	_, err := RenderHCL(cluster, testInfrastructureDetails(cluster))
	if err == nil {
		t.Fatal("RenderHCL() expected error, got nil")
	}
	if !strings.Contains(err.Error(), `auditFileStorage.mountPath "/bao/data/audit" must be "/openbao/audit" or a subdirectory`) {
		t.Fatalf("RenderHCL() error = %q, want forbidden mount path error", err.Error())
	}
}

func TestRenderSelfInitHCLWithAuditFileStorageValidatesRequestPath(t *testing.T) {
	const auditPath = "sys/audit/file"
	const allowedFilePath = "/openbao/audit/audit.jsonl"
	const otherFilePath = "/tmp/audit.jsonl"
	const containmentError = `must be under auditFileStorage.mountPath "/openbao/audit"`
	const whitespaceError = "file audit path must not have leading or trailing whitespace"
	tests := []struct {
		name     string
		path     string
		filePath string
		wantErr  string
	}{
		{name: "canonical", path: auditPath, filePath: allowedFilePath},
		{name: "optional leading slash", path: "/" + auditPath, filePath: allowedFilePath},
		{name: "canonical outside mount", path: auditPath, filePath: otherFilePath, wantErr: containmentError},
		{name: "leading slash outside mount", path: "/" + auditPath, filePath: otherFilePath, wantErr: containmentError},
		{name: "leading whitespace", path: "/" + auditPath, filePath: " " + allowedFilePath, wantErr: whitespaceError},
		{name: "trailing whitespace", path: auditPath, filePath: allowedFilePath + " ", wantErr: whitespaceError},
		{name: "whitespace in special destination", path: auditPath, filePath: " stdout", wantErr: whitespaceError},
		{
			name: "invalid repeated leading slash", path: "//" + auditPath, filePath: allowedFilePath,
			wantErr: "requires a non-empty API path with at most one leading slash",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster := selfInitAuditStorageTestCluster(tt.path, tt.filePath)

			rendered, err := RenderSelfInitHCL(cluster, nil)
			require.Equal(t, tt.path, cluster.Spec.SelfInit.Requests[0].Path, "rendering must not mutate the spec")
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.ErrorContains(t, err, "enable-file-audit")
				require.Empty(t, rendered)
				return
			}
			require.NoError(t, err)
			require.Contains(t, string(rendered), `path      = "`+auditPath+`"`)
			require.Contains(t, string(rendered), `file_path = "`+allowedFilePath+`"`)
		})
	}
}

func TestRenderHCLWithAuditFileStoragePreservesCompletedSelfInitChecks(t *testing.T) {
	const auditPath = "sys/audit/file"
	const containmentError = `must be under auditFileStorage.mountPath "/openbao/audit"`
	for _, status := range []struct {
		name            string
		initialized     bool
		selfInitialized bool
	}{
		{name: "initialized", initialized: true},
		{name: "self initialized", selfInitialized: true},
	} {
		t.Run(status.name, func(t *testing.T) {
			cluster := selfInitAuditStorageTestCluster("/"+auditPath, "/tmp/audit.jsonl")
			infra := testInfrastructureDetails(cluster)

			_, err := RenderHCL(cluster, infra)
			require.ErrorContains(t, err, containmentError)

			cluster.Status.Initialized = status.initialized
			cluster.Status.SelfInitialized = status.selfInitialized
			_, err = RenderHCL(cluster, infra)
			require.NoError(t, err, "retained bootstrap requests must not block workload updates")
			require.NoError(t, ValidateAuditFileStorageConfiguration(cluster), "must not block scale-down validation")

			_, err = RenderSelfInitHCL(cluster, nil)
			require.ErrorContains(t, err, containmentError, "rendering bootstrap still requires containment")

			cluster.Spec.SelfInit.Requests[0].Path = auditPath
			_, err = RenderHCL(cluster, infra)
			require.ErrorContains(t, err, containmentError, "preserve the existing canonical audit check")

			cluster.Spec.SelfInit.Requests[0].AuditDevice.FileOptions.FilePath = " /openbao/audit/audit.jsonl"
			_, err = RenderHCL(cluster, infra)
			require.NoError(t, err, "retain the existing checks for completed bootstrap")
			_, err = RenderSelfInitHCL(cluster, nil)
			require.ErrorContains(t, err, "file audit path must not have leading or trailing whitespace")
		})
	}
}

func selfInitAuditStorageTestCluster(requestPath, filePath string) *openbaov1alpha1.OpenBaoCluster {
	cluster := newMinimalCluster("audit-storage", "default")
	cluster.Spec.AuditFileStorage = &openbaov1alpha1.AuditFileStorageConfig{
		Mode: openbaov1alpha1.AuditFileStorageModeManagedPVC,
		Size: "5Gi",
	}
	cluster.Spec.SelfInit = &openbaov1alpha1.SelfInitConfig{
		Enabled: true,
		Requests: []openbaov1alpha1.SelfInitRequest{{
			Name:      "enable-file-audit",
			Operation: openbaov1alpha1.SelfInitOperationUpdate,
			Path:      requestPath,
			AuditDevice: &openbaov1alpha1.SelfInitAuditDevice{
				Type:        auditTypeFile,
				FileOptions: &openbaov1alpha1.FileAuditOptions{FilePath: filePath},
			},
		}},
	}
	return cluster
}

func testInfrastructureDetails(cluster *openbaov1alpha1.OpenBaoCluster) InfrastructureDetails {
	return InfrastructureDetails{
		HeadlessServiceName: cluster.Name,
		Namespace:           cluster.Namespace,
		APIPort:             8200,
		ClusterPort:         8201,
	}
}
