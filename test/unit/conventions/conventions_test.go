// Package conventions_test checks rules for the operator code that golangci-lint cannot express.
package conventions_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const root = "../../.."

// rule reports the nodes that break it. An entry in "in" or "except" is a file, or a folder that ends with a slash.
type rule struct {
	name   string
	why    string
	in     []string
	except []string
	tests  bool // check test files instead of production files
	breaks func(source, ast.Node) bool
}

// source is a parsed file. The function that contains the node being checked is in "function".
type source struct {
	path     string
	text     []byte
	file     *ast.File
	function *ast.FuncDecl
}

// str returns the source text of a node.
func (s source) str(node ast.Node) string {
	return string(s.text[node.Pos()-s.file.FileStart : node.End()-s.file.FileStart])
}

var (
	runtimeCode = []string{"internal/", "cmd/"}

	secretData   = regexp.MustCompile(`\.(Data|StringData)(\[[^\]]+\])?$`)
	sensitiveKey = regexp.MustCompile(`(?i)^"((root_)?token|jwt|password|private_?key|unseal(_key)?|credentials?|` +
		`secret_(data|key)|access_key|authorization|((request|response|http)_)?headers?|x-vault-token|` +
		`x-vault-inline-auth-parameter-jwt)"$`)
	requestKey    = regexp.MustCompile(`^"(namespace|name)"$`)
	reasonLiteral = regexp.MustCompile(`^"[A-Z][A-Za-z0-9]+"$`)
	bareDuration  = regexp.MustCompile(`^[0-9]+ \* time\.[A-Z][a-z]+$`)
	matchesText   = regexp.MustCompile(`^strings\.(Contains|EqualFold|HasPrefix|HasSuffix)$`)
	stopsTest     = regexp.MustCompile(`(^t[a-z]*\.(Fatalf?|FailNow|Skipf?|SkipNow)|^require\.\w+|^assert\.FailNow)$`)
	httpHandler   = regexp.MustCompile(`^func\(\w+ http\.ResponseWriter, \w+ \*http\.Request\)`)
)

