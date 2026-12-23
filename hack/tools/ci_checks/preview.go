package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	localPreview = "preview"
	committed    = "committed"
	mainRef      = "refs/heads/main"
)

type changePlan struct {
	Version  int                 `json:"version"`
	Mode     string              `json:"mode"`
	Base     string              `json:"base"`
	Head     string              `json:"head"`
	Fork     bool                `json:"fork"`
	Paths    []string            `json:"paths"`
	Routing  map[string]string   `json:"routing"`
	Expected checkPlan           `json:"expected"`
	Reasons  map[string][]string `json:"reasons"`
	Lanes    []previewLane       `json:"lanes"`
}

type previewLane struct {
	ID     string   `json:"id"`
	Scope  string   `json:"pr_scope"`
	Filter string   `json:"label_filter"`
	Cases  []string `json:"expected_case_ids"`
}

func preview(args []string) error {
	flags := flag.NewFlagSet("preview", flag.ContinueOnError)
	var plan changePlan
	flags.StringVar(&plan.Mode, "mode", localPreview, "preview or committed")
	flags.StringVar(&plan.Base, "base", "origin/main", "base commit")
	flags.StringVar(&plan.Head, "head", "", "PR head SHA when testing a merge commit")
	event := flags.String("event-name", eventPullRequest, "CI event")
	fork := flags.String("fork", routingFalse, "fork pull request")
	labels := flags.String("labels", "", "comma-separated CI request labels")
	manual := flags.String("manual", "", "comma-separated manual suite requests")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || (*fork != routingTrue && *fork != routingFalse) {
		return errors.New("expected --fork=true or false and no positional arguments")
	}
	plan.Version = 1
	plan.Fork = *fork == routingTrue
	if err := plan.build(*event, *labels, *manual); err != nil {
		return err
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(plan)
}

func (p *changePlan) build(event, labels, manual string) error {
	if event != eventPullRequest && (p.Fork || labels != "" || p.Head != "" || p.Mode != committed) {
		return errors.New("fork, labels, merge head and local changes apply only to pull requests")
	}
	if event != eventWorkflowDispatch && manual != "" {
		return errors.New("manual suites require workflow_dispatch")
	}
	sha, err := commitSHA("HEAD")
	if err != nil {
		return err
	}
	if err := p.collect(event, sha); err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "ci-plan-*")
	if err != nil {
		return fmt.Errorf("create plan directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	p.Routing, err = previewRouting(dir, p.Paths, manual)
	if err != nil {
		return err
	}
	if err := p.explain(event, sha, labels); err != nil {
		return err
	}
	p.Lanes = []previewLane{}
	if !p.Expected.Checks["e2e-matrix"] {
		return nil
	}
	path := filepath.Join(dir, "expected-checks.json")
	if err := writeJSON(path, p.Expected); err != nil {
		return err
	}
	cmd := exec.Command("go", "run", "-mod=vendor", "./hack/tools/e2e_plan", "--ci-plan", path, "--sha", sha)
	cmd.Stderr = os.Stderr
	data, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("expand scenarios: %w", err)
	}
	var matrix struct {
		Include []previewLane `json:"include"`
	}
	if err := json.Unmarshal(data, &matrix); err != nil {
		return fmt.Errorf("decode E2E matrix: %w", err)
	}
	if len(matrix.Include) == 0 {
		return errors.New("selected matrix contains no lanes")
	}
	for _, lane := range matrix.Include {
		if lane.ID == "" || lane.Filter == "" || !p.Expected.E2E.Scopes[lane.Scope] || len(lane.Cases) == 0 {
			return fmt.Errorf("incomplete or inconsistent lane %q", lane.ID)
		}
	}
	p.Lanes = matrix.Include
	return nil
}

func gitOutput(args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
	cmd.Stderr = os.Stderr
	data, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return string(data), nil
}

func commitSHA(ref string) (string, error) {
	if ref == "" {
		return "", errors.New("missing commit")
	}
	result, err := gitOutput("rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	return strings.TrimSpace(result), err
}

func (p *changePlan) collect(event, sha string) error {
	p.Paths = []string{}
	if p.Mode != localPreview && p.Mode != committed {
		return fmt.Errorf("unknown plan mode %q", p.Mode)
	}
	if p.Mode == committed {
		status, err := gitOutput("status", "--porcelain=v1", "--untracked-files=all")
		if err != nil {
			return err
		}
		if status != "" {
			return errors.New("committed mode needs a clean checkout to use the tested routing rules and catalog")
		}
	}
	if p.Head == "" {
		p.Head = sha
	} else {
		parents, err := gitOutput("show", "-s", "--format=%P", sha)
		if err != nil {
			return err
		}
		if p.Mode != committed || strings.TrimSpace(parents) != p.Base+" "+p.Head {
			return errors.New("base and PR head must be the two parents of the tested merge")
		}
	}
	if event == eventWorkflowDispatch {
		if p.Base != "" {
			return errors.New("workflow_dispatch has no diff; set CI_PLAN_BASE to empty")
		}
		return nil
	}
	if event == eventPush && p.Base == strings.Repeat("0", 40) {
		return p.addPaths("ls-tree", "-r", "--name-only", "-z", p.Head)
	}
	base, err := commitSHA(p.Base)
	if err != nil {
		return fmt.Errorf("resolve base %q: %w", p.Base, err)
	}
	p.Base = base
	if err := p.addPaths("diff", "--no-renames", "--name-only", "-z", base, p.Head, "--"); err != nil {
		return err
	}
	if p.Mode == localPreview {
		for _, args := range [][]string{
			{"diff", "--cached", "--no-renames", "--name-only", "-z", sha, "--"},
			{"diff", "--no-renames", "--name-only", "-z", "--"},
			{"ls-files", "--others", "--exclude-standard", "-z"},
		} {
			if err := p.addPaths(args...); err != nil {
				return err
			}
		}
	}
	slices.Sort(p.Paths)
	p.Paths = slices.Compact(p.Paths)
	return nil
}

func (p *changePlan) addPaths(args ...string) error {
	raw, err := gitOutput(args...)
	if err != nil || raw == "" {
		return err
	}
	if !strings.HasSuffix(raw, "\x00") || !utf8.ValidString(raw) {
		return errors.New("expected NUL-delimited UTF-8 paths")
	}
	p.Paths = append(p.Paths, strings.Split(raw[:len(raw)-1], "\x00")...)
	return nil
}

func previewRouting(dir string, paths []string, manual string) (map[string]string, error) {
	path := filepath.Join(dir, "paths")
	raw := strings.Join(paths, "\x00")
	if len(paths) != 0 {
		raw += "\x00"
	}
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		return nil, fmt.Errorf("write path list: %w", err)
	}
	cmd := exec.Command("bash", "hack/ci/route-paths.sh", path)
	cmd.Stderr = os.Stderr
	data, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("route paths: %w", err)
	}
	routes := map[string]string{}
	for _, key := range routingKeys {
		if strings.HasPrefix(key, "manual_") {
			routes[key] = routingFalse
		}
	}
	for line := range strings.Lines(string(data)) {
		key, value, ok := strings.Cut(strings.TrimSuffix(line, "\n"), "=")
		if !ok || !slices.Contains(routingKeys, key) || routes[key] != "" || value == "" {
			return nil, fmt.Errorf("unexpected routing output %q", line)
		}
		routes[key] = value
	}
	if manual != "" {
		for suite := range strings.SplitSeq(manual, ",") {
			key := "manual_" + suite + "_e2e"
			if routes[key] != routingFalse {
				return nil, fmt.Errorf("unknown or repeated manual suite %q", suite)
			}
			routes[key], routes["manual_e2e_requested"] = routingTrue, routingTrue
		}
	}
	return routes, nil
}

