package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/onsi/ginkgo/v2/types"
	"gopkg.in/yaml.v3"
)

// comparison collects the record while it checks the evidence.
type comparison struct {
	resultEvidence
	record   resultRecord
	outcomes map[string]string // planned job name to result
	binaries *binaryIdentity   // executables of the first lane
	// imageAttempt is the attempt that built the E2E images.
	imageAttempt int
}

func compareResults(e resultEvidence) resultRecord {
	c := &comparison{resultEvidence: e, outcomes: map[string]string{}, record: resultRecord{
		Version: resultsVersion, Scope: "required", Repository: e.Run.Repository.FullName,
		Run:  runRecord{e.Run.ID, e.Run.Attempt, e.Run.Event, e.Run.URL},
		Jobs: []jobRecord{}, Lanes: []laneRecord{},
		Inherited: []string{}, Unverified: []string{}, Unmeasured: []string{}, Problems: []string{},
	}}
	if e.Run.Event == eventWorkflowDispatch {
		c.record.Scope = "supplementary"
	}
	c.checkRun()
	c.checkSource()
	c.checkPlan()
	c.checkJobs()
	c.checkLanes()
	r := &c.record
	for _, list := range []*[]string{&r.Inherited, &r.Unverified, &r.Unmeasured, &r.Problems} {
		slices.Sort(*list)
	}
	switch {
	case len(r.Problems) > 0:
		r.Status = statusFailed
	case len(r.Inherited)+len(r.Unverified) > 0:
		r.Status = statusIncomplete
	default:
		r.Status = statusPassed
	}
	return *r
}

func (c *comparison) problem(format string, args ...any) {
	c.record.Problems = append(c.record.Problems, fmt.Sprintf(format, args...))
}

// same reports a mismatch with quoted values because evidence from a fork is untrusted.
func (c *comparison) same(what, got, want string) {
	if got != want || want == "" {
		c.problem("%s is %q, want %q", what, got, want)
	}
}

func (c *comparison) checkRun() {
	if c.Run.ID != c.ID || c.Run.Attempt != c.Attempt {
		c.problem("records describe run %d attempt %d, want run %d attempt %d", c.Run.ID, c.Run.Attempt, c.ID, c.Attempt)
	}
	if c.Run.StartedAt.IsZero() || c.Run.Repository.FullName == "" {
		c.problem("run identity is incomplete")
	}
	path, _, _ := strings.Cut(c.Run.Path, "@")
	c.same("run workflow", path, ciWorkflow)
	c.same("run event", c.Run.Event, c.Recorded.Event)
	for _, job := range c.Jobs {
		// GitHub gives inherited jobs the attempt number of the rerun too.
		if job.RunID != c.ID || job.Attempt != c.Attempt || job.HeadSHA != c.Run.HeadSHA {
			c.problem("job %q belongs to run %d attempt %d at %q", job.Name, job.RunID, job.Attempt, job.HeadSHA)
		}
	}
}

func (c *comparison) checkSource() {
	p := c.Plan
	source := &c.record.Source
	*source = sourceRecord{Commit: c.SHA, Tree: c.Tree, Base: p.Base, Head: p.Head}
	if pr := c.Event.PullRequest; c.Run.Event == eventPullRequest {
		// The plan can be wrong. Record the commits of the event and report planned values as problems.
		source.Base, source.Head = pr.Base.SHA, pr.Head.SHA
	}
	if p.Mode != committed || len(p.Source) == 0 {
		c.problem("the plan does not describe a committed revision")
		return
	}
	tested := p.Source[len(p.Source)-1]
	c.same("planned commit", tested.Commit, c.SHA)
	c.same("planned tree", tested.Tree, c.Tree)
	if !slices.Equal(tested.Parents, c.Parents) {
		c.problem("planned parents are %q, but Git records %q", tested.Parents, c.Parents)
	}
	runHead := c.SHA
	switch c.Run.Event {
	case eventPullRequest:
		pr := c.Event.PullRequest
		runHead = pr.Head.SHA
		source.Target, source.PullRequest = "refs/heads/"+pr.Base.Ref, pr.Number
		c.same("planned base", p.Base, pr.Base.SHA)
		c.same("planned head", p.Head, pr.Head.SHA)
		c.checkMerge()
		if p.Fork != (pr.Head.Repo.FullName != c.Run.Repository.FullName) {
			c.problem("planned fork status differs from the event")
		}
	case eventPush:
		source.Target = c.Event.Ref
		c.same("planned base", p.Base, c.Event.Before)
		c.same("pushed commit", c.Event.After, c.SHA)
	case eventWorkflowDispatch:
		source.Target = c.Event.Ref
	case eventMergeGroup:
		source.Target = c.Event.MergeGroup.BaseRef
		c.checkGroup()
	default:
		c.problem("unsupported event %q", c.Run.Event)
	}
	c.same("run head", c.Run.HeadSHA, runHead)
	if source.Target == "" || source.Target == "refs/heads/" {
		c.problem("target branch is missing")
	}
	if (p.Group != nil || c.Group != nil) && c.Run.Event != eventMergeGroup {
		c.problem("only a merge group has participants")
	}
}

