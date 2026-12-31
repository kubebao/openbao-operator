package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/onsi/ginkgo/v2/types"
)

const (
	exampleOld   = "1.36.0"
	exampleNew   = "1.37.0"
	otherCommit  = "ffffffffffffffffffffffffffffffffffffffff"
	jobFailure   = "failure"
	jobCancelled = "cancelled"
)

// Tests change the working directory, so resolve the examples first.
var examples, _ = filepath.Abs("testdata/results")

func exampleEvidence(t *testing.T) resultEvidence {
	t.Helper()
	return loadExample(t, examples, filepath.Join(examples, "e2e-measurements"))
}

func loadExample(t *testing.T, dir, reports string) resultEvidence {
	t.Helper()
	event, workflow := filepath.Join(examples, "event.json"), filepath.Join(examples, "ci.yml")
	evidence, err := loadResults(dir, reports, event, workflow, "")
	if err != nil {
		t.Fatal(err)
	}
	head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	evidence.testedRun = testedRun{strings.Repeat("c", 40), strings.Repeat("d", 40), []string{base, head}, base, 1001, 1}
	return evidence
}

func (e *resultEvidence) job(name string) *actionsJob {
	for i := range e.Jobs {
		if strings.HasPrefix(e.Jobs[i].Name, name) {
			return &e.Jobs[i]
		}
	}
	panic("missing fixture job " + name)
}

func (e *resultEvidence) dropJob(name string) {
	e.Jobs = slices.DeleteFunc(e.Jobs, func(job actionsJob) bool { return strings.HasPrefix(job.Name, name) })
}

func (e *resultEvidence) setImages(key, image string) {
	for i := range e.Reports {
		e.Reports[i].Lane.Images[key] = image
	}
}

// addSpec appends a copy of the last passing spec to the newer lane.
func (e *resultEvidence) addSpec(state types.SpecState, labels ...string) *types.SpecReport {
	specs := &e.Reports[1].Reports[0].SpecReports
	spec := (*specs)[len(*specs)-1]
	spec.State, spec.RunTime, spec.LeafNodeLabels = state, 0, labels
	*specs = append(*specs, spec)
	return &(*specs)[len(*specs)-1]
}

func (e *resultEvidence) renameArtifact(report int, name string) {
	lane := e.Reports[report].Lane
	for i := range e.Artifacts {
		if e.Artifacts[i].Name == lane.Artifact {
			e.Artifacts[i].Name = name
		}
	}
	e.Reports[report].Path = strings.Replace(e.Reports[report].Path, lane.Artifact, name, 1)
	lane.Artifact = name
}

// rerun turns the example into attempt 2. GitHub gives copied jobs the new attempt number and their old times.
func (e *resultEvidence) rerun(fresh ...string) {
	e.Attempt, e.Run.Attempt = 2, 2
	e.Run.StartedAt = e.Run.StartedAt.Add(time.Hour)
	for i := range e.Jobs {
		e.Jobs[i].Attempt = 2
	}
	for _, name := range append(fresh, "CI Required") {
		job := e.job(name)
		start, end := job.StartedAt.Add(time.Hour), job.FinishedAt.Add(time.Hour)
		job.StartedAt, job.FinishedAt = &start, &end
	}
	kept := []laneEvidence{}
	for i, name := range []string{"E2E (Upgrade Gateway / " + exampleOld, "E2E (Upgrade Gateway / " + exampleNew} {
		if !slices.Contains(fresh, name) {
			continue
		}
		evidence := e.Reports[i]
		evidence.Lane.Workflow.Attempt = 2
		evidence.Lane.Artifact = strings.TrimSuffix(evidence.Lane.Artifact, "1") + "2"
		evidence.Path = evidence.Lane.Artifact + "/e2e-reports/ci/upgrade-gateway"
		evidence.Reports[0].StartTime = evidence.Reports[0].StartTime.Add(time.Hour)
		artifact := e.Artifacts[3+i]
		artifact.Name = evidence.Lane.Artifact
		e.Artifacts = append(e.Artifacts, artifact)
		kept = append(kept, evidence)
	}
	e.Reports = kept
}

// replaceRun changes the run identity in every downloaded record, but not the run that the caller expects.
func (e *resultEvidence) replaceRun(id int64, attempt int) {
	e.Run.ID, e.Run.Attempt = id, attempt
	for i := range e.Jobs {
		e.Jobs[i].RunID, e.Jobs[i].Attempt = id, attempt
	}
	for i := range e.Artifacts {
		e.Artifacts[i].Run.ID = id
	}
	tag := fmt.Sprintf("e2e-%d-%d", id, attempt)
	for _, report := range e.Reports {
		for _, run := range []*evidenceRun{&report.Lane.Workflow, &report.Binaries.Workflow} {
			run.RunID, run.Attempt = fmt.Sprint(id), attempt
		}
		for key, image := range report.Lane.Images {
			report.Lane.Images[key] = strings.Replace(image, "e2e-1001-1", tag, 1)
		}
	}
}

func requireResult(t *testing.T, record resultRecord, status string, problems ...string) {
	t.Helper()
	if record.Status != status {
		t.Errorf("status %s, want %s: %q %q %q", record.Status, status, record.Problems, record.Inherited, record.Unverified)
	}
	all := strings.Join(record.Problems, "\n")
	for _, want := range problems {
		if !strings.Contains(all, want) {
			t.Errorf("problems do not mention %q:\n%s", want, all)
		}
	}
}

