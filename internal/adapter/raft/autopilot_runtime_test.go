package raft

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

func checkAutopilotBaseURL(t *testing.T, name, namespace string, service *openbaov1alpha1.ServiceConfig, want string) {
	t.Helper()
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec:       openbaov1alpha1.OpenBaoClusterSpec{Service: service},
	}
	if got := autopilotBaseURL(cluster); got != want {
		t.Fatalf("autopilotBaseURL() = %q, want %q", got, want)
	}
}

func TestAutopilotBaseURL(t *testing.T) {
	t.Parallel()
	checkAutopilotBaseURL(t, "cluster-a", "tenant-ns", &openbaov1alpha1.ServiceConfig{},
		"https://cluster-a-public.tenant-ns.svc:8200")
}

func TestAutopilotBaseURL_UsesHeadlessServiceWithoutExternalService(t *testing.T) {
	t.Parallel()
	checkAutopilotBaseURL(t, "cluster-a", "tenant-ns", nil, "https://cluster-a.tenant-ns.svc:8200")
}

func TestAutopilotBaseURL_UsesPublicServiceWhenRendered(t *testing.T) {
	checkAutopilotBaseURL(t, "openbaocluster-dev", "openbaocluster-dev", &openbaov1alpha1.ServiceConfig{},
		"https://openbaocluster-dev-public.openbaocluster-dev.svc:8200")
}

func TestAutopilotBaseURL_FallsBackToHeadlessService(t *testing.T) {
	checkAutopilotBaseURL(t, "openbaocluster-dev", "openbaocluster-dev", nil,
		"https://openbaocluster-dev.openbaocluster-dev.svc:8200")
}

func TestHandleJWTAuthError(t *testing.T) {
	t.Parallel()

	mgr := &Manager{}
	cluster := &openbaov1alpha1.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "ns"}}

	tests := []struct {
		name        string
		initialized bool
		err         error
		wantPerm    bool
		wantText    string
	}{
		{
			name:        "404 maps to prerequisite missing guidance",
			initialized: false,
			err: fmt.Errorf("failed to authenticate using JWT Auth: %w", &portopenbao.APIError{
				Operation:    "JWT auth request failed",
				StatusCode:   http.StatusNotFound,
				ResponseBody: `{"errors":["no handler for route"]}`,
			}),
			wantPerm: true,
			wantText: "Enable JWT auth",
		},
		{
			name:        "400 maps to role guidance",
			initialized: false,
			err: fmt.Errorf("failed to authenticate using JWT Auth: %w", &portopenbao.APIError{
				Operation:    "JWT auth request failed",
				StatusCode:   http.StatusBadRequest,
				ResponseBody: `{"errors":["invalid JWT token"]}`,
			}),
			wantPerm: true,
			wantText: "Ensure JWT role",
		},
		{
			name:        "initialized cluster uses manual guidance",
			initialized: true,
			err: fmt.Errorf("failed to authenticate using JWT Auth: %w", &portopenbao.APIError{
				Operation:    "JWT auth request failed",
				StatusCode:   http.StatusBadRequest,
				ResponseBody: `{"errors":["invalid JWT token"]}`,
			}),
			wantPerm: true,
			wantText: "Manually configure JWT role",
		},
		{
			name:        "other error remains generic",
			initialized: false,
			err:         errors.New("connection refused"),
			wantPerm:    false,
			wantText:    "failed to create authenticated OpenBao client",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := cluster.DeepCopy()
			c.Status.Initialized = tt.initialized
			err := mgr.handleJWTAuthError(c, tt.err)
			if tt.wantPerm && !operatorerrors.IsPermanent(err) {
				t.Fatalf("expected permanent error, got %v", err)
			}
			if !strings.Contains(err.Error(), tt.wantText) {
				t.Fatalf("error=%q, expected to contain %q", err.Error(), tt.wantText)
			}
		})
	}
}

func TestGetClientTrustBundle(t *testing.T) {
	t.Parallel()

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-a", Namespace: "tenant-ns"},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			TLS: openbaov1alpha1.TLSConfig{Enabled: true},
		},
	}

	t.Run("operator managed tls reads cluster ca secret", func(t *testing.T) {
		clientset := k8sfake.NewClientset(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster-a-tls-ca", Namespace: "tenant-ns"},
			Data:       map[string][]byte{"ca.crt": []byte("pem-data")},
		})
		mgr := NewManager(clientset, nil, nil)

		trust, err := mgr.getClientTrustBundle(context.Background(), cluster)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(trust.CACert) != "pem-data" {
			t.Fatalf("ca=%q, want pem-data", string(trust.CACert))
		}
		if trust.TLSServerName != "openbao-cluster-cluster-a.local" {
			t.Fatalf("tlsServerName=%q, want openbao-cluster-cluster-a.local", trust.TLSServerName)
		}
	})

	t.Run("private acme reads pki ca from unseal credentials secret", func(t *testing.T) {
		acmeCluster := cluster.DeepCopy()
		acmeCluster.Spec.TLS = openbaov1alpha1.TLSConfig{
			Enabled: true,
			Mode:    openbaov1alpha1.TLSModeACME,
			ACME: &openbaov1alpha1.ACMEConfig{
				Domains: []string{"cluster-a-acme.tenant-ns.svc"},
			},
		}
		acmeCluster.Spec.Configuration = &openbaov1alpha1.OpenBaoConfiguration{
			ACMECARoot: "/etc/bao/seal-creds/ca.crt",
		}
		acmeCluster.Spec.Unseal = &openbaov1alpha1.UnsealConfig{
			CredentialsSecretRef: &corev1.LocalObjectReference{Name: "seal-creds"},
		}

		clientset := k8sfake.NewClientset(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "seal-creds", Namespace: "tenant-ns"},
			Data:       map[string][]byte{"pki-ca.crt": []byte("pki-ca-data")},
		})
		mgr := NewManager(clientset, nil, nil)

		trust, err := mgr.getClientTrustBundle(context.Background(), acmeCluster)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(trust.CACert) != "pki-ca-data" {
			t.Fatalf("ca=%q, want pki-ca-data", string(trust.CACert))
		}
		if trust.TLSServerName != "cluster-a-acme.tenant-ns.svc" {
			t.Fatalf("tlsServerName=%q, want ACME service name", trust.TLSServerName)
		}
	})

	t.Run("missing secret", func(t *testing.T) {
		mgr := NewManager(k8sfake.NewClientset(), nil, nil)
		_, err := mgr.getClientTrustBundle(context.Background(), cluster)
		if err == nil || !strings.Contains(err.Error(), "failed to get OpenBao trust Secret") {
			t.Fatalf("expected missing secret error, got %v", err)
		}
	})

	t.Run("missing ca key", func(t *testing.T) {
		clientset := k8sfake.NewClientset(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster-a-tls-ca", Namespace: "tenant-ns"},
		})
		mgr := NewManager(clientset, nil, nil)
		_, err := mgr.getClientTrustBundle(context.Background(), cluster)
		if err == nil || !strings.Contains(err.Error(), `missing "ca.crt" key`) {
			t.Fatalf("expected missing key error, got %v", err)
		}
	})

	t.Run("forbidden maps to transient kubernetes api", func(t *testing.T) {
		clientset := k8sfake.NewClientset()
		clientset.PrependReactor("get", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "", Resource: "secrets"}, "cluster-a-tls-ca", errors.New("forbidden"))
		})
		mgr := NewManager(clientset, nil, nil)
		_, err := mgr.getClientTrustBundle(context.Background(), cluster)
		if err == nil {
			t.Fatalf("expected forbidden error")
		}
		if !operatorerrors.IsTransientKubernetesAPI(err) {
			t.Fatalf("expected transient kubernetes api classification, got %v", err)
		}
	})
}

