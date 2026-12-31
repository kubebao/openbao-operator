package main

import (
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2/types"
	"gopkg.in/yaml.v3"
)

const (
	resultsVersion = 1
	ciWorkflow     = ".github/workflows/ci.yml"
	matrixJob      = "e2e-matrix"
	sealLane       = "hsm"

	statusPassed     = "passed"
	statusIncomplete = "incomplete"
	statusFailed     = "failed"

	resultSuccess   = "success"
	resultSkipped   = "skipped"
	resultMissing   = "missing"
	resultDuplicate = "duplicate"
	resultInherited = "inherited"
	// resultUnverified marks successful work that a rerun may have reused.
	resultUnverified = "unverified"
)

// resultRecord compares one run attempt with its plan. It never replaces the CI gate.
type resultRecord struct {
	Version int    `json:"version"`
	Status  string `json:"status"`
	// Scope is supplementary for manual and label runs. They cannot satisfy required checks.
	Scope      string       `json:"scope"`
	Gate       string       `json:"gate"`
	Repository string       `json:"repository"`
	Run        runRecord    `json:"run"`
	Source     sourceRecord `json:"source"`
	Plan       planRecord   `json:"plan"`
	Jobs       []jobRecord  `json:"jobs"`
	Lanes      []laneRecord `json:"lanes"`
	// Inherited work ran in an earlier attempt. Unverified work lacks the timestamp that proves otherwise.
	Inherited  []string `json:"inherited"`
	Unverified []string `json:"unverified"`
	// Unmeasured work has a result but no duration.
	Unmeasured []string `json:"unmeasured"`
	Problems   []string `json:"problems"`
}

type runRecord struct {
	ID      int64  `json:"id"`
	Attempt int    `json:"attempt"`
	Event   string `json:"event"`
	URL     string `json:"url"`
}

type sourceRecord struct {
	Commit      string        `json:"commit"`
	Tree        string        `json:"tree"`
	Target      string        `json:"target"`
	Base        string        `json:"base"`
	TestedBase  string        `json:"testedBase,omitempty"`
	Head        string        `json:"head"`
	PullRequest int           `json:"pullRequest,omitempty"`
	Members     []groupMember `json:"members,omitempty"`
}

type planRecord struct {
	Version   int              `json:"version"`
	SHA256    string           `json:"sha256"`
	Artifacts []artifactRecord `json:"artifacts"`
}

type artifactRecord struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Digest string `json:"digest"`
}

type jobRecord struct {
	Job     string   `json:"job"`
	Name    string   `json:"name"`
	Result  string   `json:"result"`
	Seconds *float64 `json:"seconds,omitempty"`
}

type laneRecord struct {
	ID             string          `json:"id"`
	Kubernetes     string          `json:"kubernetes"`
	NodeImage      string          `json:"nodeImage"`
	OpenBaoImage   string          `json:"openbaoImage"`
	NetworkProfile string          `json:"networkProfile,omitempty"`
	Platform       string          `json:"platform,omitempty"`
	Result         string          `json:"result"`
	Artifact       *artifactRecord `json:"artifact,omitempty"`
	// Executables lists the SHA-256 checksums of the test binaries that the runner verified.
	Executables map[string]string `json:"executables,omitempty"`
	Cases       []caseRecord      `json:"cases"`
}

type caseRecord struct {
	ID      string   `json:"id"`
	Result  string   `json:"result"`
	Seconds *float64 `json:"seconds,omitempty"`
}

