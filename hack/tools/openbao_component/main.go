// Command openbao_component runs one CI job and streams only bounded test evidence.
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

type job struct {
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
	jobs = map[string]job{
		"openbao-policy-26": {policy, "2.6.5"}, "openbao-policy-27": {policy, "2.7.4"},
		"openbao-tls-27": {tls, "2.7.4"},
		"openbao-jwt-26": {jwt, "2.6.5"}, "openbao-jwt-27": {jwt, "2.7.4"},
	}
	sha    = regexp.MustCompile("^[a-f0-9]{40}$")
	number = regexp.MustCompile("^[1-9][0-9]{0,19}$")
)

func main() {
	name, revision := os.Getenv("GITHUB_JOB"), os.Getenv("GITHUB_SHA")
	run, attempt := os.Getenv("GITHUB_RUN_ID"), os.Getenv("GITHUB_RUN_ATTEMPT")
	selected, ok := jobs[name]
	if !ok || !sha.MatchString(revision) || !number.MatchString(run) || !number.MatchString(attempt) {
		fmt.Println("Invalid component job identity")
		os.Exit(1)
	}
	fmt.Printf("job=%s revision=%s run=%s attempt=%s\n", name, revision, run, attempt)
	if !selected.run(os.Stdout) {
		fmt.Println("Component failed. The author must investigate this attempt before considering a retry.")
		os.Exit(1)
	}
}

func (j job) run(out io.Writer) bool {
	image := j.variable + "=openbao/openbao:" + j.version
	if _, err := fmt.Fprintf(out, "Reproduce: make %s %s\n", j.target, image); err != nil {
		return false
	}
	cmd := exec.Command("make", "-s", j.target, image, "COMPONENT_TEST_FLAGS=-json")
	stream, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		_, _ = fmt.Fprintln(out, "Cannot start make")
		return false
	}
	complete := j.check(stream, out)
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

type progress struct {
	phase, last           string
	firstPhase, firstLast string
	result                string
}

// Emit checkpoints as Go reports them. A failure during cleanup must not replace
// an earlier Docker error or the assertion that caused the test to stop.
func (j job) check(stream io.Reader, out io.Writer) bool {
	start := time.Now()
	states := map[string]*progress{}
	for _, name := range j.cases {
		states[name] = &progress{phase: "setup", last: "make started"}
	}
	failed := false
	scan := bufio.NewScanner(stream)
	for scan.Scan() {
		var e event
		if json.Unmarshal(scan.Bytes(), &e) != nil || e.Package != "github.com/kubebao/openbao-operator/test/"+j.pkg {
			continue
		}
		name, _, _ := strings.Cut(e.Test, "/")
		state := states[name]
		if state == nil {
			continue
		}
		detail := state.observe(e)
		if detail != "" {
			_, err := fmt.Fprintf(out, "%s %s %s phase=%q last=%q\n",
				time.Since(start).Round(time.Millisecond), name, detail, state.phase, state.last)
			failed = failed || err != nil
		}
		if e.Action == fail || e.Action == skip || state.firstPhase != "" {
			failed = true
		}
	}
	if scan.Err() != nil {
		_, _ = io.Copy(io.Discard, stream)
		_, _ = fmt.Fprintln(out, "Incomplete test stream")
		failed = true
	}
	for _, name := range j.cases {
		if states[name].result == "" {
			_, _ = fmt.Fprintf(out, "%s missing result\n", name)
			failed = true
		}
	}
	return !failed
}

func (p *progress) observe(e event) string {
	switch e.Action {
	case "run":
		if !strings.Contains(e.Test, "/") {
			p.last = "test started"
		}
	case attr:
		if p.firstPhase == "" && (e.Key == "exit" || (e.Key == "failure" && e.Value == "before cleanup")) {
			p.firstPhase, p.firstLast = p.phase, p.last
		}
		if operation(e.Value) {
			switch e.Key {
			case "phase":
				p.phase = e.Value
				return "start"
			case "completed":
				p.last = e.Value
			}
		}
	case pass, fail, skip:
		if !strings.Contains(e.Test, "/") {
			p.result = e.Action
			if e.Action == fail && p.firstPhase != "" {
				p.phase, p.last = p.firstPhase, p.firstLast
			}
		}
	}
	return e.observation()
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
	location = regexp.MustCompile(`\b(?:policies|tls|external|controller_jwt` +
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
		if e.Key == "failure" && e.Value == "before cleanup" {
			return "failed before cleanup"
		}
		if e.Key == "exit" && exitCode.MatchString(e.Value) {
			return "exit=" + e.Value
		}
		if e.Key == "symptom" && openbaotest.KnownSymptom(e.Value) {
			return "symptom=" + e.Value
		}
	case "output":
		if strings.Contains(e.Output, "Error Trace:") {
			return "assertion=" + location.FindString(e.Output)
		}
		if strings.Contains(e.Output, "context deadline exceeded") || strings.Contains(e.Output, "Client.Timeout") ||
			strings.Contains(e.Output, "Condition never satisfied") || strings.Contains(e.Output, "test timed out after") {
			return "timeout"
		}
	}
	return ""
}