// Run the workflow step against the examples, including its exit status and saved record.
func TestResultExamples(t *testing.T) {
	var script, condition string
	job := readChannelWorkflow(t, "../../../"+ciWorkflow).Jobs["ci-measurement"]
	for _, step := range job.Steps {
		if step.Name == "Compare planned results with this attempt" {
			script, condition = step.Run, step.If
		}
	}
	if script == "" || condition != "${{ always() && steps.inventory.outcome == 'success' && "+
		"hashFiles('artifacts/change-plan/plan.json') != '' }}" {
		t.Fatalf("missing advisory result step, condition %q", condition)
	}
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, path := range []string{"go.mod", "go.sum", "vendor", "hack"} {
		if err := os.MkdirAll(filepath.Join(dir, "source"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(root, path), filepath.Join(dir, "source", path)); err != nil {
			t.Fatal(err)
		}
	}
	// The example commits do not exist, so replace only the lookups of their tree and history in the checkout.
	commit, tree := strings.Repeat("c", 40), strings.Repeat("d", 40)
	head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	writeFile(t, filepath.Join(dir, "bin/git"), "#!/bin/sh\ncase \"$*\" in\n"+
		"'rev-parse --verify "+commit+"^{tree}') echo "+tree+" ;;\n"+
		"'show -s --format=%P "+commit+"') echo "+base+" "+head+" ;;\n"+
		"'merge-base "+base+" "+commit+"^1') echo "+base+" ;;\n*) exit 1 ;;\nesac\n")
	if err := os.Chmod(filepath.Join(dir, "bin/git"), 0700); err != nil {
		t.Fatal(err)
	}
	artifacts := filepath.Join(dir, "artifacts")
	if err := os.CopyFS(artifacts, os.DirFS(examples)); err != nil {
		t.Fatal(err)
	}
	workflow, err := os.ReadFile(filepath.Join(examples, "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "source", ciWorkflow), string(workflow))
	for _, name := range []string{"passed", "failed"} {
		reports := filepath.Join(artifacts, "e2e-measurements")
		if name == "failed" {
			if err := os.RemoveAll(reports); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(filepath.Join(artifacts, "failed-reports"), reports); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command("bash", "-ec", script)
		cmd.Dir = filepath.Join(dir, "source")
		cmd.Env = append(os.Environ(), "GOFLAGS="+trimmedBuild, "GITHUB_SHA="+commit, "GITHUB_RUN_ID=1001",
			"GITHUB_EVENT_NAME="+eventPullRequest,
			"GITHUB_RUN_ATTEMPT=1", "PATH="+filepath.Join(dir, "bin")+":"+os.Getenv("PATH"),
			"GITHUB_EVENT_PATH="+filepath.Join(artifacts, "event.json"),
			"GITHUB_STEP_SUMMARY="+filepath.Join(dir, "summary.md"))
		if log, err := cmd.CombinedOutput(); (err == nil) != (name == "passed") {
			t.Fatalf("%s example: %v\n%s", name, err, log)
		}
		got, err := os.ReadFile(filepath.Join(artifacts, "change-plan/results.json"))
		if err != nil {
			t.Fatal(err)
		}
		want, err := os.ReadFile(filepath.Join(examples, name+".json"))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(want) {
			t.Errorf("%s record differs from testdata\n%s", name, got)
		}
	}
	summary, err := os.ReadFile(filepath.Join(dir, "summary.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{statusPassed, statusFailed} {
		if !strings.Contains(string(summary), "Status: **"+status+"**") {
			t.Errorf("step summary lacks status %s:\n%s", status, summary)
		}
	}
}

func TestResultsRejectMismatchedEvidence(t *testing.T) {
	const newLane = `lane "upgrade-gateway" on Kubernetes 1.37.0: `
	cases := func(e *resultEvidence) types.SpecReports { return e.Reports[1].Reports[0].SpecReports }
	for _, test := range []struct {
		name, want string
		change     func(*resultEvidence)
	}{
		{"another revision", "planned commit", func(e *resultEvidence) { e.SHA = otherCommit }},
		{"moved base", "planned base", func(e *resultEvidence) { e.Event.PullRequest.Base.SHA = otherCommit }},
		{"changed head", "planned head", func(e *resultEvidence) { e.Event.PullRequest.Head.SHA = otherCommit }},
		{"wrong parents", "planned parents", func(e *resultEvidence) { e.Plan.Source[0].Parents[0] = otherCommit }},
		{"substituted tested base", "but Git records", func(e *resultEvidence) {
			e.Plan.TestedBase, e.Plan.Source[0].Parents[0] = otherCommit, otherCommit
		}},
		{"older or unrelated tested base", "does not descend from the event base", func(e *resultEvidence) {
			e.advanceTarget()
			e.MergeBase = strings.Repeat("e", 40)
		}},
		{"tested base without shared history", "does not descend from the event base", func(e *resultEvidence) {
			e.advanceTarget()
			e.MergeBase = ""
		}},
		{"plan without a tested base", "planned tested base", func(e *resultEvidence) { e.Plan.TestedBase = "" }},
		{"merge of another head", "does not merge", func(e *resultEvidence) {
			e.Parents[1], e.Plan.Source[0].Parents[1] = otherCommit, otherCommit
		}},
		{"tested commit without a merge", "does not merge", func(e *resultEvidence) {
			e.Parents, e.Plan.Source[0].Parents = e.Parents[1:], e.Parents[1:]
		}},
		{"tested commit without parents", "does not merge", func(e *resultEvidence) {
			e.Parents, e.Plan.Source[0].Parents = nil, nil
		}},
		{"failed job after the target advanced", `"Detect Changes": failure`, func(e *resultEvidence) {
			e.advanceTarget()
			e.job("Detect").Conclusion = jobFailure
		}},
		{"wrong tree", "planned tree", func(e *resultEvidence) { e.Plan.Source[0].Tree = otherCommit }},
		{"missing tree", "planned tree", func(e *resultEvidence) { e.Plan.Source[0].Tree = "" }},
		{"consistent records from another run", "records describe run 2002", func(e *resultEvidence) {
			e.replaceRun(2002, 1)
		}},
		{"consistent records from another attempt", "attempt 2, want run 1001 attempt 1", func(e *resultEvidence) {
			e.replaceRun(1001, 2)
		}},
		{"missing target", "target branch", func(e *resultEvidence) { e.Event.PullRequest.Base.Ref = "" }},
		{"hidden fork", "fork status", func(e *resultEvidence) { e.Event.PullRequest.Head.Repo.FullName = "fork/x" }},
		{"local preview", "committed revision", func(e *resultEvidence) { e.Plan.Mode = localPreview }},
		{"unexpected participants", "only a merge group", func(e *resultEvidence) { e.Group = &mergeGroup{} }},
		{"Nightly run", "run workflow", func(e *resultEvidence) { e.Run.Path = ".github/workflows/nightly.yml" }},
		{"supplementary run", "run event", func(e *resultEvidence) { e.Run.Event = eventWorkflowDispatch }},
		{"job from another run", "belongs to run 7", func(e *resultEvidence) { e.job("E2E").RunID = 7 }},
		{"job from another attempt", "run 1001 attempt 3", func(e *resultEvidence) { e.Jobs[4].Attempt = 3 }},
		{"job without an attempt", "run 1001 attempt 0", func(e *resultEvidence) { e.Jobs[4].Attempt = 0 }},
		{"job from another head", "belongs to run", func(e *resultEvidence) { e.job("E2E").HeadSHA = otherCommit }},
		{"changed job plan", "job plan differs", func(e *resultEvidence) {
			e.Recorded.Checks = map[string]bool{"changes": true}
		}},
		{"changed matrix", "matrix differs", func(e *resultEvidence) { e.Matrix = e.Matrix[:1] }},
		{"missing matrix", "matrix differs", func(e *resultEvidence) { e.Matrix = nil }},
		{"future plan", "incompatible", func(e *resultEvidence) { e.Recorded.Version = 2 }},
		{"repeated lane", "the plan repeats", func(e *resultEvidence) { e.Plan.Lanes[1] = e.Plan.Lanes[0] }},
		{"repeated planned case", "no cases or repeats", func(e *resultEvidence) {
			for _, lane := range []previewLane{e.Plan.Lanes[1], e.Reports[1].Lane.Lane} {
				lane["expected_case_ids"] = []any{"gateway-http-cutover", "gateway-http-cutover"}
			}
		}},

		{"missing job", `"Detect Changes": missing`, func(e *resultEvidence) { e.dropJob("Detect") }},
		{"duplicate job", `"Detect Changes": duplicate`, func(e *resultEvidence) {
			e.Jobs = append(e.Jobs, *e.job("Detect"))
		}},
		{"skipped job", `"Detect Changes": skipped`, func(e *resultEvidence) {
			e.job("Detect").Conclusion = "skipped"
		}},
		{"cancelled lane", `1.36.0)": cancelled`, func(e *resultEvidence) { e.job("E2E").Conclusion = jobCancelled }},
		{"failed lane", `1.36.0)": failure`, func(e *resultEvidence) { e.job("E2E").Conclusion = jobFailure }},
		{"unfinished job", "not completed", func(e *resultEvidence) { e.job("Detect").Status = "in_progress" }},
		{"skipped matrix", `1.37.0)": skipped`, func(e *resultEvidence) {
			skipped := *e.job("E2E")
			skipped.Name, skipped.Conclusion = e.Workflow["e2e"].Name, "skipped"
			e.dropJob("E2E")
			e.Jobs, e.Reports = append(e.Jobs, skipped), nil
		}},
		{"failed excluded job", `excluded job "Docs Build"`, func(e *resultEvidence) {
			e.job("Docs").Conclusion = jobFailure
		}},
		{"failed gate", `"CI Required": failure`, func(e *resultEvidence) {
			e.job("CI Required").Conclusion = jobFailure
		}},
		{"unnamed job", "no named job", func(e *resultEvidence) { delete(e.Workflow, "changes") }},

		{"missing minor", newLane + "found 0 report sets", func(e *resultEvidence) { e.Reports = e.Reports[:1] }},
		{"one minor twice", newLane + "found 0 report sets", func(e *resultEvidence) { e.Reports[1] = e.Reports[0] }},
		{"repeated reports", "1.37.0: found 2 report sets", func(e *resultEvidence) {
			e.Reports = append(e.Reports, e.Reports[1])
		}},
		{"wrong minor", "unplanned configuration", func(e *resultEvidence) {
			e.Reports[1].Lane.Lane["k8s"] = "1.35.0"
		}},
		{"wrong network", "unplanned configuration", func(e *resultEvidence) {
			e.Reports[1].Lane.Lane["network_profile"] = "ipv6"
		}},
		{"unbound reports", "not bound to a lane", func(e *resultEvidence) { e.Reports[1].Lane = nil }},
		{"reports from another run", `belong to run "7"`, func(e *resultEvidence) {
			e.Reports[1].Lane.Workflow.RunID = "7"
		}},
		{"reports from another commit", "reports belong", func(e *resultEvidence) {
			e.Reports[1].Lane.Workflow.TestedSHA = otherCommit
		}},
		{"reports from another attempt", "attempt 2", func(e *resultEvidence) {
			e.Reports[1].Lane.Workflow.Attempt = 2
		}},
		{"early suite", "started before", func(e *resultEvidence) {
			e.Reports[1].Reports[0].StartTime = e.Run.StartedAt.Add(-time.Minute)
		}},
		{"swapped directories", "name \"e2e-artifacts", func(e *resultEvidence) {
			e.Reports[1].Path = e.Reports[0].Path
		}},
		{"wrong node", "summary reports", func(e *resultEvidence) {
			e.Reports[1].Summary.Kubernetes = "kindest/node:v1.36.0"
		}},
		{"wrong OpenBao", "E2E_OPENBAO_IMAGE", func(e *resultEvidence) {
			e.setImages("E2E_OPENBAO_IMAGE", "openbao:old")
		}},
		{"unexpected KMIP", "E2E_KMIP_SERVER_IMAGE", func(e *resultEvidence) {
			e.setImages("E2E_KMIP_SERVER_IMAGE", "kmip:x")
		}},
		{"images from another run", newLane + "E2E_OPERATOR_IMAGE is", func(e *resultEvidence) {
			e.setImages("E2E_OPERATOR_IMAGE", "ghcr.io/example/pr-e2e-openbao-operator:e2e-1002-1")
		}},
		{"swapped images", newLane + "E2E_BACKUP_EXECUTOR_IMAGE is", func(e *resultEvidence) {
			images := e.Reports[1].Lane.Images
			images["E2E_OPERATOR_IMAGE"], images["E2E_BACKUP_EXECUTOR_IMAGE"] =
				images["E2E_BACKUP_EXECUTOR_IMAGE"], images["E2E_OPERATOR_IMAGE"]
		}},
		{"one image for two roles", "E2E_CONFIG_INIT_IMAGE is", func(e *resultEvidence) {
			for _, report := range e.Reports {
				report.Lane.Images["E2E_CONFIG_INIT_IMAGE"] = report.Lane.Images["E2E_OPERATOR_IMAGE"]
			}
		}},
		{"unrelated image repository", "E2E_BACKUP_EXECUTOR_IMAGE is", func(e *resultEvidence) {
			e.setImages("E2E_BACKUP_EXECUTOR_IMAGE", "ghcr.io/other/tool:e2e-1001-1")
		}},
		{"main image in a pull request", "E2E_OPERATOR_IMAGE is", func(e *resultEvidence) {
			e.setImages("E2E_OPERATOR_IMAGE", "ghcr.io/example/ci-e2e-openbao-operator:e2e-1001-1")
		}},
		{"missing image", "E2E_OPERATOR_IMAGE is", func(e *resultEvidence) {
			delete(e.Reports[1].Lane.Images, "E2E_OPERATOR_IMAGE")
		}},
		{"wrong platform", "linux/amd64", func(e *resultEvidence) { e.Reports[1].Binaries.GOARCH = "arm64" }},
		{"executables from another run", "test executables", func(e *resultEvidence) {
			e.Reports[1].Binaries.Workflow.RunID = "7"
		}},
		{"executables from another commit", "test executables were not built", func(e *resultEvidence) {
			e.Reports[1].Binaries.SHA = otherCommit
		}},
		{"invalid checksum in every lane", "lack valid SHA-256", func(e *resultEvidence) {
			for _, report := range e.Reports {
				report.Binaries.SHA256["e2e.test"] = "-"
			}
		}},
		{"missing executable", "lack valid SHA-256", func(e *resultEvidence) {
			delete(e.Reports[1].Binaries.SHA256, "ginkgo")
		}},
		{"unexpected executable", "lack valid SHA-256", func(e *resultEvidence) {
			e.Reports[1].Binaries.SHA256["other"] = strings.Repeat("0", 64)
		}},
		{"missing executable archive", `found 0 artifacts named "e2e-binaries"`, func(e *resultEvidence) {
			e.Artifacts = slices.Delete(e.Artifacts, 2, 3)
		}},
		{"foreign executable archive", `"e2e-binaries" belongs to another run`, func(e *resultEvidence) {
			e.Artifacts[2].Run.ID = 7
		}},
		{"different executable", "differ from the other lanes", func(e *resultEvidence) {
			e.Reports[1].Binaries.SHA256["e2e.test"] = strings.Repeat("0", 64)
		}},
		{"missing artifact", "found 0 artifacts", func(e *resultEvidence) { e.Artifacts = e.Artifacts[:4] }},
		{"duplicate artifact", "found 2 artifacts", func(e *resultEvidence) {
			e.Artifacts = append(e.Artifacts, e.Artifacts[4])
		}},
		{"foreign artifact", "belongs to another run", func(e *resultEvidence) { e.Artifacts[4].Run.ID = 7 }},
		{"missing digest", "has no digest", func(e *resultEvidence) { e.Artifacts[4].Digest = "" }},

		{"missing case", `"gateway-tls-health": missing`, func(e *resultEvidence) {
			e.Reports[1].Reports[0].SpecReports = cases(e)[:1]
		}},
		{"same count", `"gateway-tls-health": missing`, func(e *resultEvidence) { cases(e)[1] = cases(e)[0] }},
		{"repeated case", `"gateway-http-cutover": duplicate`, func(e *resultEvidence) { cases(e)[1] = cases(e)[0] }},
		{"unplanned case", `unplanned case "other"`, func(e *resultEvidence) {
			cases(e)[1].LeafNodeLabels = []string{"case:other"}
		}},
		{"failed case", `"gateway-tls-health": failed`, func(e *resultEvidence) {
			cases(e)[1].State = types.SpecStateFailed
		}},
		{"skipped case", `"gateway-tls-health": skipped`, func(e *resultEvidence) {
			cases(e)[1].State = types.SpecStateSkipped
		}},
		{"interrupted case", `"gateway-tls-health": interrupted`, func(e *resultEvidence) {
			cases(e)[1].State = types.SpecStateInterrupted
		}},
		{"failed suite", "suite did not succeed", func(e *resultEvidence) {
			e.Reports[1].Reports[0].SuiteSucceeded = false
		}},
		{"dry run", "suite did not succeed", func(e *resultEvidence) {
			e.Reports[1].Reports[0].SuiteConfig.DryRun = true
		}},
		{"other selector", "used the selector", func(e *resultEvidence) {
			e.Reports[1].Reports[0].SuiteConfig.LabelFilter = "smoke"
		}},
		{"two case labels", `"gateway-tls-health" has 2 case labels`, func(e *resultEvidence) {
			cases(e)[1].LeafNodeLabels = append(cases(e)[1].LeafNodeLabels, "case:other")
		}},
		{"no case label", `"gateway-tls-health" has 0 case labels`, func(e *resultEvidence) {
			cases(e)[1].LeafNodeLabels = nil
		}},
		{"skipped copy with two case labels", `"gateway-tls-health" has 2 case labels`, func(e *resultEvidence) {
			e.addSpec(types.SpecStateSkipped, "upgrade", "gateway", "case:gateway-tls-health", "case:other")
		}},
		{"excluded copy that started", `"gateway-tls-health" has 2 case labels`, func(e *resultEvidence) {
			e.addSpec(types.SpecStateSkipped, "case:gateway-tls-health", "case:other").Failure.Message = "setup"
		}},
		{"no planned selector", "no valid selector", func(e *resultEvidence) {
			for _, lane := range []previewLane{e.Plan.Lanes[1], e.Matrix[1], e.Reports[1].Lane.Lane} {
				lane["label_filter"] = ""
			}
		}},
		{"case label on a suite node", `"gateway-tls-health": missing`, func(e *resultEvidence) {
			cases(e)[1].LeafNodeType = types.NodeTypeBeforeSuite
		}},
		{"empty report", "no usable suite report", func(e *resultEvidence) { e.Reports[1].Reports = nil }},
	} {
		t.Run(test.name, func(t *testing.T) {
			evidence := exampleEvidence(t)
			test.change(&evidence)
			requireResult(t, compareResults(evidence), statusFailed, test.want)
		})
	}
	// Ginkgo lists the specs that the selector excluded as skipped.
	evidence := exampleEvidence(t)
	evidence.addSpec(types.SpecStateSkipped, "case:gateway-tls-health", "case:other")
	requireResult(t, compareResults(evidence), statusPassed)
	evidence = exampleEvidence(t)
	evidence.job("E2E").Conclusion = jobCancelled
	record := compareResults(evidence)
	if record.Lanes[0].Result != statusFailed || record.Lanes[1].Result != statusPassed {
		t.Errorf("a cancelled lane passed or affected another minor: %+v", record.Lanes)
	}
}

// advanceTarget moves the first parent of the tested merge past the event base.
func (e *resultEvidence) advanceTarget() {
	e.Plan.TestedBase, e.Parents[0], e.Plan.Source[0].Parents[0] = otherCommit, otherCommit, otherCommit
}

func TestResultsReportEachSource(t *testing.T) {
	evidence := exampleEvidence(t)
	evidence.advanceTarget()
	record := compareResults(evidence)
	requireResult(t, record, statusPassed)
	source, base, head := record.Source, strings.Repeat("b", 40), strings.Repeat("a", 40)
	if source.Commit != evidence.SHA || source.Base != base || source.TestedBase != otherCommit || source.Head != head {
		t.Errorf("record confuses the source commits: %+v", source)
	}
	for _, want := range []string{
		"commit `" + evidence.SHA + "`", "Event base `" + base + "`", "tested base `" + otherCommit + "`",
		"head `" + head + "`", "The tested base differs",
	} {
		if !strings.Contains(record.markdown(), want) {
			t.Errorf("summary lacks %q:\n%s", want, record.markdown())
		}
	}
	if summary := compareResults(exampleEvidence(t)).markdown(); strings.Contains(summary, "The tested base differs") {
		t.Errorf("summary reports a move between equal bases:\n%s", summary)
	}
}

// A plan with other commits must not change what the record says about the event and the tested merge.
func TestResultsKeepEventSourcesForAnotherPlan(t *testing.T) {
	base, head, otherHead := strings.Repeat("b", 40), strings.Repeat("a", 40), strings.Repeat("9", 40)
	for _, mode := range []string{committed, localPreview} {
		evidence := exampleEvidence(t)
		evidence.advanceTarget()
		evidence.Plan.Mode, evidence.Plan.Base, evidence.Plan.Head = mode, otherCommit, otherHead
		record := compareResults(evidence)
		if record.Source.Base != base || record.Source.Head != head {
			t.Errorf("%s plan replaces the event commits: %+v", mode, record.Source)
		}
		summary := record.markdown()
		if strings.Contains(summary, "CI selected") {
			t.Errorf("summary claims a selection that the comparison did not verify:\n%s", summary)
		}
		if mode == localPreview {
			requireResult(t, record, statusFailed, "committed revision")
			continue
		}
		requireResult(t, record, statusFailed, fmt.Sprintf("planned base is %q, want %q", otherCommit, base),
			fmt.Sprintf("planned head is %q, want %q", otherHead, head))
		for _, want := range []string{
			"Event base `" + base + "`, tested base `" + otherCommit + "`, pull request head `" + head + "`.",
			"The tested base differs from the event base.",
		} {
			if !strings.Contains(summary, want) {
				t.Errorf("summary lacks %q:\n%s", want, summary)
			}
		}
	}
}

func TestResultsSeparateInheritedWork(t *testing.T) {
	const oldLane, newLane = "E2E (Upgrade Gateway / 1.36.0", "E2E (Upgrade Gateway / 1.37.0"
	evidence := exampleEvidence(t)
	evidence.rerun(newLane)
	record := compareResults(evidence)
	requireResult(t, record, statusIncomplete)
	if len(record.Inherited) != 4 || record.Lanes[0].Result != resultInherited || len(record.Lanes[0].Cases) != 0 ||
		record.Lanes[1].Result != statusPassed {
		t.Errorf("inherited work is not separate: %q %+v", record.Inherited, record.Lanes)
	}
	for _, job := range record.Jobs {
		if (job.Result == resultInherited) != (job.Seconds == nil) {
			t.Errorf("inherited time counted again: %+v", job)
		}
	}

	evidence = exampleEvidence(t)
	stale := evidence.Reports[0]
	evidence.rerun(newLane)
	evidence.Reports = append(evidence.Reports, stale)
	requireResult(t, compareResults(evidence), statusFailed, "attempt 1")

	// A producer that ran again cannot supply images or executables from the first attempt.
	evidence = exampleEvidence(t)
	evidence.rerun("Build E2E Images", "Plan E2E", newLane)
	requireResult(t, compareResults(evidence), statusFailed,
		"openbao-operator:e2e-1001-2", "test executables were not built")

	// A reused producer has one earlier attempt for every role and lane, never the current one.
	images := func(attempt string, reports ...laneEvidence) {
		for _, report := range reports {
			for key, image := range report.Lane.Images {
				report.Lane.Images[key] = strings.Replace(image, "e2e-1001-1", "e2e-1001-"+attempt, 1)
			}
		}
	}
	evidence = exampleEvidence(t)
	evidence.rerun(oldLane, newLane)
	requireResult(t, compareResults(evidence), statusIncomplete)
	images("2", evidence.Reports...)
	requireResult(t, compareResults(evidence), statusFailed, "does not name the attempt that built it")
	evidence = exampleEvidence(t)
	evidence.rerun(oldLane, newLane)
	evidence.Reports[1].Binaries.Workflow.Attempt = 2
	requireResult(t, compareResults(evidence), statusFailed, "test executables were not built")

	evidence = exampleEvidence(t)
	evidence.rerun(oldLane, newLane)
	evidence.Attempt, evidence.Run.Attempt = 3, 3
	for i := range evidence.Jobs {
		evidence.Jobs[i].Attempt = 3
	}
	for i := range evidence.Reports {
		evidence.Reports[i].Lane.Workflow.Attempt = 3
		evidence.renameArtifact(i, strings.TrimSuffix(evidence.Reports[i].Lane.Artifact, "2")+"3")
	}
	requireResult(t, compareResults(evidence), statusIncomplete)
	images("2", evidence.Reports[1])
	requireResult(t, compareResults(evidence), statusFailed, `1.37.0: E2E_OPERATOR_IMAGE is`)

	evidence = exampleEvidence(t)
	evidence.rerun("Detect", "Build E2E Images", "Plan E2E", oldLane, newLane)
	for i := range evidence.Reports {
		evidence.Reports[i].Binaries.Workflow.Attempt = 2
	}
	images("2", evidence.Reports...)
	requireResult(t, compareResults(evidence), statusPassed)
}

func TestResultsSeparateMissingTimes(t *testing.T) {
	untimed := func(e *resultEvidence) {
		e.job("E2E").StartedAt = nil
		e.Reports[1].Reports[0].SpecReports[0].RunTime = 0
	}
	evidence := exampleEvidence(t)
	untimed(&evidence)
	record := compareResults(evidence)
	requireResult(t, record, statusPassed)
	if len(record.Unmeasured) != 2 || record.Lanes[1].Cases[0].Seconds != nil {
		t.Errorf("missing times are not reported: %q", record.Unmeasured)
	}
	// In a rerun, the start time also proves that the job is not inherited.
	evidence = exampleEvidence(t)
	evidence.rerun("E2E (Upgrade Gateway / 1.36.0", "E2E (Upgrade Gateway / 1.37.0")
	untimed(&evidence)
	record = compareResults(evidence)
	requireResult(t, record, statusIncomplete)
	if len(record.Unverified) != 1 || !strings.Contains(record.Unverified[0], "1.36.0") {
		t.Errorf("freshness without a start time: %q", record.Unverified)
	}
	// Reused work without a start time is unverified, but it is not missing or mismatched.
	evidence = exampleEvidence(t)
	evidence.rerun("E2E (Upgrade Gateway / 1.37.0")
	for _, name := range []string{"Build E2E Images", "Plan E2E", "E2E (Upgrade Gateway / 1.36.0"} {
		evidence.job(name).StartedAt = nil
	}
	record = compareResults(evidence)
	requireResult(t, record, statusIncomplete)
	if len(record.Unverified) != 3 || record.Lanes[0].Result != resultUnverified ||
		record.Lanes[1].Result != statusPassed {
		t.Errorf("reuse without a start time: %q %+v", record.Unverified, record.Lanes)
	}
	evidence.Reports[0].Lane.Images["E2E_OPERATOR_IMAGE"] = "ghcr.io/example/pr-e2e-openbao-operator:e2e-1001-3"
	requireResult(t, compareResults(evidence), statusFailed, "does not name the attempt that built it")
	// One job builds the executables, so all lanes must name the same attempt.
	evidence = exampleEvidence(t)
	evidence.rerun("E2E (Upgrade Gateway / 1.36.0", "E2E (Upgrade Gateway / 1.37.0")
	evidence.job("Plan E2E").StartedAt = nil
	requireResult(t, compareResults(evidence), statusIncomplete)
	evidence.Reports[1].Binaries.Workflow.Attempt = 2
	requireResult(t, compareResults(evidence), statusFailed, "test executables differ from the other lanes")
}

func TestResultsAcceptPlannedOverrides(t *testing.T) {
	evidence := exampleEvidence(t)
	for _, lane := range []previewLane{evidence.Plan.Lanes[1], evidence.Matrix[1], evidence.Reports[1].Lane.Lane} {
		lane["id"] = sealLane
	}
	evidence.renameArtifact(1, "e2e-artifacts-ci-hsm-1.37.0-1")
	seal := &evidence.Reports[1]
	const softhsm = "ghcr.io/example/pr-e2e-openbao-softhsm:e2e-1001-1"
	seal.Lane.Images["E2E_OPENBAO_IMAGE"], seal.Summary.OpenBao = softhsm, softhsm
	seal.Lane.Images["E2E_KMIP_SERVER_IMAGE"] = "ghcr.io/example/pr-e2e-pykmip-server:e2e-1001-1"
	record := compareResults(evidence)
	requireResult(t, record, statusPassed)
	if record.Lanes[1].OpenBaoImage != softhsm {
		t.Errorf("record hides the seal image: %+v", record.Lanes[1])
	}
	planned := evidence.Plan.Lanes[1].text("openbao_image")
	seal.Lane.Images["E2E_OPENBAO_IMAGE"], seal.Summary.OpenBao = planned, planned
	requireResult(t, compareResults(evidence), statusFailed, "E2E_OPENBAO_IMAGE")

	evidence = exampleEvidence(t)
	const hardenedInit = "ghcr.io/example/openbao-init@sha256:1"
	for _, lane := range []previewLane{evidence.Plan.Lanes[1], evidence.Matrix[1], evidence.Reports[1].Lane.Lane} {
		lane["hardened_init_image"] = hardenedInit
	}
	requireResult(t, compareResults(evidence), statusFailed, "E2E_HARDENED_CONFIG_INIT_IMAGE")
	evidence.Reports[1].Lane.Images["E2E_HARDENED_CONFIG_INIT_IMAGE"] = hardenedInit
	requireResult(t, compareResults(evidence), statusPassed)
}

func TestResultsMatchImageProducer(t *testing.T) {
	fork := exampleEvidence(t)
	fork.Plan.Fork, fork.Event.PullRequest.Head.Repo.FullName = true, "fork/operator"
	fork.Workflow["fork-e2e"], fork.Workflow["build-e2e-image-artifacts"] =
		fork.Workflow["e2e"], fork.Workflow["build-e2e-images"]
	requireResult(t, compareResults(fork), statusFailed, `want "openbao-fork-e2e-manager:1001-1"`)
	fork.useImageArtifacts()
	requireResult(t, compareResults(fork), statusPassed)

	push := exampleEvidence(t)
	push.onRef(eventPush, mainRef)
	push.Event.Before, push.Event.After = push.Plan.Base, push.SHA
	requireResult(t, compareResults(push), statusPassed)
	push.setImages("E2E_OPERATOR_IMAGE", "ghcr.io/example/pr-e2e-openbao-operator:e2e-1001-1")
	requireResult(t, compareResults(push), statusFailed, "E2E_OPERATOR_IMAGE is")
}

func (e *resultEvidence) useImageArtifacts() {
	for key, role := range map[string]string{"E2E_OPERATOR_IMAGE": "manager", "E2E_CONFIG_INIT_IMAGE": "config-init",
		"E2E_BACKUP_EXECUTOR_IMAGE": "backup-executor"} {
		e.setImages(key, "openbao-fork-e2e-"+role+":1001-1")
	}
}

// A group never uses the registry, even if every member comes from this repository.
func TestGroupResultsUseImageArtifacts(t *testing.T) {
	evidence := exampleEvidence(t)
	evidence.onRef(eventMergeGroup, "")
	evidence.Workflow["fork-e2e"], evidence.Workflow["build-e2e-image-artifacts"] =
		evidence.Workflow["e2e"], evidence.Workflow["build-e2e-images"]
	target, fork := strings.Repeat("a", 40), false
	group := mergeGroup{target, target, evidence.SHA, []groupMember{
		{11, strings.Repeat("b", 40), evidence.SHA, &fork, []string{}}}}
	evidence.Group, evidence.Plan.Group, evidence.Plan.Base = &group, &group, target
	evidence.Plan.Source = []testedCommit{{evidence.SHA, evidence.Tree, []string{target}, evidence.Tree}}
	evidence.Parents = []string{target}
	event := &evidence.Event.MergeGroup
	event.BaseRef, event.BaseSHA, event.HeadSHA = mainRef, target, evidence.SHA
	requireResult(t, compareResults(evidence), statusFailed, `want "openbao-fork-e2e-manager:1001-1"`)
	evidence.useImageArtifacts()
	requireResult(t, compareResults(evidence), statusPassed)
	for _, image := range []string{
		"openbao-fork-e2e-manager:1001-2", "openbao-fork-e2e-manager:1002-1",
		"ghcr.io/example/pr-e2e-openbao-operator:e2e-1001-1",
	} {
		evidence.setImages("E2E_OPERATOR_IMAGE", image)
		requireResult(t, compareResults(evidence), statusFailed, "E2E_OPERATOR_IMAGE")
	}
}

// onRef turns the example into a run on a branch, which has no pull request merge commit.
func (e *resultEvidence) onRef(event, ref string) {
	e.Run.Event, e.Recorded.Event, e.Plan.Expected.Event = event, event, event
	e.Event = resultEvent{Ref: ref}
	e.Run.HeadSHA = e.SHA
	for i := range e.Jobs {
		e.Jobs[i].HeadSHA = e.SHA
	}
	for _, report := range e.Reports {
		report.Lane.Workflow.HeadSHA = e.SHA
		if ref == mainRef {
			for key, image := range report.Lane.Images {
				report.Lane.Images[key] = strings.Replace(image, "/pr-e2e-", "/ci-e2e-", 1)
			}
		}
	}
	for i := range e.Reports {
		e.Reports[i].Binaries.Workflow.HeadSHA = e.SHA
	}
}

func TestSupplementaryResultsStaySeparate(t *testing.T) {
	evidence := exampleEvidence(t)
	evidence.onRef(eventWorkflowDispatch, "refs/heads/feature")
	record := compareResults(evidence)
	requireResult(t, record, statusFailed, `"CI Supplementary": missing`)
	evidence.job("CI Required").Name = "CI Supplementary"
	record = compareResults(evidence)
	requireResult(t, record, statusPassed)
	if record.Scope != "supplementary" {
		t.Errorf("manual run claims scope %q", record.Scope)
	}

	draft := exampleEvidence(t)
	draft.Event.PullRequest.Draft = true
	requireResult(t, compareResults(draft), statusFailed, `"CI Draft": missing`)
	draft.job("CI Required").Name = "CI Draft"
	record = compareResults(draft)
	requireResult(t, record, statusPassed)
	if record.Scope != "draft" {
		t.Errorf("draft run claims scope %q", record.Scope)
	}
}

// download-artifact creates one directory per artifact, but extracts a single match into the root.
func TestLaneEvidenceLayouts(t *testing.T) {
	const report = "e2e-artifacts-ci-upgrade-gateway-1.37.0-1"
	source := filepath.Join(examples, "e2e-measurements", report)
	single := t.TempDir()
	if err := os.CopyFS(single, os.DirFS(source)); err != nil {
		t.Fatal(err)
	}
	evidence := loadExample(t, examples, single)
	evidence.Plan.Lanes, evidence.Matrix = evidence.Plan.Lanes[1:], evidence.Matrix[1:]
	evidence.dropJob("E2E (Upgrade Gateway / 1.36.0")
	requireResult(t, compareResults(evidence), statusPassed)
	other := evidence.Artifacts[4]
	other.ID, other.Name = 9, "e2e-artifacts-ci-core-1"
	evidence.Artifacts = append(evidence.Artifacts, other)
	evidence.Reports[0].Lane.Artifact = other.Name
	requireResult(t, compareResults(evidence), statusFailed, `name artifact "e2e-artifacts-ci-core-1"`)

	merged := t.TempDir()
	if err := os.CopyFS(merged, os.DirFS(filepath.Join(examples, "e2e-measurements"))); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(merged, report), filepath.Join(merged, "e2e-reports")); err != nil {
		t.Fatal(err)
	}
	requireResult(t, compareResults(loadExample(t, examples, merged)), statusFailed, `artifact "e2e-reports"`)

	for file, want := range map[string]string{
		"lane.json": "lane.json is missing", "ginkgo.json": "ginkgo.json is missing",
		"binary-metadata.json": "binary-metadata.json is missing",
	} {
		partial := t.TempDir()
		if err := os.CopyFS(partial, os.DirFS(filepath.Join(examples, "e2e-measurements"))); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(partial, report, "e2e-reports/ci/upgrade-gateway", file)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		requireResult(t, compareResults(loadExample(t, examples, partial)), statusFailed, want)
		writeFile(t, path, "{")
		requireResult(t, compareResults(loadExample(t, examples, partial)), statusFailed, file+" is invalid")
	}
	missing := loadExample(t, examples, filepath.Join(t.TempDir(), "none"))
	requireResult(t, compareResults(missing), statusFailed, "1.36.0: found 0 report sets", "1.37.0: found 0 report sets")
}

// groupEvidence records a passing documentation run for a group that contains real commits.
func groupEvidence(t *testing.T, plan changePlan, group mergeGroup) resultEvidence {
	t.Helper()
	evidence := exampleEvidence(t)
	evidence.SHA, evidence.Plan, evidence.Recorded = group.Head, plan, plan.Expected
	evidence.Tree = gitCommand(t, ".", "rev-parse", group.Head+"^{tree}")
	evidence.Parents = strings.Fields(gitCommand(t, ".", "show", "-s", "--format=%P", group.Head))
	evidence.Group, evidence.Matrix, evidence.Reports = &group, nil, nil
	evidence.Event = resultEvent{}
	event := &evidence.Event.MergeGroup
	event.BaseRef, event.BaseSHA, event.HeadSHA = mainRef, group.Base, group.Head
	evidence.Run.Event, evidence.Run.HeadSHA = eventMergeGroup, group.Head
	for i := range evidence.Jobs {
		evidence.Jobs[i].HeadSHA, evidence.Jobs[i].Conclusion = group.Head, "success"
	}
	return evidence
}

func TestResultsBindGroupParticipants(t *testing.T) {
	dir := previewRepo(t)
	// Runners have no Git identity, and git merge --squash also needs one.
	gitCommand(t, dir, "config", "user.name", "CI test")
	gitCommand(t, dir, "config", "user.email", "ci@example.invalid")
	target := commitFixture(t, dir)
	t.Chdir(dir)
	branch := func(path, data string) string {
		gitCommand(t, dir, "checkout", "--quiet", "--detach", target)
		writeFile(t, filepath.Join(dir, path), data)
		return commitFixture(t, dir)
	}
	heads := make([]string, 0, 3)
	for _, name := range []string{"one", "two", "three"} {
		heads = append(heads, branch("website/"+name+".md", name+"\n"))
	}
	replacement := branch("website/one.md", "changed\n")
	build := func(squash bool) mergeGroup {
		group := mergeGroup{Target: target}
		for i, head := range heads {
			gitCommand(t, dir, "checkout", "--quiet", "--detach", group.tip())
			if squash {
				gitCommand(t, dir, "merge", "--quiet", "--squash", head)
				commitFixture(t, dir)
			} else {
				gitCommand(t, dir, "-c", "core.hooksPath=/dev/null", "-c", "commit.gpgsign=false",
					"merge", "--quiet", "--no-ff", "-m", "fixture", head)
			}
			fork := false
			commit := gitCommand(t, dir, "rev-parse", "HEAD")
			group.Members = append(group.Members, groupMember{11 + i, head, commit, &fork, []string{}})
		}
		group.Base, group.Head = group.Members[1].Commit, group.tip()
		return group
	}
	compare := func(planned, recorded mergeGroup) resultRecord {
		t.Helper()
		plan, err := planGroup(t, planned.Target, planned, goMatcher)
		if err != nil {
			t.Fatal(err)
		}
		return compareResults(groupEvidence(t, plan, recorded))
	}
	withHead := func(group mergeGroup, index int, head string) mergeGroup {
		group.Members = slices.Clone(group.Members)
		group.Members[index].Head = head
		return group
	}
	group := build(false)
	requireResult(t, compare(group, group), statusPassed)
	replaced := withHead(group, 0, replacement)
	requireResult(t, compare(replaced, replaced), statusFailed, "member #11 does not contain head")

	group = build(true)
	record := compare(group, group)
	requireResult(t, record, statusPassed)
	if len(record.Source.Members) != 3 || record.Source.Base != target || record.Source.Target != mainRef {
		t.Errorf("record lacks the group source: %+v", record.Source)
	}
	// Both records can name a new head while the group still contains the previous one.
	replaced = withHead(group, 0, replacement)
	requireResult(t, compare(replaced, replaced), statusFailed, "member #11 does not contain head")
	requireResult(t, compare(group, replaced), statusFailed, "participants differ")

	absent := group
	absent.Target, absent.Members = group.Members[0].Commit, group.Members[1:]
	requireResult(t, compare(absent, group), statusFailed, "participants differ", "planned base")
	reordered := group
	reordered.Members = []groupMember{group.Members[1], group.Members[0], group.Members[2]}
	requireResult(t, compare(group, reordered), statusFailed, "participants differ")

	plan, err := planGroup(t, target, group, goMatcher)
	if err != nil {
		t.Fatal(err)
	}
	evidence := groupEvidence(t, plan, group)
	evidence.Event.MergeGroup.BaseSHA = target
	requireResult(t, compareResults(evidence), statusFailed, "group base")
	evidence = groupEvidence(t, plan, group)
	evidence.Group = nil
	requireResult(t, compareResults(evidence), statusFailed, "participants are missing")
	evidence = groupEvidence(t, plan, group)
	evidence.Plan.Source = evidence.Plan.Source[1:]
	requireResult(t, compareResults(evidence), statusFailed, "every commit")
}

// The comparison must know every job that feeds the gate.
func TestResultsNameEveryGateJob(t *testing.T) {
	routing := emptyRouting()
	for _, key := range routingKeys {
		if !strings.HasPrefix(key, "manual_") {
			routing[key] = routingTrue
		}
	}
	for _, head := range []string{"owner/repo", "fork/repo"} {
		plan, err := buildPlan(eventPullRequest, "refs/pull/1/merge", "owner/repo", "sha", prEvent(head), routing)
		if err != nil {
			t.Fatal(err)
		}
		evidence, err := loadResults(examples, "", filepath.Join(examples, "event.json"), "../../../"+ciWorkflow, "")
		if err != nil {
			t.Fatal(err)
		}
		c := comparison{resultEvidence: evidence}
		c.Plan.Lanes = []previewLane{{"name": "Core"}, {"name": "Seal"}}
		for job, required := range plan.Checks {
			names, err := c.jobNames(job)
			if err != nil {
				t.Errorf("%s: %v", job, err)
			}
			want := max(1, map[string]int{"e2e": 2, "fork-e2e": 2}[job])
			if required && len(names) != want {
				t.Errorf("%s has names %q", job, names)
			}
		}
	}
}

func TestResultsCommandRequiresIndependentInputs(t *testing.T) {
	event, workflow := filepath.Join(examples, "event.json"), filepath.Join(examples, "ci.yml")
	valid := []string{"--artifacts=" + examples, "--event=" + event, "--workflow=" + workflow,
		"--sha=" + strings.Repeat("c", 40), "--tree=" + strings.Repeat("d", 40), "--run-id=1001", "--attempt=1",
		"--out=" + filepath.Join(t.TempDir(), "results.json"),
		"--parents=" + strings.Repeat("b", 40) + " " + strings.Repeat("a", 40), "--merge-base=" + strings.Repeat("b", 40)}
	if err := results(valid); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		nil, valid[1:], slices.Delete(slices.Clone(valid), 3, 4), slices.Delete(slices.Clone(valid), 4, 5),
		slices.Delete(slices.Clone(valid), 5, 6), slices.Delete(slices.Clone(valid), 6, 7),
		slices.Delete(slices.Clone(valid), 8, 9), slices.Delete(slices.Clone(valid), 9, 10),
		append(slices.Clone(valid), "extra"),
		append(slices.Clone(valid), "--group=missing.json"), append(slices.Clone(valid), "--workflow=missing.yml"),
		append(slices.Clone(valid), "--reports="+filepath.Join(examples, "failed-reports")),
	} {
		if err := results(args); err == nil {
			t.Errorf("accepted %q", args)
		}
	}
	record := resultRecord{}
	data, err := os.ReadFile(filepath.Join(examples, "failed.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &record); err != nil || record.Gate != resultSuccess || record.Status != statusFailed {
		t.Errorf("the failing example must show a passing gate: %v %+v", err, record)
	}
}

// Replay the operation-lock timeout and the following skipped case. A later
// successful lane cannot turn either observation into a pass on this attempt.
func TestOperationLockTimeoutAndSkip(t *testing.T) {
	const failed = "backup-first-rolling-operation-order"
	const skipped = "upgrade-backup-lock-contention"
	e := exampleEvidence(t)
	for _, lane := range []previewLane{e.Plan.Lanes[1], e.Matrix[1], e.Reports[1].Lane.Lane} {
		lane["expected_case_ids"] = []any{failed, skipped}
		lane["label_filter"] = "operation-lock"
	}
	report := &e.Reports[1].Reports[0]
	report.SuiteSucceeded = false
	report.SuiteConfig.LabelFilter = "operation-lock"
	timeout, next := &report.SpecReports[0], &report.SpecReports[1]
	timeout.LeafNodeLabels = []string{"operation-lock", "case:" + failed}
	timeout.State = types.SpecStateFailed
	timeout.RunTime = 600 * time.Second
	timeout.Failure.Message = "replacement backup Job still active after leader discovery"
	next.LeafNodeLabels = []string{"operation-lock", "case:" + skipped}
	next.State, next.RunTime = types.SpecStateSkipped, 0
	requireResult(t, compareResults(e), statusFailed, `"backup-first-rolling-operation-order": failed`,
		`"upgrade-backup-lock-contention": skipped`)
}
