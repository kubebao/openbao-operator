package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCatalogDistinguishesFixtureContractsFromGinkgoSpecs(t *testing.T) {
	for _, test := range []struct {
		name, source string
		want         bool
	}{
		{"regular Go test", "package e2e\nimport \"testing\"\nfunc TestFixture(t *testing.T) {}", false},
		{"dot import", "package e2e\nimport . \"github.com/onsi/ginkgo/v2\"", true},
		{"named import", "package e2e\nimport ginkgo \"github.com/onsi/ginkgo/v2\"", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "fixture_test.go")
			if err := os.WriteFile(path, []byte(test.source), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := importsGinkgo(path)
			if err != nil || got != test.want {
				t.Fatalf("importsGinkgo() = %t, %v; want %t", got, err, test.want)
			}
		})
	}
	// A directory containing only fixture contracts must not launch Ginkgo.
	dir := t.TempDir()
	source := []byte("package e2e\nimport \"testing\"")
	if err := os.WriteFile(filepath.Join(dir, "fixture_test.go"), source, 0o600); err != nil {
		t.Fatal(err)
	}
	cases, err := collectCases(options{InputDir: dir, GinkgoPath: "ginkgo-must-not-run"})
	if err != nil || len(cases) != 0 {
		t.Fatalf("fixture-only catalog = %v, %v", cases, err)
	}
}

func TestFlattenSpecsInheritsLabelsAndSteps(t *testing.T) {
	t.Parallel()

	nodes := []outlineNode{
		{
			Name:   "Describe",
			Text:   "Upgrade Strategies",
			Labels: []string{"upgrade", "slow"},
			Nodes: []outlineNode{
				{
					Name:   "Context",
					Text:   "Rolling Upgrade",
					Labels: []string{"rolling"},
					Nodes: []outlineNode{
						{
							Name: "It",
							Text: "performs rolling upgrade",
							Spec: true,
							Labels: []string{
								"case:upgrade-rolling-happy-path",
								"covers:rolling-upgrade",
								"covers:voter-readiness",
							},
							Nodes: []outlineNode{
								{Name: "By", Text: "starting a rolling upgrade"},
								{Name: "By", Text: "verifying that each voter is ready"},
							},
						},
					},
				},
			},
		},
	}

	cases := flattenSpecs(nodes, "test/e2e/upgrade_strategies_test.go", nil, nil)
	if len(cases) != 1 {
		t.Fatalf("expected 1 case, got %d", len(cases))
	}

	tc := cases[0]
	if tc.ID == "" {
		t.Fatal("expected case id to be populated")
	}
	if got, want := tc.ID, "upgrade-rolling-happy-path"; got != want {
		t.Fatalf("id = %q, want %q", got, want)
	}
	if got, want := tc.GeneratedID, "upgrade-strategies-performs-rolling-upgrade-a830f37d"; got != want {
		t.Fatalf("generated id = %q, want %q", got, want)
	}
	if got, want := tc.CaseLabel, "upgrade-rolling-happy-path"; got != want {
		t.Fatalf("case label = %q, want %q", got, want)
	}
	if got, want := strings.Join(tc.Coverage, ","), "rolling-upgrade,voter-readiness"; got != want {
		t.Fatalf("coverage = %q, want %q", got, want)
	}
	if got, want := strings.Join(tc.Path, " > "),
		"Upgrade Strategies > Rolling Upgrade > performs rolling upgrade"; got != want {
		t.Fatalf("path = %q, want %q", got, want)
	}
	if got, want := strings.Join(tc.Labels, ","),
		"upgrade,slow,rolling,case:upgrade-rolling-happy-path,"+
			"covers:rolling-upgrade,covers:voter-readiness"; got != want {
		t.Fatalf("raw labels = %q, want %q", got, want)
	}
	if got, want := strings.Join(tc.DomainLabels, ","), "upgrade,slow,rolling"; got != want {
		t.Fatalf("domain labels = %q, want %q", got, want)
	}
	if got, want := len(tc.Steps), 2; got != want {
		t.Fatalf("steps len = %d, want %d", got, want)
	}
}

func TestCollectStepsIgnoresUndefinedAndEmptyText(t *testing.T) {
	t.Parallel()

	steps := collectSteps(outlineNode{
		Name: "It",
		Text: "example",
		Nodes: []outlineNode{
			{Name: "By", Text: "first checkpoint"},
			{Name: "By", Text: "undefined"},
			{Name: "By", Text: "  "},
			{
				Name: "Context",
				Text: "nested",
				Nodes: []outlineNode{
					{Name: "By", Text: "second checkpoint"},
				},
			},
		},
	})

	if got, want := strings.Join(steps, ","), "first checkpoint,second checkpoint"; got != want {
		t.Fatalf("steps = %q, want %q", got, want)
	}
}
