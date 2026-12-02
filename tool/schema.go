package tool

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

// Schema is the subset of JSON Schema that WAYNE generates and validates.
type Schema struct {
	Type        string             `json:"type"`
	Description string             `json:"description,omitempty"`
	Properties  map[string]*Schema `json:"properties,omitempty"`
	Required    []string           `json:"required,omitempty"`
	// false for structs, a *Schema for maps.
	AdditionalProperties any      `json:"additionalProperties,omitempty"`
	Items                *Schema  `json:"items,omitempty"`
	Enum                 []string `json:"enum,omitempty"`
}

// SchemaFor builds the schema of a Go type. Struct fields use their json
// name; a field is required unless it is a pointer or tagged omitempty.
// Two extra tags feed the model: desc:"..." and enum:"a,b,c".
func SchemaFor(t reflect.Type) (*Schema, error) {
	return schemaFor(t, map[reflect.Type]bool{})
}

func schemaFor(t reflect.Type, path map[reflect.Type]bool) (*Schema, error) {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.String:
		return &Schema{Type: "string"}, nil
	case reflect.Bool:
		return &Schema{Type: "boolean"}, nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return &Schema{Type: "integer"}, nil
	case reflect.Float32, reflect.Float64:
		return &Schema{Type: "number"}, nil
	case reflect.Slice, reflect.Array:
		items, err := schemaFor(t.Elem(), path)
		if err != nil {
			return nil, err
		}
		return &Schema{Type: "array", Items: items}, nil
	case reflect.Map:
		if t.Key().Kind() != reflect.String {
			return nil, fmt.Errorf("map key %s: only string keys can be JSON object keys", t.Key())
		}
		values, err := schemaFor(t.Elem(), path)
		if err != nil {
			return nil, err
		}
		return &Schema{Type: "object", AdditionalProperties: values}, nil
	case reflect.Struct:
		return structSchema(t, path)
	}
	return nil, fmt.Errorf("type %s has no JSON Schema mapping", t)
}

func structSchema(t reflect.Type, path map[reflect.Type]bool) (*Schema, error) {
	if path[t] {
		return nil, fmt.Errorf("type %s is recursive", t)
	}
	path[t] = true
	defer delete(path, t)

	s := &Schema{Type: "object", Properties: map[string]*Schema{}, AdditionalProperties: false}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		if f.Anonymous {
			return nil, fmt.Errorf("%s.%s: embedded structs are not supported", t, f.Name)
		}
		name, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		if name == "" {
			name = f.Name
		}
		fs, err := schemaFor(f.Type, path)
		if err != nil {
			return nil, fmt.Errorf("%s.%s: %w", t, f.Name, err)
		}
		fs.Description = f.Tag.Get("desc")
		if enum := f.Tag.Get("enum"); enum != "" {
			if fs.Type != "string" {
				return nil, fmt.Errorf("%s.%s: enum is only supported on strings", t, f.Name)
			}
			fs.Enum = strings.Split(enum, ",")
		}
		s.Properties[name] = fs
		optional := f.Type.Kind() == reflect.Pointer || slices.Contains(strings.Split(opts, ","), "omitempty")
		if !optional {
			s.Required = append(s.Required, name)
		}
	}
	return s, nil
}

// Validate checks a decoded JSON value against s. Decode with UseNumber so
// that integers and floats can be told apart.
func (s *Schema) Validate(v any) error { return s.validate("input", v) }

func (s *Schema) validate(at string, v any) error {
	switch s.Type {
	case "object":
		obj, ok := v.(map[string]any)
		if !ok {
			return fmt.Errorf("%s: want an object, got %s", at, jsonType(v))
		}
		for _, name := range s.Required {
			if _, ok := obj[name]; !ok {
				return fmt.Errorf("%s: missing required field %q", at, name)
			}
		}
		// Sorted so the first error reported is the same every time.
		keys := make([]string, 0, len(obj))
		for k := range obj {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			// Models often send null for an optional field they mean to skip.
			if obj[k] == nil && !slices.Contains(s.Required, k) {
				continue
			}
			child, err := s.childSchema(k)
			if err != nil {
				return fmt.Errorf("%s: %w", at, err)
			}
			if err := child.validate(at+"."+k, obj[k]); err != nil {
				return err
			}
		}
	case "array":
		arr, ok := v.([]any)
		if !ok {
			return fmt.Errorf("%s: want an array, got %s", at, jsonType(v))
		}
		for i, item := range arr {
			if err := s.Items.validate(fmt.Sprintf("%s[%d]", at, i), item); err != nil {
				return err
			}
		}
	case "string":
		str, ok := v.(string)
		if !ok {
			return fmt.Errorf("%s: want a string, got %s", at, jsonType(v))
		}
		if len(s.Enum) > 0 && !slices.Contains(s.Enum, str) {
			return fmt.Errorf("%s: %q is not one of %s", at, str, strings.Join(s.Enum, ", "))
		}
	case "boolean":
		if _, ok := v.(bool); !ok {
			return fmt.Errorf("%s: want a boolean, got %s", at, jsonType(v))
		}
	case "integer":
		n, ok := v.(json.Number)
		if !ok {
			return fmt.Errorf("%s: want an integer, got %s", at, jsonType(v))
		}
		if _, err := strconv.ParseInt(n.String(), 10, 64); err != nil {
			return fmt.Errorf("%s: want an integer, got %s", at, n)
		}
	case "number":
		if _, ok := v.(json.Number); !ok {
			return fmt.Errorf("%s: want a number, got %s", at, jsonType(v))
		}
	}
	return nil
}

func (s *Schema) childSchema(key string) (*Schema, error) {
	if child, ok := s.Properties[key]; ok {
		return child, nil
	}
	if extra, ok := s.AdditionalProperties.(*Schema); ok {
		return extra, nil
	}
	return nil, fmt.Errorf("unknown field %q", key)
}

func jsonType(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case map[string]any:
		return "an object"
	case []any:
		return "an array"
	case string:
		return "a string"
	case bool:
		return "a boolean"
	case json.Number:
		return "a number"
	}
	return fmt.Sprintf("%T", v)
}
