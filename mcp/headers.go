package mcp

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// paramHeader is a tool argument a server asks to see as an HTTP header
// (x-mcp-header), so a gateway can route on it without reading the body.
type paramHeader struct {
	name string   // the header is Mcp-Param-<name>
	path []string // properties chain from the schema root to the value
}

const maxSchemaDepth = 64

// paramHeaders finds the x-mcp-header annotations of an input schema. A
// tool with an invalid one must not be offered at all, so any problem is
// an error.
func paramHeaders(schema map[string]any) ([]paramHeader, error) {
	var out []paramHeader
	seen := map[string]bool{}
	if err := walkSchema(schema, nil, true, 0, &out, seen); err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b paramHeader) int { return strings.Compare(a.name, b.name) })
	return out, nil
}

// walkSchema visits every subschema. static says the node is reachable from
// the root through "properties" keys alone, the only place the annotation
// is allowed.
func walkSchema(node any, path []string, static bool, depth int, out *[]paramHeader, seen map[string]bool) error {
	if depth > maxSchemaDepth {
		return fmt.Errorf("the schema is nested more than %d levels deep", maxSchemaDepth)
	}
	switch n := node.(type) {
	case []any:
		for _, item := range n {
			if err := walkSchema(item, path, false, depth+1, out, seen); err != nil {
				return err
			}
		}
	case map[string]any:
		if v, ok := n["x-mcp-header"]; ok {
			if err := checkParamHeader(n, v, path, static, seen); err != nil {
				return err
			}
			*out = append(*out, paramHeader{name: v.(string), path: slices.Clone(path)})
		}
		for k, v := range n {
			switch k {
			case "x-mcp-header", "default", "examples", "const", "enum":
				// Values, not subschemas.
			case "properties":
				props, ok := v.(map[string]any)
				if !ok {
					continue
				}
				for name, child := range props {
					if err := walkSchema(child, append(path, name), static, depth+1, out, seen); err != nil {
						return err
					}
				}
			default:
				if err := walkSchema(v, path, false, depth+1, out, seen); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func checkParamHeader(node map[string]any, v any, path []string, static bool, seen map[string]bool) error {
	where := "/" + strings.Join(path, "/")
	name, ok := v.(string)
	if !ok || name == "" || !isToken(name) {
		return fmt.Errorf("x-mcp-header at %s is not a valid header name", where)
	}
	if !static || len(path) == 0 {
		return fmt.Errorf("x-mcp-header %q at %s is not reachable through properties alone", name, where)
	}
	if seen[strings.ToLower(name)] {
		return fmt.Errorf("x-mcp-header %q is used twice", name)
	}
	seen[strings.ToLower(name)] = true
	types := []any{node["type"]}
	if list, ok := node["type"].([]any); ok {
		types = list
	}
	for _, t := range types {
		switch t {
		case "string", "integer", "boolean", "null":
		default:
			return fmt.Errorf("x-mcp-header %q at %s is on a %v property; only string, integer and boolean are allowed", name, where, node["type"])
		}
	}
	return nil
}

func isToken(s string) bool {
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.ContainsRune("!#$%&'*+-.^_`|~", c):
		default:
			return false
		}
	}
	return true
}

const maxSafeInteger = 1<<53 - 1

// value finds the argument at h.path. A missing or null value means no
// header. args must be decoded with UseNumber.
func (h paramHeader) value(args map[string]any) (string, bool) {
	var cur any = args
	for _, key := range h.path {
		obj, ok := cur.(map[string]any)
		if !ok {
			return "", false
		}
		if cur, ok = obj[key]; !ok {
			return "", false
		}
	}
	switch v := cur.(type) {
	case string:
		return v, true
	case bool:
		return strconv.FormatBool(v), true
	case json.Number:
		n, err := strconv.ParseInt(v.String(), 10, 64)
		if err != nil || n > maxSafeInteger || n < -maxSafeInteger {
			return "", false
		}
		return strconv.FormatInt(n, 10), true
	}
	return "", false
}