var rules = []rule{
	{
		name:   "only opslifecycle writes the operation lock",
		why:    "other writers can break the mutual exclusion of operations",
		in:     []string{"internal/"},
		except: []string{"internal/service/opslifecycle/"},
		breaks: assigns(`\.Status\.OperationLock$`),
	},
	{
		name:   "only the tenant reconciler writes the tenant result",
		why:    "a second writer overwrites the provisioning result",
		in:     []string{"internal/"},
		except: []string{"internal/app/provisioner/tenant_reconcile.go"},
		breaks: assigns(`\.Status\.(Provisioned|LastError)$`),
	},
	{
		name:   "only the workload reconciler writes the workload error",
		why:    "a second writer hides the workload error",
		in:     []string{"internal/"},
		except: []string{"internal/app/openbaocluster/workload.go"},
		breaks: assigns(`\.Status\.Workload\.LastError$`),
	},
	{
		name:   "adapters do not write status",
		why:    "return the result and let the application write status",
		in:     []string{"internal/adapter/"},
		breaks: assigns(`\.Status(\.\w+)*$`),
	},
	{
		name:   "controllers watch child resources only in single-tenant mode",
		why:    "the multi-tenant role may not watch namespaced resources",
		in:     []string{"internal/controller/"},
		breaks: watchesChildren,
	},
	{
		name:   "lists are limited to a namespace",
		why:    "a list across all namespaces crosses the tenant boundary",
		in:     []string{"internal/controller/", "internal/app/", "internal/service/"},
		breaks: listsAllNamespaces,
	},
	{
		name: "logs contain no Secret data",
		why:  "logs are not a safe place for credentials",
		in:   runtimeCode,
		breaks: func(s source, node ast.Node) bool {
			return logs(s, node, secretData) || logs(s, node, sensitiveKey)
		},
	},
	{
		name: "controller logs name the cluster",
		why:  "use cluster_namespace and cluster_name",
		in:   []string{"internal/controller/"},
		breaks: func(s source, node ast.Node) bool {
			return logs(s, node, requestKey)
		},
	},
	{
		name: "errors are not classified by their text",
		why:  "use errors.Is, errors.As or a status helper",
		in:   runtimeCode,
		except: []string{
			"internal/platform/admission/canary.go",              // the API server returns only text for a policy denial
			"internal/adapter/security/image_verifier_verify.go", // cosign has no typed error for a missing signature
		},
		breaks: func(s source, node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			return ok && matchesText.MatchString(s.str(call.Fun)) && strings.Contains(s.str(call.Args[0]), ".Error()")
		},
	},
	{
		name: "wrapped errors keep their chain",
		why:  "use %w for the error",
		in:   runtimeCode,
		breaks: func(s source, node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			return ok && s.str(call.Fun) == "fmt.Errorf" && s.str(call.Args[len(call.Args)-1]) == "err" &&
				!strings.Contains(s.str(call.Args[0]), "%w")
		},
	},
	{
		name: "controllers start no goroutines",
		why:  "use the concurrency settings of controller-runtime",
		in:   []string{"internal/controller/"},
		breaks: func(_ source, node ast.Node) bool {
			_, ok := node.(*ast.GoStmt)
			return ok
		},
	},
	{
		name: "requeue delays have a name",
		why:  "use a named constant",
		in:   runtimeCode,
		breaks: func(s source, node ast.Node) bool {
			field, ok := node.(*ast.KeyValueExpr)
			return ok && s.str(field.Key) == "RequeueAfter" && bareDuration.MatchString(s.str(field.Value))
		},
	},
	{
		name:   "condition and event reasons have a name",
		why:    "users match on reasons, so use a named constant",
		in:     runtimeCode,
		breaks: usesReasonLiteral,
	},
	{
		name:   "adapters do not re-export other packages",
		why:    "move the shared type or constant to a port or platform package",
		in:     []string{"internal/adapter/"},
		breaks: reexports,
	},
	{
		name:   "HTTP test handlers do not stop the test",
		why:    "a handler runs in its own goroutine, so report the failure to the test instead",
		in:     []string{"internal/", "cmd/", "test/", "hack/", "api/"},
		tests:  true,
		breaks: stopsTestInHandler,
	},
}

func TestConventions(t *testing.T) {
	files := parse(t, "api", "cmd", "hack", "internal", "test")
	for _, rule := range rules {
		t.Run(rule.name, func(t *testing.T) {
			for _, s := range files {
				if strings.HasSuffix(s.path, "_test.go") != rule.tests || !within(s.path, rule.in) || within(s.path, rule.except) {
					continue
				}
				for _, declaration := range s.file.Decls {
					s.function, _ = declaration.(*ast.FuncDecl)
					ast.Inspect(declaration, func(node ast.Node) bool {
						if node != nil && rule.breaks(s, node) {
							line := 1 + strings.Count(string(s.text[:node.Pos()-s.file.FileStart]), "\n")
							t.Errorf("%s:%d: %s: %s", s.path, line, rule.why, s.str(node))
						}
						return true
					})
				}
			}
		})
	}
}

