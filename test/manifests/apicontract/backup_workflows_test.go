package apicontract

import (
	"strconv"
	"testing"
)

func TestBackupDependencyChangeRouting(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{"go.mod", true},
		{"go.sum", true},
		{"vendor/modules.txt", true},
		{"vendor/github.com/aws/aws-sdk-go-v2/service/s3/api_op_PutObject.go", true},
		{"vendor/cloud.google.com/go/storage/writer.go", true},
		{"vendor/github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob/client.go", true},
		{"internal/adapter/storage/gcs.go", true},
		{"internal/adapter/storageenv/credentials.go", true},
		{"internal/service/backup/manager.go", true},
		{"internal/service/restore/manager.go", true},
		{"internal/service/init/manager_reconcile.go", true},
		{"internal/adapter/config/builder.go", true},
		{"cmd/bao-backup/main.go", true},
		{"Dockerfile.backup", true},
		{"hack/ci/release-please/package-lock.json", false},
		{"internal/adapter/config/render_seal.go", false},
		{"website/content/contribute/testing.md", false},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			outputs := routingForPath(t, tc.path)
			if got, want := outputs["e2e_backup"], strconv.FormatBool(tc.want); got != want {
				t.Fatalf("e2e_backup = %q, want %s", got, want)
			}
			if tc.want && outputs["e2e"] != "true" {
				t.Fatalf("backup changes must schedule the E2E matrix, got e2e=%q", outputs["e2e"])
			}
		})
	}
}
