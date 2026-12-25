package versionprefix_test

import (
	"testing"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/port/workload"
)

func TestOnlyThePrefixCountsAsAPrefixDifference(t *testing.T) {
	for _, tt := range []struct {
		name    string
		current string
		want    bool
	}{
		{name: "same spelling", current: "2.7.4"},
		{name: "prefix", current: "v2.7.4", want: true},
		{name: "padding", current: "2.7.4 "},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := &api.OpenBaoCluster{}
			cluster.Spec.Version, cluster.Status.CurrentVersion = "2.7.4", tt.current
			if got := workload.VersionPrefixDiffers(cluster); got != tt.want {
				t.Fatalf("VersionPrefixDiffers(%q, %q) = %v, want %v", tt.current, cluster.Spec.Version, got, tt.want)
			}
		})
	}
}
