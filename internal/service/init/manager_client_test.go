package init

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/openbao"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

func TestNewOpenBaoClientsUsesClusterUID(t *testing.T) {
	t.Parallel()
	clients := openbao.NewClientManager(portopenbao.ClientConfig{})
	t.Cleanup(clients.Close)
	manager := newTestManager(t, &rest.Config{}, kubernetesfake.NewClientset(), clients)
	for _, tt := range []struct {
		uid types.UID
		ip  string
		url string
	}{
		{uid: "old-uid", ip: "192.0.2.1", url: "https://192.0.2.1:8200"},
		{uid: "new-uid", ip: "2001:db8::1", url: "https://[2001:db8::1]:8200"},
	} {
		t.Run(string(tt.uid), func(t *testing.T) {
			cluster := &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "same-name", UID: tt.uid},
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: cluster.Namespace, Name: "same-name-blue-0"},
				Status:     corev1.PodStatus{PodIP: tt.ip},
			}
			clients, err := manager.newOpenBaoClients(t.Context(), cluster, pod)
			require.NoError(t, err)
			require.Len(t, clients, 1)
			require.Equal(t, tt.url, clients[0].BaseURL())
		})
	}
	require.ElementsMatch(t, []string{"old-uid", "new-uid"}, clients.ClusterKeys())
}

func TestNewOpenBaoClientsWaitForPodIP(t *testing.T) {
	t.Parallel()
	manager := newTestManager(t, &rest.Config{}, kubernetesfake.NewClientset(), nil)
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "cluster"},
	}
	clients, err := manager.newOpenBaoClients(t.Context(), cluster, &corev1.Pod{})
	require.Nil(t, clients)
	require.ErrorContains(t, err, "has no eligible IP address")
	require.True(t, operatorerrors.IsTransient(err))
}

func TestBootstrapPodAddressesExcludeNonUnicast(t *testing.T) {
	t.Parallel()
	for _, address := range []string{
		"127.0.0.1", "::ffff:127.0.0.1", "::1", "169.254.1.1", "fe80::1",
		"224.0.0.1", "ff02::1", "0.0.0.0", "::", "fd00::1%test",
	} {
		t.Run(address, func(t *testing.T) {
			pod := &corev1.Pod{Status: corev1.PodStatus{PodIP: address}}
			require.Empty(t, bootstrapPodAddresses(pod))
		})
	}
}

func TestBootstrapPodAddressesKeepPrimaryAndSecondary(t *testing.T) {
	t.Parallel()
	const primary = "::ffff:10.20.30.40"
	const secondary = "fd00::2"
	pod := &corev1.Pod{Status: corev1.PodStatus{
		PodIP:  primary,
		PodIPs: []corev1.PodIP{{IP: primary}, {IP: secondary}},
	}}
	require.Equal(t, []netip.Addr{netip.MustParseAddr("10.20.30.40"), netip.MustParseAddr(secondary)},
		bootstrapPodAddresses(pod))
}

func TestProbeBootstrapHealthLeavesTimeForSecondaryAddress(t *testing.T) {
	t.Parallel()
	primary := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer primary.Close()
	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"initialized":false,"sealed":true}`))
	}))
	defer secondary.Close()
	first, err := openbao.NewClient(portopenbao.ClientConfig{BaseURL: primary.URL})
	require.NoError(t, err)
	second, err := openbao.NewClient(portopenbao.ClientConfig{BaseURL: secondary.URL})
	require.NoError(t, err)

	selected, health, err := probeBootstrapHealth(t.Context(), []*openbao.Client{first, second}, 3*time.Second)
	require.NoError(t, err)
	require.Same(t, second, selected)
	require.False(t, health.Initialized)
	require.True(t, health.Sealed)
}
