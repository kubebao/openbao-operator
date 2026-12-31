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
	shellMatcher = "shell"
	goMatcher    = "go"
)

var requestLabels = []string{"ci:full-e2e", "ci:backup", "ci:upgrade", "ci:hardened", "ci:seal"}

type changePlan struct {
	Version int    `json:"version"`
	Mode    string `json:"mode"`
	Matcher string `json:"matcher"`
	// Base is where the diff starts. For a pull request, CI routes from the base that the event names.
	Base string `json:"base"`
	// TestedBase is the target commit in the tested merge. It descends from Base if the target advanced.
	TestedBase string `json:"testedBase,omitempty"`

	Head     string              `json:"head"`
	Fork     bool                `json:"fork"`
	Draft    bool                `json:"draft,omitempty"`
	Source   *testedCommit       `json:"source,omitempty"`
	Paths    []string            `json:"paths"`
	Unrouted []string            `json:"unrouted,omitempty"`
	Routing  map[string]string   `json:"routing"`
	Expected checkPlan           `json:"expected"`
	Reasons  map[string][]string `json:"reasons"`
	Lanes    []previewLane       `json:"lanes"`
}

// testedCommit records what Git stores for the tested commit.
type testedCommit struct {
	Commit  string   `json:"commit"`
	Tree    string   `json:"tree"`
	Parents []string `json:"parents"`
}

// previewLane is a complete matrix row, including its versions, images, and preload settings.
type previewLane map[string]any

