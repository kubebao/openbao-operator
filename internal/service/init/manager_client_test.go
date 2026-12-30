package init

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	restfake "k8s.io/client-go/rest/fake"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/openbao"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

func TestNewOpenBaoClientKeepsBootstrapDNSAndClusterUID(t *testing.T) {
	t.Parallel()
	clients := openbao.NewClientManager(portopenbao.ClientConfig{})
	t.Cleanup(clients.Close)
	manager := newTestManager(t, &rest.Config{}, kubernetesfake.NewClientset(), clients)
	for _, uid := range []types.UID{"old-uid", "new-uid"} {
		t.Run(string(uid), func(t *testing.T) {
			cluster := &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "same-name", UID: uid},
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: cluster.Namespace, Name: "same-name-0"},
				Status:     corev1.PodStatus{PodIP: "192.0.2.1"},
			}
			client, err := manager.newOpenBaoClient(t.Context(), cluster, pod)
			require.NoError(t, err)
			require.Equal(t, "https://same-name-0.same-name.tenant-a.svc:8200", client.BaseURL())
		})
	}
	require.ElementsMatch(t, []string{"old-uid", "new-uid"}, clients.ClusterKeys())
}

func TestRevisionedVoterOnlySupportsSelfInit(t *testing.T) {
	t.Parallel()
	clients := openbao.NewClientManager(portopenbao.ClientConfig{})
	t.Cleanup(clients.Close)
	manager := newTestManager(t, &rest.Config{}, kubernetesfake.NewClientset(), clients)
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "cluster"},
		Status:     openbaov1alpha1.OpenBaoClusterStatus{AcceptedUpgradeStrategy: openbaov1alpha1.UpdateStrategyRollingUpdate},
	}
	cluster.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{Revision: "retained"})
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: cluster.Namespace, Name: "cluster-retained-0"}}
	client, err := manager.newOpenBaoClient(t.Context(), cluster, pod)
	require.NoError(t, err)
	require.Equal(t, "https://cluster-retained-0.cluster.tenant-a.svc:8200", client.BaseURL())

	client, _, err = manager.prepareOperatorInit(t.Context(), cluster, pod)
	require.Nil(t, client)
	require.ErrorContains(t, err, "requires an unrevisioned voter")
	require.True(t, operatorerrors.IsTransient(err))

	pod.Name = "cluster-candidate-0"
	_, err = manager.newOpenBaoClient(t.Context(), cluster, pod)
	require.ErrorContains(t, err, "requires the first voter")
}

func TestBootstrapPodIPs(t *testing.T) {
	const v4, v6 = "192.0.2.1", "2001:db8::1"
	for _, tt := range []struct {
		name, primary string
		ips, want     []string
	}{
		{"primary only", v4, nil, []string{v4}},
		{"IPv6 only", v6, []string{v6}, []string{v6}},
		{"dual stack", v6, []string{v6, v4}, []string{v6, v4}},
		{"missing status", "", nil, nil},
		{"different primary", v6, []string{v4}, nil},
		{"malformed secondary", v4, []string{v4, "invalid"}, nil},
		{"duplicate family", v4, []string{v4, "192.0.2.2"}, nil},
		{"loopback", "::ffff:127.0.0.1", nil, nil},
		{"link local", "169.254.1.1", nil, nil},
		{"zone", "2001:db8::1%eth0", nil, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			status := corev1.PodStatus{PodIP: tt.primary}
			for _, ip := range tt.ips {
				status.PodIPs = append(status.PodIPs, corev1.PodIP{IP: ip})
			}
			got, err := bootstrapPodIPs(status)
			if tt.want == nil {
				require.Error(t, err)
				require.Empty(t, got)
				return
			}
			require.NoError(t, err)
			require.Len(t, got, len(tt.want))
			for i, ip := range tt.want {
				require.Equal(t, netip.MustParseAddr(ip), got[i])
			}
		})
	}
}