func TestReconcileAutopilotConfig_EarlyBranches(t *testing.T) {
	t.Parallel()

	t.Run("cluster not initialized is no-op", func(t *testing.T) {
		mgr := NewManager(k8sfake.NewClientset(), nil, nil)
		cluster := &openbaov1alpha1.OpenBaoCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "ns"},
			Spec:       openbaov1alpha1.OpenBaoClusterSpec{Replicas: 3},
			Status:     openbaov1alpha1.OpenBaoClusterStatus{Initialized: false},
		}
		if err := mgr.ReconcileAutopilotConfig(context.Background(), logr.Discard(), cluster, portopenbao.BuildAutopilotConfig(cluster)); err != nil {
			t.Fatalf("expected nil error for uninitialized cluster, got %v", err)
		}
	})

	t.Run("missing root token secret is skipped", func(t *testing.T) {
		mgr := NewManager(k8sfake.NewClientset(), nil, nil)
		cluster := &openbaov1alpha1.OpenBaoCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "ns"},
			Spec: openbaov1alpha1.OpenBaoClusterSpec{
				Replicas: 3,
				TLS:      openbaov1alpha1.TLSConfig{Enabled: true},
			},
			Status: openbaov1alpha1.OpenBaoClusterStatus{Initialized: true},
		}
		if err := mgr.ReconcileAutopilotConfig(context.Background(), logr.Discard(), cluster, portopenbao.BuildAutopilotConfig(cluster)); err != nil {
			t.Fatalf("expected nil error for missing root token secret, got %v", err)
		}
	})

	t.Run("self-init without operator jwt bootstrap is skipped", func(t *testing.T) {
		mgr := NewManager(k8sfake.NewClientset(), nil, nil)
		cluster := &openbaov1alpha1.OpenBaoCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "ns"},
			Spec: openbaov1alpha1.OpenBaoClusterSpec{
				Replicas: 3,
				SelfInit: &openbaov1alpha1.SelfInitConfig{
					Enabled: true,
				},
			},
			Status: openbaov1alpha1.OpenBaoClusterStatus{Initialized: true},
		}
		if err := mgr.ReconcileAutopilotConfig(context.Background(), logr.Discard(), cluster, portopenbao.BuildAutopilotConfig(cluster)); err != nil {
			t.Fatalf("expected nil error when operator JWT bootstrap is disabled, got %v", err)
		}
	})

	t.Run("missing tls secret after root token returns error", func(t *testing.T) {
		cluster := &openbaov1alpha1.OpenBaoCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "ns", UID: maintenanceClusterUID},
			Spec:       openbaov1alpha1.OpenBaoClusterSpec{Replicas: 3},
			Status:     openbaov1alpha1.OpenBaoClusterStatus{Initialized: true},
		}
		mgr := NewManager(k8sfake.NewClientset(maintenanceRootTokenSecret(cluster)), nil, nil)
		err := mgr.ReconcileAutopilotConfig(context.Background(), logr.Discard(), cluster, portopenbao.BuildAutopilotConfig(cluster))
		if err == nil || !strings.Contains(err.Error(), "failed to create authenticated OpenBao client") {
			t.Fatalf("expected authenticated client creation error, got %v", err)
		}
	})
}

func TestRaftRequiresCurrentInitializationResult(t *testing.T) {
	t.Parallel()
	const previousUID = "previous"
	for _, tt := range []struct {
		name   string
		change func(*corev1.Secret)
	}{
		{"retained", func(s *corev1.Secret) {
			s.OwnerReferences = nil
			s.Annotations[constants.AnnotationOpenBaoOwnerUID] = previousUID
		}},
		{"previous owner", func(s *corev1.Secret) { s.OwnerReferences[0].UID = previousUID }},
		{"missing controller", func(s *corev1.Secret) { s.OwnerReferences = nil }},
		{"missing annotation", func(s *corev1.Secret) { s.Annotations = nil }},
		{"wrong annotation", func(s *corev1.Secret) { s.Annotations[constants.AnnotationOpenBaoOwnerUID] = previousUID }},
		{"deleting", func(s *corev1.Secret) {
			now := metav1.Now()
			s.DeletionTimestamp = &now
		}},
		{"empty", func(s *corev1.Secret) { s.Data = nil }},
		{"blank", func(s *corev1.Secret) { s.Data[rootTokenSecretKey] = []byte("  ") }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mgr, cluster := newMaintenanceTestManager(&fakeScaleDownClient{})
			cluster.Status.SelfInitialized = true
			secret := maintenanceRootTokenSecret(cluster)
			tt.change(secret)
			factory := &fakeScaleDownFactory{client: &fakeScaleDownClient{}}
			mgr.clientFactoryProvider = &fakeScaleDownFactoryProvider{factory: factory}

			// A previous successful read cannot authorize a different snapshot.
			_, err := mgr.newAuthenticatedRaftClient(t.Context(), cluster, autopilotBaseURL(cluster))
			require.NoError(t, err)
			require.Equal(t, 1, factory.newWithToken)
			_, err = mgr.clientset.CoreV1().Secrets(cluster.Namespace).Update(t.Context(), secret, metav1.UpdateOptions{})
			require.NoError(t, err)
			require.NoError(t, mgr.ReconcileAutopilotConfig(t.Context(), logr.Discard(), cluster, portopenbao.BuildAutopilotConfig(cluster)))
			require.Equal(t, 1, factory.newWithToken)
			client, err := mgr.newAuthenticatedRaftClient(t.Context(), cluster, autopilotBaseURL(cluster))
			require.Error(t, err)
			require.Nil(t, client)
			require.Equal(t, 1, factory.newWithToken)
		})
	}
}

