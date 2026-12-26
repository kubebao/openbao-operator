package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Exercise the actual Make recipes and test2json stream with tiny packages.
// No Docker daemon, Envtest installation or downloaded modules are needed.
func TestMakeComponentSelection(t *testing.T) {
	dir := t.TempDir()
	recipes, err := os.ReadFile("../../../mk/development.mk")
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, content string) {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module github.com/kubebao/openbao-operator\n\ngo 1.27.5\n")
	write("Makefile", "GOFLAGS_VENDOR=-mod=mod\nENVTEST=true\nsetup-envtest: ;\n"+string(recipes))
	t.Chdir(dir)
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOWORK", "off")
	for name, expected := range map[string]string{
		"openbao-policy-26": "test-policy-reconciliation-openbao POLICY_TEST_OPENBAO_IMAGE=openbao/openbao:2.6.5",
		"openbao-policy-27": "test-policy-reconciliation-openbao POLICY_TEST_OPENBAO_IMAGE=openbao/openbao:2.7.4",
		"openbao-tls-27":    "test-tls-key-exchange-openbao PQ_TLS_TEST_OPENBAO_IMAGE=openbao/openbao:2.7.4",
		"openbao-jwt-26":    "test-controller-jwt-openbao OPENBAO_JWT_TEST_IMAGE=openbao/openbao:2.6.5",
		"openbao-jwt-27":    "test-controller-jwt-openbao OPENBAO_JWT_TEST_IMAGE=openbao/openbao:2.7.4",
	} {
		j := jobs[name]
		tag := "e2e"
		if j.pkg == "integration" {
			tag = "integration"
		}
		target, image, _ := strings.Cut(expected, " ")
		key, value, _ := strings.Cut(image, "=")
		var src strings.Builder
		fmt.Fprintf(&src, "//go:build %s\n\npackage fixture\nimport (\"testing\"; \"os\")\n", tag)
		for _, test := range j.cases {
			fmt.Fprintf(&src, `func %s(t *testing.T) {
    if os.Getenv(%q)!=%q { t.Fatal("wrong image") }
    t.Attr("phase","docker run")
    t.Log("do-not-copy")
   }
`, test, key, value)
		}
		write("test/"+j.pkg+"/component_test.go", src.String())
		var log bytes.Buffer
		if !j.run(&log) || j.target != target || !strings.Contains(log.String(), expected) ||
			!strings.Contains(log.String(), `phase="docker run"`) || strings.Contains(log.String(), "do-not-copy") {
			t.Errorf("%s: %s", name, log.String())
		}
	}
}

// The first JWT attempt had two exit codes of 125, followed by a passing
// static rollover. The next attempt passed both versions. The cause is unknown.
func TestJWTAttempts(t *testing.T) {
	var first, retry bytes.Buffer
	for _, test := range jwt.cases {
		e := event{Test: test, Package: "github.com/kubebao/openbao-operator/test/integration", Action: pass}
		send(t, &retry, e)
		if test == jwt.cases[2] || test == jwt.cases[4] {
			e.Action, e.Key, e.Value = attr, "phase", "docker run"
			send(t, &first, e)
			e.Key, e.Value = "exit", "125"
			send(t, &first, e)
			e.Key, e.Value = "symptom", "unknown"
			send(t, &first, e)
			e.Action = "fail"
		}
		send(t, &first, e)
	}
	var log bytes.Buffer
	if jobs["openbao-jwt-26"].check(&first, &log) {
		t.Fatal("failed attempt passed")
	}
	saved := log.String()
	for _, id := range []string{"openbao-jwt-26", "openbao-jwt-27"} {
		if !jobs[id].check(bytes.NewReader(retry.Bytes()), &log) {
			t.Fatal("retry failed")
		}
	}
	if !strings.HasPrefix(log.String(), saved) || strings.Count(saved, `exit=125 phase="docker run"`) != 2 ||
		strings.Count(saved, "symptom=unknown") != 2 || !strings.Contains(saved, jwt.cases[5]+" pass") {
		t.Fatal(log.String())
	}
}

func send(t *testing.T, b *bytes.Buffer, e event) {
	t.Helper()
	if err := json.NewEncoder(b).Encode(e); err != nil {
		t.Fatal(err)
	}
}

func TestTLSFailureBeforeCleanup(t *testing.T) {
	var input, log bytes.Buffer
	e := event{Test: "TestExternalMLDSALifecycle", Package: "github.com/kubebao/openbao-operator/test/e2e/tlskeyexchange"}
	for _, pair := range [][2]string{{"completed", "health"}, {"phase", "PUT /v1/sys/init"}, {"symptom", "secret"}} {
		e.Action, e.Key, e.Value = attr, pair[0], pair[1]
		send(t, &input, e)
	}
	e.Action, e.Output = "output", "Error Trace: /secret/external_test.go:81"
	send(t, &input, e)
	e.Output = "Client.Timeout exceeded while awaiting headers secret"
	send(t, &input, e)
	e.Action, e.Key, e.Value = attr, "failure", "before cleanup"
	send(t, &input, e)
	e.Action, e.Key, e.Value = attr, "phase", "docker rm"
	send(t, &input, e)
	e.Action = "fail"
	send(t, &input, e)
	if jobs["openbao-tls-27"].check(&input, &log) {
		t.Fatal("timeout passed")
	}
	got := log.String()
	timeout := strings.Index(got, `timeout phase="PUT /v1/sys/init" last="health"`)
	if timeout < 0 || strings.Index(got, "failed before cleanup") < timeout ||
		strings.Index(got, "docker rm") < timeout ||
		!strings.Contains(got, "assertion=external_test.go:81") ||
		!strings.Contains(got, `fail phase="PUT /v1/sys/init" last="health"`) ||
		strings.Contains(got, "secret") {
		t.Fatal(got)
	}
}

func TestRejectIncompleteResults(t *testing.T) {
	for _, e := range []event{
		{Action: pass, Package: "wrong"},
		{Action: "skip", Package: "github.com/kubebao/openbao-operator/test/e2e/policyreconciliation"},
		{Action: pass, Package: "github.com/kubebao/openbao-operator/test/e2e/policyreconciliation", Test: "/subtest"},
		{},
	} {
		e.Test = policy.cases[0] + e.Test
		var input, log bytes.Buffer
		send(t, &input, e)
		if jobs["openbao-policy-26"].check(&input, &log) {
			t.Errorf("accepted %+v", e)
		}
	}
}