// Replay each active input through the existing planner so the explanation
// follows its job policy, including the mutually exclusive image transports.
func (p *changePlan) explain(event, sha, labels string) error {
	repo, ref := "base/repo", mainRef
	var payload eventPayload
	if event == eventMergeGroup {
		if err := readJSON(os.Getenv("GITHUB_EVENT_PATH"), &payload); err != nil {
			return err
		}
		repo, ref = os.Getenv("GITHUB_REPOSITORY"), os.Getenv("GITHUB_REF")
	}
	payload.PullRequest.Head.Repo.FullName = repo
	if p.Fork {
		payload.PullRequest.Head.Repo.FullName = "fork/repo"
	}
	empty := make(map[string]string, len(routingKeys))
	for _, key := range routingKeys {
		empty[key] = routingFalse
	}
	baseline, err := buildPlan(event, ref, repo, sha, payload, empty)
	if err != nil {
		return err
	}
	p.Reasons = map[string][]string{}
	for job, selected := range baseline.Checks {
		if selected {
			p.Reasons[job] = []string{event}
		}
	}
	add := func(reason string, input eventPayload, routes map[string]string) error {
		plan, err := buildPlan(event, ref, repo, sha, input, routes)
		if err != nil {
			return err
		}
		for job, selected := range plan.Checks {
			if selected && !baseline.Checks[job] {
				p.Reasons[job] = append(p.Reasons[job], reason)
			}
		}
		return nil
	}
	for _, key := range routingKeys {
		if key == "manual_e2e_requested" || p.Routing[key] != routingTrue {
			continue
		}
		one := maps.Clone(empty)
		one[key] = routingTrue
		if strings.HasPrefix(key, "manual_") {
			one["manual_e2e_requested"] = routingTrue
		}
		if err := add(key, payload, one); err != nil {
			return err
		}
	}
	if labels != "" {
		for label := range strings.SplitSeq(strings.ToLower(labels), ",") {
			switch label {
			case "ci:full-e2e", "ci:backup", "ci:upgrade", "ci:hardened", "ci:seal":
			default:
				return fmt.Errorf("unknown CI request label %q", label)
			}
			one := payload
			one.PullRequest.Labels = []requestLabel{{Name: label}}
			if err := add(label, one, empty); err != nil {
				return err
			}
			payload.PullRequest.Labels = append(payload.PullRequest.Labels, requestLabel{Name: label})
		}
	}
	p.Expected, err = buildPlan(event, ref, repo, sha, payload, p.Routing)
	return err
}