func TestRaftInitializationResultReadError(t *testing.T) {
	t.Parallel()
	mgr, cluster := newMaintenanceTestManager(&fakeScaleDownClient{})
	clientset := k8sfake.NewClientset()
	clientset.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, context.DeadlineExceeded
	})
	mgr.clientset = clientset
	require.ErrorIs(t, mgr.ReconcileAutopilotConfig(t.Context(), logr.Discard(), cluster, portopenbao.BuildAutopilotConfig(cluster)), context.DeadlineExceeded)
	client, err := mgr.newAuthenticatedRaftClient(t.Context(), cluster, autopilotBaseURL(cluster))
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Nil(t, client)
}

type fakeScaleDownClient struct {
	calls            []string
	configureCalls   []portopenbao.AutopilotConfig
	configureErr     error
	autopilotConfig  portopenbao.AutopilotConfig
	autopilotReadErr error
	raftConfig       *portopenbao.RaftConfigurationResponse
	autopilotState   *portopenbao.RaftAutopilotStateResponse
	readErr          error
	removeCalls      []string
	removeErr        error
	stepDownCalls    int
	stepDownErr      error
}

func (c *fakeScaleDownClient) ReadRaftAutopilotConfig(context.Context) (*portopenbao.AutopilotConfig, error) {
	c.calls = append(c.calls, "read-autopilot")
	return &c.autopilotConfig, c.autopilotReadErr
}

func (c *fakeScaleDownClient) ConfigureRaftAutopilot(_ context.Context, config portopenbao.AutopilotConfig) error {
	c.calls = append(c.calls, "configure")
	c.configureCalls = append(c.configureCalls, config)
	if c.configureErr == nil {
		c.autopilotConfig = config
	}
	return c.configureErr
}

func (c *fakeScaleDownClient) ReadRaftConfiguration(context.Context) (*portopenbao.RaftConfigurationResponse, error) {
	c.calls = append(c.calls, "read")
	if c.readErr != nil {
		return nil, c.readErr
	}
	return c.raftConfig, nil
}

func (c *fakeScaleDownClient) ReadRaftAutopilotState(context.Context) (*portopenbao.RaftAutopilotStateResponse, error) {
	if c.readErr != nil {
		return nil, c.readErr
	}
	return c.autopilotState, nil
}

func (c *fakeScaleDownClient) RemoveRaftPeer(_ context.Context, serverID string) error {
	c.calls = append(c.calls, "remove:"+serverID)
	c.removeCalls = append(c.removeCalls, serverID)
	return c.removeErr
}

func (c *fakeScaleDownClient) StepDownLeader(context.Context) error {
	c.calls = append(c.calls, "step-down")
	c.stepDownCalls++
	return c.stepDownErr
}

func (c *fakeScaleDownClient) PrepareLocalStepDown(context.Context) (portopenbao.LeaderStepDown, error) {
	c.calls = append(c.calls, "prepare-local")
	return c, nil
}

type fakeScaleDownFactory struct {
	client       Client
	newWithToken int
	baseURL      string
}

func (f *fakeScaleDownFactory) NewWithJWT(_ context.Context, baseURL, _, _ string) (Client, error) {
	f.baseURL = baseURL
	return f.client, nil
}

func (f *fakeScaleDownFactory) NewWithToken(baseURL, _ string) (Client, error) {
	f.baseURL = baseURL
	f.newWithToken++
	return f.client, nil
}

type fakeScaleDownFactoryProvider struct {
	factory       ClientFactory
	clusterKey    string
	caCert        []byte
	tlsServerName string
}

func (p *fakeScaleDownFactoryProvider) FactoryFor(clusterKey string, caCert []byte, tlsServerName string) ClientFactory {
	p.clusterKey = clusterKey
	p.caCert = append([]byte(nil), caCert...)
	p.tlsServerName = tlsServerName
	return p.factory
}

func TestPrepareVoterStepDown(t *testing.T) {
	c := &fakeScaleDownClient{raftConfig: &portopenbao.RaftConfigurationResponse{
		Config: portopenbao.RaftConfiguration{Servers: []portopenbao.RaftServer{
			{NodeID: "cluster-0", Voter: true, Leader: true},
			{NodeID: "cluster-1", Voter: true},
		}},
	}}
	mgr, cluster := newMaintenanceTestManager(c)
	factory := &fakeScaleDownFactory{client: c}
	mgr.clientFactoryProvider = &fakeScaleDownFactoryProvider{factory: factory}
	leader, err := mgr.PrepareVoterStepDown(t.Context(), cluster, "cluster-1")
	require.NoError(t, err)
	require.Nil(t, leader)
	leader, err = mgr.PrepareVoterStepDown(t.Context(), cluster, "cluster-0")
	require.NoError(t, err)
	require.NotNil(t, leader)
	require.Equal(t, "https://cluster-0.cluster.ns.svc:8200", factory.baseURL)
	require.Equal(t, []string{"read", "read", "prepare-local"}, c.calls)
	require.NoError(t, leader.StepDownLeader(t.Context()))
	require.Equal(t, []string{"read", "read", "prepare-local", "step-down"}, c.calls)
}

func allowScaleDown(context.Context) error { return nil }

func TestScaleDownRechecksBeforeRaftChanges(t *testing.T) {
	changed := errors.New("restore acquired the operation lock")
	for _, tc := range []struct {
		name           string
		reader, leader bool
		stopAfter      string
		want           []string
	}{
		{"Autopilot", false, false, "read-autopilot", []string{"read-autopilot", "read"}},
		{"step down", false, true, "read", []string{"read-autopilot", "configure", "read"}},
		{"remove voter", false, false, "read", []string{"read-autopilot", "configure", "read"}},
		{"remove reader", true, false, "read", []string{"read"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &fakeScaleDownClient{raftConfig: &portopenbao.RaftConfigurationResponse{Config: portopenbao.RaftConfiguration{
				Servers: []portopenbao.RaftServer{{NodeID: "cluster-2", Voter: !tc.reader, Leader: tc.leader}},
			}}}
			mgr, cluster := newMaintenanceTestManager(c)
			check := func(context.Context) error {
				if len(c.calls) > 0 && c.calls[len(c.calls)-1] == tc.stopAfter {
					return changed
				}
				return nil
			}
			var err error
			if tc.reader {
				err = mgr.RemoveReadReplicaForScaleDown(t.Context(), logr.Discard(), cluster, "cluster", 3, 2, check)
			} else {
				var voterRemovalAcknowledged bool
				voterRemovalAcknowledged, err = mgr.RemoveVoterForScaleDown(t.Context(), logr.Discard(), cluster, "cluster", 3, 2, check)
				require.False(t, voterRemovalAcknowledged)
			}
			require.ErrorIs(t, err, changed)
			require.Equal(t, tc.want, c.calls)
		})
	}
}

