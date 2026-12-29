package operations

import (
	"bytes"
	"encoding/json"
	"io"
	"slices"
	"unicode/utf8"
)

const (
	// maxPlanJSONBytes bounds a serialized plan.
	maxPlanJSONBytes = 16 * 1024
	// maxPlanJSONDepth bounds the nesting of a serialized plan.
	maxPlanJSONDepth = 32
)

// UnmarshalJSON rejects missing or null intent, unknown fields, and duplicate
// keys. A missing enabled field must never become a resume or disable request.
// Invalid input leaves the destination unchanged and returns no source text.
// A decoded plan that fails validation returns the validation field path.
func (p *Plan) UnmarshalJSON(raw []byte) error {
	type plainPlan Plan
	var input struct {
		plainPlan
		Enabled *bool `json:"enabled"`
	}
	if p == nil || !decodePlan(raw, &input, "contract", "target", "generation", "control", "enabled", "maintenanceState") ||
		input.Enabled == nil {
		return ErrInvalidPlan
	}
	value := Plan(input.plainPlan)
	value.Enabled = *input.Enabled
	if err := value.Validate(); err != nil {
		return err
	}
	*p = value
	return nil
}

// UnmarshalJSON requires the restart marker and the exact saved target.
func (p *RestartPlan) UnmarshalJSON(raw []byte) error {
	type plain RestartPlan
	var input plain
	if p == nil || !decodePlan(raw, &input, "contract", "target", "generation", "runtimeState", "restartAt") {
		return ErrInvalidPlan
	}
	if err := RestartPlan(input).Validate(); err != nil {
		return err
	}
	*p = RestartPlan(input)
	return nil
}

// encoding/json accepts case-insensitive keys and silently replaces duplicate
// keys. Verify the exact field names before decoding the operation.
func decodePlan(raw []byte, target any, root ...string) bool {
	if len(raw) > maxPlanJSONBytes || !utf8.Valid(raw) {
		return false
	}
	tokens := json.NewDecoder(bytes.NewReader(raw))
	tokens.UseNumber()
	if consumePlanJSON(tokens, 0, "", root) != nil {
		return false
	}
	if _, err := tokens.Token(); err != io.EOF {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(target) == nil
}

var planJSONFields = map[string][]string{
	"target":                 {"identity", "apiVersion", "resourceVersion", "collectedAt", "field"},
	"target.identity":        {"origin", "group", "kind", "namespace", "name", "uid"},
	"generation":             {"state", "value"},
	"target.resourceVersion": {"state", "value"},
	"target.collectedAt":     {"state", "value"},
}

func consumePlanJSON(decoder *json.Decoder, depth int, path string, allowed []string) error {
	if depth > maxPlanJSONDepth {
		return ErrInvalidPlan
	}
	token, err := decoder.Token()
	if err != nil {
		return ErrInvalidPlan
	}
	delimiter, compound := token.(json.Delim)
	if !compound {
		return nil
	}
	if delimiter != '{' {
		return ErrInvalidPlan
	}
	keys := map[string]bool{}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return ErrInvalidPlan
		}
		name, valid := key.(string)
		if !valid || keys[name] || !slices.Contains(allowed, name) {
			return ErrInvalidPlan
		}
		keys[name] = true
		child := name
		if path != "" {
			child = path + "." + name
		}
		if consumePlanJSON(decoder, depth+1, child, planJSONFields[child]) != nil {
			return ErrInvalidPlan
		}
	}
	closing, err := decoder.Token()
	if err != nil || closing != json.Delim('}') {
		return ErrInvalidPlan
	}
	return nil
}
