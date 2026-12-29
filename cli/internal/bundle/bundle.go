// Package bundle stores bounded, projected evidence for offline diagnosis.
package bundle

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kubebao/openbao-operator-cli/clikit/commandline"
	ui "github.com/kubebao/openbao-operator-cli/clikit/terminal"

	"github.com/kubebao/openbao-operator/cli/internal/buildinfo"
	"github.com/kubebao/openbao-operator/cli/internal/doctor"
	"github.com/kubebao/openbao-operator/cli/internal/evidence"
	"github.com/kubebao/openbao-operator/cli/internal/render"
	"github.com/kubebao/openbao-operator/client/diagnose"
	shared "github.com/kubebao/openbao-operator/client/evidence"
)

const (
	baseFormat        = "v3"
	operationalFormat = "v4"
)

// Older readers reject unknown capture fields. Keep their format for
// collections without voter or upgrade records, including partial reads.
func captureFormat(capture *diagnose.Capture) string {
	if capture != nil && len(capture.Clusters) == 1 {
		c := capture.Clusters[0].Observation
		if c != nil && (c.Voters != nil || c.ActiveUpgrade != nil || c.LastUpgrade != nil) {
			return operationalFormat
		}
	}
	return baseFormat
}

// Manifest describes collection independently of diagnostic completeness.
type Manifest struct {
	FormatVersion    string          `json:"formatVersion"`
	CLI              buildinfo.Info  `json:"cli"`
	StartedAt        time.Time       `json:"startedAt"`
	CompletedAt      time.Time       `json:"completedAt"`
	Target           evidence.Target `json:"target"`
	CollectionResult string          `json:"collectionResult"`
	Collection       []evidence.Step `json:"collection"`
	Options          Options         `json:"options"`
	Policy           diagnose.Policy `json:"policy"`
}

type Options struct {
	IncludeLogs    bool          `json:"includeLogs"`
	RequestTimeout time.Duration `json:"requestTimeout"`
}

// Bundle contains only projected evidence. Display reports are recomputed on read.
type Bundle struct {
	Manifest Manifest
	Capture  *diagnose.Capture
}

func New(snapshot evidence.Snapshot, policy diagnose.Policy, info buildinfo.Info, timeout time.Duration) Bundle {
	// A local target association belongs to the live report, never the archive.
	snapshot.Target.DeclaredTarget = ""
	snapshot.Target.Selection = nil
	return Bundle{
		Manifest: Manifest{
			FormatVersion: captureFormat(snapshot.NormalizedEvidence),
			CLI:           info, StartedAt: snapshot.StartedAt, CompletedAt: snapshot.CompletedAt,
			Target: snapshot.Target, CollectionResult: snapshot.ResultCode,
			Collection: snapshot.Collection, Options: Options{RequestTimeout: timeout}, Policy: policy,
		},
		Capture: snapshot.NormalizedEvidence,
	}
}

// Snapshot rebuilds the analysis input without trusting archived display reports.
// Live display projections are not deserialized.
func (b Bundle) Snapshot() evidence.Snapshot {
	target := b.Manifest.Target
	target.Context = commandline.Clean(target.Context)
	target.KubernetesCluster = commandline.Clean(target.KubernetesCluster)
	return evidence.Snapshot{
		Read: evidence.Read{
			SchemaVersion: "v2", ResultCode: b.Manifest.CollectionResult,
			StartedAt: b.Manifest.StartedAt, CompletedAt: b.Manifest.CompletedAt,
			Target: target, Collection: b.Manifest.Collection,
		}, NormalizedEvidence: b.Capture,
	}
}

func unsupportedFormat() error {
	return errors.New("unsupported bundle format; collect a new bundle with the current CLI")
}