func TestScaleDownReadsMembershipAfterRefusedAutopilotChange(t *testing.T) {
	refused := errors.New("startup input is missing")
	for _, tc := range []struct {
		name    string
		voters  int32
		victim  bool
		readErr error
		want    error
		calls   []string
	}{
		{"absent peer", 3, false, nil, nil, []string{"read-autopilot", "read"}},
		{"present peer", 3, true, nil, refused, []string{"read-autopilot", "read"}},
		{"unreadable membership", 3, false, errors.New("unavailable"), refused, []string{"read-autopilot", "read"}},
		{"absent peer of two", 2, false, nil, refused, []string{"read-autopilot"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			servers := raftVoters(int(tc.voters) - 1)
			if tc.victim {
				servers = raftVoters(int(tc.voters))
			}
			c := &fakeScaleDownClient{readErr: tc.readErr, raftConfig: &portopenbao.RaftConfigurationResponse{
				Config: portopenbao.RaftConfiguration{Servers: servers},
			}}
			mgr, cluster := newMaintenanceTestManager(c)
			voterRemovalAcknowledged, err := mgr.RemoveVoterForScaleDown(t.Context(), logr.Discard(), cluster, "cluster", tc.voters, tc.voters-1,
				func(context.Context) error { return refused })
			require.False(t, voterRemovalAcknowledged)
			require.ErrorIs(t, err, tc.want)
			require.Equal(t, tc.calls, c.calls)
		})
	}
}

func raftVoters(count int) []portopenbao.RaftServer {
	servers := make([]portopenbao.RaftServer, 0, count)
	for i := range count {
		name := fmt.Sprintf("cluster-%d", i)
		servers = append(servers, portopenbao.RaftServer{NodeID: name, Address: name + ".cluster.ns.svc:8201", Voter: true, Leader: i == 0})
	}
	return servers
}

func TestScaleDownRequiresRetainedVoters(t *testing.T) {
	refused := errors.New("startup input is missing")
	reader := portopenbao.RaftServer{NodeID: "cluster-read-0", Address: "cluster-read-0.cluster.ns.svc:8201"}
	for _, tc := range []struct {
		name   string
		change func([]portopenbao.RaftServer) []portopenbao.RaftServer
		ok     bool
	}{
		{"all retained voters", func(s []portopenbao.RaftServer) []portopenbao.RaftServer { return s }, true},
		{"node IDs that are not Pod names", func(s []portopenbao.RaftServer) []portopenbao.RaftServer {
			s[0].NodeID, s[1].NodeID = "node-a", "node-b"
			return s
		}, true},
		{"address with scheme and cluster domain", func(s []portopenbao.RaftServer) []portopenbao.RaftServer {
			s[1].Address = "https://cluster-1.cluster.ns.svc.cluster.local:8201"
			return s
		}, true},
		{"read replica", func(s []portopenbao.RaftServer) []portopenbao.RaftServer { return append(s, reader) }, true},
		{"missing voter", func(s []portopenbao.RaftServer) []portopenbao.RaftServer { return s[:1] }, false},
		{"missing voter with read replica", func(s []portopenbao.RaftServer) []portopenbao.RaftServer { return append(s[:1], reader) }, false},
		{"nonvoting retained member", func(s []portopenbao.RaftServer) []portopenbao.RaftServer {
			s[1].Voter = false
			return s
		}, false},
		{"voting read replica", func(s []portopenbao.RaftServer) []portopenbao.RaftServer {
			r := reader
			r.Voter = true
			return append(s, r)
		}, false},
		{"duplicate node ID", func(s []portopenbao.RaftServer) []portopenbao.RaftServer {
			s[1].NodeID = s[0].NodeID
			return s
		}, false},
		{"duplicate address", func(s []portopenbao.RaftServer) []portopenbao.RaftServer {
			s[1].NodeID, s[1].Address = "node-b", s[0].Address
			return s
		}, false},
		{"empty node ID", func(s []portopenbao.RaftServer) []portopenbao.RaftServer {
			s[1].NodeID = ""
			return s
		}, false},
		{"node ID of another Pod", func(s []portopenbao.RaftServer) []portopenbao.RaftServer {
			s[1].NodeID = reader.NodeID
			return s
		}, false},
		{"unknown voter", func(s []portopenbao.RaftServer) []portopenbao.RaftServer {
			return append(s, portopenbao.RaftServer{NodeID: "node-c", Address: "10.0.0.3:8201", Voter: true})
		}, false},
		{"another namespace", func(s []portopenbao.RaftServer) []portopenbao.RaftServer {
			s[1].Address = "cluster-1.cluster.other.svc:8201"
			return s
		}, false},
	} {
		for _, pending := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/pending Autopilot %t", tc.name, pending), func(t *testing.T) {
				c := &fakeScaleDownClient{raftConfig: &portopenbao.RaftConfigurationResponse{
					Config: portopenbao.RaftConfiguration{Servers: tc.change(raftVoters(2))},
				}}
				mgr, cluster := newMaintenanceTestManager(c)
				if !pending {
					step := cluster.DeepCopy()
					step.Spec.Replicas = 2
					c.autopilotConfig = portopenbao.BuildAutopilotConfig(step)
				}
				voterRemovalAcknowledged, err := mgr.RemoveVoterForScaleDown(t.Context(), logr.Discard(), cluster, "cluster", 3, 2,
					func(context.Context) error { return refused })
				require.False(t, voterRemovalAcknowledged)
				require.Equal(t, []string{"read-autopilot", "read"}, c.calls)
				if tc.ok {
					require.NoError(t, err)
					return
				}
				require.ErrorContains(t, err, "cannot confirm the retained voters")
				require.Equal(t, pending, errors.Is(err, refused))
			})
		}
	}
}

