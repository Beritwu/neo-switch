package translate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"google.golang.org/genai"
)

// ToolInputSchemas extracts the JSON Schemas of the final function declarations
// in config, keyed by tool name. It is used by all strict output paths to
// validate tool arguments against the declarations that were actually offered
// for this request. Declarations without a schema are omitted (permissive).
func ToolInputSchemas(config *genai.GenerateContentConfig) map[string]any {
	if config == nil || len(config.Tools) == 0 {
		return nil
	}
	out := map[string]any{}
	for _, tool := range config.Tools {
		if tool == nil {
			continue
		}
		for _, decl := range tool.FunctionDeclarations {
			if decl == nil || decl.Name == "" {
				continue
			}
			if schema := FunctionDeclarationSchema(decl); schema != nil {
				out[decl.Name] = schema
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// FunctionDeclarationSchema returns the declaration's parameters schema decoded
// with json.Number so numeric constraints keep full precision, or nil when the
// declaration carries no parameters schema.
func FunctionDeclarationSchema(decl *genai.FunctionDeclaration) any {
	if decl == nil {
		return nil
	}
	if decl.ParametersJsonSchema != nil {
		if schema := decodeSchemaValue(decl.ParametersJsonSchema); schema != nil {
			return schema
		}
	}
	if decl.Parameters != nil {
		if schema := decodeSchemaValue(decl.Parameters); schema != nil {
			return schema
		}
	}
	return nil
}

func decodeSchemaValue(v any) any {
	raw, err := json.Marshal(v)
	if err != nil || len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var out any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil || out == nil {
		return nil
	}
	return out
}

// ValidateToolArgsSchema validates tool arguments against a decoded JSON Schema
// (a map or bool). Errors describe the JSON path and expected type without
// echoing argument values, so diagnostics stay free of tool parameters.
func ValidateToolArgsSchema(toolName string, args any, schema any) error {
	if schema == nil {
		return nil
	}
	v := &schemaValidator{root: schema}
	if err := v.validate(args, schema, "", 0); err != nil {
		return fmt.Errorf("tool %q argument %s", toolName, err.Error())
	}
	return nil
}

// ValidateToolBlockInput decodes a tool_use block's JSON input with full numeric
// precision and validates it against schema. An empty or null input is treated
// as an empty object, matching the translation's FunctionCall convention; it
// still fails when the schema declares required properties.
func ValidateToolBlockInput(toolName string, input json.RawMessage, schema any) error {
	if schema == nil {
		return nil
	}
	trimmed := strings.TrimSpace(string(input))
	var value any
	if trimmed == "" || trimmed == "null" {
		value = map[string]any{}
	} else {
		dec := json.NewDecoder(bytes.NewReader(input))
		dec.UseNumber()
		if err := dec.Decode(&value); err != nil {
			return fmt.Errorf("tool %q input is not valid JSON", toolName)
		}
	}
	if _, ok := value.(map[string]any); !ok {
		return fmt.Errorf("tool %q input must be a JSON object", toolName)
	}
	return ValidateToolArgsSchema(toolName, value, schema)
}

type schemaValidator struct {
	root any
}

func (v *schemaValidator) validate(value, schema any, path string, depth int) error {
	if depth > 64 {
		return fmt.Errorf("at %s: schema nesting is too deep", displayPath(path))
	}
	switch s := schema.(type) {
	case nil:
		return nil
	case bool:
		if s {
			return nil
		}
		return fmt.Errorf("at %s: is not allowed by schema", displayPath(path))
	case map[string]any:
		return v.validateMap(value, s, path, depth)
	default:
		// Unknown schema shape: do not reject arguments based on it.
		return nil
	}
}

func (v *schemaValidator) validateMap(value any, schema map[string]any, path string, depth int) error {
	if ref, ok := schema["$ref"].(string); ok && ref != "" {
		target, err := v.resolveRef(ref)
		if err != nil {
			return fmt.Errorf("at %s: %v", displayPath(path), err)
		}
		return v.validate(value, target, path, depth+1)
	}
	if nullable, _ := schema["nullable"].(bool); nullable && value == nil {
		return nil
	}
	if typ, ok := schema["type"]; ok {
		if !matchesAnyType(value, typ) {
			return fmt.Errorf("at %s: expected %s, got %s", displayPath(path), typeDescription(typ), valueType(value))
		}
	}
	if enum, ok := schema["enum"].([]any); ok && len(enum) > 0 {
		matched := false
		for _, candidate := range enum {
			if schemaValuesEqual(value, candidate) {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("at %s: is not one of the allowed enum values", displayPath(path))
		}
	}
	if constant, ok := schema["const"]; ok {
		if !schemaValuesEqual(value, constant) {
			return fmt.Errorf("at %s: does not match the required constant", displayPath(path))
		}
	}
	if all, ok := schema["allOf"].([]any); ok {
		for _, sub := range all {
			if err := v.validate(value, sub, path, depth+1); err != nil {
				return err
			}
		}
	}
	if anyOf, ok := schema["anyOf"].([]any); ok && len(anyOf) > 0 {
		matched := false
		for _, sub := range anyOf {
			if v.validate(value, sub, path, depth+1) == nil {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("at %s: does not match any allowed schema variant", displayPath(path))
		}
	}
	if oneOf, ok := schema["oneOf"].([]any); ok && len(oneOf) > 0 {
		count := 0
		for _, sub := range oneOf {
			if v.validate(value, sub, path, depth+1) == nil {
				count++
			}
		}
		if count != 1 {
			return fmt.Errorf("at %s: must match exactly one allowed schema variant, matched %d", displayPath(path), count)
		}
	}
	if not, ok := schema["not"]; ok {
		if v.validate(value, not, path, depth+1) == nil {
			return fmt.Errorf("at %s: matches a forbidden schema", displayPath(path))
		}
	}
	switch typed := value.(type) {
	case map[string]any:
		if err := v.validateObject(typed, schema, path, depth); err != nil {
			return err
		}
	case []any:
		if err := v.validateArray(typed, schema, path, depth); err != nil {
			return err
		}
	case string:
		if err := validateString(typed, schema, path); err != nil {
			return err
		}
	case json.Number, float64, float32, int, int32, int64, uint, uint32, uint64:
		if err := validateNumber(value, schema, path); err != nil {
			return err
		}
	}
	return nil
}

func (v *schemaValidator) validateObject(value map[string]any, schema map[string]any, path string, depth int) error {
	if min, ok := schemaInt(schema["minProperties"]); ok && len(value) < min {
		return fmt.Errorf("at %s: expected at least %d properties, got %d", displayPath(path), min, len(value))
	}
	if max, ok := schemaInt(schema["maxProperties"]); ok && len(value) > max {
		return fmt.Errorf("at %s: expected at most %d properties, got %d", displayPath(path), max, len(value))
	}
	if required, ok := schemaStringList(schema["required"]); ok {
		for _, key := range required {
			if _, present := value[key]; !present {
				return fmt.Errorf("at %s: required property %q is missing", displayPath(path), key)
			}
		}
	}
	props, _ := schema["properties"].(map[string]any)
	for key, propValue := range value {
		childPath := joinPath(path, key)
		if propSchema, declared := props[key]; declared {
			if err := v.validate(propValue, propSchema, childPath, depth+1); err != nil {
				return err
			}
			continue
		}
		switch additional := schema["additionalProperties"].(type) {
		case bool:
			if !additional {
				return fmt.Errorf("at %s: additional property %q is not allowed", displayPath(childPath), key)
			}
		case map[string]any:
			if err := v.validate(propValue, additional, childPath, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

func (v *schemaValidator) validateArray(value []any, schema map[string]any, path string, depth int) error {
	if min, ok := schemaInt(schema["minItems"]); ok && len(value) < min {
		return fmt.Errorf("at %s: expected at least %d items, got %d", displayPath(path), min, len(value))
	}
	if max, ok := schemaInt(schema["maxItems"]); ok && len(value) > max {
		return fmt.Errorf("at %s: expected at most %d items, got %d", displayPath(path), max, len(value))
	}
	if items, ok := schema["items"]; ok && items != nil {
		for i, item := range value {
			if err := v.validate(item, items, fmt.Sprintf("%s/%d", path, i), depth+1); err != nil {
				return err
			}
		}
	}
	if unique, _ := schema["uniqueItems"].(bool); unique {
		for i := 0; i < len(value); i++ {
			for j := i + 1; j < len(value); j++ {
				if schemaValuesEqual(value[i], value[j]) {
					return fmt.Errorf("at %s/%d: duplicate array item is not allowed", path, j)
				}
			}
		}
	}
	return nil
}

func validateString(value string, schema map[string]any, path string) error {
	length := utf8.RuneCountInString(value)
	if min, ok := schemaInt(schema["minLength"]); ok && length < min {
		return fmt.Errorf("at %s: string is shorter than %d characters", displayPath(path), min)
	}
	if max, ok := schemaInt(schema["maxLength"]); ok && length > max {
		return fmt.Errorf("at %s: string is longer than %d characters", displayPath(path), max)
	}
	if pattern, ok := schema["pattern"].(string); ok && pattern != "" {
		re, err := regexp.Compile(pattern)
		if err != nil {
			return fmt.Errorf("at %s: schema pattern is invalid", displayPath(path))
		}
		if !re.MatchString(value) {
			return fmt.Errorf("at %s: string does not match the required pattern", displayPath(path))
		}
	}
	return nil
}

func validateNumber(value any, schema map[string]any, path string) error {
	rat, ok := numberRat(value)
	if !ok {
		return nil
	}
	bound := func(key string) (*big.Rat, bool) {
		raw, present := schema[key]
		if !present {
			return nil, false
		}
		r, ok := numberRat(raw)
		return r, ok
	}
	if min, ok := bound("minimum"); ok && rat.Cmp(min) < 0 {
		return fmt.Errorf("at %s: number is below the minimum", displayPath(path))
	}
	if max, ok := bound("maximum"); ok && rat.Cmp(max) > 0 {
		return fmt.Errorf("at %s: number is above the maximum", displayPath(path))
	}
	if min, ok := bound("exclusiveMinimum"); ok && rat.Cmp(min) <= 0 {
		return fmt.Errorf("at %s: number is not greater than the exclusive minimum", displayPath(path))
	}
	if max, ok := bound("exclusiveMaximum"); ok && rat.Cmp(max) >= 0 {
		return fmt.Errorf("at %s: number is not less than the exclusive maximum", displayPath(path))
	}
	return nil
}

func (v *schemaValidator) resolveRef(ref string) (any, error) {
	if !strings.HasPrefix(ref, "#") {
		return nil, fmt.Errorf("schema uses an external $ref that cannot be validated locally")
	}
	pointer := strings.TrimPrefix(ref, "#")
	if pointer == "" {
		return v.root, nil
	}
	if !strings.HasPrefix(pointer, "/") {
		return nil, fmt.Errorf("schema uses an unsupported $ref")
	}
	current := v.root
	for _, segment := range strings.Split(strings.TrimPrefix(pointer, "/"), "/") {
		segment = strings.ReplaceAll(strings.ReplaceAll(segment, "~1", "/"), "~0", "~")
		switch node := current.(type) {
		case map[string]any:
			next, ok := node[segment]
			if !ok {
				return nil, fmt.Errorf("schema $ref target was not found")
			}
			current = next
		case []any:
			idx, err := strconv.Atoi(segment)
			if err != nil || idx < 0 || idx >= len(node) {
				return nil, fmt.Errorf("schema $ref target was not found")
			}
			current = node[idx]
		default:
			return nil, fmt.Errorf("schema $ref target was not found")
		}
	}
	return current, nil
}

func matchesAnyType(value any, typ any) bool {
	switch t := typ.(type) {
	case string:
		return matchesType(value, t)
	case []any:
		for _, item := range t {
			if s, ok := item.(string); ok && matchesType(value, s) {
				return true
			}
		}
		return false
	case []string:
		for _, s := range t {
			if matchesType(value, s) {
				return true
			}
		}
		return false
	default:
		return true
	}
}

func matchesType(value any, typ string) bool {
	switch strings.ToLower(strings.TrimSpace(typ)) {
	case "object":
		_, ok := value.(map[string]any)
		return ok
	case "array":
		_, ok := value.([]any)
		return ok
	case "string":
		_, ok := value.(string)
		return ok
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "null":
		return value == nil
	case "number":
		_, ok := numberRat(value)
		return ok
	case "integer":
		return isIntegerValue(value)
	default:
		return true
	}
}

func valueType(value any) string {
	switch typed := value.(type) {
	case nil:
		return "null"
	case map[string]any:
		return "object"
	case []any:
		return "array"
	case string:
		return "string"
	case bool:
		return "boolean"
	case json.Number, float64, float32, int, int32, int64, uint, uint32, uint64:
		if isIntegerValue(typed) {
			return "integer"
		}
		return "number"
	default:
		return "value"
	}
}

func typeDescription(typ any) string {
	switch t := typ.(type) {
	case string:
		return strings.ToLower(t)
	case []any:
		parts := make([]string, 0, len(t))
		for _, item := range t {
			if s, ok := item.(string); ok {
				parts = append(parts, strings.ToLower(s))
			}
		}
		return strings.Join(parts, " or ")
	default:
		return "declared type"
	}
}

func isIntegerValue(value any) bool {
	rat, ok := numberRat(value)
	return ok && rat.IsInt()
}

func numberRat(value any) (*big.Rat, bool) {
	switch n := value.(type) {
	case json.Number:
		s := strings.TrimSpace(string(n))
		if s == "" {
			return nil, false
		}
		if r, ok := new(big.Rat).SetString(s); ok {
			return r, true
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return new(big.Rat).SetFloat64(f), true
		}
		return nil, false
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return nil, false
		}
		return new(big.Rat).SetFloat64(n), true
	case float32:
		f := float64(n)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, false
		}
		return new(big.Rat).SetFloat64(f), true
	case int:
		return new(big.Rat).SetInt64(int64(n)), true
	case int32:
		return new(big.Rat).SetInt64(int64(n)), true
	case int64:
		return new(big.Rat).SetInt64(n), true
	case uint:
		return new(big.Rat).SetUint64(uint64(n)), true
	case uint32:
		return new(big.Rat).SetUint64(uint64(n)), true
	case uint64:
		return new(big.Rat).SetUint64(n), true
	default:
		return nil, false
	}
}

func schemaValuesEqual(a, b any) bool {
	if ar, ok := numberRat(a); ok {
		if br, ok := numberRat(b); ok {
			return ar.Cmp(br) == 0
		}
		return false
	}
	ab, errA := json.Marshal(a)
	bb, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		return false
	}
	return bytes.Equal(ab, bb)
}

func schemaInt(v any) (int, bool) {
	rat, ok := numberRat(v)
	if !ok || !rat.IsInt() {
		return 0, false
	}
	n := rat.Num()
	if !n.IsInt64() {
		return 0, false
	}
	return int(n.Int64()), true
}

func schemaStringList(v any) ([]string, bool) {
	switch list := v.(type) {
	case []any:
		out := make([]string, 0, len(list))
		for _, item := range list {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out, true
	case []string:
		return list, true
	default:
		return nil, false
	}
}

func joinPath(path, key string) string {
	escaped := strings.ReplaceAll(strings.ReplaceAll(key, "~", "~0"), "/", "~1")
	if path == "" {
		return "/" + escaped
	}
	return path + "/" + escaped
}

func displayPath(path string) string {
	if path == "" {
		return "/"
	}
	return path
}