func (b Bundle) Validate() error {
	m := b.Manifest
	if m.FormatVersion != captureFormat(b.Capture) {
		return unsupportedFormat()
	}
	if m.StartedAt.IsZero() || m.CompletedAt.Before(m.StartedAt) || !m.Policy.ReferenceTime.Equal(m.CompletedAt) ||
		m.Options.IncludeLogs || m.Options.RequestTimeout <= 0 || len(m.Collection) > 128 ||
		m.Policy.MaxSubjects > 3001 {
		return errors.New("invalid bundle collection metadata")
	}
	if err := validateMetadata(m); err != nil {
		return err
	}
	if b.Capture == nil {
		if m.Target.UID != "" {
			return errors.New("bundle lacks the selected target evidence")
		}
		// Deletion, replacement and verification all require a prior named read.
		switch m.CollectionResult {
		case "incomplete", "not_found", "ambiguous_api_group", "invalid_resource":
		default:
			return errors.New("bundle result requires a captured cluster")
		}
		// Validate the policy even when discovery or the initial read failed.
		_, err := diagnose.Analyze(diagnose.Capture{}, m.Policy)
		if err != nil {
			return errors.New("unsupported or invalid diagnostic policy")
		}
		return nil
	}
	if len(b.Capture.Clusters) != 1 {
		return errors.New("bundle must contain exactly one selected cluster")
	}
	input := b.Capture.Clusters[0]
	id := input.Subject
	if id.Name != m.Target.Name || id.Namespace != m.Target.Namespace || id.UID != m.Target.UID ||
		id.Group != m.Target.APIGroup || input.Observation == nil || input.Observation.Reference.APIVersion != m.Target.APIVersion {
		return errors.New("bundle target identity does not match captured evidence")
	}
	if err := validateCollection(m, input); err != nil {
		return err
	}
	if _, err := diagnose.Analyze(*b.Capture, m.Policy); err != nil {
		return errors.New("unsupported or invalid normalized evidence or policy")
	}
	return nil
}

// Only discovery has no counterpart in the normalized capture. A selected
// cluster requires one successful discovery, possibly alongside an unsupported group.
func validDiscovery(steps []evidence.Step, selected string) bool {
	groups := []string{selected}
	if len(steps) == 2 {
		groups = []string{"kubebao.org", "openbao.org"}
	}
	if len(steps) != len(groups) {
		return false
	}
	for i, group := range groups {
		want := evidence.Step{
			Resource:    "openbaoclusters",
			Action:      "discover",
			APIGroup:    group,
			Outcome:     "not_applicable",
			CollectedAt: steps[i].CollectedAt,
		}
		if group == selected {
			want.Outcome = "collected"
		}
		if steps[i] != want {
			return false
		}
	}
	return true
}

func validateCollection(m Manifest, in diagnose.ClusterInput) error {
	if in.Collection.Scope.Action != shared.ReadGet || in.Collection.Outcome != shared.CollectionComplete || in.Collection.Items != 1 {
		return errors.New("bundle lacks a successful named cluster read")
	}
	reads := []shared.Collection{in.Collection}
	if in.StatefulSets != nil {
		reads = append(reads, in.StatefulSets.Collection)
	}
	if in.Pods != nil {
		reads = append(reads, in.Pods.Collection)
	}
	if in.Restores != nil {
		reads = append(reads, in.Restores.Collection)
	}
	var state shared.VerificationState
	if in.Verification != nil {
		state = in.Verification.State
		reads = append(reads, in.Verification.Read)
	}

	first := len(m.Collection) - len(reads)
	if first < 1 || !validDiscovery(m.Collection[:first], in.Subject.Group) {
		return errors.New("bundle discovery does not match the selected API group")
	}
	complete := in.StatefulSets != nil && in.Pods != nil && in.Restores != nil && in.Verification != nil
	for i, read := range reads {
		want := evidence.ReadStep(read, nil)
		switch {
		case i == 0:
			want = evidence.ReadStep(read, &in.Observation.Reference)
		case i == len(reads)-1 && in.Verification != nil:
			want = evidence.VerificationStep(*in.Verification)
		}
		if !sameStep(m.Collection[first+i], want) {
			return errors.New("bundle collection step does not match captured evidence")
		}
		complete = complete && read.Outcome == shared.CollectionComplete
		if read.Outcome == shared.CollectionNotCollected && read.Interval.StartedAt.IsZero() && read.Interval.CompletedAt.IsZero() {
			continue
		}
		if read.Interval.StartedAt.Before(m.StartedAt) || read.Interval.CompletedAt.After(m.CompletedAt) {
			return errors.New("captured read is outside the bundle collection interval")
		}
	}
	// A deadline can expire after the final individual read. The manifest
	// may record that interruption, but cannot upgrade a partial capture.
	result := evidence.DiagnosticResult(complete, state)
	if result == "completed" && m.CollectionResult == "incomplete" {
		return nil
	}
	if m.CollectionResult != result {
		return errors.New("bundle collection result does not match captured evidence")
	}
	return nil
}

func sameStep(got, want evidence.Step) bool {
	got.CollectedAt, want.CollectedAt = got.CollectedAt.UTC(), want.CollectedAt.UTC()
	if got.Generation != nil && want.Generation != nil && *got.Generation == *want.Generation {
		got.Generation = want.Generation
	}
	return got == want
}