func TestRemoveVoterForScaleDown_RemovesFollowerAndUpdatesAutopilot(t *testing.T) {
	t.Parallel()

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "ns", UID: maintenanceClusterUID},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Profile:  openbaov1alpha1.ProfileDevelopment,
			Replicas: 3,
			TLS:      openbaov1alpha1.TLSConfig{Enabled: true},
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{Initialized: true},
	}

	client := &fakeScaleDownClient{
		raftConfig: &portopenbao.RaftConfigurationResponse{
			Config: portopenbao.RaftConfiguration{
				Servers: []portopenbao.RaftServer{
					{NodeID: "cluster-0", Address: "https://cluster-0.cluster.ns.svc:8200", Leader: true, Voter: true},
					{NodeID: "cluster-1", Address: "https://cluster-1.cluster.ns.svc:8200", Voter: true},
					{NodeID: "cluster-2", Address: "https://cluster-2.cluster.ns.svc:8200", Voter: true},
				},
			},
		},
	}
	factory := &fakeScaleDownFactory{client: client}
	provider := &fakeScaleDownFactoryProvider{factory: factory}

	clientset := k8sfake.NewClientset(
		maintenanceRootTokenSecret(cluster),
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster-tls-ca", Namespace: "ns"},
			Data:       map[string][]byte{"ca.crt": []byte("pem-data")},
		},
	)

	mgr := NewManager(clientset, provider, nil)
	voterRemovalAcknowledged, err := mgr.RemoveVoterForScaleDown(t.Context(), logr.Discard(), cluster, "cluster", 3, 2, allowScaleDown)
	require.True(t, voterRemovalAcknowledged)
	if err != nil {
		t.Fatalf("RemoveVoterForScaleDown() error = %v", err)
	}

	if len(client.configureCalls) != 1 {
		t.Fatalf("expected one autopilot update, got %d", len(client.configureCalls))
	}
	if got := client.configureCalls[0].MinQuorum; got != 2 {
		t.Fatalf("autopilot min_quorum = %d, want 2", got)
	}
	if client.configureCalls[0].CleanupDeadServers {
		t.Fatalf("cleanup_dead_servers = true, want false for 2 replicas")
	}
	if len(client.removeCalls) != 1 || client.removeCalls[0] != "cluster-2" {
		t.Fatalf("removeCalls = %v, want [cluster-2]", client.removeCalls)
	}
	if client.stepDownCalls != 0 {
		t.Fatalf("stepDownCalls = %d, want 0", client.stepDownCalls)
	}
	if factory.newWithToken != 1 {
		t.Fatalf("NewWithToken() calls = %d, want 1", factory.newWithToken)
	}
	if provider.clusterKey != maintenanceClusterUID {
		t.Fatalf("clusterKey = %q, want cluster-uid", provider.clusterKey)
	}
	if string(provider.caCert) != "pem-data" {
		t.Fatalf("caCert = %q, want pem-data", string(provider.caCert))
	}
	if provider.tlsServerName != "openbao-cluster-cluster.local" {
		t.Fatalf("tlsServerName = %q, want openbao-cluster-cluster.local", provider.tlsServerName)
	}
	if want := []string{"read-autopilot", "configure", "read", "remove:cluster-2"}; !slices.Equal(client.calls, want) {
		t.Fatalf("calls = %v, want %v", client.calls, want)
	}
}

func TestRemoveVoterForScaleDown_StepsDownLeaderVictim(t *testing.T) {
	t.Parallel()

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "ns", UID: maintenanceClusterUID},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Profile:  openbaov1alpha1.ProfileDevelopment,
			Replicas: 3,
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{Initialized: true},
	}

	client := &fakeScaleDownClient{
		raftConfig: &portopenbao.RaftConfigurationResponse{
			Config: portopenbao.RaftConfiguration{
				Servers: []portopenbao.RaftServer{
					{NodeID: "cluster-0", Address: "https://cluster-0.cluster.ns.svc:8200", Voter: true},
					{NodeID: "cluster-1", Address: "https://cluster-1.cluster.ns.svc:8200", Voter: true},
					{NodeID: "cluster-2", Address: "https://cluster-2.cluster.ns.svc:8200", Leader: true, Voter: true},
				},
			},
		},
	}

	clientset := k8sfake.NewClientset(
		maintenanceRootTokenSecret(cluster),
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster-tls-ca", Namespace: "ns"},
			Data:       map[string][]byte{"ca.crt": []byte("pem-data")},
		},
	)

	mgr := NewManager(clientset, &fakeScaleDownFactoryProvider{factory: &fakeScaleDownFactory{client: client}}, nil)
	voterRemovalAcknowledged, err := mgr.RemoveVoterForScaleDown(t.Context(), logr.Discard(), cluster, "cluster", 3, 2, allowScaleDown)
	require.False(t, voterRemovalAcknowledged)
	if err == nil || !strings.Contains(err.Error(), "waiting for leader step-down on cluster-2 to complete") {
		t.Fatalf("expected step-down wait error, got %v", err)
	}
	if client.stepDownCalls != 1 {
		t.Fatalf("stepDownCalls = %d, want 1", client.stepDownCalls)
	}
	if len(client.removeCalls) != 0 {
		t.Fatalf("removeCalls = %v, want none", client.removeCalls)
	}
	if operatorerrors.IsTransient(err) || operatorerrors.IsPermanent(err) {
		t.Fatalf("leader wait error gained a classification: %v", err)
	}
	if want := []string{"read-autopilot", "configure", "read", "step-down"}; !slices.Equal(client.calls, want) {
		t.Fatalf("calls = %v, want %v", client.calls, want)
	}
}

func TestRemoveReadReplicaForScaleDown_RemovesNonVoter(t *testing.T) {
	t.Parallel()

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "ns", UID: maintenanceClusterUID},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Profile:  openbaov1alpha1.ProfileDevelopment,
			Replicas: 3,
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{Initialized: true},
	}

	client := &fakeScaleDownClient{
		raftConfig: &portopenbao.RaftConfigurationResponse{
			Config: portopenbao.RaftConfiguration{
				Servers: []portopenbao.RaftServer{
					{NodeID: "cluster-0", Address: "https://cluster-0.cluster.ns.svc:8200", Leader: true, Voter: true},
					{NodeID: "cluster-read-0", Address: "https://cluster-read-0.cluster.ns.svc:8200", Voter: false},
					{NodeID: "cluster-read-1", Address: "https://cluster-read-1.cluster.ns.svc:8200", Voter: false},
				},
			},
		},
	}

	clientset := k8sfake.NewClientset(
		maintenanceRootTokenSecret(cluster),
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster-tls-ca", Namespace: "ns"},
			Data:       map[string][]byte{"ca.crt": []byte("pem-data")},
		},
	)

	mgr := NewManager(clientset, &fakeScaleDownFactoryProvider{factory: &fakeScaleDownFactory{client: client}}, nil)
	err := mgr.RemoveReadReplicaForScaleDown(context.Background(), logr.Discard(), cluster, "cluster-read", 2, 1, allowScaleDown)
	if err != nil {
		t.Fatalf("RemoveReadReplicaForScaleDown() error = %v", err)
	}
	if len(client.removeCalls) != 1 || client.removeCalls[0] != "cluster-read-1" {
		t.Fatalf("removeCalls = %v, want [cluster-read-1]", client.removeCalls)
	}
	if len(client.configureCalls) != 0 {
		t.Fatalf("configureCalls = %v, want none", client.configureCalls)
	}
	if client.stepDownCalls != 0 {
		t.Fatalf("stepDownCalls = %d, want 0", client.stepDownCalls)
	}
	if want := []string{"read", "remove:cluster-read-1"}; !slices.Equal(client.calls, want) {
		t.Fatalf("calls = %v, want %v", client.calls, want)
	}
}

