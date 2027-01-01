// Command openbao_component runs the OpenBao component tests and streams only bounded evidence.
// Never forward Make output, Go Output events, environment values or subtest names.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/kubebao/openbao-operator/hack/tools/openbao_component/openbaotest"
)

type suite struct {
	target, variable, pkg string
	cases                 []string
}

type component struct {
	name string
	suite
	version string
}

var (
	policy = suite{"test-policy-reconciliation-openbao", "POLICY_TEST_OPENBAO_IMAGE", "e2e/policyreconciliation",
		[]string{"TestApprovedPolicyRepair"}}
	tls = suite{"test-tls-key-exchange-openbao", "PQ_TLS_TEST_OPENBAO_IMAGE", "e2e/tlskeyexchange",
		[]string{"TestHybridPQKeyExchange", "TestExternalMLDSALifecycle"}}
	jwt = suite{"test-controller-jwt-openbao", "OPENBAO_JWT_TEST_IMAGE", "integration", []string{
		"TestControllerJWTMode_CreateContract", "TestControllerJWTMode_StorageDefaultingBoundary",
		"TestControllerJWT_OpenBaoDynamicJWKSRolloverAndRollback", "TestControllerJWT_TokenRequestRBACAndAudience",
		"TestControllerJWT_OpenBaoCrossTargetReplay", "TestControllerJWT_OpenBaoStaticSigningKeyRollover",
		"TestControllerJWTMode_MigrationContract", "TestControllerJWTMode_RequiresJWTBootstrap",
	}}
	components = []component{
		{"policy", policy, "2.6.5"}, {"policy", policy, "2.7.4"},
		{"tls", tls, "2.7.4"},
		{"jwt", jwt, "2.6.5"}, {"jwt", jwt, "2.7.4"},
	}
	sha    = regexp.MustCompile("^[a-f0-9]{40}$")
	number = regexp.MustCompile("^[1-9][0-9]{0,19}$")
)

func main() {
	revision := os.Getenv("GITHUB_SHA")
	run, attempt := os.Getenv("GITHUB_RUN_ID"), os.Getenv("GITHUB_RUN_ATTEMPT")
	if !sha.MatchString(revision) || !number.MatchString(run) || !number.MatchString(attempt) {
		fmt.Println("Invalid component job identity")
		os.Exit(1)
	}
	fmt.Printf("revision=%s run=%s attempt=%s\n", revision, run, attempt)
	passed := true
	for _, selected := range components {
		// Run the other components after a failure too, so one attempt shows all problems.
		fmt.Printf("component=%s version=%s\n", selected.name, selected.version)
		passed = selected.run(os.Stdout) && passed
	}
	if !passed {
		fmt.Println("Component failed. The author must investigate this attempt before considering a retry.")
		os.Exit(1)
	}
}

func (c component) run(out io.Writer) bool {
	image := c.variable + "=openbao/openbao:" + c.version
	if _, err := fmt.Fprintf(out, "Reproduce: make %s %s\n", c.target, image); err != nil {
		return false
	}
	cmd := exec.Command("make", "-s", c.target, image, "COMPONENT_TEST_FLAGS=-json")
	start := time.Now()
	stream, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		_, _ = fmt.Fprintf(out, "%s Cannot start make phase=\"setup\" last=\"job started\"\n",
			time.Since(start).Round(time.Millisecond))
		return false
	}
	complete := c.check(stream, out)
	err = cmd.Wait()
	if err != nil {
		_, _ = fmt.Fprintf(out, "make exit=%d\n", cmd.ProcessState.ExitCode())
	}
	return err == nil && complete
}

const (
	pass = "pass"
	fail = "fail"
	skip = "skip"
	attr = "attr"
)

type event struct {
	Package, Action, Test, Key, Value, Output string
}

type checkpoint struct {
	phase, last string
}

type progress struct {
	current, first checkpoint
	result         string
}

