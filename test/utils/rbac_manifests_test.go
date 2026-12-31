package utils

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

func TestRBACManifestsGrantNoBroadAccess(t *testing.T) {
	paths, err := filepath.Glob("../../config/rbac/*.yaml")
	if err != nil || len(paths) == 0 {
		t.Fatalf("find RBAC manifests: %v, %v", paths, err)
	}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, document := range bytes.Split(data, []byte("\n---")) {
			// Reads both roles and bindings.
			var object struct {
				Rules   []rbacv1.PolicyRule `json:"rules"`
				RoleRef rbacv1.RoleRef      `json:"roleRef"`
			}
			if err := yaml.Unmarshal(document, &object); err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			if object.RoleRef.Name == "cluster-admin" {
				t.Errorf("%s binds cluster-admin", path)
			}
			if filepath.Base(path) == "openbaocluster_admin_role.yaml" {
				continue // gives users all verbs on OpenBaoCluster only
			}
			for _, rule := range object.Rules {
				if slices.Contains(slices.Concat(rule.Verbs, rule.APIGroups, rule.Resources, rule.NonResourceURLs), "*") {
					t.Errorf("%s contains a wildcard: %+v", path, rule)
				}
			}
		}
	}
}
