/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"testing"

	"github.com/kubebao/openbao-operator/internal/platform/constants"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func TestUnavailableHelperImageDefaultFields(t *testing.T) {
	t.Run("returns all helper image fields when operator version is missing", func(t *testing.T) {
		t.Setenv(constants.EnvOperatorVersion, "")

		fields := unavailableHelperImageDefaultFields()
		if len(fields) != 2 {
			t.Fatalf("unavailableHelperImageDefaultFields() len = %d, want 2 (%v)", len(fields), fields)
		}
	})

	t.Run("returns no fields when operator version is present", func(t *testing.T) {
		t.Setenv(constants.EnvOperatorVersion, "0.1.0")

		fields := unavailableHelperImageDefaultFields()
		if len(fields) != 0 {
			t.Fatalf("unavailableHelperImageDefaultFields() = %v, want empty", fields)
		}
	})
}

func TestNewManagerOptions_DisablesPDBCacheInMultiTenantMode(t *testing.T) {
	opts := newManagerOptions(runtime.NewScheme(), buildMetricsServerOptions(runConfig{}), "0", false, "")
	if opts.Client.Cache == nil {
		t.Fatal("expected client cache options")
	}

	for _, obj := range opts.Client.Cache.DisableFor {
		if _, ok := obj.(*policyv1.PodDisruptionBudget); ok {
			return
		}
	}

	t.Fatalf("expected PodDisruptionBudget reads to bypass the shared cache, got %T", opts.Client.Cache.DisableFor)
}
