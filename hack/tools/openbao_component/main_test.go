package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Exercise the actual Make recipes and test2json stream with tiny packages.
// No Docker daemon, Envtest installation or downloaded modules are needed.
func componentFixture(t *testing.T, setup string) func(string, string) {
	t.Helper()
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
	write("Makefile", `GOFLAGS_VENDOR=-mod=mod
ENVTEST=true
kustomize: ; mkdir -p bin && touch bin/kustomize
setup-envtest: ; `+setup+"\n"+string(recipes))
	t.Chdir(dir)
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOWORK", "off")
	return write
}

func find(t *testing.T, name string) component {
	t.Helper()
	for _, c := range components {
		if c.name+" "+c.version == name {
			return c
		}
	}
	t.Fatalf("no component %s", name)
	return component{}
}

func TestMakeComponentSelection(t *testing.T) {
	for name, expected := range map[string]string{
		"policy 2.6.5": "test-policy-reconciliation-openbao POLICY_TEST_OPENBAO_IMAGE=openbao/openbao:2.6.5",
		"policy 2.7.4": "test-policy-reconciliation-openbao POLICY_TEST_OPENBAO_IMAGE=openbao/openbao:2.7.4",
		"tls 2.7.4":    "test-tls-key-exchange-openbao PQ_TLS_TEST_OPENBAO_IMAGE=openbao/openbao:2.7.4",
		"jwt 2.6.5":    "test-controller-jwt-openbao OPENBAO_JWT_TEST_IMAGE=openbao/openbao:2.6.5",
		"jwt 2.7.4":    "test-controller-jwt-openbao OPENBAO_JWT_TEST_IMAGE=openbao/openbao:2.7.4",
	} {
		t.Run(name, func(t *testing.T) {
			write := componentFixture(t, "true")
			j := find(t, name)
			tag := "e2e"
			if j.pkg == "integration" {
				tag = "integration"
			}
			target, image, _ := strings.Cut(expected, " ")
			key, value, _ := strings.Cut(image, "=")
			var src strings.Builder
			fmt.Fprintf(&src, "//go:build %s\n\npackage fixture\nimport (\"testing\"; \"os\")\n", tag)
			for _, test := range j.cases {
				// Only the admission cases need Kustomize. Require the fixture's
				// local marker even when a developer has kustomize on PATH.
				var prerequisite string
				switch test {
				case "TestControllerJWTMode_CreateContract", "TestControllerJWTMode_MigrationContract",
					"TestControllerJWTMode_RequiresJWTBootstrap":
					prerequisite = `if _, err := os.Stat("../../bin/kustomize"); err != nil {
        t.Fatal("kustomize binary not found at do-not-copy")
    }`
				}
				fmt.Fprintf(&src, `func %s(t *testing.T) {
    if os.Getenv(%q)!=%q { t.Fatal("wrong image") }
    %s
    t.Attr("phase","docker run")
    t.Log("do-not-copy")
   }
`, test, key, value, prerequisite)
			}
			write("test/"+j.pkg+"/component_test.go", src.String())
			var log bytes.Buffer
			if !j.run(&log) || j.target != target || !strings.Contains(log.String(), expected) ||
				!strings.Contains(log.String(), `phase="docker run"`) || strings.Contains(log.String(), "do-not-copy") {
				t.Errorf("%s: %s", name, log.String())
			}
		})
	}
}

func TestMakeSetupFailure(t *testing.T) {
	componentFixture(t, "echo do-not-copy && exit 1")
	var log bytes.Buffer
	if find(t, "jwt 2.6.5").run(&log) {
		t.Fatal("setup failure passed")
	}
	got := log.String()
	if !regexp.MustCompile(`(?m)^[0-9.]+[a-z]+ .*phase="setup" last="make started"$`).MatchString(got) ||
		strings.Count(got, "missing result") != len(jwt.cases) || !strings.Contains(got, "make exit=") ||
		strings.Contains(got, "do-not-copy") {
		t.Fatal(got)
	}
}

