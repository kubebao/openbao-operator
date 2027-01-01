// Command e2e_catalog builds the scenario catalog from the Ginkgo specs
// registered by the operator's end-to-end suite.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"go/parser"
	"go/token"
	"hash/fnv"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const (
	defaultGinkgoPath = "bin/ginkgo"
	defaultInputDir   = "test/e2e"
	defaultOutputDir  = "test/e2e/catalog"
)

type options struct {
	GinkgoPath string
	InputDir   string
	OutputDir  string
}

type outlineNode struct {
	Name    string        `json:"name"`
	Text    string        `json:"text"`
	Spec    bool          `json:"spec"`
	Focused bool          `json:"focused"`
	Pending bool          `json:"pending"`
	Labels  []string      `json:"labels"`
	Nodes   []outlineNode `json:"nodes"`
}

type testCase struct {
	ID           string   `json:"id"`
	GeneratedID  string   `json:"generatedId"`
	CaseLabel    string   `json:"caseLabel,omitempty"`
	Coverage     []string `json:"coverage,omitempty"`
	File         string   `json:"file"`
	Type         string   `json:"type"`
	Name         string   `json:"name"`
	Path         []string `json:"path"`
	Labels       []string `json:"labels"`
	DomainLabels []string `json:"domainLabels,omitempty"`
	Steps        []string `json:"steps"`
	Focused      bool     `json:"focused"`
	Pending      bool     `json:"pending"`
}

func main() {
	opts, err := parseOptions()
	if err != nil {
		fmt.Fprintf(os.Stderr, "e2e_catalog: %v\n", err)
		os.Exit(2)
	}

	cases, err := collectCases(opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "e2e_catalog: %v\n", err)
		os.Exit(1)
	}

	if err := writeCatalog(opts.OutputDir, cases); err != nil {
		fmt.Fprintf(os.Stderr, "e2e_catalog: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("Wrote %d cases to %s\n", len(cases), opts.OutputDir)
}

func parseOptions() (options, error) {
	var opts options

	flag.StringVar(&opts.GinkgoPath, "ginkgo", defaultGinkgoPath, "path to the ginkgo binary")
	flag.StringVar(&opts.InputDir, "input-dir", defaultInputDir, "directory containing *_test.go E2E files")
	flag.StringVar(&opts.OutputDir, "output-dir", defaultOutputDir, "directory for generated catalog output")
	flag.Parse()

	if strings.TrimSpace(opts.GinkgoPath) == "" {
		return options{}, fmt.Errorf("ginkgo path is required")
	}
	if strings.TrimSpace(opts.InputDir) == "" {
		return options{}, fmt.Errorf("input directory is required")
	}
	if strings.TrimSpace(opts.OutputDir) == "" {
		return options{}, fmt.Errorf("output directory is required")
	}
	return opts, nil
}

func collectCases(opts options) ([]testCase, error) {
	pattern := filepath.Join(opts.InputDir, "*_test.go")
	files, err := filepath.Glob(pattern)
	if err != nil {
		return nil, fmt.Errorf("glob %q: %w", pattern, err)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no *_test.go files found under %s", opts.InputDir)
	}
	sort.Strings(files)

	var cases []testCase
	for _, file := range files {
		ginkgoFile, err := importsGinkgo(file)
		if err != nil {
			return nil, err
		}
		if !ginkgoFile {
			continue
		}
		outline, err := outlineFile(opts.GinkgoPath, file)
		if err != nil {
			return nil, err
		}
		cases = append(cases, flattenSpecs(outline, file, nil, nil)...)
	}

	sort.Slice(cases, func(i, j int) bool {
		if cases[i].File != cases[j].File {
			return cases[i].File < cases[j].File
		}
		return strings.Join(cases[i].Path, "\x00") < strings.Join(cases[j].Path, "\x00")
	})

	return cases, nil
}

// Regular Go tests exercise fixture contracts without registering E2E specs.
func importsGinkgo(path string) (bool, error) {
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
	if err != nil {
		return false, fmt.Errorf("parse test imports %s: %w", path, err)
	}
	for _, imported := range file.Imports {
		path, err := strconv.Unquote(imported.Path.Value)
		if err != nil {
			return false, err
		}
		if path == "github.com/onsi/ginkgo/v2" {
			return true, nil
		}
	}
	return false, nil
}

func outlineFile(ginkgoPath, filePath string) ([]outlineNode, error) {
	// The catalog calls the validated Ginkgo binary discovered for local repo tooling.
	// #nosec G204 -- controlled tool invocation.
	// nosemgrep
	cmd := exec.Command(ginkgoPath, "outline", "--format=json", filePath)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("outline %s: %s", filePath, msg)
	}

	var nodes []outlineNode
	if err := json.Unmarshal(stdout.Bytes(), &nodes); err != nil {
		return nil, fmt.Errorf("parse outline json for %s: %w", filePath, err)
	}
	return nodes, nil
}