// resultEvent holds the event fields that identify the tested revision independently of the plan.
type resultEvent struct {
	Ref         string `json:"ref"`
	Before      string `json:"before"`
	After       string `json:"after"`
	PullRequest struct {
		Number int  `json:"number"`
		Draft  bool `json:"draft"`
		Base   struct {
			Ref string `json:"ref"`
			SHA string `json:"sha"`
		} `json:"base"`
		Head struct {
			SHA  string `json:"sha"`
			Repo struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"head"`
	} `json:"pull_request"`
	MergeGroup struct {
		BaseRef string `json:"base_ref"`
		BaseSHA string `json:"base_sha"`
		HeadSHA string `json:"head_sha"`
	} `json:"merge_group"`
}

type actionsRun struct {
	ID         int64     `json:"id"`
	Attempt    int       `json:"run_attempt"`
	Event      string    `json:"event"`
	Path       string    `json:"path"`
	HeadSHA    string    `json:"head_sha"`
	StartedAt  time.Time `json:"run_started_at"`
	URL        string    `json:"html_url"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

type actionsJob struct {
	Name       string     `json:"name"`
	RunID      int64      `json:"run_id"`
	Attempt    int        `json:"run_attempt"`
	HeadSHA    string     `json:"head_sha"`
	Status     string     `json:"status"`
	Conclusion string     `json:"conclusion"`
	StartedAt  *time.Time `json:"started_at"`
	FinishedAt *time.Time `json:"completed_at"`
}

type actionsArtifact struct {
	artifactRecord
	Run struct {
		ID int64 `json:"id"`
	} `json:"workflow_run"`
}

type ciJob struct {
	Name     string `yaml:"name"`
	Strategy struct {
		Matrix yaml.Node `yaml:"matrix"`
	} `yaml:"strategy"`
	Steps []struct {
		Uses string            `yaml:"uses"`
		With map[string]string `yaml:"with"`
	} `yaml:"steps"`
}

// laneEvidence is one downloaded report directory. Lane is nil if the evidence cannot be bound to a row.
type laneEvidence struct {
	Path    string
	Lane    *laneIdentity
	Summary struct {
		Kubernetes string `json:"kubernetesVersion"`
		OpenBao    string `json:"openbaoVersion"`
	}
	Binaries binaryIdentity
	Reports  []types.Report
	Errors   []string
}

type evidenceRun struct {
	Repository string `json:"repository"`
	RunID      string `json:"runId"`
	Attempt    int    `json:"buildAttempt"`
	HeadSHA    string `json:"headSHA"`
	TestedSHA  string `json:"testedSHA"`
}

type laneIdentity struct {
	Version  int               `json:"version"`
	Workflow evidenceRun       `json:"workflow"`
	Artifact string            `json:"artifact"`
	Lane     previewLane       `json:"lane"`
	Images   map[string]string `json:"images"`
}

type binaryIdentity struct {
	SHA      string            `json:"sha"`
	Workflow evidenceRun       `json:"workflow"`
	GOOS     string            `json:"goos"`
	GOARCH   string            `json:"goarch"`
	SHA256   map[string]string `json:"sha256"`
}

// testedRun identifies the expected result. The caller takes it from the checkout and the runner, not from the records.
type testedRun struct {
	SHA     string
	Tree    string
	Parents []string
	// MergeBase is the common ancestor of the event base and the first parent, for a pull request.
	MergeBase string
	ID        int64
	Attempt   int
}

type resultEvidence struct {
	testedRun
	Event     resultEvent
	Run       actionsRun
	Jobs      []actionsJob
	Artifacts []actionsArtifact
	Workflow  map[string]ciJob
	Plan      changePlan
	Recorded  checkPlan
	Matrix    []previewLane
	Group     *mergeGroup
	Reports   []laneEvidence
}

func results(args []string) error {
	flags := flag.NewFlagSet("results", flag.ContinueOnError)
	dir := flags.String("artifacts", "", "directory with the records of one run attempt")
	reports := flags.String("reports", "", "E2E report directory (default: e2e-measurements in --artifacts)")
	event := flags.String("event", "", "GitHub event JSON path")
	var tested testedRun
	flags.StringVar(&tested.SHA, "sha", "", "tested commit")
	flags.StringVar(&tested.Tree, "tree", "", "tree of the tested commit, read from the checkout")
	parents := flags.String("parents", "", "space-separated parents of the tested commit, read from the checkout")
	flags.StringVar(&tested.MergeBase, "merge-base", "",
		"merge base of the event base and the first parent of a pull request merge, read from the checkout")
	flags.Int64Var(&tested.ID, "run-id", 0, "workflow run ID")
	flags.IntVar(&tested.Attempt, "attempt", 0, "workflow run attempt")
	workflow := flags.String("workflow", ciWorkflow, "CI workflow at the tested commit")
	group := flags.String("group", "", "merge group participants recorded independently of the plan")
	out := flags.String("out", "", "result record path")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *dir == "" || *event == "" || *out == "" || flags.NArg() != 0 {
		return errors.New("--artifacts, --event and --out are required")
	}
	if tested.SHA == "" || tested.Tree == "" || tested.ID < 1 || tested.Attempt < 1 {
		return errors.New("--sha, --tree, --run-id and --attempt must identify the tested run")
	}
	if *reports == "" {
		*reports = filepath.Join(*dir, "e2e-measurements")
	}
	evidence, err := loadResults(*dir, *reports, *event, *workflow, *group)
	if err != nil {
		return err
	}
	tested.Parents = strings.Fields(*parents)
	evidence.testedRun = tested
	record := compareResults(evidence)
	if err := writeJSON(*out, record); err != nil {
		return err
	}
	fmt.Print(record.markdown())
	if record.Status != statusPassed {
		return fmt.Errorf("planned results are %s", record.Status)
	}
	return nil
}

func loadResults(dir, reports, event, workflow, group string) (resultEvidence, error) {
	var e resultEvidence
	var jobs struct {
		Jobs []actionsJob `json:"jobs"`
	}
	var artifacts struct {
		Artifacts []actionsArtifact `json:"artifacts"`
	}
	for path, target := range map[string]any{
		event: &e.Event,
		filepath.Join(dir, "ci-measurements/run.json"):        &e.Run,
		filepath.Join(dir, "ci-measurements/jobs.json"):       &jobs,
		filepath.Join(dir, "change-plan/artifacts.json"):      &artifacts,
		filepath.Join(dir, "ci-routing/expected-checks.json"): &e.Recorded,
		filepath.Join(dir, "change-plan/plan.json"):           &e.Plan,
	} {
		if err := readJSON(path, target); err != nil {
			return e, err
		}
	}
	e.Jobs, e.Artifacts = jobs.Jobs, artifacts.Artifacts
	var matrix struct {
		Include []previewLane `json:"include"`
	}
	err := readJSON(filepath.Join(dir, "e2e-plan/matrix.json"), &matrix)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return e, err
	}
	e.Matrix = matrix.Include
	if group != "" {
		if err := readJSON(group, &e.Group); err != nil {
			return e, err
		}
	}
	data, err := os.ReadFile(workflow)
	if err != nil {
		return e, fmt.Errorf("read workflow: %w", err)
	}
	var spec struct {
		Jobs map[string]ciJob `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &spec); err != nil {
		return e, fmt.Errorf("decode workflow: %w", err)
	}
	e.Workflow = spec.Jobs
	e.Reports, err = loadLaneEvidence(reports)
	return e, err
}

// loadLaneEvidence keeps damaged and incomplete reports so that the comparison can name them.
func loadLaneEvidence(root string) ([]laneEvidence, error) {
	var dirs []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() && slices.Contains([]string{"lane.json", "summary.json", "ginkgo.json"}, entry.Name()) {
			dirs = append(dirs, filepath.Dir(path))
		}
		return nil
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read E2E reports: %w", err)
	}
	slices.Sort(dirs)
	var all []laneEvidence
	for _, dir := range slices.Compact(dirs) {
		path, err := filepath.Rel(root, dir)
		if err != nil {
			return nil, err
		}
		item := laneEvidence{Path: filepath.ToSlash(path)}
		for name, target := range map[string]any{
			"lane.json": &item.Lane, "summary.json": &item.Summary,
			"binary-metadata.json": &item.Binaries, "ginkgo.json": &item.Reports,
		} {
			if err := readJSON(filepath.Join(dir, name), target); errors.Is(err, os.ErrNotExist) {
				item.Errors = append(item.Errors, name+" is missing")
			} else if err != nil {
				item.Errors = append(item.Errors, name+" is invalid")
			}
		}
		slices.Sort(item.Errors)
		all = append(all, item)
	}
	return all, nil
}

func (r resultRecord) markdown() string {
	var b strings.Builder
	passed, cases := 0, 0
	for _, lane := range r.Lanes {
		for _, item := range lane.Cases {
			cases++
			if item.Result == statusPassed {
				passed++
			}
		}
	}
	fmt.Fprintf(&b, "## Planned CI results (advisory)\n\nStatus: **%s**. Scope: %s. Gate: %s.\n\n",
		r.Status, r.Scope, r.Gate)
	fmt.Fprintf(&b, "Run %d, attempt %d, commit `%s`, tree `%s`.\n",
		r.Run.ID, r.Run.Attempt, r.Source.Commit, r.Source.Tree)
	if r.Source.TestedBase != "" {
		fmt.Fprintf(&b, "Event base `%s`, tested base `%s`, pull request head `%s`.\n",
			r.Source.Base, r.Source.TestedBase, r.Source.Head)
		if r.Source.TestedBase != r.Source.Base {
			b.WriteString("The tested base differs from the event base. " +
				"A valid plan compares the pull request head with the event base.\n")
		}
	}
	fmt.Fprintf(&b, "%d planned jobs, %d lanes, %d of %d reported cases passed.\n",
		len(r.Jobs), len(r.Lanes), passed, cases)
	for _, section := range []struct {
		title string
		items []string
	}{
		{"Problems", r.Problems}, {"Inherited from an earlier attempt", r.Inherited},
		{"Freshness not verified", r.Unverified}, {"No duration recorded", r.Unmeasured},
	} {
		if len(section.items) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n%s:\n\n", section.title)
		for _, item := range section.items {
			fmt.Fprintf(&b, "    %s\n", item)
		}
	}
	return b.String()
}
