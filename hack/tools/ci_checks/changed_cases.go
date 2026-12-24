package main

import (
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

const (
	modulePath  = "github.com/kubebao/openbao-operator/"
	testSources = "test/"
	e2eSources  = testSources + "e2e/"
	// Suite setup applies these files only in lanes with installCSIHostPath.
	csiFixtures = testSources + "manifests/csi-hostpath/"
)

var (
	// routedE2EPaths contain no scenario code. The path rules already select their consumers.
	routedE2EPaths = regexp.MustCompile(
		`^test/e2e/(catalog/|suites\.yaml$|images/(openbao-softhsm|pykmip-server)/)|\.md$`)
	// goTestPaths belong to the Go tests of other packages, which E2E code cannot import.
	goTestPaths = regexp.MustCompile(`_test\.go$|/testdata/`)
	// testPath finds a repository path in a string, up to the first formatting verb.
	testPath = regexp.MustCompile(`test/[^\s"'%]*`)
)

type automaticCase struct {
	id, file, scope string
	csi             bool
}

// selectChangedCases adds the scenarios that use changed E2E files or shared fixtures, and the scopes of
// their lanes. It never removes a selection. Every automatic scenario is added when the consumers are uncertain.
func (p *checkPlan) selectChangedCases(root string, paths []string) error {
	var changed []string
	for _, path := range paths {
		if !strings.HasPrefix(path, testSources) || routedE2EPaths.MatchString(path) ||
			(!strings.HasPrefix(path, e2eSources) && goTestPaths.MatchString(path)) {
			continue
		}
		changed = append(changed, path)
	}
	// A full run already includes every automatic scenario.
	if p.E2E.Full || len(changed) == 0 {
		return nil
	}
	cases, cataloged, err := automaticCases(root)
	if err != nil {
		return err
	}
	fixtures, err := routeRule{files: []string{fixturePaths}}.compile(root)
	if err != nil {
		return err
	}
	specs, uncertain, err := specConsumers(root, changed, fixtures.MatchString)
	if err != nil {
		return err
	}
	all, csi := false, false
	for file := range specs {
		all = all || !cataloged[file]
	}
	for _, path := range uncertain {
		fixture := strings.HasPrefix(path, csiFixtures)
		all, csi = all || !fixture, csi || fixture
	}
	for _, path := range changed {
		specs[path] = specs[path] || cataloged[path]
	}
	for _, scenario := range cases {
		if all || specs[scenario.file] || (csi && scenario.csi) {
			p.E2E.Cases = append(p.E2E.Cases, scenario.id)
			p.E2E.Scopes[scenario.scope] = true
		}
	}
	slices.Sort(p.E2E.Cases)
	if len(p.E2E.Cases) != 0 && !p.Checks["e2e-matrix"] {
		return fmt.Errorf("E2E code uses a changed file, but the path routes select no E2E; add its path to %s (changed: %s)",
			fixturePaths, strings.Join(changed, ", "))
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
			CSI     bool   `yaml:"installCSIHostPath"`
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
				cases = append(cases, automaticCase{scenario.ID, scenario.File, lane.Scope, lane.CSI})
			}
		}
	}
	return cases, files, nil
}

var (
	ginkgoContainer = regexp.MustCompile(`^[FPX]?(Describe|DescribeTable|DescribeTableSubtree|Context|When)$`)
	ginkgoSuite     = regexp.MustCompile(`^(RunSpecs|(Synchronized|Report)?(Before|After)Suite)$`)
)

// declaration is one top-level Go declaration, every identifier it contains and the test paths it names.
type declaration struct {
	file        string
	names, uses map[string]bool
	paths       []string
	suite       bool
}

// e2eCode holds the declarations of test/e2e and of the other test packages it imports.
type e2eCode struct {
	files    map[string][]*declaration
	specs    map[string]bool
	packages map[string]bool // Directories outside test/e2e.
	broken   bool
}

func loadE2ECode(root string) (*e2eCode, error) {
	code := &e2eCode{files: map[string][]*declaration{}, specs: map[string]bool{}, packages: map[string]bool{}}
	var pending []string
	err := fs.WalkDir(os.DirFS(filepath.Join(root, e2eSources)), ".",
		func(path string, _ fs.DirEntry, err error) error {
			if err == nil && filepath.Ext(path) == ".go" {
				pending = append(pending, code.add(root, e2eSources+path)...)
			}
			return err
		})
	if err != nil {
		return nil, fmt.Errorf("read E2E sources: %w", err)
	}
	for len(pending) != 0 {
		dir := pending[0]
		pending = pending[1:]
		if code.packages[dir] || strings.HasPrefix(dir+"/", e2eSources) {
			continue
		}
		code.packages[dir] = true
		entries, err := os.ReadDir(filepath.Join(root, dir))
		if err != nil {
			code.broken = true
		}
		for _, entry := range entries {
			path := dir + "/" + entry.Name()
			if filepath.Ext(path) == ".go" && !goTestPaths.MatchString(path) {
				pending = append(pending, code.add(root, path)...)
			}
		}
	}
	return code, nil
}