func TestSelfInitHealthRequiresTheSameVoter(t *testing.T) {
	for _, tt := range []struct {
		name             string
		sealed, complete bool
		change           func(*corev1.Pod)
	}{
		{name: "delayed seal label", complete: true},
		{name: "still sealed", sealed: true},
		{name: "replacement reuses the address", change: func(p *corev1.Pod) { p.UID = "replacement" }},
		{name: "registration changes", change: func(p *corev1.Pod) {
			p.Labels[portopenbao.LabelInitialized] = "false"
			p.ResourceVersion = "2"
		}},
		{name: "owner lost", change: func(p *corev1.Pod) { p.OwnerReferences = nil }},
		{name: "different voter controller", change: func(p *corev1.Pod) { p.OwnerReferences[0].Name = "cluster-candidate" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "default"},
				Status:     openbaov1alpha1.OpenBaoClusterStatus{AcceptedUpgradeStrategy: openbaov1alpha1.UpdateStrategyRollingUpdate},
			}
			cluster.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{Revision: "retained"})
			pod := registeredBootstrapPod(cluster)
			pod.Name, pod.ResourceVersion = "cluster-retained-0", "1"
			pod.Status.PodIP = "192.0.2.1"
			pod.Labels[portopenbao.LabelSealed] = "true"
			sts := bindBootstrapTestPod(cluster, pod)
			clientset := kubernetesfake.NewClientset(sts, pod)
			manager := newTestManager(t, &rest.Config{}, clientset, nil)
			observe := func(ctx context.Context, ips []netip.Addr) (*portopenbao.HealthStatus, error) {
				require.Equal(t, []netip.Addr{netip.MustParseAddr(pod.Status.PodIP)}, ips)
				if tt.change != nil {
					current := pod.DeepCopy()
					tt.change(current)
					_, err := clientset.CoreV1().Pods(pod.Namespace).Update(ctx, current, metav1.UpdateOptions{})
					require.NoError(t, err)
				}
				return &portopenbao.HealthStatus{Initialized: true, Sealed: tt.sealed}, nil
			}
			confirmed, err := manager.confirmSelfInitHealth(t.Context(), cluster, pod, observe)
			require.NoError(t, err)
			require.Equal(t, tt.complete, confirmed)
		})
	}
}

func TestSelfInitOwnershipRecheckUsesReconcileDeadline(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "default"},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-0", Namespace: "default", ResourceVersion: "1"},
		Status:     corev1.PodStatus{PodIP: "192.0.2.1"},
	}
	sts := bindBootstrapTestPod(cluster, pod)
	resources := map[string]metav1.Object{
		"/apis/apps/v1/namespaces/default/statefulsets/cluster": sts,
		"/api/v1/namespaces/default/pods/cluster-0":             pod,
	}

	for _, tt := range []struct {
		name      string
		timeout   time.Duration
		confirmed bool
	}{
		{"health deadline passes during lookup", bootstrapHealthTimeout + 3*time.Second, true},
		{"reconcile deadline passes during lookup", bootstrapHealthTimeout + time.Second, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Health returns with one second left. Each Kubernetes read takes 1.5 seconds.
				observe := func(ctx context.Context, _ []netip.Addr) (*portopenbao.HealthStatus, error) {
					deadline, ok := ctx.Deadline()
					require.True(t, ok)
					require.Equal(t, bootstrapHealthTimeout, time.Until(deadline))
					<-time.After(bootstrapHealthTimeout - time.Second)
					return &portopenbao.HealthStatus{Initialized: true}, nil
				}
				api := restfake.CreateHTTPClient(func(req *http.Request) (*http.Response, error) {
					require.Contains(t, resources, req.URL.Path)
					select {
					case <-time.After(1500 * time.Millisecond):
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
					body, err := json.Marshal(resources[req.URL.Path])
					require.NoError(t, err)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(bytes.NewReader(body)),
					}, nil
				})
				cfg := &rest.Config{Host: "https://kubernetes.test"}
				clientset, err := kubernetes.NewForConfigAndClient(cfg, api)
				require.NoError(t, err)
				manager := newTestManager(t, cfg, clientset, nil)
				ctx, cancel := context.WithTimeout(t.Context(), tt.timeout)
				defer cancel()
				confirmed, err := manager.confirmSelfInitHealth(ctx, cluster, pod, observe)
				require.ErrorIs(t, err, ctx.Err())
				require.Equal(t, tt.confirmed, confirmed)
			})
		})
	}
}