func validateMetadata(m Manifest) error {
	switch m.CollectionResult {
	case "completed", "incomplete", "not_found", "ambiguous_api_group", "invalid_resource", "resource_deleted", "resource_replaced",
		"target_changed", "target_verification_incomplete":
	default:
		return errors.New("invalid bundle collection result")
	}
	values := []string{
		m.CLI.Version, m.CLI.Commit, m.CLI.GoVersion, m.CLI.OS, m.CLI.Arch,
		m.Target.Context, m.Target.KubernetesCluster, m.Target.Namespace, m.Target.Name,
		m.Target.APIGroup, m.Target.APIVersion, m.Target.UID,
	}
	if m.Target.DeclaredTarget != "" {
		return errors.New("bundle cannot select a local target")
	}
	if m.Target.Name == "" || m.Target.Namespace == "" {
		return errors.New("bundle target is missing")
	}
	for _, step := range m.Collection {
		uncollected := step.Outcome == string(shared.CollectionNotCollected) && step.CollectedAt.IsZero()
		if !uncollected && (step.CollectedAt.Before(m.StartedAt) || step.CollectedAt.After(m.CompletedAt)) {
			return errors.New("collection step is outside the bundle interval")
		}
		values = append(values, step.Resource, step.Namespace, step.Name, step.APIGroup, step.Action,
			step.Outcome, step.UID, step.ResourceVersion)
	}
	for _, value := range values {
		if len(value) > 4096 || commandline.Clean(value) != value {
			return errors.New("invalid bundle display metadata")
		}
	}
	return nil
}

func (b Bundle) entries() (map[string][]byte, error) {
	if err := b.Validate(); err != nil {
		return nil, err
	}
	report, err := doctor.Analyze(b.Snapshot(), b.Manifest.Policy)
	if err != nil {
		return nil, errors.New("cannot analyze bundle evidence")
	}
	result := "completed"
	if b.Manifest.CollectionResult != "completed" || !report.Complete {
		result = "incomplete"
	}
	var summary bytes.Buffer
	// The summary is a file: it never contains terminal escape sequences.
	plain := ui.Plain(&summary)
	if _, err := fmt.Fprintf(plain, "Support bundle summary\nCaptured %s to %s · the cluster %s\n\n",
		b.Manifest.StartedAt.Format(time.RFC3339Nano), b.Manifest.CompletedAt.Format(time.RFC3339Nano),
		render.TargetResult(b.Manifest.CollectionResult)); err != nil {
		return nil, err
	}
	if err := doctor.WriteText(plain, report, result, doctor.TextOptions{Verbose: true, Offline: true}); err != nil {
		return nil, err
	}
	entries := map[string][]byte{"summary.txt": summary.Bytes()}
	for name, value := range map[string]any{
		"manifest.json": b.Manifest, "evidence/capture.json": b.Capture,
		"findings.json": struct {
			Policy   diagnose.Policy       `json:"policy"`
			Complete bool                  `json:"complete"`
			Findings []doctor.Finding      `json:"findings"`
			Coverage []doctor.RuleCoverage `json:"coverage"`
		}{report.Policy, report.Complete, report.Findings, report.Coverage},
	} {
		data, err := json.Marshal(value)
		if err != nil {
			return nil, errors.New("cannot encode bundle evidence")
		}
		entries[name] = append(data, '\n')
	}
	for name, data := range entries {
		if int64(len(data)) > entryLimit(name) {
			return nil, errors.New("bundle entry exceeds its size limit")
		}
	}
	return entries, nil
}

func decodeJSON(data []byte, value any) error {
	if !utf8.Valid(data) {
		return errors.New("bundle JSON is not valid UTF-8")
	}
	// Inspect object keys before typed decoding. encoding/json otherwise accepts
	// duplicate keys, which can make identity and policy interpretation ambiguous.
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := jsonValue(decoder, 0); err != nil {
		return errors.New("invalid bundle JSON")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("invalid trailing bundle JSON")
	}
	decoder = json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return errors.New("unsupported or invalid bundle JSON fields")
	}
	return nil
}

func jsonValue(decoder *json.Decoder, depth int) error {
	if depth > 64 {
		return errors.New("JSON nesting limit reached")
	}
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	keys := map[string]bool{}
	for decoder.More() {
		if delim == '{' {
			key, err := decoder.Token()
			if err != nil {
				return err
			}
			name, ok := key.(string)
			name = strings.Map(foldKeyRune, name)
			if !ok || keys[name] {
				return errors.New("duplicate or invalid JSON key")
			}
			keys[name] = true
		}
		if err := jsonValue(decoder, depth+1); err != nil {
			return err
		}
	}
	_, err = decoder.Token()
	return err
}

// encoding/json matches struct fields with Unicode simple case folding.
// Lowercasing alone misses equivalent spellings such as S and ſ.
func foldKeyRune(r rune) rune {
	for {
		next := unicode.SimpleFold(r)
		if next <= r {
			return next
		}
		r = next
	}
}