// checkMerge requires the merge that Git records to join the pull request head and a target commit that is, or
// descends from, the event base. The target can advance between the event and the merge.
func (c *comparison) checkMerge() {
	pr := c.Event.PullRequest
	if len(c.Parents) != 2 || c.Parents[1] != pr.Head.SHA {
		c.problem("tested commit with parents %q does not merge the pull request head into its target", c.Parents)
		return
	}
	base := c.Parents[0]
	c.record.Source.TestedBase = base
	c.same("planned tested base", c.Plan.TestedBase, base)
	if pr.Base.SHA == "" || c.MergeBase != pr.Base.SHA {
		c.problem("tested base %q does not descend from the event base %q", base, pr.Base.SHA)
	}
}

// checkGroup requires the planned participants to match an independent record and the tested content.
func (c *comparison) checkGroup() {
	planned := c.Plan.Group
	if planned == nil || c.Group == nil {
		c.problem("merge group participants are missing")
		return
	}
	c.record.Source.Members = planned.Members
	if !reflect.DeepEqual(planned, c.Group) {
		c.problem("planned participants differ from the recorded merge group")
	}
	c.same("planned base", c.Plan.Base, c.Group.Target)
	c.same("group base", c.Group.Base, c.Event.MergeGroup.BaseSHA)
	c.same("group head", c.Event.MergeGroup.HeadSHA, c.SHA)
	if len(c.Plan.Source) != len(planned.Members) {
		c.problem("the plan does not record every commit in the merge group")
		return
	}
	previous := planned.Target
	bases := []string{planned.Target}
	for i, member := range planned.Members {
		commit := c.Plan.Source[i]
		if commit.Commit != member.Commit || len(commit.Parents) == 0 || commit.Parents[0] != previous {
			c.problem("member #%d does not follow the preceding commit", member.Number)
		}
		// A merge commit names the head. A squashed commit must contain the same result as merging it.
		merged := len(commit.Parents) == 2 && commit.Parents[1] == member.Head
		squashed := len(commit.Parents) == 1 && commit.Tree != "" && commit.Tree == commit.Merged
		if !merged && !squashed {
			c.problem("member #%d does not contain head %q", member.Number, member.Head)
		}
		previous = member.Commit
		bases = append(bases, member.Commit)
	}
	if !slices.Contains(bases[:len(bases)-1], c.Group.Base) {
		c.problem("group base is neither the target nor an earlier member")
	}
}

