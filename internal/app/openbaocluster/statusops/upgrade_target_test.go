package statusops

import (
	"testing"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
)

func TestAcceptedBlueGreenTargetReportedWhileFinishingForward(t *testing.T) {
	t.Parallel()
	c := &api.OpenBaoCluster{}
	c.Status.CurrentVersion = "2.6.1"
	c.Status.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseCleanup, GreenVersion: "2.7.0"}
	c.Spec.Version = "2.7.1"
	from, to := blueGreenVersionRange(&c.Status, c.Spec.Version)
	if from != "2.6.1" || to != "2.7.0" {
		t.Fatalf("reported upgrade %s to %s, want the accepted 2.7.0 target", from, to)
	}
}