// Emit checkpoints as Go reports them. A failure during cleanup must not replace
// an earlier Docker error or the assertion that caused the test to stop.
func (c component) check(stream io.Reader, out io.Writer) bool {
	start := time.Now()
	states := map[string]*progress{}
	for _, name := range c.cases {
		states[name] = &progress{current: checkpoint{"setup", "make started"}}
	}
	failed := false
	seenTest := false
	setup := "no named test observed"
	scan := bufio.NewScanner(stream)
	for scan.Scan() {
		var e event
		if json.Unmarshal(scan.Bytes(), &e) != nil {
			continue
		}
		if e.Action == "build-fail" {
			setup = "Go build failed"
			failed = true
		}
		if e.Package != "github.com/kubebao/openbao-operator/test/"+c.pkg {
			continue
		}
		name, _, _ := strings.Cut(e.Test, "/")
		state := states[name]
		if state == nil {
			continue
		}
		seenTest = true
		detail, at := state.observe(e)
		if detail != "" {
			_, err := fmt.Fprintf(out, "%s %s %s phase=%q last=%q\n",
				time.Since(start).Round(time.Millisecond), name, detail, at.phase, at.last)
			failed = failed || err != nil
		}
		if e.Action == fail || e.Action == skip || state.first.phase != "" {
			failed = true
		}
	}
	if scan.Err() != nil {
		_, _ = io.Copy(io.Discard, stream)
		_, _ = fmt.Fprintln(out, "Incomplete test stream")
		failed = true
	}
	if !seenTest {
		_, _ = fmt.Fprintf(out, "%s %s phase=\"setup\" last=\"make started\"\n",
			time.Since(start).Round(time.Millisecond), setup)
	}
	for _, name := range c.cases {
		if states[name].result == "" {
			_, _ = fmt.Fprintf(out, "%s missing result\n", name)
			failed = true
		}
	}
	return !failed
}

func (p *progress) observe(e event) (string, checkpoint) {
	parent := !strings.Contains(e.Test, "/")
	// A delayed child result still fails the job. Do not attribute it to
	// the current phase when the failure was already recorded.
	if !parent && e.Action == fail && p.first.phase != "" {
		return "", p.first
	}
	marker := e.Action == attr && e.Key == "failure" && (e.Value == "subtest" || e.Value == "before cleanup")
	if p.first.phase == "" && (e.Action == fail || marker || (e.Action == attr && e.Key == "exit")) {
		p.first = p.current
	}
	switch e.Action {
	case "run":
		if parent {
			p.current.last = "test started"
		}
	case attr:
		if marker {
			if e.Value == "subtest" {
				return "subtest failed", p.current
			}
			return "failed before cleanup", p.first
		}
		if operation(e.Value) {
			switch e.Key {
			case "phase":
				p.current.phase = e.Value
				return "start", p.current
			case "completed":
				p.current.last = e.Value
			}
		}
	case pass, fail, skip:
		if parent {
			p.result = e.Action
			if e.Action == fail {
				return fail, p.first
			}
		}
	}
	return e.observation(), p.current
}

func operation(value string) bool {
	switch value {
	case "docker run", "docker port", "docker rm", "docker network create", "docker network rm", "docker restart",
		"health", "PUT /v1/sys/init", "assertions":
		return true
	}
	return false
}

var (
	exitCode = regexp.MustCompile("^(?:-1|[0-9]{1,3})$")
	location = regexp.MustCompile(`\b(?:policies|tls|external|kube_apply|controller_jwt` +
		`(?:_issuance|_rollover|_dynamic_jwks|_creation|_defaulting)?)_test\.go:[1-9][0-9]{0,4}\b`)
)

func (e event) observation() string {
	switch e.Action {
	case fail, skip:
		return e.Action
	case pass:
		if !strings.Contains(e.Test, "/") {
			return e.Action
		}
	case attr:
		if e.Key == "exit" && exitCode.MatchString(e.Value) {
			return "exit=" + e.Value
		}
		if e.Key == "symptom" && openbaotest.KnownSymptom(e.Value) {
			return "symptom=" + e.Value
		}
	case "output":
		if strings.Contains(e.Output, "kustomize binary not found at ") {
			return "symptom=kustomize unavailable"
		}
		if strings.Contains(e.Output, "kustomize build ") && strings.Contains(e.Output, " failed:") {
			return "symptom=kustomize build failed"
		}
		loc := location.FindString(e.Output)
		if loc != "" && strings.Contains(e.Output, "Error Trace:") {
			return "assertion=" + loc
		}
		if strings.Contains(e.Output, "context deadline exceeded") || strings.Contains(e.Output, "Client.Timeout") ||
			strings.Contains(e.Output, "Condition never satisfied") || strings.Contains(e.Output, "test timed out after") {
			return "timeout"
		}
		if loc != "" && strings.HasPrefix(strings.TrimSpace(e.Output), loc+":") {
			return "location=" + loc
		}
	}
	return ""
}