func preview(args []string) error {
	flags := flag.NewFlagSet("preview", flag.ContinueOnError)
	var plan changePlan
	format := flags.String("format", "json", "json or text")
	flags.StringVar(&plan.Mode, "mode", localPreview, "preview or committed")
	flags.StringVar(&plan.Base, "base", "origin/main", "base commit")
	flags.StringVar(&plan.Head, "head", "", "PR head SHA when testing a merge commit")
	event := flags.String("event-name", eventPullRequest, "CI event")
	fork := flags.String("fork", routingFalse, "fork pull request")
	draft := flags.String("draft", routingFalse, "draft pull request")
	labels := flags.String("labels", "", "comma-separated CI request labels")
	manual := flags.String("manual", "", "comma-separated manual suite requests")
	flags.StringVar(&plan.Matcher, "matcher", shellMatcher, "path matcher: shell drives CI, go is compared with it")
	testedBy := flags.String("tested-by", "", "URL of the merge group run that tested the pushed commit")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || (*fork != routingTrue && *fork != routingFalse) ||
		(*draft != routingTrue && *draft != routingFalse) {
		return errors.New("expected true or false for --fork and --draft, and no positional arguments")
	}
	if *format != "json" && *format != "text" {
		return errors.New("expected --format=json or text")
	}
	plan.Version = 1
	plan.Fork, plan.Draft = *fork == routingTrue, *draft == routingTrue
	plan.Expected.TestedBy = *testedBy
	if err := plan.build(*event, *labels, *manual); err != nil {
		return err
	}
	if *format == "text" {
		_, err := fmt.Print(plan.text())
		return err
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(plan)
}

func (p *changePlan) build(event, labels, manual string) error {
	if p.Matcher != shellMatcher && p.Matcher != goMatcher {
		return fmt.Errorf("unknown path matcher %q", p.Matcher)
	}
	if event != eventPullRequest && (p.Fork || p.Draft || labels != "" || p.Head != "" || p.Mode != committed) {
		return errors.New("fork, draft, labels, merge head and local changes apply only to pull requests")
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
	// The preview is JSON, which cannot hold other bytes. The plan of a CI run keeps them.
	if !utf8.ValidString(joinPaths(p.Paths)) {
		return errors.New("expected UTF-8 paths")
	}
	if p.Mode == committed {
		if err := p.recordSource(sha); err != nil {
			return err
		}
	}
	return p.plan(event, sha, labels, manual)
}

func (p *changePlan) recordSource(sha string) error {
	data, err := gitOutput("show", "-s", "--format=%T %P", sha)
	if err != nil {
		return err
	}
	fields := strings.Fields(data)
	if len(fields) == 0 {
		return fmt.Errorf("commit %s has no tree", sha)
	}
	p.Source = &testedCommit{Commit: sha, Tree: fields[0], Parents: fields[1:]}
	return nil
}

// expect turns the collected paths and requests into job expectations.
func (p *changePlan) expect(event, sha, labels, manual string) error {
	var err error
	if event == eventMergeGroup || event == eventPush {
		p.Routing = map[string]string{}
		for key := range routeRules {
			p.Routing[key] = routingTrue
		}
	} else if p.Matcher == goMatcher {
		p.Routing, p.Unrouted, err = routePaths(".", p.Paths)
	} else {
		p.Routing, err = selectorRouting(".", p.Paths)
	}
	if err != nil {
		return err
	}
	if err := addManual(p.Routing, manual); err != nil {
		return err
	}
	return p.explain(event, sha, labels)
}

// plan adds the scenarios of each lane to the job expectations.
func (p *changePlan) plan(event, sha, labels, manual string) error {
	if err := p.expect(event, sha, labels, manual); err != nil {
		return err
	}
	p.Lanes = []previewLane{}
	if !p.Expected.Checks["e2e-matrix"] {
		return nil
	}
	dir, err := os.MkdirTemp("", "ci-plan-*")
	if err != nil {
		return fmt.Errorf("create plan directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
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
		Include []struct {
			ID     string   `json:"id"`
			Scope  string   `json:"pr_scope"`
			Filter string   `json:"label_filter"`
			Cases  []string `json:"expected_case_ids"`
		} `json:"include"`
	}
	var rows struct {
		Include []previewLane `json:"include"`
	}
	if err := errors.Join(json.Unmarshal(data, &matrix), json.Unmarshal(data, &rows)); err != nil {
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
	p.Lanes = rows.Include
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

// checkMode rejects a committed plan when local edits could change its rules or catalog.
func (p *changePlan) checkMode() error {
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
	return nil
}

func (p *changePlan) collect(event, sha string) error {
	p.Paths = []string{}
	if err := p.checkMode(); err != nil {
		return err
	}
	if p.Head == "" {
		p.Head = sha
	} else if err := p.verifyMerge(sha); err != nil {
		return err
	}
	if event != eventPullRequest {
		if p.Base != "" {
			return fmt.Errorf("%s has no diff; set CI_PLAN_BASE to empty", event)
		}
		return nil
	}
	base, err := commitSHA(p.Base)
	if err != nil {
		return fmt.Errorf("resolve base %q: %w", p.Base, err)
	}
	p.Base = base
	if err := p.addDiff(base, p.Head); err != nil {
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
	p.sortPaths()
	return nil
}

// verifyMerge requires the tested commit to merge the PR head into the event base or a later target commit.
// The target can advance between the event and the merge. Changes from the target do not belong to the pull
// request, so Base stays the start of the diff and TestedBase records the first parent.
func (p *changePlan) verifyMerge(sha string) error {
	if p.Mode != committed {
		return errors.New("a PR head applies only to a committed merge")
	}
	// An abbreviated or symbolic revision can move.
	if base, err := commitSHA(p.Base); err != nil || base != p.Base {
		return fmt.Errorf("event base: expected an available full commit SHA, got %q", p.Base)
	}
	data, err := gitOutput("show", "-s", "--format=%P", sha)
	if err != nil {
		return err
	}
	parents := strings.Fields(data)
	if len(parents) != 2 {
		return fmt.Errorf("tested commit %s has %d parents, want the target and the PR head", sha, len(parents))
	}
	if parents[1] != p.Head {
		return fmt.Errorf("tested commit %s merges head %s, but the event names head %s", sha, parents[1], p.Head)
	}
	_, err = gitOutput("merge-base", "--is-ancestor", p.Base, parents[0])
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return fmt.Errorf("tested base %s does not descend from the event base %s", parents[0], p.Base)
	}
	if err != nil {
		return err
	}
	p.TestedBase = parents[0]
	return nil
}

func (p *changePlan) sortPaths() {
	slices.Sort(p.Paths)
	p.Paths = slices.Compact(p.Paths)
}

// addDiff includes both paths of a rename.
func (p *changePlan) addDiff(base, head string) error {
	return p.addPaths("diff", "--no-renames", "--name-only", "-z", base, head, "--")
}

func (p *changePlan) addPaths(args ...string) error {
	raw, err := gitOutput(args...)
	if err != nil {
		return err
	}
	paths, err := splitPaths(raw)
	p.Paths = append(p.Paths, paths...)
	return err
}

// splitPaths reads Git's NUL-delimited path list and keeps the bytes of each path.
func splitPaths(raw string) ([]string, error) {
	if raw == "" {
		return nil, nil
	}
	list, terminated := strings.CutSuffix(raw, "\x00")
	paths := strings.Split(list, "\x00")
	if !terminated || slices.Contains(paths, "") {
		return nil, errors.New("expected NUL-delimited paths")
	}
	return paths, nil
}

// joinPaths is the reverse of splitPaths.
func joinPaths(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	return strings.Join(paths, "\x00") + "\x00"
}

// selectorFixtures matches fixturePaths as the shell matcher does.
func selectorFixtures(root string, paths []string) ([]string, error) {
	cmd := exec.Command("grep", "-zE", "-f", fixturePaths)
	cmd.Dir, cmd.Env = root, append(os.Environ(), "LC_ALL=C")
	cmd.Stdin, cmd.Stderr = strings.NewReader(joinPaths(paths)), os.Stderr
	data, err := cmd.Output()
	// grep reports no match with exit status 1.
	if failed := (*exec.ExitError)(nil); err != nil && (!errors.As(err, &failed) || failed.ExitCode() != 1) {
		return nil, fmt.Errorf("match fixture paths: %w", err)
	}
	return splitPaths(string(data))
}

// selectorRouting runs the shell matcher that currently drives CI.
func selectorRouting(root string, paths []string) (map[string]string, error) {
	list, err := os.CreateTemp("", "ci-paths-*")
	if err != nil {
		return nil, fmt.Errorf("create path list: %w", err)
	}
	defer func() { _ = os.Remove(list.Name()) }()
	_, writeErr := list.WriteString(joinPaths(paths))
	if err := errors.Join(writeErr, list.Close()); err != nil {
		return nil, fmt.Errorf("write path list: %w", err)
	}
	cmd := exec.Command("bash", "hack/ci/route-paths.sh", list.Name())
	cmd.Dir, cmd.Stderr = root, os.Stderr
	data, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("route paths: %w", err)
	}
	routes := map[string]string{}
	for line := range strings.Lines(string(data)) {
		key, value, ok := strings.Cut(strings.TrimSuffix(line, "\n"), "=")
		known := slices.Contains(routingKeys, key) && !strings.HasPrefix(key, "manual_")
		if !ok || !known || routes[key] != "" || value == "" {
			return nil, fmt.Errorf("unexpected routing output %q", line)
		}
		routes[key] = value
	}
	return routes, nil
}

func addManual(routes map[string]string, manual string) error {
	for _, key := range routingKeys {
		if strings.HasPrefix(key, "manual_") {
			routes[key] = routingFalse
		}
	}
	if manual != "" {
		for suite := range strings.SplitSeq(manual, ",") {
			key := "manual_" + suite + "_e2e"
			if routes[key] != routingFalse {
				return fmt.Errorf("unknown or repeated manual suite %q", suite)
			}
			routes[key], routes["manual_e2e_requested"] = routingTrue, routingTrue
		}
	}
	return nil
}

// Replay each active input through the existing planner so the explanation
// follows its job policy, including the mutually exclusive image transports.
func (p *changePlan) explain(event, sha, labels string) error {
	const repo = "base/repo"
	var payload eventPayload
	payload.PullRequest.Draft = p.Draft
	payload.PullRequest.Head.Repo.FullName = repo
	if p.Fork {
		payload.PullRequest.Head.Repo.FullName = "fork/repo"
	}
	empty := make(map[string]string, len(routingKeys))
	for _, key := range routingKeys {
		empty[key] = routingFalse
	}
	baseline, err := buildPlan(event, mainRef, repo, sha, payload, empty)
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
		plan, err := buildPlan(event, mainRef, repo, sha, input, routes)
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
			if !slices.Contains(requestLabels, label) {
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
	testedBy := p.Expected.TestedBy
	p.Expected, err = buildPlan(event, mainRef, repo, sha, payload, p.Routing)
	if err != nil {
		return err
	}
	if testedBy != "" {
		p.Reasons = map[string][]string{changesJob: {event}}
		return p.Expected.skipTested(testedBy)
	}
	return p.Expected.selectChangedCases(".", p.Paths, p.Matcher)
}
