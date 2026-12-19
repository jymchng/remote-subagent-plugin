package cli

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"testing"
)

// validate checks v against the subset of JSON Schema docs/schemas uses: type, const, enum,
// minimum, properties, required, additionalProperties (false or a schema), items, oneOf, $ref
// into #/$defs. Unknown keywords are an error, so the schema cannot quietly say more than is
// checked.
func validate(root, s map[string]any, v any, path string) error {
	known := map[string]bool{"$schema": true, "$id": true, "title": true, "description": true, "$defs": true,
		"type": true, "const": true, "enum": true, "minimum": true, "properties": true, "required": true,
		"additionalProperties": true, "items": true, "oneOf": true, "$ref": true}
	for k := range s {
		if !known[k] {
			return fmt.Errorf("%s: schema keyword %q not supported by the test validator", path, k)
		}
	}
	if ref, ok := s["$ref"].(string); ok {
		name := strings.TrimPrefix(ref, "#/$defs/")
		def, ok := root["$defs"].(map[string]any)[name].(map[string]any)
		if !ok {
			return fmt.Errorf("%s: bad $ref %s", path, ref)
		}
		return validate(root, def, v, path)
	}
	if alts, ok := s["oneOf"].([]any); ok {
		n, var_errs := 0, []string{}
		for _, a := range alts {
			if err := validate(root, a.(map[string]any), v, path); err == nil {
				n++
			} else {
				var_errs = append(var_errs, err.Error())
			}
		}
		if n != 1 {
			return fmt.Errorf("%s: matches %d of oneOf (%s)", path, n, strings.Join(var_errs, " | "))
		}
		return nil
	}
	if c, ok := s["const"]; ok && fmt.Sprint(c) != fmt.Sprint(v) {
		return fmt.Errorf("%s: %v, want const %v", path, v, c)
	}
	if e, ok := s["enum"].([]any); ok {
		found := false
		for _, x := range e {
			found = found || fmt.Sprint(x) == fmt.Sprint(v)
		}
		if !found {
			return fmt.Errorf("%s: %v not in %v", path, v, e)
		}
	}
	if t, ok := s["type"].(string); ok {
		okType := false
		switch t {
		case "object":
			_, okType = v.(map[string]any)
		case "array":
			_, okType = v.([]any)
		case "string":
			_, okType = v.(string)
		case "boolean":
			_, okType = v.(bool)
		case "integer":
			f, isNum := v.(float64)
			okType = isNum && f == math.Trunc(f)
		case "number":
			_, okType = v.(float64)
		}
		if !okType {
			return fmt.Errorf("%s: %v is not a %s", path, v, t)
		}
	}
	if m, ok := s["minimum"].(float64); ok {
		if f, _ := v.(float64); f < m {
			return fmt.Errorf("%s: %v below minimum %v", path, v, m)
		}
	}
	if obj, ok := v.(map[string]any); ok {
		props, _ := s["properties"].(map[string]any)
		for _, r := range anyStrings(s["required"]) {
			if _, ok := obj[r]; !ok {
				return fmt.Errorf("%s: missing required %q", path, r)
			}
		}
		keys := make([]string, 0, len(obj))
		for k := range obj {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if ps, ok := props[k].(map[string]any); ok {
				if err := validate(root, ps, obj[k], path+"."+k); err != nil {
					return err
				}
				continue
			}
			switch ap := s["additionalProperties"].(type) {
			case bool:
				if !ap {
					return fmt.Errorf("%s: property %q not in the schema", path, k)
				}
			case map[string]any:
				if err := validate(root, ap, obj[k], path+"."+k); err != nil {
					return err
				}
			}
		}
	}
	if arr, ok := v.([]any); ok {
		if is, ok := s["items"].(map[string]any); ok {
			for i, x := range arr {
				if err := validate(root, is, x, fmt.Sprintf("%s[%d]", path, i)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func anyStrings(v any) []string {
	var out []string
	l, _ := v.([]any)
	for _, x := range l {
		out = append(out, x.(string))
	}
	return out
}

func loadSchema(t *testing.T, name string) map[string]any {
	t.Helper()
	b, err := os.ReadFile("../../docs/schemas/" + name)
	if err != nil {
		t.Fatal(err)
	}
	var s map[string]any
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return s
}

// PRD-16 acceptance: `rsap status --json` validates against its JSON schema, running or not.
func TestStatusJSONMatchesSchema(t *testing.T) {
	schema := loadSchema(t, "status.schema.json")
	e := newEnv(t)
	check := func(when string, wantCode int) {
		so, se, code := e.run(nil, "status", "--json")
		if code != wantCode {
			t.Fatalf("%s: status --json exit %d, want %d (%q)", when, code, wantCode, se)
		}
		var v any
		if err := json.Unmarshal([]byte(so), &v); err != nil {
			t.Fatalf("%s: %v: %q", when, err, so)
		}
		if err := validate(schema, schema, v, "status"); err != nil {
			t.Fatalf("%s: %v\n%s", when, err, so)
		}
	}
	check("daemon down", ExitNotRunning)
	e.up()
	check("daemon up", ExitOK)
}

// The validator rejects what the schema forbids, so the test above can fail.
func TestSchemaValidatorRejects(t *testing.T) {
	schema := loadSchema(t, "status.schema.json")
	good := `{"schema_version":1,"running":true,"machine":"m","pid":1,"uptime_seconds":0,"hook_url":"h","sessions":0,"spawned":0}`
	for _, bad := range []string{
		`{"running":false}`, // no schema_version
		`{"schema_version":1,"running":true,"machine":"m","pid":1,"uptime_seconds":0,"hook_url":"h","sessions":0}`,    // spawned missing
		strings.Replace(good, `"spawned":0`, `"spawned":0,"extra":1`, 1),                                              // unknown field
		strings.Replace(good, `"pid":1`, `"pid":1.5`, 1),                                                              // not an integer
		strings.Replace(good, `"spawned":0`, `"spawned":0,"alerts":[{"code":"c","severity":"meh","message":"m"}]`, 1), // bad enum
	} {
		var v any
		json.Unmarshal([]byte(bad), &v)
		if validate(schema, schema, v, "status") == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	var v any
	json.Unmarshal([]byte(good), &v)
	if err := validate(schema, schema, v, "status"); err != nil {
		t.Fatal(err)
	}
}