func parse(t *testing.T, folders ...string) []source {
	t.Helper()
	var files []source
	for _, folder := range folders {
		err := filepath.WalkDir(filepath.Join(root, folder), func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || filepath.Ext(path) != ".go" {
				return err
			}
			text, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, text, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			relative, err := filepath.Rel(root, path)
			files = append(files, source{path: filepath.ToSlash(relative), text: text, file: file})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return files
}

func within(path string, places []string) bool {
	for _, place := range places {
		if path == place || strings.HasSuffix(place, "/") && strings.HasPrefix(path, place) {
			return true
		}
	}
	return false
}

func assigns(target string) func(source, ast.Node) bool {
	pattern := regexp.MustCompile(target)
	return func(s source, node ast.Node) bool {
		assignment, ok := node.(*ast.AssignStmt)
		return ok && slices.ContainsFunc(assignment.Lhs, func(left ast.Expr) bool { return pattern.MatchString(s.str(left)) })
	}
}

// method returns the called method and its arguments.
func method(node ast.Node) (*ast.SelectorExpr, []ast.Expr) {
	if call, ok := node.(*ast.CallExpr); ok {
		if selector, ok := call.Fun.(*ast.SelectorExpr); ok {
			return selector, call.Args
		}
	}
	return nil, nil
}

func watchesChildren(s source, node ast.Node) bool {
	called, args := method(node)
	if called == nil || called.Sel.Name != "Owns" && called.Sel.Name != "Watches" ||
		s.str(args[0]) == "&openbaov1alpha1.OpenBaoRestore{}" {
		return false
	}
	allowed := false
	ast.Inspect(s.function, func(outer ast.Node) bool {
		if check, ok := outer.(*ast.IfStmt); ok && s.str(check.Cond) == "r.SingleTenantMode" &&
			check.Body.Pos() < node.Pos() && node.End() < check.Body.End() {
			allowed = true
		}
		return true
	})
	return !allowed
}

func listsAllNamespaces(s source, node ast.Node) bool {
	called, args := method(node)
	if called == nil || called.Sel.Name != "List" || len(args) < 2 {
		return false
	}
	if _, clientset := args[1].(*ast.CompositeLit); clientset || s.str(args[1]) == "prefix" {
		return false // a clientset takes the namespace earlier, and object storage has none
	}
	for _, option := range args[2:] {
		if namesNamespace(s, option) {
			return false
		}
	}
	return true
}

// namesNamespace also follows an option that the same function assigned to a variable.
func namesNamespace(s source, option ast.Expr) bool {
	text := s.str(option)
	if _, variable := option.(*ast.Ident); variable {
		ast.Inspect(s.function, func(node ast.Node) bool {
			if assignment, ok := node.(*ast.AssignStmt); ok && s.str(assignment.Lhs[0]) == s.str(option) {
				text = s.str(assignment.Rhs[0])
			}
			return true
		})
	}
	return strings.Contains(text, "client.InNamespace(") || strings.Contains(text, "Namespace:")
}

// logs reports a structured log call with an argument that matches the pattern.
func logs(s source, node ast.Node, argument *regexp.Regexp) bool {
	called, args := method(node)
	return called != nil && (called.Sel.Name == "Info" || called.Sel.Name == "Error") &&
		slices.ContainsFunc(args, func(arg ast.Expr) bool { return argument.MatchString(s.str(arg)) })
}

func usesReasonLiteral(s source, node ast.Node) bool {
	switch node := node.(type) {
	case *ast.KeyValueExpr:
		return s.str(node.Key) == "Reason" && reasonLiteral.MatchString(s.str(node.Value))
	case *ast.AssignStmt:
		return strings.HasSuffix(s.str(node.Lhs[0]), ".Reason") && reasonLiteral.MatchString(s.str(node.Rhs[0]))
	case *ast.CallExpr:
		called, args := method(node)
		return called != nil && called.Sel.Name == "Eventf" && len(args) > 4 && reasonLiteral.MatchString(s.str(args[3]))
	}
	return false
}

func reexports(_ source, node ast.Node) bool {
	switch node := node.(type) {
	case *ast.TypeSpec:
		return node.Assign.IsValid()
	case *ast.GenDecl:
		if node.Tok != token.CONST {
			return false
		}
		for _, spec := range node.Specs {
			for _, value := range spec.(*ast.ValueSpec).Values {
				if _, other := value.(*ast.SelectorExpr); other {
					return true
				}
			}
		}
	}
	return false
}

func stopsTestInHandler(s source, node ast.Node) bool {
	handler, ok := node.(*ast.FuncLit)
	if !ok || !httpHandler.MatchString(s.str(handler)) {
		return false
	}
	stops := false
	ast.Inspect(handler, func(inner ast.Node) bool {
		if call, ok := inner.(*ast.CallExpr); ok && stopsTest.MatchString(s.str(call.Fun)) {
			stops = true
		}
		return true
	})
	return stops
}