func TestRemoveVoterForScaleDown_OperationResults(t *testing.T) {
	t.Parallel()

	failure := errors.New("injected failure")
	follower := &portopenbao.RaftConfigurationResponse{Config: portopenbao.RaftConfiguration{
		Servers: []portopenbao.RaftServer{{NodeID: "peer-id", Address: "cluster-2.cluster.ns.svc", Voter: true}},
	}}
	leader := &portopenbao.RaftConfigurationResponse{Config: portopenbao.RaftConfiguration{
		Servers: []portopenbao.RaftServer{{NodeID: "peer-id", Address: "cluster-2.cluster.ns.svc", Leader: true, Voter: true}},
	}}
	nonvoter := &portopenbao.RaftConfigurationResponse{Config: portopenbao.RaftConfiguration{
		Servers: []portopenbao.RaftServer{{NodeID: "peer-id", Address: "cluster-2.cluster.ns.svc"}},
	}}
	nonvoterLeader := &portopenbao.RaftConfigurationResponse{Config: portopenbao.RaftConfiguration{
		Servers: []portopenbao.RaftServer{{NodeID: "peer-id", Address: "cluster-2.cluster.ns.svc", Leader: true}},
	}}
	tests := []struct {
		name        string
		readReplica bool
		client      *fakeScaleDownClient
		wantCalls   []string
		wantError   string
		wantClass   error
		wantCause   error
	}{
		{
			name: "configure failure stops before membership read", client: &fakeScaleDownClient{configureErr: failure, raftConfig: follower},
			wantCalls: []string{"read-autopilot", "configure"}, wantError: "transient connection error: failed to configure Raft Autopilot: injected failure",
			wantClass: operatorerrors.ErrTransientConnection, wantCause: failure,
		},
		{
			name: "membership failure stops before removal", client: &fakeScaleDownClient{readErr: failure, raftConfig: follower},
			wantCalls: []string{"read-autopilot", "configure", "read"}, wantError: "failed to read Raft configuration before scale down: injected failure", wantCause: failure,
		},
		{
			name: "step-down failure never removes peer", client: &fakeScaleDownClient{raftConfig: leader, stepDownErr: failure},
			wantCalls: []string{"read-autopilot", "configure", "read", "step-down"}, wantError: "failed to step down leader cluster-2 before scale down: injected failure", wantCause: failure,
		},
		{
			name: "successful step-down waits without removal", client: &fakeScaleDownClient{raftConfig: leader},
			wantCalls: []string{"read-autopilot", "configure", "read", "step-down"}, wantError: "waiting for leader step-down on cluster-2 to complete",
		},
		{
			name: "removal failure preserves server id", client: &fakeScaleDownClient{raftConfig: follower, removeErr: failure},
			wantCalls: []string{"read-autopilot", "configure", "read", "remove:peer-id"}, wantError: `failed to remove Raft peer "peer-id" before scale down: injected failure`, wantCause: failure,
		},
		{
			name: "nil membership cannot confirm removal", client: &fakeScaleDownClient{},
			wantCalls: []string{"read-autopilot", "configure", "read"}, wantError: "cannot confirm the retained voters: no Raft membership was returned",
		},
		{
			name: "empty membership cannot confirm removal", client: &fakeScaleDownClient{raftConfig: &portopenbao.RaftConfigurationResponse{}},
			wantCalls: []string{"read-autopilot", "configure", "read"}, wantError: "cannot confirm the retained voters: found 0 of 2 expected voters",
		},
		{
			name: "absent peer still configures autopilot", wantCalls: []string{"read-autopilot", "configure", "read"},
			client: &fakeScaleDownClient{raftConfig: &portopenbao.RaftConfigurationResponse{Config: portopenbao.RaftConfiguration{Servers: raftVoters(2)}}},
		},
		{
			name: "read replica membership failure", readReplica: true, client: &fakeScaleDownClient{raftConfig: nonvoter, readErr: failure},
			wantCalls: []string{"read"}, wantError: "failed to read Raft configuration before read-replica scale down: injected failure", wantCause: failure,
		},
		{
			name: "read replica removal failure", readReplica: true, client: &fakeScaleDownClient{raftConfig: nonvoter, removeErr: failure},
			wantCalls: []string{"read", "remove:peer-id"}, wantError: `failed to remove read-replica Raft peer "peer-id" before scale down: injected failure`, wantCause: failure,
		},
		{
			name: "read replica voter refusal", readReplica: true, client: &fakeScaleDownClient{raftConfig: follower},
			wantCalls: []string{"read"}, wantError: "permanent prerequisites missing: read-replica pod cluster-2 is registered as a voter; refusing read-replica scale down",
			wantClass: operatorerrors.ErrPermanentPrerequisitesMissing,
		},
		{
			name: "read replica voter leader refusal precedes step-down", readReplica: true, client: &fakeScaleDownClient{raftConfig: leader},
			wantCalls: []string{"read"}, wantError: "permanent prerequisites missing: read-replica pod cluster-2 is registered as a voter; refusing read-replica scale down",
			wantClass: operatorerrors.ErrPermanentPrerequisitesMissing,
		},
		{name: "read replica nonvoter leader is removed without step-down", readReplica: true, client: &fakeScaleDownClient{raftConfig: nonvoterLeader}, wantCalls: []string{"read", "remove:peer-id"}},
		{name: "read replica nil membership", readReplica: true, client: &fakeScaleDownClient{}, wantCalls: []string{"read"}},
		{name: "read replica absent peer", readReplica: true, client: &fakeScaleDownClient{raftConfig: &portopenbao.RaftConfigurationResponse{}}, wantCalls: []string{"read"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mgr, cluster := newMaintenanceTestManager(tt.client)
			before := cluster.DeepCopy()
			var err error
			if tt.readReplica {
				err = mgr.RemoveReadReplicaForScaleDown(t.Context(), logr.Discard(), cluster, "cluster", 3, 2, allowScaleDown)
			} else {
				var voterRemovalAcknowledged bool
				voterRemovalAcknowledged, err = mgr.RemoveVoterForScaleDown(t.Context(), logr.Discard(), cluster, "cluster", 3, 2, allowScaleDown)
				require.False(t, voterRemovalAcknowledged)
			}
			if tt.wantError == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			} else if err == nil || err.Error() != tt.wantError {
				t.Fatalf("error = %v, want %q", err, tt.wantError)
			}
			if tt.wantClass != nil {
				if !errors.Is(err, tt.wantClass) {
					t.Errorf("error = %v, want classification %v", err, tt.wantClass)
				}
			} else if operatorerrors.IsTransient(err) || operatorerrors.IsPermanent(err) {
				t.Errorf("error gained a classification: %v", err)
			}
			if tt.wantCause != nil && !errors.Is(err, tt.wantCause) {
				t.Errorf("error = %v, want wrapped cause %v", err, tt.wantCause)
			}
			if !slices.Equal(tt.client.calls, tt.wantCalls) {
				t.Errorf("calls = %v, want %v", tt.client.calls, tt.wantCalls)
			}
			if !tt.readReplica && (len(tt.client.configureCalls) != 1 || tt.client.configureCalls[0].MinQuorum != 2) {
				t.Errorf("configure calls = %+v, want desired replicas quorum 2", tt.client.configureCalls)
			}
			if !reflect.DeepEqual(cluster, before) {
				t.Fatal("scale-down preparation mutated the input cluster")
			}
		})
	}
}