// add records one source file and returns the directories of the test packages it imports. Like the
// catalog, it finds specs by their container calls in test files that import Ginkgo, however they are
// registered.
func (c *e2eCode) add(root, file string) []string {
	source, err := parser.ParseFile(token.NewFileSet(), filepath.Join(root, file), nil, parser.SkipObjectResolution)
	if err != nil {
		c.broken = true
		return nil
	}
	var packages []string
	ginkgo := false
	for _, imported := range source.Imports {
		path, err := strconv.Unquote(imported.Path.Value)
		ginkgo = ginkgo || (err == nil && path == "github.com/onsi/ginkgo/v2")
		if dir, ok := strings.CutPrefix(path, modulePath); ok && strings.HasPrefix(dir, testSources) {
			packages = append(packages, dir)
		}
	}
	_, container := ginkgoCalls(source)
	c.specs[file] = ginkgo && container && strings.HasSuffix(file, "_test.go")
	c.files[file] = []*declaration{}
	for _, node := range source.Decls {
		c.files[file] = append(c.files[file], newDeclaration(file, node))
	}
	return packages
}

// readers returns the declarations that name path or one of its parent directories.
func (c *e2eCode) readers(path string) []*declaration {
	var found []*declaration
	for _, declarations := range c.files {
		for _, d := range declarations {
			if slices.ContainsFunc(d.paths, func(named string) bool { return strings.HasPrefix(path, named) }) {
				found = append(found, d)
			}
		}
	}
	return found
}

// specConsumers follows references by name from each changed file to the spec files. Names can match
// unrelated declarations, which only adds consumers. It also returns the changed files whose consumers are
// uncertain: deleted or unreadable sources, suite-wide code, unknown file types and helpers without a
// consumer. Files outside the E2E packages matter only when E2E code names their path or routed reports that
// E2E uses them. The consumers of a routed file that no code names are uncertain.
func specConsumers(root string, changed []string, routed func(string) bool) (map[string]bool, []string, error) {
	code, err := loadE2ECode(root)
	if err != nil {
		return nil, nil, err
	}
	specs := map[string]bool{}
	var uncertain []string
	for _, path := range changed {
		pending, exists := code.files[path]
		pending = slices.Clone(pending)
		if !strings.HasPrefix(path, e2eSources) && !code.packages[filepath.Dir(path)] {
			pending = code.readers(path)
			if exists = len(pending) != 0; !exists && !routed(path) {
				continue
			}
		}
		seen := map[*declaration]bool{}
		found, suite := false, false
		for len(pending) != 0 {
			next := pending[0]
			pending = pending[1:]
			if seen[next] {
				continue
			}
			seen[next] = true
			if code.specs[next.file] {
				specs[next.file], found = true, true
			}
			suite = suite || next.suite
			for _, others := range code.files {
				for _, other := range others {
					if !seen[other] && next.usedBy(other) {
						pending = append(pending, other)
					}
				}
			}
		}
		// Go tests of the fixtures have no consumer. An unused helper is unexpected.
		if code.broken || suite || !exists || (!found && !strings.HasSuffix(path, "_test.go")) {
			uncertain = append(uncertain, path)
		}
	}
	return specs, uncertain, nil
}

func newDeclaration(file string, node ast.Decl) *declaration {
	d := &declaration{file: file, names: map[string]bool{}, uses: map[string]bool{}}
	composed := map[ast.Expr]bool{}
	ast.Inspect(node, func(child ast.Node) bool {
		if name, ok := child.(*ast.Ident); ok {
			d.uses[name.Name] = true
			d.suite = d.suite || ginkgoSuite.MatchString(name.Name)
		}
		// A part of a composed path alone can name a parent directory that other fixtures share.
		if expr, ok := child.(ast.Expr); ok && !composed[expr] {
			d.paths = append(d.paths, testPath.FindAllString(composedText(expr, composed), -1)...)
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

// composedText returns the string that expr builds from literals with + or a Join function, and records the
// expressions it combines. Other values become a formatting verb, where testPath stops.
func composedText(expr ast.Expr, composed map[ast.Expr]bool) string {
	composed[expr] = true
	switch expr := expr.(type) {
	case *ast.BasicLit:
		if text, err := strconv.Unquote(expr.Value); err == nil && expr.Kind == token.STRING {
			return text
		}
	case *ast.ParenExpr:
		return composedText(expr.X, composed)
	case *ast.BinaryExpr:
		if expr.Op == token.ADD {
			return composedText(expr.X, composed) + composedText(expr.Y, composed)
		}
	case *ast.CallExpr:
		if called, ok := expr.Fun.(*ast.SelectorExpr); ok && called.Sel.Name == "Join" {
			parts := make([]string, len(expr.Args))
			for i, arg := range expr.Args {
				parts[i] = composedText(arg, composed)
			}
			return filepath.Join(parts...)
		}
	}
	return "%"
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