func (c *comparison) checkPlan() {
	p := &c.record.Plan
	p.Version, p.Artifacts = c.Recorded.Version, []artifactRecord{}
	if c.Recorded.Version != planVersion || !c.Recorded.Checks[changesJob] {
		c.problem("recorded plan is incompatible or incomplete")
	}
	c.same("recorded plan commit", c.Recorded.SHA, c.SHA)
	if !reflect.DeepEqual(c.Recorded, c.Plan.Expected) {
		c.problem("recorded job plan differs from the plan for the tested commit")
	}
	if len(c.Matrix)+len(c.Plan.Lanes) > 0 && !reflect.DeepEqual(c.Matrix, c.Plan.Lanes) {
		c.problem("recorded E2E matrix differs from the plan for the tested commit")
	}
	data, err := json.Marshal(struct {
		Expected checkPlan
		Lanes    []previewLane
	}{c.Plan.Expected, c.Plan.Lanes})
	if err != nil {
		c.problem("cannot encode the plan")
		return
	}
	p.SHA256 = fmt.Sprintf("%x", sha256.Sum256(data))
	names := []string{"ci-routing"}
	if c.Recorded.Checks[matrixJob] {
		names = append(names, "e2e-plan", "e2e-binaries")
	}
	for _, name := range names {
		if artifact := c.artifact(name); artifact != nil {
			p.Artifacts = append(p.Artifacts, *artifact)
		}
	}
}

var artifactDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func (c *comparison) artifact(name string) *artifactRecord {
	var found []actionsArtifact
	for _, artifact := range c.Artifacts {
		if artifact.Name == name {
			found = append(found, artifact)
		}
	}
	if len(found) != 1 {
		c.problem("found %d artifacts named %q, want 1", len(found), name)
		return nil
	}
	if found[0].Run.ID != c.ID || found[0].ID == 0 || !artifactDigest.MatchString(found[0].Digest) {
		c.problem("artifact %q belongs to another run or has no digest", name)
		return nil
	}
	return &found[0].artifactRecord
}

var matrixValue = regexp.MustCompile(`\$\{\{\s*matrix\.(\w+)\s*\}\}`)