func TestRemoveVoterForScaleDown_NoDownscaleSkipsValidation(t *testing.T) {
	t.Parallel()

	mgr := &Manager{}
	for _, replicas := range []int32{2, 3} {
		voterRemovalAcknowledged, err := mgr.RemoveVoterForScaleDown(t.Context(), logr.Discard(), nil, "", 2, replicas, allowScaleDown)
		require.False(t, voterRemovalAcknowledged)
		if err != nil {
			t.Errorf("RemoveVoterForScaleDown(2, %d) = %v, want nil", replicas, err)
		}
		if err := mgr.RemoveReadReplicaForScaleDown(context.Background(), logr.Discard(), nil, "", 2, replicas, allowScaleDown); err != nil {
			t.Errorf("RemoveReadReplicaForScaleDown(2, %d) = %v, want nil", replicas, err)
		}
	}
}

func TestAutopilotConfiguration_ErrorClassification(t *testing.T) {
	t.Parallel()

	for _, initial := range []bool{true, false} {
		t.Run(fmt.Sprintf("initial=%t", initial), func(t *testing.T) {
			failure := errors.New("configuration rejected")
			client := &fakeScaleDownClient{configureErr: failure}
			mgr, cluster := newMaintenanceTestManager(client)
			var err error
			wantText := "failed to configure Raft Autopilot: configuration rejected"
			if initial {
				err = mgr.ConfigureAutopilot(context.Background(), logr.Discard(), cluster, "root-token")
			} else {
				err = mgr.ReconcileAutopilotConfig(context.Background(), logr.Discard(), cluster, portopenbao.BuildAutopilotConfig(cluster))
				wantText = "transient connection error: " + wantText
			}
			if err == nil || err.Error() != wantText || !errors.Is(err, failure) {
				t.Fatalf("error = %v, want %q wrapping %v", err, wantText, failure)
			}
			if operatorerrors.IsTransient(err) != !initial || operatorerrors.IsPermanent(err) {
				t.Errorf("unexpected error classification: %v", err)
			}
			want := []string{"configure"}
			if !initial {
				want = append([]string{"read-autopilot"}, want...)
			}
			if !slices.Equal(client.calls, want) {
				t.Errorf("calls = %v, want %v", client.calls, want)
			}
		})
	}
}

func TestAutopilotConfiguration_InvalidConfig(t *testing.T) {
	t.Parallel()

	for _, initial := range []bool{true, false} {
		t.Run(fmt.Sprintf("initial=%t", initial), func(t *testing.T) {
			failure := portopenbao.NewAPIError("autopilot config request failed", http.StatusBadRequest,
				[]byte(`{"errors":["invalid Autopilot configuration"]}`))
			client := &fakeScaleDownClient{configureErr: failure}
			mgr, cluster := newMaintenanceTestManager(client)
			var err error
			if initial {
				err = mgr.ConfigureAutopilot(t.Context(), logr.Discard(), cluster, "root-token")
			} else {
				err = mgr.ReconcileAutopilotConfig(t.Context(), logr.Discard(), cluster, portopenbao.BuildAutopilotConfig(cluster))
			}
			if !errors.Is(err, failure) || !portopenbao.IsStatus(err, http.StatusBadRequest) {
				t.Fatalf("error = %v, want original HTTP 400 rejection", err)
			}
			if operatorerrors.IsTransient(err) || operatorerrors.IsPermanent(err) != !initial {
				t.Fatalf("unexpected error classification: %v", err)
			}
		})
	}
}

const maintenanceClusterUID = "cluster-uid"

func maintenanceRootTokenSecret(cluster *openbaov1alpha1.OpenBaoCluster) *corev1.Secret {
	owner := metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:            cluster.Name + constants.SuffixRootToken,
			Namespace:       cluster.Namespace,
			OwnerReferences: []metav1.OwnerReference{*owner},
			Annotations:     map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)},
		},
		Data: map[string][]byte{rootTokenSecretKey: []byte("fixture")},
	}
}

func newMaintenanceTestManager(client *fakeScaleDownClient) (*Manager, *openbaov1alpha1.OpenBaoCluster) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "ns", UID: maintenanceClusterUID},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Profile: openbaov1alpha1.ProfileDevelopment, Replicas: 3,
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{Initialized: true},
	}
	clientset := k8sfake.NewClientset(
		maintenanceRootTokenSecret(cluster),
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster-tls-ca", Namespace: "ns"},
			Data:       map[string][]byte{"ca.crt": []byte("pem-data")},
		},
	)
	return NewManager(clientset, &fakeScaleDownFactoryProvider{factory: &fakeScaleDownFactory{client: client}}, nil), cluster
}

func TestWrapScaleDownPermissionError_SelfInitClusterRequiresUpdatedPolicy(t *testing.T) {
	t.Parallel()

	mgr := &Manager{}
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "ns"},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			SelfInit: &openbaov1alpha1.SelfInitConfig{
				Enabled: true,
				OIDC:    &openbaov1alpha1.SelfInitOIDCConfig{Enabled: true},
			},
		},
	}

	err := mgr.wrapScaleDownPermissionError(cluster, fmt.Errorf("read raft config: %w", &portopenbao.APIError{
		Operation:    "raft configuration request failed",
		StatusCode:   http.StatusForbidden,
		ResponseBody: `{"errors":["permission denied"]}`,
	}))
	if err == nil {
		t.Fatal("expected permission error")
	}
	if !operatorerrors.IsPermanent(err) {
		t.Fatalf("expected permanent classification, got %v", err)
	}
	if !strings.Contains(err.Error(), "remove-peer") {
		t.Fatalf("expected permission guidance, got %v", err)
	}
}

