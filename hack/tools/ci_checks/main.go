// ci_checks records job expectations and validates the completed CI dependency graph.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
)

const (
	planVersion           = 1
	eventPullRequest      = "pull_request"
	eventPush             = "push"
	eventMergeGroup       = "merge_group"
	eventWorkflowDispatch = "workflow_dispatch"
	routingTrue           = "true"
	routingFalse          = "false"
	changesJob            = "changes"
)

type checkPlan struct {
	Version int    `json:"version"`
	SHA     string `json:"sha"`
	Event   string `json:"event"`
	// Fast leaves E2E and fuzzing to the merge queue, except for the suites that a label requests.
	Fast   bool            `json:"fast,omitempty"`
	Checks map[string]bool `json:"checks"`
	// TestedBy is the merge group run that tested the pushed commit. A push then only builds and publishes it.
	TestedBy string       `json:"testedBy,omitempty"`
	Reason   string       `json:"e2eExclusionReason,omitempty"`
	E2E      e2eSelection `json:"e2eSelection"`
}

// e2eSelection records lane routing once, before the matrix is expanded.
type e2eSelection struct {
	Full           bool            `json:"full"`
	Scopes         map[string]bool `json:"scopes"`
	IncludePentest bool            `json:"includePentest"`
	// Cases lists the scenarios that run changed E2E files. Lanes add them to their usual selection.
	Cases []string `json:"cases"`
}

type requestLabel struct {
	Name string `json:"name"`
}

