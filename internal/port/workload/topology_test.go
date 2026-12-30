package workload

import (
	"slices"
	"testing"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func TestBlueGreenActiveRevision_SwitchesInCleanup(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Version:  "2.5.0",
			Image:    "openbao/openbao:2.5.0",
			Replicas: 3,
			Upgrade: &openbaov1alpha1.UpgradeConfig{
				Strategy: openbaov1alpha1.UpdateStrategyBlueGreen,
			},
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			BlueGreen: &openbaov1alpha1.BlueGreenStatus{
				BlueRevision:  "blue-rev",
				GreenRevision: "green-rev",
				Phase:         openbaov1alpha1.PhaseCleanup,
			},
		},
	}

	if got := ResolveVoterTopology(cluster).ActiveRevision; got != "green-rev" {
		t.Fatalf("expected green revision in cleanup phase, got %q", got)
	}

	cluster.Status.BlueGreen.Phase = openbaov1alpha1.PhaseDemotingBlue
	if got := ResolveVoterTopology(cluster).ActiveRevision; got != "blue-rev" {
		t.Fatalf("expected blue revision before cleanup phase, got %q", got)
	}

	cluster.Status.BlueGreen.BlueRevision = ""
	cluster.Status.BlueGreen.Phase = openbaov1alpha1.PhaseCleanup
	if got := ResolveVoterTopology(cluster).ActiveRevision; got != "green-rev" {
		t.Fatalf("expected green revision in cleanup after unrevisioned Blue, got %q", got)
	}
}

func TestResolveVoterTopology(t *testing.T) {
	if got := ResolveVoterTopology(nil); got != (VoterTopology{}) {
		t.Fatalf("nil cluster: got %+v", got)
	}

	t.Setenv(constants.EnvOpenBaoImageRepo, "registry.example/bao")
	initial := OpenBaoClusterRevision("2.5.0", "registry.example/bao:2.5.0", 3)
	explicit := OpenBaoClusterRevision("2.5.0", "example/bao:custom", 3)
	for _, test := range []struct {
		name     string
		accepted openbaov1alpha1.UpdateStrategyType
		image    string
		status   *openbaov1alpha1.BlueGreenStatus
		want     VoterTopology
	}{
		{
			name: "derive initial Blue with the configured repository",
			want: VoterTopology{BlueGreen: true, BlueRevision: initial, ActiveRevision: initial},
		},
		{
			name:  "trim explicit image before deriving initial Blue",
			image: " example/bao:custom ",
			want:  VoterTopology{BlueGreen: true, BlueRevision: explicit, ActiveRevision: explicit},
		},
		{
			name:     "pending strategy switch keeps the original rolling workload",
			accepted: openbaov1alpha1.UpdateStrategyRollingUpdate,
			want:     VoterTopology{},
		},
		{
			name:   "recorded empty Blue keeps the original name",
			status: &openbaov1alpha1.BlueGreenStatus{BlueRevision: " ", BlueControllerRevision: " controller "},
			want:   VoterTopology{BlueGreen: true, ControllerRevision: "controller"},
		},
		{
			name: "empty Green keeps Blue during cleanup",
			status: &openbaov1alpha1.BlueGreenStatus{
				Phase: openbaov1alpha1.PhaseCleanup, BlueRevision: " blue ", GreenRevision: " ", BlueControllerRevision: "controller",
			},
			want: VoterTopology{BlueGreen: true, BlueRevision: "blue", ActiveRevision: "blue"},
		},
		{
			name:     "rolling retains recorded Blue",
			accepted: openbaov1alpha1.UpdateStrategyRollingUpdate,
			status:   &openbaov1alpha1.BlueGreenStatus{BlueRevision: " blue "},
			want:     VoterTopology{BlueRevision: "blue", ActiveRevision: "blue"},
		},
		{
			name:     "rolling ignores a retained controller revision",
			accepted: openbaov1alpha1.UpdateStrategyRollingUpdate,
			status:   &openbaov1alpha1.BlueGreenStatus{BlueControllerRevision: "controller"},
			want:     VoterTopology{},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			cluster := &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Version: "2.5.0", Replicas: 3, Image: test.image,
					Upgrade: &openbaov1alpha1.UpgradeConfig{Strategy: openbaov1alpha1.UpdateStrategyBlueGreen},
				},
				Status: openbaov1alpha1.OpenBaoClusterStatus{
					AcceptedUpgradeStrategy: test.accepted, BlueGreen: test.status,
				},
			}
			if got := ResolveVoterTopology(cluster); got != test.want {
				t.Fatalf("got %+v, want %+v", got, test.want)
			}
		})
	}
}

