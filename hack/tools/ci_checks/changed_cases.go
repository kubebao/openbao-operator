package main

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/onsi/ginkgo/v2/types"
	"gopkg.in/yaml.v3"
)

const e2eSources = "test/e2e/"

// routedE2EPaths contain no scenario code. The path rules already select their consumers.
var routedE2EPaths = regexp.MustCompile(
	`^test/e2e/(catalog/|suites\.yaml$|images/(openbao-softhsm|pykmip-server)/|.*\.md$)`)

type automaticCase struct{ id, file, scope string }

// selectChangedCases adds the scenarios that run changed E2E files, and the scopes of their lanes.
// It never removes a selection. Every automatic scenario is added when the consumers are uncertain.
func (p *checkPlan) selectChangedCases(root string, paths []string) error {
	var changed []string
	for _, path := range paths {
		if strings.HasPrefix(path, e2eSources) && !routedE2EPaths.MatchString(path) {
			changed = append(changed, path)
		}
	}
	// A full run already includes every automatic scenario.
	if p.E2E.Full || len(changed) == 0 {
		return nil
	}
	cases, cataloged, err := automaticCases(root)
	if err != nil {
		return err
	}
	specs, certain, err := specConsumers(root, changed)
	if err != nil {
		return err
	}
	for file := range specs {
		certain = certain && cataloged[file]
	}
	for _, path := range changed {
		specs[path] = specs[path] || cataloged[path]
	}
	for _, scenario := range cases {
		if !certain || specs[scenario.file] {
			p.E2E.Cases = append(p.E2E.Cases, scenario.id)
			p.E2E.Scopes[scenario.scope] = true
		}
	}
	slices.Sort(p.E2E.Cases)
	if len(p.E2E.Cases) != 0 && !p.Checks["e2e-matrix"] {
		return errors.New("changed E2E scenarios need the E2E matrix, but the path routes do not select it")
	}
	return nil
}

// automaticCases returns the scenarios with a lane in the pull request matrix, and every file in the
// catalog. Scenarios that need a manual environment have no such lane.
func automaticCases(root string) ([]automaticCase, map[string]bool, error) {
	var manifest struct {
		Lanes []struct {
			ID      string `yaml:"id"`
			Filter  string `yaml:"labelFilter"`
			Scope   string `yaml:"prScope"`
			Include *bool  `yaml:"includeInPRMatrix"`
		} `yaml:"ciLanes"`
	}
	data, err := os.ReadFile(filepath.Join(root, e2eSources, "suites.yaml"))
	if err != nil {
		return nil, nil, fmt.Errorf("read suite manifest: %w", err)
	}
	if err := yaml.Unmarshal(data, &manifest); err != nil {
		return nil, nil, fmt.Errorf("decode suite manifest: %w", err)
	}
	var catalog []struct {
		ID     string   `json:"id"`
		File   string   `json:"file"`
		Labels []string `json:"labels"`
	}
	if err := readJSON(filepath.Join(root, e2eSources, "catalog/cases.json"), &catalog); err != nil {
		return nil, nil, err
	}
	var cases []automaticCase
	files := map[string]bool{}
	for _, scenario := range catalog {
		files[scenario.File] = true
	}
	for _, lane := range manifest.Lanes {
		if lane.Include != nil && !*lane.Include {
			continue
		}
		selected, err := types.ParseLabelFilter(lane.Filter)
		if err != nil {
			return nil, nil, fmt.Errorf("lane %s labelFilter: %w", lane.ID, err)
		}
		for _, scenario := range catalog {
			if selected(scenario.Labels) {
				cases = append(cases, automaticCase{scenario.ID, scenario.File, lane.Scope})
			}
		}
	}
	return cases, files, nil
}

var (
	ginkgoContainer = regexp.MustCompile(`^[FPX]?(Describe|DescribeTable|DescribeTableSubtree|Context|When)$`)
	ginkgoSuite     = regexp.MustCompile(`^(RunSpecs|(Synchronized|Report)?(Before|After)Suite)$`)
)

// declaration is one top-level Go declaration and every identifier it contains.
type declaration struct {
	file        string
	names, uses map[string]bool
	suite       bool
}