func TestAutopilotReconcileReadsBeforeWriting(t *testing.T) {
	for _, tt := range []struct {
		name        string
		scaleDown   bool
		drift       bool
		readFailure bool
	}{
		{name: "steady reconciliation"},
		{name: "reconciliation repairs drift", drift: true},
		{name: "reconciliation read failure", readFailure: true},
		{name: "scale down already configured", scaleDown: true},
		{name: "scale down configuration drift", scaleDown: true, drift: true},
		{name: "scale down read failure", scaleDown: true, readFailure: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := &fakeScaleDownClient{raftConfig: &portopenbao.RaftConfigurationResponse{Config: portopenbao.RaftConfiguration{Servers: raftVoters(2)}}}
			mgr, cluster := newMaintenanceTestManager(c)
			target := cluster.DeepCopy()
			if tt.scaleDown {
				target.Spec.Replicas = 2
			}
			c.autopilotConfig = portopenbao.BuildAutopilotConfig(target)
			c.autopilotConfig.DeadServerLastContactThreshold = "300s"
			if tt.drift {
				c.autopilotConfig.MinQuorum++
			}
			failure := errors.New("config read failed")
			if tt.readFailure {
				c.autopilotReadErr = failure
			}
			var err error
			if tt.scaleDown {
				_, err = mgr.RemoveVoterForScaleDown(t.Context(), logr.Discard(), cluster, "cluster", 3, 2, allowScaleDown)
			} else {
				err = mgr.ReconcileAutopilotConfig(t.Context(), logr.Discard(), cluster, portopenbao.BuildAutopilotConfig(cluster))
			}
			want := []string{"read-autopilot"}
			if tt.readFailure {
				if !errors.Is(err, failure) || !operatorerrors.IsTransient(err) {
					t.Fatalf("expected transient read failure, got %v", err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if tt.drift {
					want = append(want, "configure")
				}
				if tt.scaleDown {
					want = append(want, "read")
				}
			}
			if !slices.Equal(c.calls, want) {
				t.Fatalf("calls = %v, want %v", c.calls, want)
			}
			if !tt.readFailure {
				c.calls = nil
				if tt.scaleDown {
					_, err = mgr.RemoveVoterForScaleDown(t.Context(), logr.Discard(), cluster, "cluster", 3, 2, allowScaleDown)
				} else {
					err = mgr.ReconcileAutopilotConfig(t.Context(), logr.Discard(), cluster, portopenbao.BuildAutopilotConfig(cluster))
				}
				if err != nil {
					t.Fatal(err)
				}
				want = []string{"read-autopilot"}
				if tt.scaleDown {
					want = append(want, "read")
				}
				if !slices.Equal(c.calls, want) {
					t.Fatalf("repeat calls = %v, want %v", c.calls, want)
				}
			}
		})
	}
}

// A malformed Target object must not select legacy root-token authentication,
// even when admission enforcement is disabled or an old object bypassed it.
func TestTargetJWT_IssuanceFailureNeverUsesRootToken(t *testing.T) {
	t.Parallel()
	for _, selfInit := range []*openbaov1alpha1.SelfInitConfig{nil, {Enabled: true}} {
		cluster := &openbaov1alpha1.OpenBaoCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "ns", UID: maintenanceClusterUID},
			Spec: openbaov1alpha1.OpenBaoClusterSpec{
				ControllerJWTMode: openbaov1alpha1.ControllerJWTModeTarget,
				SelfInit:          selfInit, Replicas: 3, TLS: openbaov1alpha1.TLSConfig{Enabled: true},
			},
			Status: openbaov1alpha1.OpenBaoClusterStatus{Initialized: true},
		}
		clientset := k8sfake.NewClientset(
			maintenanceRootTokenSecret(cluster),
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "cluster-tls-ca", Namespace: "ns"},
				Data: map[string][]byte{"ca.crt": []byte("pem-data")}},
		)
		factory := &fakeScaleDownFactory{}
		issuanceErr := errors.New("target issuance unavailable")
		provider := controllerTokenProviderFunc(func(context.Context, *openbaov1alpha1.OpenBaoCluster) (string, error) {
			return "", issuanceErr
		})
		mgr := NewManager(clientset, &fakeScaleDownFactoryProvider{factory: factory}, provider)
		_, err := mgr.newAuthenticatedRaftClient(context.Background(), cluster, autopilotBaseURL(cluster))
		if !errors.Is(err, issuanceErr) {
			t.Fatalf("scale-down error = %v, want issuance error", err)
		}
		leader, err := mgr.PrepareVoterStepDown(t.Context(), cluster, "cluster-0")
		require.ErrorIs(t, err, issuanceErr)
		require.Nil(t, leader)
		err = mgr.ReconcileAutopilotConfig(context.Background(), logr.Discard(), cluster, portopenbao.BuildAutopilotConfig(cluster))
		if !errors.Is(err, issuanceErr) {
			t.Fatalf("Autopilot error = %v, want issuance error", err)
		}
		if factory.newWithToken != 0 {
			t.Fatal("Target authentication fell back to the root token")
		}
	}
}

type controllerTokenProviderFunc func(context.Context, *openbaov1alpha1.OpenBaoCluster) (string, error)

func (f controllerTokenProviderFunc) Token(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (string, error) {
	return f(ctx, cluster)
}

func TestNewOpenBaoClientsUseClusterUID(t *testing.T) {
	t.Parallel()
	for _, jwt := range []bool{false, true} {
		t.Run(fmt.Sprintf("JWT=%t", jwt), func(t *testing.T) {
			provider := &fakeScaleDownFactoryProvider{factory: &fakeScaleDownFactory{client: &fakeScaleDownClient{}}}
			tokens := controllerTokenProviderFunc(func(context.Context, *openbaov1alpha1.OpenBaoCluster) (string, error) {
				return "test-jwt", nil
			})
			manager := NewManager(k8sfake.NewClientset(), provider, tokens)
			for _, uid := range []types.UID{"old-uid", "new-uid"} {
				cluster := &openbaov1alpha1.OpenBaoCluster{
					ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "same-name", UID: uid},
				}
				var err error
				if jwt {
					_, err = manager.newOpenBaoClient(t.Context(), cluster, autopilotBaseURL(cluster))
				} else {
					_, err = manager.newOpenBaoClientWithToken(t.Context(), cluster, autopilotBaseURL(cluster), "test-token")
				}
				require.NoError(t, err)
				require.Equal(t, string(uid), provider.clusterKey)
			}
		})
	}
}