func TestRecordedVoterTopologyDoesNotPredictPublication(t *testing.T) {
	c := &openbaov1alpha1.OpenBaoCluster{}
	c.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyBlueGreen
	c.Spec.Version, c.Spec.Replicas = "2.7.3", 5
	initial := ResolveVoterTopology(c)
	if initial.ActiveRevision == "" {
		t.Fatal("expected a name for a new publication")
	}
	c.Spec.Replicas = 3
	if got := RecordedVoterTopology(c); got.ActiveRevision != "" || got.BlueRevision != "" || !got.BlueGreen {
		t.Fatalf("no recorded publication, got %+v", got)
	}
	c.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{BlueRevision: initial.ActiveRevision}
	if got := RecordedVoterTopology(c); got != initial || got != ResolveVoterTopology(c) {
		t.Fatalf("got %+v, want the original publication %+v", got, initial)
	}
}

func TestSurvivingPoolNames(t *testing.T) {
	const reader = "cluster-read"
	for _, test := range []struct {
		name   string
		status *openbaov1alpha1.BlueGreenStatus
		want   []string
	}{
		{name: "no recorded revisions", want: []string{reader}},
		{name: "idle", status: &openbaov1alpha1.BlueGreenStatus{Phase: openbaov1alpha1.PhaseIdle, BlueRevision: "blue"},
			want: []string{reader}},
		{name: "Green before cutover", want: []string{reader, "cluster-green"},
			status: &openbaov1alpha1.BlueGreenStatus{Phase: openbaov1alpha1.PhaseDeployingGreen, BlueRevision: "blue", GreenRevision: "green"}},
		{name: "Blue during cleanup", want: []string{reader, "cluster-blue"},
			status: &openbaov1alpha1.BlueGreenStatus{Phase: openbaov1alpha1.PhaseCleanup, BlueRevision: "blue", GreenRevision: "green"}},
		{name: "original voters during cleanup", want: []string{reader, "cluster"},
			status: &openbaov1alpha1.BlueGreenStatus{Phase: openbaov1alpha1.PhaseCleanup, GreenRevision: "green"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			cluster := &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{Version: "2.5.0", Replicas: 3,
					Upgrade: &openbaov1alpha1.UpgradeConfig{Strategy: openbaov1alpha1.UpdateStrategyBlueGreen}},
				Status: openbaov1alpha1.OpenBaoClusterStatus{BlueGreen: test.status},
			}
			cluster.Name = "cluster"
			if got := SurvivingPoolNames(cluster); !slices.Equal(got, test.want) {
				t.Fatalf("got %v, want %v", got, test.want)
			}
		})
	}
}

func TestServingVoterIdentityOutlivesStrategy(t *testing.T) {
	const promoted = "promoted"
	c := &openbaov1alpha1.OpenBaoCluster{}
	c.Name = "bao"
	c.Status.Initialized = true
	c.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyRollingUpdate
	c.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{Revision: promoted, ControllerRevision: "controller"})
	if got := StableVoterStatefulSetName(c); got != "bao-promoted" || !IdlePromotion(c) {
		t.Fatalf("rolling after promotion selected %s", got)
	}
	for _, strategy := range []openbaov1alpha1.UpdateStrategyType{openbaov1alpha1.UpdateStrategyRollingUpdate, openbaov1alpha1.UpdateStrategyBlueGreen} {
		c.Status.AcceptedUpgradeStrategy = strategy
		if got := ResolveVoterTopology(c); got.ActiveRevision != promoted || got.BlueRevision != promoted {
			t.Fatalf("lost pool without upgrade progress under %s: %+v", strategy, got)
		}
	}
	c.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{
		Phase: openbaov1alpha1.PhaseCleanup, BlueRevision: promoted, GreenRevision: "candidate",
	}
	if got := RecordedVoterTopology(c); got.ActiveRevision != promoted {
		t.Fatalf("phase alone moved service to %s", got.ActiveRevision)
	}
	c.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{Revision: "candidate"})
	if got := RecordedVoterTopology(c); got.ActiveRevision != "candidate" || got.BlueRevision != promoted {
		t.Fatalf("cutover discarded source or failed to switch: %+v", got)
	}
	c.Status.BlueGreen = nil
	if got := StableVoterPodName(c, 1); got != "bao-candidate-1" {
		t.Fatalf("retiring the old pool changed Pod identity: %s", got)
	}
}