type eventPayload struct {
	PullRequest struct {
		Base struct {
			Ref string `json:"ref"`
		} `json:"base"`
		Head struct {
			Repo struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"head"`
		Labels []requestLabel `json:"labels"`
	} `json:"pull_request"`
}

type jobResult struct {
	Result string `json:"result"`
}

var routingKeys = []string{
	"manual_e2e_requested", "manual_full_e2e", "manual_backup_e2e", "manual_upgrade_e2e",
	"manual_hardened_e2e", "manual_seal_e2e", "chart", "workflow", "toolchain", "docs",
	"go_quality", "api_contract", "go_toolchain", "go_tests", "config_compat", "security_scan",
	"dependency_licenses", "security_image", "fuzz", "e2e", "operator_upgrade_e2e", "e2e_backup", "e2e_upgrade",
	"e2e_hardened", "e2e_hardened_extended", "e2e_seal",
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "ci_checks: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("expected preview, plan, check or results command")
	}
	switch args[0] {
	case "preview":
		return preview(args[1:])
	case "results":
		return results(args[1:])
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	planPath := flags.String("plan", "", "job expectation JSON path")
	sha := flags.String("sha", "", "tested source SHA")
	eventName := flags.String("event-name", "", "GitHub event name")
	eventPath := flags.String("event", "", "GitHub event JSON path")
	ref := flags.String("ref", "", "GitHub ref")
	repository := flags.String("repository", "", "GitHub repository name")
	routingPath := flags.String("routing", "", "change-detection outputs JSON path")
	changedPath := flags.String("changed-paths", "", "NUL-delimited changed path list; empty without a diff")
	testedBy := flags.String("tested-by", "", "URL of the merge group run that tested the pushed commit")
	needsPath := flags.String("needs", "", "completed GitHub needs JSON path")
	outputPath := flags.String("github-output", "", "GitHub step output path")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if *planPath == "" || *sha == "" || flags.NArg() != 0 {
		return errors.New("--plan and --sha are required; positional arguments are not supported")
	}
	switch args[0] {
	case "plan":
		inputs := planInputs{*eventName, *eventPath, *ref, *repository, *sha, *routingPath, *changedPath, *testedBy}
		plan, err := inputs.build()
		if err != nil {
			return err
		}
		return plan.record(*planPath, *outputPath)
	case "check":
		var plan checkPlan
		var results map[string]jobResult
		if err := readJSON(*planPath, &plan); err != nil {
			return err
		}
		if *eventName == "" || plan.Event != *eventName {
			return fmt.Errorf("CI plan event %q does not match run event %q", plan.Event, *eventName)
		}
		if err := readJSON(*needsPath, &results); err != nil {
			return err
		}
		if err := validateResults(plan, *sha, results); err != nil {
			return err
		}
		fmt.Println("CI graph matches the recorded job expectations.")
		return nil
	default:
		return fmt.Errorf("unsupported command %q", args[0])
	}
}

type planInputs struct {
	EventName, Event, Ref, Repository, SHA string
	Routing, ChangedPaths, TestedBy        string
}

func (in planInputs) build() (checkPlan, error) {
	var event eventPayload
	if err := readJSON(in.Event, &event); err != nil {
		return checkPlan{}, err
	}
	var routing map[string]string
	if err := readJSON(in.Routing, &routing); err != nil {
		return checkPlan{}, err
	}
	// A missing list must not look like a change without E2E files.
	data, err := os.ReadFile(in.ChangedPaths)
	if err != nil {
		return checkPlan{}, fmt.Errorf("read changed paths: %w", err)
	}
	paths, err := splitPaths(string(data))
	if err != nil {
		return checkPlan{}, err
	}
	plan, err := buildPlan(in.EventName, in.Ref, in.Repository, in.SHA, event, routing)
	if err != nil {
		return checkPlan{}, err
	}
	if in.TestedBy != "" {
		return plan, plan.skipTested(in.TestedBy)
	}
	err = plan.selectChangedCases(".", paths, shellMatcher)
	return plan, err
}

// skipTested keeps only change detection, because a merge group run already tested the pushed commit.
func (p *checkPlan) skipTested(run string) error {
	if p.Event != eventPush {
		return errors.New("only a push can use the result of a merge group run")
	}
	for job := range p.Checks {
		p.Checks[job] = job == changesJob
	}
	p.E2E = buildE2ESelection(p.Event, false, eventPayload{}, nil)
	p.TestedBy, p.Reason = run, "A merge group run already tested this commit."
	return nil
}

func (p checkPlan) record(path, output string) error {
	if err := writeJSON(path, p); err != nil {
		return err
	}
	if output == "" {
		return nil
	}
	checks, err := json.Marshal(p.Checks)
	if err != nil {
		return fmt.Errorf("encode check expectations: %w", err)
	}
	f, err := os.OpenFile(output, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("open GitHub output: %w", err)
	}
	_, writeErr := fmt.Fprintf(f, "expected_checks=%s\n", checks)
	return errors.Join(writeErr, f.Close())
}

func buildPlan(
	eventName, ref, repository, sha string,
	event eventPayload, routing map[string]string,
) (checkPlan, error) {
	if !slices.Contains([]string{eventPullRequest, eventPush, eventMergeGroup, eventWorkflowDispatch}, eventName) {
		return checkPlan{}, fmt.Errorf("unsupported event %q", eventName)
	}
	if repository == "" || sha == "" {
		return checkPlan{}, errors.New("repository and source SHA are required")
	}
	source, target := event.PullRequest.Head.Repo.FullName, event.PullRequest.Base.Ref
	if eventName == eventPullRequest && slices.Contains([]string{source, target}, "") {
		return checkPlan{}, errors.New("pull request head repository or target branch is missing")
	}
	fast := usesMergeQueue(eventName, target)
	routes, err := parseRouting(eventName, fast, routing)
	if err != nil {
		return checkPlan{}, err
	}
	everything := eventName == eventMergeGroup || (eventName == eventPush && ref == mainRef)
	selection := buildE2ESelection(eventName, everything, event, routes)
	// Forks and merge groups must not publish images, so their images travel as artifacts.
	artifacts := eventName == eventMergeGroup ||
		(eventName == eventPullRequest && source != repository)
	e2e := false
	for _, selected := range selection.Scopes {
		e2e = e2e || selected
	}
	build := e2e || routes["operator_upgrade_e2e"]
	checks := map[string]bool{
		changesJob: true,
		"lint":     everything || routes["go_quality"],
		"repository-checks": everything || eventName == eventWorkflowDispatch || routes["go_quality"] ||
			routes["go_toolchain"] || routes["dependency_licenses"] || routes["api_contract"],
		"build-artifacts": build, "build-e2e-images": build && !artifacts,
		"build-e2e-image-artifacts": build && artifacts,
		"operator-upgrade-e2e":      build && !artifacts, "fork-operator-upgrade-e2e": build && artifacts,
		"e2e-matrix": e2e, "e2e": e2e && !artifacts, "fork-e2e": e2e && artifacts,
	}
	for job, route := range map[string]string{
		"security": "security_scan", "security-image": "security_image",
		"workflow-lint": "workflow",
		"test-unit":     "go_tests", "test-integration": "go_tests", "fuzz": "fuzz",
		"openbao-components":    "go_tests",
		"openbao-config-compat": "config_compat", "docs": "docs", "helm": "chart",
	} {
		checks[job] = everything || routes[route]
	}
	plan := checkPlan{Version: planVersion, SHA: sha, Event: eventName, Fast: fast, Checks: checks}
	plan.E2E = selection
	if !e2e {
		plan.Reason = map[bool]string{
			true:  "The merge queue runs the E2E tests. A `ci:` label adds a suite to this pull request.",
			false: "Current path, label, and manual-input policy does not select the Ginkgo E2E matrix.",
		}[fast]
	}
	return plan, nil
}

// usesMergeQueue is false for release branches. They have no queue, so their pull requests run the selected E2E tests.
func usesMergeQueue(eventName, target string) bool {
	return eventName == eventPullRequest && !strings.HasPrefix(target, "release-")
}

func buildE2ESelection(eventName string, everything bool, event eventPayload, routes map[string]bool) e2eSelection {
	labels := map[string]bool{}
	if eventName == eventPullRequest {
		for _, label := range event.PullRequest.Labels {
			labels[strings.ToLower(label.Name)] = true
		}
	}
	requested := routes["manual_full_e2e"] || labels["ci:full-e2e"]
	full := everything || requested
	hardened := routes["manual_hardened_e2e"] || labels["ci:hardened"] || routes["e2e_hardened_extended"]
	return e2eSelection{
		Full: full,
		Scopes: map[string]bool{
			"always":   full || routes["e2e"],
			"backup":   full || routes["manual_backup_e2e"] || labels["ci:backup"] || routes["e2e_backup"],
			"upgrade":  full || routes["manual_upgrade_e2e"] || labels["ci:upgrade"] || routes["e2e_upgrade"],
			"hardened": full || hardened || routes["e2e_hardened"],
			"seal":     full || routes["manual_seal_e2e"] || labels["ci:seal"] || routes["e2e_seal"],
			// Scenarios that are so slow that they run nightly. CI runs them only on request, and a pull request also
			// when their own specs change.
			"full": requested,
		},
		IncludePentest: full || hardened,
		Cases:          []string{},
	}
}

func parseRouting(eventName string, fast bool, routing map[string]string) (map[string]bool, error) {
	routes := make(map[string]bool, len(routingKeys))
	for _, key := range routingKeys {
		value := routing[key]
		if value != routingTrue && value != routingFalse {
			return nil, fmt.Errorf("routing output %s = %q, want true or false", key, value)
		}
		routes[key] = value == routingTrue
	}
	manual := routes["manual_full_e2e"] || routes["manual_backup_e2e"] || routes["manual_upgrade_e2e"] ||
		routes["manual_hardened_e2e"] || routes["manual_seal_e2e"]
	if routes["manual_e2e_requested"] != manual || (manual && eventName != eventWorkflowDispatch) {
		return nil, errors.New("manual E2E outputs are inconsistent with the event or requested suites")
	}
	if fast {
		// Request labels still select their suites.
		for key := range routes {
			routes[key] = routes[key] && key != "fuzz" && !strings.Contains(key, "e2e")
		}
	}
	return routes, nil
}

func validateResults(plan checkPlan, sha string, results map[string]jobResult) error {
	if plan.Version != planVersion || plan.SHA != sha || !plan.Checks[changesJob] {
		return errors.New("missing, incompatible, or source-mismatched job expectations")
	}
	var failures []string
	for job, required := range plan.Checks {
		result, exists := results[job]
		if !exists {
			failures = append(failures, job+": missing result")
		} else if result.Result != "success" && (required || result.Result != "skipped") {
			failures = append(failures, fmt.Sprintf("%s: %s (required=%t)", job, result.Result, required))
		}
	}
	for job := range results {
		if _, exists := plan.Checks[job]; !exists {
			failures = append(failures, job+": missing expectation")
		}
	}
	if len(failures) > 0 {
		slices.Sort(failures)
		return fmt.Errorf("required CI graph failures:\n  %s", strings.Join(failures, "\n  "))
	}
	return nil
}

func readJSON(path string, target any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if err := json.Unmarshal(data, target); err != nil {
		return fmt.Errorf("decode %s: %w", path, err)
	}
	return nil
}

func writeJSON(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("encode %s: %w", path, err)
	}
	return os.WriteFile(path, append(data, '\n'), 0600)
}