// jobNames returns one displayed name for each planned instance of a job.
func (c *comparison) jobNames(job string) ([]string, error) {
	spec, ok := c.Workflow[job]
	if !ok || spec.Name == "" {
		return nil, errors.New("the tested workflow has no named job")
	}
	rows := c.Plan.Lanes
	switch spec.Strategy.Matrix.Kind {
	case 0:
		rows = []previewLane{{}}
	case yaml.MappingNode:
		var matrix struct {
			Include []previewLane  `yaml:"include"`
			Other   map[string]any `yaml:",inline"`
		}
		if err := spec.Strategy.Matrix.Decode(&matrix); err != nil || len(matrix.Other) > 0 {
			return nil, errors.New("unsupported job matrix")
		}
		rows = matrix.Include
	}
	var names []string
	for _, row := range rows {
		name, err := renderJobName(spec.Name, row)
		if err != nil {
			return nil, err
		}
		if slices.Contains(names, name) {
			return nil, fmt.Errorf("matrix rows share the name %q", name)
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return nil, errors.New("the job has no planned matrix rows")
	}
	return names, nil
}

func renderJobName(name string, row previewLane) (string, error) {
	name = matrixValue.ReplaceAllStringFunc(name, func(match string) string {
		if value, ok := row[matrixValue.FindStringSubmatch(match)[1]]; ok {
			return fmt.Sprint(value)
		}
		return match
	})
	if strings.Contains(name, "${{") {
		return "", fmt.Errorf("cannot resolve the job name %q", name)
	}
	return name, nil
}

func (c *comparison) checkJobs() {
	gate := "CI Required"
	if c.record.Scope != "required" {
		gate = "CI Supplementary"
	}
	record := c.checkJob("ci-required", gate, gate)
	c.record.Gate = record.Result
	for _, job := range sortedKeys(c.Recorded.Checks) {
		display := c.Workflow[job].Name
		if !c.Recorded.Checks[job] {
			// The gate accepts excluded work that is skipped or successful.
			for _, found := range c.Jobs {
				if found.Name == display && found.Conclusion != resultSkipped && found.Conclusion != resultSuccess {
					c.problem("excluded job %q: %s", found.Name, found.outcome())
				}
			}
			continue
		}
		names, err := c.jobNames(job)
		if err != nil {
			c.problem("job %s: %v", job, err)
			continue
		}
		for _, name := range names {
			record := c.checkJob(job, name, display)
			if c.outcomes[name] == "" {
				c.outcomes[name] = record.Result
			}
			c.record.Jobs = append(c.record.Jobs, record)
		}
	}
}

func (j actionsJob) outcome() string {
	if j.Status != "completed" || j.Conclusion == "" {
		return "not completed"
	}
	return j.Conclusion
}

// checkJob finds one planned instance. GitHub lists a matrix that never expanded under its unrendered name.
func (c *comparison) checkJob(job, name, unexpanded string) jobRecord {
	record := jobRecord{Job: job, Name: name, Result: resultMissing}
	var found []actionsJob
	for _, candidate := range c.Jobs {
		switch candidate.Name {
		case name:
			found = append(found, candidate)
		case unexpanded:
			record.Result = candidate.outcome()
		}
	}
	if len(found) > 1 {
		record.Result = resultDuplicate
	}
	if len(found) != 1 {
		c.problem("job %q: %s", name, record.Result)
		return record
	}
	result := found[0]
	record.Result = result.outcome()
	if record.Result != resultSuccess {
		c.problem("job %q: %s", name, record.Result)
		return record
	}
	switch {
	case result.StartedAt != nil && result.StartedAt.Before(c.Run.StartedAt):
		// GitHub copies earlier successful jobs into a rerun with the new attempt number.
		record.Result = resultInherited
		c.record.Inherited = append(c.record.Inherited, fmt.Sprintf("job %q", name))
		return record
	case result.StartedAt == nil && c.Attempt > 1:
		c.record.Unverified = append(c.record.Unverified, fmt.Sprintf("job %q", name))
		c.outcomes[name] = resultUnverified
	}
	if result.StartedAt == nil || result.FinishedAt == nil || result.FinishedAt.Before(*result.StartedAt) {
		c.record.Unmeasured = append(c.record.Unmeasured, fmt.Sprintf("job %q", name))
		return record
	}
	seconds := result.FinishedAt.Sub(*result.StartedAt).Seconds()
	record.Seconds = &seconds
	return record
}

func (c *comparison) checkLanes() {
	used := make([]bool, len(c.Reports))
	seen := []previewLane{}
	for _, row := range c.Plan.Lanes {
		if slices.ContainsFunc(seen, func(other previewLane) bool { return reflect.DeepEqual(row, other) }) {
			c.problem("the plan repeats %s", laneName(row))
			continue
		}
		seen = append(seen, row)
		var found []laneEvidence
		for i, evidence := range c.Reports {
			if evidence.Lane != nil && reflect.DeepEqual(evidence.Lane.Lane, row) {
				used[i] = true
				found = append(found, evidence)
			}
		}
		c.record.Lanes = append(c.record.Lanes, c.checkLane(row, found))
	}
	for i, evidence := range c.Reports {
		if evidence.Lane == nil {
			c.problem("reports in %q are not bound to a lane: %s", evidence.Path, strings.Join(evidence.Errors, ", "))
		} else if !used[i] {
			c.problem("reports in %q describe an unplanned configuration", evidence.Path)
		}
	}
}

func (c *comparison) checkLane(row previewLane, found []laneEvidence) laneRecord {
	name := laneName(row)
	lane := laneRecord{ID: row.text("id"), Kubernetes: row.text("k8s"), NodeImage: row.text("kind_node_image"),
		OpenBaoImage: row.text("openbao_image"), NetworkProfile: row.text("network_profile"),
		Result: statusFailed, Cases: []caseRecord{}}
	job := "e2e"
	if c.Plan.usesImageArtifacts() {
		job = "fork-e2e"
	}
	display, err := renderJobName(c.Workflow[job].Name, row)
	if err != nil {
		c.problem("%s: %v", name, err)
	}
	outcome := c.outcomes[display]
	reusable := outcome == resultInherited || outcome == resultUnverified
	if reusable && len(found) == 0 {
		// Its reports can belong to an earlier attempt. The job already marks the gap.
		lane.Result = outcome
		return lane
	}
	problems := len(c.record.Problems)
	if len(found) != 1 {
		c.problem("%s: found %d report sets, want 1", name, len(found))
	}
	// A failed or cancelled job never has a passing lane, even if its reports were saved first.
	jobPassed := outcome == resultSuccess || reusable
	var reports []types.Report
	if len(found) == 1 {
		evidence := found[0]
		for _, issue := range evidence.Errors {
			c.problem("%s: %s", name, issue)
		}
		lane.OpenBaoImage = evidence.Lane.Images["E2E_OPENBAO_IMAGE"]
		lane.Platform = evidence.Binaries.GOOS + "/" + evidence.Binaries.GOARCH
		lane.Executables = evidence.Binaries.SHA256
		c.checkEvidence(name, job, row, evidence)
		if len(evidence.Reports) == 0 && !slices.Contains(evidence.Errors, "ginkgo.json is missing") {
			c.problem("%s: ginkgo.json has no usable suite report", name)
		}
		lane.Artifact = c.artifact(evidence.Lane.Artifact)
		reports = evidence.Reports
	}
	lane.Cases = c.checkCases(name, row, reports)
	if jobPassed && len(c.record.Problems) == problems {
		lane.Result = statusPassed
	}
	return lane
}

// checkEvidence binds one report set to this attempt and to the configuration that the lane received.
func (c *comparison) checkEvidence(name, job string, row previewLane, evidence laneEvidence) {
	lane := evidence.Lane
	want := evidenceRun{c.Run.Repository.FullName, fmt.Sprint(c.ID), c.Attempt, c.Run.HeadSHA, c.SHA}
	if lane.Version != 1 || lane.Workflow != want {
		c.problem("%s: reports belong to run %q attempt %d at %q", name,
			lane.Workflow.RunID, lane.Workflow.Attempt, lane.Workflow.TestedSHA)
	}
	if artifact, err := c.artifactName(job, row); err != nil || lane.Artifact != artifact {
		c.problem("%s: reports name artifact %q, want %q", name, lane.Artifact, artifact)
	}
	// download-artifact omits the artifact directory if only one artifact matches.
	root, _, _ := strings.Cut(evidence.Path, "/")
	single := root == "e2e-reports" && len(c.Reports) == 1
	if root != lane.Artifact && !single {
		c.problem("%s: reports from artifact %q name %q", name, root, lane.Artifact)
	}
	c.checkImages(name, row, lane.Images)
	if evidence.Summary.Kubernetes != row.text("kind_node_image") ||
		evidence.Summary.OpenBao != lane.Images["E2E_OPENBAO_IMAGE"] {
		c.problem("%s: summary reports Kubernetes %q and OpenBao %q", name,
			evidence.Summary.Kubernetes, evidence.Summary.OpenBao)
	}
	binaries := evidence.Binaries
	attempt := binaries.Workflow.Attempt
	want.Attempt = attempt
	if binaries.Workflow != want || binaries.SHA != c.SHA || !c.producedHere(attempt, matrixJob) ||
		binaries.GOOS != "linux" || binaries.GOARCH != "amd64" {
		c.problem("%s: test executables were not built for this attempt on linux/amd64", name)
	}
	valid := len(binaries.SHA256) == len(executables)
	for _, file := range executables {
		valid = valid && fileDigest.MatchString(binaries.SHA256[file])
	}
	if !valid {
		c.problem("%s: test executables lack valid SHA-256 checksums", name)
	}
	if c.binaries == nil {
		c.binaries = &binaries
	} else if c.binaries.Workflow.Attempt != attempt || !reflect.DeepEqual(c.binaries.SHA256, binaries.SHA256) {
		c.problem("%s: test executables differ from the other lanes", name)
	}
}

// artifactName renders the name that the tested workflow gives to a lane's reports.
func (c *comparison) artifactName(job string, row previewLane) (string, error) {
	for _, step := range c.Workflow[job].Steps {
		if step.Uses == "./.github/actions/run-e2e-lane" {
			name := strings.ReplaceAll(step.With["artifact-name"], "${{ github.run_attempt }}", fmt.Sprint(c.Attempt))
			return renderJobName(name, row)
		}
	}
	return "", errors.New("the tested workflow has no E2E lane step")
}

// executables match the bundle that hack/ci/e2e-binaries.py records and verifies on each runner.
var executables = []string{"e2e.test", "ginkgo", "e2e_report"}

var fileDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

// producedHere accepts an earlier producer only if GitHub reused, or may have reused, its job in this attempt.
func (c *comparison) producedHere(attempt int, job string) bool {
	switch c.outcomes[c.Workflow[job].Name] {
	case resultInherited:
		return attempt > 0 && attempt < c.Attempt
	case resultUnverified:
		return attempt > 0 && attempt <= c.Attempt
	}
	return attempt == c.Attempt
}

// builtImages lists the image names that ci.yml and hack/ci/e2e-images.py give to each role.
// This run never builds the hardened init image.
var builtImages = []struct{ key, registry, fork string }{
	{"E2E_OPERATOR_IMAGE", "openbao-operator", "manager"},
	{"E2E_CONFIG_INIT_IMAGE", "openbao-init", "config-init"},
	{"E2E_HARDENED_CONFIG_INIT_IMAGE", "", ""},
	{"E2E_BACKUP_EXECUTOR_IMAGE", "openbao-backup", "backup-executor"},
	{"E2E_UPGRADE_EXECUTOR_IMAGE", "openbao-upgrade", "upgrade-executor"},
	{"E2E_OPENBAO_IMAGE", "openbao-softhsm", "openbao-softhsm"},
	{"E2E_KMIP_SERVER_IMAGE", "pykmip-server", "pykmip-server"},
}

// checkImages requires the planned image, or the image that this run built, for every role in a lane.
func (c *comparison) checkImages(name string, row previewLane, images map[string]string) {
	planned := map[string]string{"E2E_HARDENED_CONFIG_INIT_IMAGE": row.text("hardened_init_image")}
	if row.text("id") != sealLane {
		// The seal lane replaces the planned OpenBao image and adds a KMIP server.
		planned["E2E_OPENBAO_IMAGE"], planned["E2E_KMIP_SERVER_IMAGE"] = row.text("openbao_image"), ""
	}
	if image := row.text("hardened_upgrade_executor_image"); image != "" {
		planned["E2E_UPGRADE_EXECUTOR_IMAGE"] = image
	}
	producer := "build-e2e-images"
	if c.Plan.usesImageArtifacts() {
		producer = "build-e2e-image-artifacts"
	}
	// One job builds every image. A reused job keeps the tag of its own attempt in all lanes.
	attempt := c.imageAttempt
	if attempt == 0 {
		attempt = c.Attempt
		outcome := c.outcomes[c.Workflow[producer].Name]
		if outcome == resultInherited || outcome == resultUnverified {
			attempt = taggedAttempt(images["E2E_OPERATOR_IMAGE"])
		}
		if !c.producedHere(attempt, producer) {
			c.problem("%s: E2E_OPERATOR_IMAGE %q does not name the attempt that built it", name,
				images["E2E_OPERATOR_IMAGE"])
			return
		}
		c.imageAttempt = attempt
	}
	owner, _, _ := strings.Cut(c.Run.Repository.FullName, "/")
	prefix := "pr-e2e"
	if c.Event.Ref == mainRef {
		prefix = "ci-e2e"
	}
	for _, role := range builtImages {
		want, ok := planned[role.key]
		if !ok && c.Plan.usesImageArtifacts() {
			want = fmt.Sprintf("openbao-fork-e2e-%s:%d-%d", role.fork, c.ID, attempt)
		} else if !ok {
			want = fmt.Sprintf("ghcr.io/%s/%s-%s:e2e-%d-%d", owner, prefix, role.registry, c.ID, attempt)
		}
		if image := images[role.key]; image != want {
			c.problem("%s: %s is %q, want %q", name, role.key, image, want)
		}
	}
}

var attemptSuffix = regexp.MustCompile(`-([1-9][0-9]*)$`)

func taggedAttempt(image string) int {
	match := attemptSuffix.FindStringSubmatch(image)
	if match == nil {
		return 0
	}
	attempt, err := strconv.Atoi(match[1])
	if err != nil {
		return 0
	}
	return attempt
}

func (c *comparison) checkCases(name string, row previewLane, reports []types.Report) []caseRecord {
	planned := map[string][]types.SpecReport{}
	ids, _ := row["expected_case_ids"].([]any)
	for _, id := range ids {
		planned[fmt.Sprint(id)] = nil
	}
	if len(ids) == 0 || len(planned) != len(ids) {
		c.problem("%s: the plan has no cases or repeats one", name)
	}
	selected, err := types.ParseLabelFilter(row.text("label_filter"))
	if err != nil || strings.TrimSpace(row.text("label_filter")) == "" {
		c.problem("%s: the plan has no valid selector", name)
		selected = func([]string) bool { return true }
	}
	if len(reports) > 1 {
		c.problem("%s: found %d suite reports, want 1", name, len(reports))
	}
	for _, report := range reports {
		if !report.SuiteSucceeded || report.SuiteConfig.DryRun {
			c.problem("%s: the suite did not succeed", name)
		}
		if report.SuiteConfig.LabelFilter != row.text("label_filter") {
			c.problem("%s: the suite used the selector %q", name, report.SuiteConfig.LabelFilter)
		}
		if report.StartTime.Before(c.Run.StartedAt) {
			c.problem("%s: the suite started before this attempt", name)
		}
		for _, spec := range report.SpecReports {
			if spec.LeafNodeType.Is(types.NodeTypesForSuiteLevelNodes) || strings.TrimSpace(spec.LeafNodeText) == "" {
				continue
			}
			// Ginkgo also reports the specs that the selector excluded. Use the same rule as e2e_report.
			if !selected(spec.Labels()) && !ran(spec) {
				continue
			}
			ids := caseIDs(spec)
			if len(ids) != 1 {
				c.problem("%s: spec %q has %d case labels, want 1", name, spec.LeafNodeText, len(ids))
			} else if _, ok := planned[ids[0]]; ok {
				planned[ids[0]] = append(planned[ids[0]], spec)
			} else {
				c.problem("%s: unplanned case %q: %s", name, ids[0], spec.State)
			}
		}
	}
	cases := []caseRecord{}
	for _, id := range sortedKeys(planned) {
		specs := planned[id]
		item := caseRecord{ID: id, Result: resultMissing}
		if len(specs) > 1 {
			item.Result = resultDuplicate
		} else if len(specs) == 1 {
			item.Result = specs[0].State.String()
		}
		if item.Result == resultMissing && len(reports) == 0 {
			// The missing or unreadable report set is already a problem.
			cases = append(cases, item)
			continue
		}
		if item.Result != statusPassed {
			c.problem("%s: case %q: %s", name, id, item.Result)
		} else if seconds := specs[0].RunTime.Seconds(); seconds > 0 {
			item.Seconds = &seconds
		} else {
			c.record.Unmeasured = append(c.record.Unmeasured, fmt.Sprintf("%s: case %q", name, id))
		}
		cases = append(cases, item)
	}
	return cases
}

func ran(spec types.SpecReport) bool {
	return spec.State.Is(types.SpecStatePassed|types.SpecStateFailureStates) || spec.RunTime > 0 ||
		spec.State.Is(types.SpecStateSkipped) && strings.TrimSpace(spec.Failure.Message) != ""
}

func caseIDs(spec types.SpecReport) []string {
	var ids []string
	for _, label := range spec.Labels() {
		if id, ok := strings.CutPrefix(label, "case:"); ok {
			ids = append(ids, id)
		}
	}
	return ids
}

func (l previewLane) text(key string) string {
	value, _ := l[key].(string)
	return value
}

func laneName(row previewLane) string {
	name := fmt.Sprintf("lane %q on Kubernetes %s", row.text("id"), row.text("k8s"))
	if profile := row.text("network_profile"); profile != "" {
		name += " with " + profile
	}
	return name
}

func sortedKeys[T any](values map[string]T) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
