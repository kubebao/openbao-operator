package workload

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestOpenBaoClusterRevision(t *testing.T) {
	// Fixed values protect the names of voter StatefulSets across operator upgrades.
	tests := []struct {
		name     string
		version  string
		image    string
		replicas int32
		want     string
	}{
		{"basic revision", "1.0.0", "openbao:1.0.0", 3, "9a193fe604dd8ef0"},
		{"different version", "1.0.1", "openbao:1.0.0", 3, "30b1090d66549592"},
		{"different replicas", "1.0.0", "openbao:1.0.0", 5, "430e99cd8243bf2e"},
		{"empty image", "1.0.0", "", 3, "630953ba85bf87c3"},
		{"explicit image", "2.7.3", "registry.example.org/bao:2.7.3", 3, "5a16a0c4b4e305a6"},
		{"image with spaces", "2.7.3", " registry.example.org/bao:2.7.3 ", 3, "b891dcc7f7d85ec8"},
		{"version prefix", "v2.7.3", "registry.example.org/bao:2.7.3", 3, "0dac2d8c58aa7179"},
		{"build metadata", "2.7.3+build.5", "registry.example.org/bao:2.7.3", 3, "135aacab49b1b133"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, OpenBaoClusterRevision(tt.version, tt.image, tt.replicas))
		})
	}
}