func flattenSpecs(nodes []outlineNode, filePath string, parents, inheritedLabels []string) []testCase {
	var cases []testCase

	for _, node := range nodes {
		nodeText := strings.TrimSpace(node.Text)
		labels := mergeLabels(inheritedLabels, node.Labels)

		if node.Spec {
			path := append(append([]string{}, parents...), nodeText)
			generatedID := buildCaseID(filePath, path)
			caseLabel := firstPrefixedLabel(labels, "case:")
			coverage := prefixedLabels(labels, "covers:")
			domainLabels := filterLabels(labels, "case:", "covers:")
			id := generatedID
			if caseLabel != "" {
				id = caseLabel
			}
			cases = append(cases, testCase{
				ID:           id,
				GeneratedID:  generatedID,
				CaseLabel:    caseLabel,
				Coverage:     coverage,
				File:         filepath.ToSlash(filePath),
				Type:         node.Name,
				Name:         nodeText,
				Path:         path,
				Labels:       labels,
				DomainLabels: domainLabels,
				Steps:        collectSteps(node),
				Focused:      node.Focused,
				Pending:      node.Pending,
			})
			continue
		}

		nextParents := parents
		if node.Name != "By" && nodeText != "" {
			nextParents = append(append([]string{}, parents...), nodeText)
		}
		cases = append(cases, flattenSpecs(node.Nodes, filePath, nextParents, labels)...)
	}

	return cases
}

func mergeLabels(parent, current []string) []string {
	merged := make([]string, 0, len(parent)+len(current))
	for _, label := range append(append([]string{}, parent...), current...) {
		label = strings.TrimSpace(label)
		if label == "" || contains(merged, label) {
			continue
		}
		merged = append(merged, label)
	}
	return merged
}

func collectSteps(node outlineNode) []string {
	var steps []string
	for _, child := range node.Nodes {
		if child.Name == "By" {
			if text, ok := normalizeStep(child.Text); ok {
				steps = append(steps, text)
			}
		}
		steps = append(steps, collectSteps(child)...)
	}
	return steps
}

func normalizeStep(raw string) (string, bool) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return "", false
	}
	if strings.EqualFold(text, "undefined") {
		return "", false
	}
	return text, true
}

func writeCatalog(outputDir string, cases []testCase) error {
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}
	data, err := json.MarshalIndent(cases, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal cases json: %w", err)
	}
	path := filepath.Join(outputDir, "cases.json")
	if err := os.WriteFile(path, append(data, '\n'), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

func buildCaseID(filePath string, path []string) string {
	fileSlug := normalizeSlug([]string{strings.TrimSuffix(filepath.Base(filePath), filepath.Ext(filePath))})
	fileSlug = strings.TrimSuffix(fileSlug, "-test")
	specSlug := ""
	if len(path) > 0 {
		specSlug = shortenSlug(normalizeSlug([]string{path[len(path)-1]}), 6)
	}
	sum := fnv.New32a()
	_, _ = sum.Write([]byte(filepath.ToSlash(filePath)))
	_, _ = sum.Write([]byte{0})
	_, _ = sum.Write([]byte(strings.Join(path, "\x00")))

	switch {
	case fileSlug == "" && specSlug == "":
		return fmt.Sprintf("case-%08x", sum.Sum32())
	case specSlug == "":
		return fmt.Sprintf("%s-%08x", fileSlug, sum.Sum32())
	default:
		return fmt.Sprintf("%s-%s-%08x", fileSlug, specSlug, sum.Sum32())
	}
}

func firstPrefixedLabel(labels []string, prefix string) string {
	for _, label := range labels {
		if value, ok := trimLabelPrefix(label, prefix); ok {
			return value
		}
	}
	return ""
}

func prefixedLabels(labels []string, prefix string) []string {
	var values []string
	for _, label := range labels {
		if value, ok := trimLabelPrefix(label, prefix); ok && !contains(values, value) {
			values = append(values, value)
		}
	}
	return values
}

func filterLabels(labels []string, prefixes ...string) []string {
	var filtered []string
	for _, label := range labels {
		skip := false
		for _, prefix := range prefixes {
			if strings.HasPrefix(label, prefix) {
				skip = true
				break
			}
		}
		if !skip {
			filtered = append(filtered, label)
		}
	}
	return filtered
}

func trimLabelPrefix(label, prefix string) (string, bool) {
	if !strings.HasPrefix(label, prefix) {
		return "", false
	}
	value := strings.TrimSpace(strings.TrimPrefix(label, prefix))
	if value == "" {
		return "", false
	}
	return value, true
}

func normalizeSlug(parts []string) string {
	var b strings.Builder
	writeDash := false
	for _, part := range parts {
		for _, r := range strings.ToLower(strings.TrimSpace(part)) {
			switch {
			case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
				b.WriteRune(r)
				writeDash = true
			case writeDash:
				b.WriteRune('-')
				writeDash = false
			}
		}
		if writeDash {
			b.WriteRune('-')
			writeDash = false
		}
	}
	return strings.Trim(b.String(), "-")
}

func shortenSlug(slug string, maxParts int) string {
	if maxParts <= 0 || slug == "" {
		return slug
	}
	parts := strings.Split(slug, "-")
	if len(parts) <= maxParts {
		return slug
	}
	return strings.Join(parts[:maxParts], "-")
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