func TestMakeBuildFailure(t *testing.T) {
	write := componentFixture(t, "true")
	write("test/integration/controller_jwt_test.go", "package fixture\nvar _ = privateBuildError\n")
	var log bytes.Buffer
	if find(t, "jwt 2.7.4").run(&log) ||
		!strings.Contains(log.String(), `Go build failed phase="setup" last="make started"`) ||
		strings.Contains(log.String(), "privateBuildError") {
		t.Fatal(log.String())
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
	if find(t, "jwt 2.6.5").check(&first, &log) {
		t.Fatal("failed attempt passed")
	}
	saved := log.String()
	for _, id := range []string{"jwt 2.6.5", "jwt 2.7.4"} {
		if !find(t, id).check(bytes.NewReader(retry.Bytes()), &log) {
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
	if find(t, "tls 2.7.4").check(&input, &log) {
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

func TestTLSSubtestFailureSurvivesLaterHealthCheck(t *testing.T) {
	var input, log bytes.Buffer
	for _, e := range []event{
		{Action: attr, Key: "completed", Value: "PUT /v1/sys/init"},
		{Action: attr, Key: "phase", Value: "assertions"},
		{Action: fail, Test: "/private"},
		{Action: attr, Key: "phase", Value: "health", Test: "/another"},
		{Action: attr, Key: "completed", Value: "health", Test: "/another"},
		{Action: pass, Test: "/another"},
		{Action: attr, Key: "failure", Value: "before cleanup"},
		{Action: attr, Key: "phase", Value: "docker rm"},
		{Action: attr, Key: "completed", Value: "docker rm"},
		{Action: fail},
	} {
		e.Test = "TestExternalMLDSALifecycle" + e.Test
		e.Package = "github.com/kubebao/openbao-operator/test/e2e/tlskeyexchange"
		send(t, &input, e)
	}
	if find(t, "tls 2.7.4").check(&input, &log) {
		t.Fatal("failed subtest passed")
	}
	got := log.String()
	const first = ` phase="assertions" last="PUT /v1/sys/init"`
	if strings.Count(got, " fail"+first) != 2 || !strings.Contains(got, "failed before cleanup"+first) ||
		!strings.Contains(got, `start phase="docker rm" last="health"`) || strings.Contains(got, "private") {
		t.Fatal(got)
	}
}

// Use real subtests: test2json can emit a child's fail action after parent cleanup.
func TestTLSSubtestFailureSurvivesLaterActivity(t *testing.T) {
	const dir = "test/e2e/tlskeyexchange/"
	helper, err := os.ReadFile("../../../" + dir + "subtest_test.go")
	if err != nil {
		t.Fatal(err)
	}
	write := componentFixture(t, "true")
	write(dir+"subtest_test.go", string(helper))
	write(dir+"external_test.go", `package tlskeyexchange
import "testing"

func cleanup(t *testing.T) {
	if t.Failed() { t.Attr("failure", "before cleanup") }
	t.Attr("phase", "docker rm")
	t.Attr("completed", "docker rm")
}

func TestExternalMLDSALifecycle(t *testing.T) {
	t.Cleanup(func() { cleanup(t) })
	t.Attr("completed", "PUT /v1/sys/init")
	t.Attr("phase", "assertions")
	t.Run("private-first", func(t *testing.T) {
		defer reportSubtestFailure(t)
		t.Attr("phase", "health")
		t.Error("private-error")
	})
	t.Run("private-later", func(t *testing.T) {
		defer reportSubtestFailure(t)
		t.Attr("phase", "health")
		t.Attr("completed", "health")
		t.Attr("phase", "assertions")
	})
}

func TestHybridPQKeyExchange(t *testing.T) {
	t.Cleanup(func() { cleanup(t) })
	t.Attr("completed", "health")
	t.Attr("phase", "assertions")
	t.Run("private-group", func(t *testing.T) {
		defer reportSubtestFailure(t)
		t.Fatal("private-fatal")
	})
	t.Attr("phase", "docker restart")
	t.Attr("completed", "docker restart")
}
`)
	var log bytes.Buffer
	if find(t, "tls 2.7.4").run(&log) {
		t.Fatal("failed subtests passed")
	}
	got := log.String()
	if strings.Contains(got, "private") || strings.Count(got, "subtest failed") != 2 ||
		strings.Count(got, " fail phase=") != 2 {
		t.Fatal(got)
	}
	for _, tc := range []struct{ name, first, later, last string }{
		{"TestExternalMLDSALifecycle", `phase="health" last="PUT /v1/sys/init"`, "health", "health"},
		{"TestHybridPQKeyExchange", `phase="assertions" last="health"`, "docker restart", "docker restart"},
	} {
		rest := got
		for _, want := range []string{
			"subtest failed " + tc.first,
			`start phase="` + tc.later + `"`,
			"failed before cleanup " + tc.first,
			`start phase="docker rm" last="` + tc.last + `"`,
			"fail " + tc.first,
		} {
			var found bool
			_, rest, found = strings.Cut(rest, tc.name+" "+want)
			if !found {
				t.Fatalf("missing or out of order: %s %s\n%s", tc.name, want, got)
			}
		}
	}
}

func TestSetupDiagnostics(t *testing.T) {
	for output, want := range map[string]string{
		"    controller_jwt_creation_test.go:37: kustomize binary not found at private": "symptom=kustomize unavailable",
		"    kube_apply_test.go:35: kustomize build \"private\" failed: private":        "symptom=kustomize build failed",
		"    controller_jwt_test.go:53: private":                                        "location=controller_jwt_test.go:53",
		"    private_test.go:123: private":                                              "",
	} {
		if got := (event{Action: "output", Output: output}).observation(); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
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
		if find(t, "policy 2.6.5").check(&input, &log) {
			t.Errorf("accepted %+v", e)
		}
	}
}