// specConsumers follows references by name from each changed file to the spec files. Like the catalog,
// it finds specs by their container calls in test files that import Ginkgo, however they are registered.
// Names can match unrelated declarations, which only adds consumers. The result is uncertain for
// deleted or unreadable sources, suite-wide code, unknown file types and helpers without a consumer.
func specConsumers(root string, changed []string) (map[string]bool, bool, error) {
	declarations := map[string][]*declaration{}
	specFiles := map[string]bool{}
	certain := true
	err := fs.WalkDir(os.DirFS(filepath.Join(root, e2eSources)), ".",
		func(path string, _ fs.DirEntry, err error) error {
			if err != nil || filepath.Ext(path) != ".go" {
				return err
			}
			file := e2eSources + path
			source, err := parser.ParseFile(token.NewFileSet(), filepath.Join(root, file), nil, parser.SkipObjectResolution)
			if err != nil {
				certain = false
				return nil
			}
			_, container := ginkgoCalls(source)
			specFiles[file] = container && strings.HasSuffix(file, "_test.go") &&
				slices.ContainsFunc(source.Imports, func(imported *ast.ImportSpec) bool {
					path, err := strconv.Unquote(imported.Path.Value)
					return err == nil && path == "github.com/onsi/ginkgo/v2"
				})
			declarations[file] = []*declaration{}
			for _, node := range source.Decls {
				declarations[file] = append(declarations[file], newDeclaration(file, node))
			}
			return nil
		})
	if err != nil {
		return nil, false, fmt.Errorf("read E2E sources: %w", err)
	}
	specs := map[string]bool{}
	for _, path := range changed {
		pending, exists := declarations[path]
		pending = slices.Clone(pending)
		seen := map[*declaration]bool{}
		found := false
		for len(pending) != 0 {
			next := pending[0]
			pending = pending[1:]
			if seen[next] {
				continue
			}
			seen[next] = true
			if specFiles[next.file] {
				specs[next.file], found = true, true
			}
			certain = certain && !next.suite
			for _, others := range declarations {
				for _, other := range others {
					if !seen[other] && next.usedBy(other) {
						pending = append(pending, other)
					}
				}
			}
		}
		// Go tests of the fixtures have no consumer. An unused helper is unexpected.
		if !exists || (!found && !strings.HasSuffix(path, "_test.go")) {
			certain = false
		}
	}
	return specs, certain, nil
}

func newDeclaration(file string, node ast.Decl) *declaration {
	d := &declaration{file: file, names: map[string]bool{}, uses: map[string]bool{}}
	ast.Inspect(node, func(child ast.Node) bool {
		if identifier, ok := child.(*ast.Ident); ok {
			d.uses[identifier.Name] = true
			d.suite = d.suite || ginkgoSuite.MatchString(identifier.Name)
		}
		return true
	})
	switch node := node.(type) {
	case *ast.FuncDecl:
		initializer := node.Name.Name == "init"
		d.names[node.Name.Name] = !initializer // Go code cannot refer to init.
		d.suite = d.suite || initializer || node.Name.Name == "TestMain"
	case *ast.GenDecl:
		for _, spec := range node.Specs {
			switch spec := spec.(type) {
			case *ast.TypeSpec:
				d.names[spec.Name.Name] = true
			case *ast.ValueSpec:
				for _, name := range spec.Names {
					d.names[name.Name] = name.Name != "_"
				}
				// Calls in a variable run before the suite and can register a hook for every spec. Only a container
				// limits its hooks to its own specs.
				calls, container := ginkgoCalls(spec)
				d.suite = d.suite || (node.Tok == token.VAR && calls && !container)
			}
		}
	}
	return d
}

// ginkgoCalls reports whether node calls any function, and whether it calls a Ginkgo container.
func ginkgoCalls(node ast.Node) (calls, container bool) {
	ast.Inspect(node, func(child ast.Node) bool {
		call, ok := child.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch called := call.Fun.(type) {
		case *ast.ArrayType: // A conversion, such as []rune("abc"), calls no function.
			return true
		case *ast.Ident:
			container = container || ginkgoContainer.MatchString(called.Name)
		case *ast.SelectorExpr:
			container = container || ginkgoContainer.MatchString(called.Sel.Name)
		}
		calls = true
		return true
	})
	return calls, container
}

// usedBy reports a reference to d. Other packages can use only exported names outside test files.
func (d *declaration) usedBy(other *declaration) bool {
	local := filepath.Dir(d.file) == filepath.Dir(other.file)
	if !local && strings.HasSuffix(d.file, "_test.go") {
		return false
	}
	for name, named := range d.names {
		if named && other.uses[name] && (local || ast.IsExported(name)) {
			return true
		}
	}
	return false
}
