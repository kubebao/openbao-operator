//go:build component

package snapshot_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/util/cert"

	"github.com/kubebao/openbao-operator/internal/adapter/openbao"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

func TestSnapshotRecoveryPoint(t *testing.T) {
	timeout := 45 * time.Second
	if deadline, ok := t.Deadline(); ok {
		timeout = min(timeout, time.Until(deadline)-time.Second)
	}
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	node := startNode(ctx, t)
	client := node.initialize(ctx, t)

	capture := func() []byte {
		t.Helper()
		var data bytes.Buffer
		if err := client.Snapshot(ctx, &data); err != nil {
			t.Fatal("snapshot failed")
		}
		return data.Bytes()
	}
	restore := func(data []byte, want string) {
		t.Helper()
		if err := client.Restore(ctx, bytes.NewReader(data), portopenbao.RestoreOptions{}); err != nil {
			t.Fatal("OpenBao did not accept the complete snapshot")
		}
		// Acceptance precedes application. Observe the value without resubmitting.
		node.wait(ctx, t, "restored value "+want, func() bool { return node.hasValue(ctx, want) })
	}

	const before, after = "captured", "overwritten"
	node.writeAndCheck(ctx, t, before)
	snapshot := capture()
	const prefix = 4
	require.Greater(t, len(snapshot), prefix)
	node.writeAndCheck(ctx, t, after)

	// Cut inside the gzip header. OpenBao 2.7.2 reports HTTP 500, so check the
	// server's reason to distinguish truncation from an unrelated failure.
	truncated := bytes.NewReader(snapshot[:prefix])
	err := client.Restore(ctx, truncated, portopenbao.RestoreOptions{})
	apiErr, ok := errors.AsType[*portopenbao.APIError](err)
	require.True(t, ok && strings.Contains(apiErr.ResponseBody, "unexpected EOF"),
		"expected OpenBao to report a truncated snapshot")
	require.True(t, node.hasValue(ctx, after), "rejected restore changed the value")

	restore(snapshot, before)

	// A valid capture of the same node before the restore cannot recover a
	// subsequent write. Read back the new data after another overwrite.
	const replacement = "written-after-restore"
	node.writeAndCheck(ctx, t, replacement)
	fresh := capture()
	node.writeAndCheck(ctx, t, "overwritten-again")
	restore(fresh, replacement)
}

type raftNode struct {
	config portopenbao.ClientConfig
	http   *http.Client
	done   chan struct{}
}

func startNode(ctx context.Context, t *testing.T) *raftNode {
	t.Helper()
	binary := os.Getenv("OPENBAO_TEST_BINARY")
	require.True(t, filepath.IsAbs(binary), "set OPENBAO_TEST_BINARY to the absolute path of a local bao executable")
	_, err := exec.LookPath(binary)
	require.NoError(t, err, "OPENBAO_TEST_BINARY must be executable")

	dir := t.TempDir()
	config := configureNode(t, dir)
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(config.CACert))
	httpClient := &http.Client{
		Transport:     &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       5 * time.Second,
	}
	t.Cleanup(httpClient.CloseIdleConnections)

	cmd := exec.CommandContext(ctx, binary, "server", "-config=server.hcl")
	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + dir, "TMPDIR=" + dir, "GOMAXPROCS=2", "GOMEMLIMIT=2GiB"}
	require.NoError(t, cmd.Start())
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() { <-done })
	return &raftNode{config: config, http: httpClient, done: done}
}

func configureNode(t *testing.T, dir string) portopenbao.ClientConfig {
	t.Helper()
	// Pin the API to this process even if another listener claims a port before startup.
	crt, key, err := cert.GenerateSelfSignedCertKey("127.0.0.1", nil, nil)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "server.crt"), crt, 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "server.key"), key, 0600))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "data"), 0700))

	api, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = api.Close() }()
	cluster, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = cluster.Close() }()
	config := fmt.Sprintf(`
disable_mlock = true
api_addr = "https://%[1]s"
cluster_addr = "https://%[2]s"
listener "tcp" {
  address = "%[1]s"
  cluster_address = "%[2]s"
  tls_cert_file = "server.crt"
  tls_key_file = "server.key"
}
storage "raft" {
  path = "data"
  node_id = "snapshot-test"
  performance_multiplier = 1
}
`, api.Addr(), cluster.Addr())
	require.NoError(t, os.WriteFile(filepath.Join(dir, "server.hcl"), []byte(config), 0600))
	return portopenbao.ClientConfig{BaseURL: "https://" + api.Addr().String(), CACert: crt}
}

func (n *raftNode) initialize(ctx context.Context, t *testing.T) *openbao.Client {
	t.Helper()
	probe, err := openbao.NewClient(n.config)
	require.NoError(t, err)
	n.wait(ctx, t, "uninitialized node", func() bool {
		state, err := probe.BootstrapHealth(ctx)
		return err == nil && !state.Initialized
	})
	var init struct {
		Keys  []string `json:"keys"`
		Token string   `json:"root_token"`
	}
	require.NoError(t, n.request(ctx, "sys/init", map[string]int{"secret_shares": 1, "secret_threshold": 1}, &init))
	require.True(t, len(init.Keys) == 1 && init.Token != "", "init did not return one key and a token")
	require.NoError(t, n.request(ctx, "sys/unseal", map[string]string{"key": init.Keys[0]}, nil))
	n.wait(ctx, t, "active node", func() bool {
		active, err := probe.IsLeader(ctx)
		return err == nil && active
	})
	n.config.Token = init.Token
	client, err := openbao.NewClient(n.config)
	require.NoError(t, err)
	return client
}

const valuePath = "cubbyhole/recovery-point"

func (n *raftNode) writeAndCheck(ctx context.Context, t *testing.T, value string) {
	t.Helper()
	require.NoError(t, n.request(ctx, valuePath, map[string]string{"value": value}, nil))
	require.True(t, n.hasValue(ctx, value), "could not read back %q", value)
}

func (n *raftNode) hasValue(ctx context.Context, want string) bool {
	var response struct{ Data struct{ Value string } }
	return n.request(ctx, valuePath, nil, &response) == nil && response.Data.Value == want
}

func (n *raftNode) request(ctx context.Context, path string, input, output any) error {
	method := http.MethodGet
	var body bytes.Buffer
	if input != nil {
		method = http.MethodPut
		if err := json.NewEncoder(&body).Encode(input); err != nil {
			return fmt.Errorf("encode %s: %w", path, err)
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, n.config.BaseURL+"/v1/"+path, &body)
	if err != nil {
		return fmt.Errorf("create %s request: %w", path, err)
	}
	req.Header.Set("Content-Type", "application/json")
	if n.config.Token != "" {
		req.Header.Set("X-Vault-Token", n.config.Token)
	}
	resp, err := n.http.Do(req)
	if err != nil {
		return fmt.Errorf("request %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("%s returned HTTP %d", path, resp.StatusCode)
	}
	if output != nil {
		if err := json.NewDecoder(resp.Body).Decode(output); err != nil {
			return fmt.Errorf("decode %s: %w", path, err)
		}
	}
	return nil
}

func (n *raftNode) wait(ctx context.Context, t *testing.T, description string, ready func() bool) {
	t.Helper()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for !ready() {
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s", description)
		case <-n.done:
			t.Fatalf("OpenBao exited while waiting for %s", description)
		case <-ticker.C:
		}
	}
}
