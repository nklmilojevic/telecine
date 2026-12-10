package openapicheck

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
)

// Spec holds a parsed OpenAPI 3.x specification document.
type Spec struct {
	OpenAPI    string                `json:"openapi"`
	Paths      map[string]PathItem   `json:"paths"`
	Components Components            `json:"components"`
	compiled   []compiledPathPattern `json:"-"`
}

// Components holds reusable OpenAPI schema and response definitions.
type Components struct {
	Schemas   map[string]*Schema   `json:"schemas"`
	Responses map[string]*Response `json:"responses"`
}

// PathItem maps HTTP methods (lowercase) to operations.
type PathItem map[string]*Operation

// Operation represents an OpenAPI path operation.
type Operation struct {
	Responses map[string]*ResponseSpec `json:"responses"`
}

// Response represents a reusable OpenAPI response definition under components.responses.
type Response = ResponseSpec

// ResponseSpec describes a single HTTP status response in an OpenAPI operation.
type ResponseSpec struct {
	Ref         string                `json:"$ref"`
	Description string                `json:"description"`
	Content     map[string]*MediaType `json:"content"`
}

// MediaType describes the schema for a response content-type.
type MediaType struct {
	Schema *Schema `json:"schema"`
}

// Schema represents a subset of OpenAPI 3.x JSON Schema.
type Schema struct {
	Ref                  string                `json:"$ref"`
	Type                 string                `json:"type"`
	Format               string                `json:"format"`
	Nullable             bool                  `json:"nullable"`
	Enum                 []any                 `json:"enum"`
	Required             []string              `json:"required"`
	Properties           map[string]*Schema    `json:"properties"`
	Items                *Schema               `json:"items"`
	AdditionalProperties *AdditionalProperties `json:"additionalProperties"`
	AllOf                []*Schema             `json:"allOf"`
	OneOf                []*Schema             `json:"oneOf"`
	AnyOf                []*Schema             `json:"anyOf"`
}

// AdditionalProperties represents an OpenAPI `additionalProperties` value, which may be a boolean or a Schema.
type AdditionalProperties struct {
	Allowed bool
	Schema  *Schema
}

// UnmarshalJSON parses either a JSON boolean or a Schema object into AdditionalProperties.
func (a *AdditionalProperties) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if bytes.Equal(trimmed, []byte("true")) {
		a.Allowed = true
		return nil
	}
	if bytes.Equal(trimmed, []byte("false")) {
		a.Allowed = false
		return nil
	}
	var s Schema
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return err
	}
	a.Allowed = true
	a.Schema = &s
	return nil
}

// HTTPResponse is the response input validated against the OpenAPI specification.
type HTTPResponse struct {
	Method      string `json:"method"`
	Path        string `json:"path"`
	StatusCode  int    `json:"status"`
	ContentType string `json:"contentType"`
	Body        []byte `json:"body"`
}

type compiledPathPattern struct {
	template string
	segments []string
	literals int
}

// LoadFile reads and parses an OpenAPI 3.x JSON file from disk.
func LoadFile(path string) (*Spec, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("openapi spec path must not be empty")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read openapi spec %q: %w", path, err)
	}
	spec, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("parse openapi spec %q: %w", path, err)
	}
	return spec, nil
}

// Parse parses and validates an OpenAPI 3.x JSON specification from raw bytes.
func Parse(data []byte) (*Spec, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("openapi spec is empty")
	}
	var spec Spec
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&spec); err != nil {
		return nil, fmt.Errorf("invalid openapi JSON: %w", err)
	}
	if !strings.HasPrefix(spec.OpenAPI, "3.") {
		return nil, fmt.Errorf("unsupported or missing openapi version %q (expected 3.x)", spec.OpenAPI)
	}
	if len(spec.Paths) == 0 {
		return nil, fmt.Errorf("openapi spec contains no paths")
	}

	spec.compiled = compilePaths(spec.Paths)
	return &spec, nil
}

// PathCount returns the number of path templates defined in the specification.
func (s *Spec) PathCount() int {
	return len(s.Paths)
}

// SchemaCount returns the number of component schemas defined in the specification.
func (s *Spec) SchemaCount() int {
	return len(s.Components.Schemas)
}

func compilePaths(paths map[string]PathItem) []compiledPathPattern {
	out := make([]compiledPathPattern, 0, len(paths))
	for tmpl := range paths {
		segs := splitPathSegments(tmpl)
		literals := 0
		for _, seg := range segs {
			if !isParamSegment(seg) {
				literals++
			}
		}
		out = append(out, compiledPathPattern{
			template: tmpl,
			segments: segs,
			literals: literals,
		})
	}
	// Prefer exact literal matches (more literal segments, then deterministic alphabetical order).
	sort.Slice(out, func(i, j int) bool {
		if out[i].literals != out[j].literals {
			return out[i].literals > out[j].literals
		}
		return out[i].template < out[j].template
	})
	return out
}

func splitPathSegments(p string) []string {
	if idx := strings.IndexByte(p, '?'); idx >= 0 {
		p = p[:idx]
	}
	p = strings.TrimSpace(p)
	if p == "" || p == "/" {
		return nil
	}
	p = strings.Trim(p, "/")
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

func isParamSegment(seg string) bool {
	return strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") && len(seg) >= 3
}

// ValidateResponse verifies that resp conforms to the path, method, status code,
// content-type, and JSON response schema in the OpenAPI specification.
func (s *Spec) ValidateResponse(resp HTTPResponse) error {
	if s == nil {
		return fmt.Errorf("openapi spec is nil")
	}
	method := strings.ToLower(strings.TrimSpace(resp.Method))
	if method == "" {
		return fmt.Errorf("HTTP method must not be empty")
	}
	if strings.TrimSpace(resp.Path) == "" {
		return fmt.Errorf("HTTP path must not be empty")
	}

	tmpl, pathItem, ok := s.matchPath(resp.Path)
	if !ok {
		return fmt.Errorf("unknown path %q not found in OpenAPI spec", resp.Path)
	}

	op, ok := pathItem[method]
	if !ok || op == nil {
		return fmt.Errorf("method %s is not defined for path %s (matched %s)", strings.ToUpper(method), resp.Path, tmpl)
	}

	codeKey := strconv.Itoa(resp.StatusCode)
	respSpec, ok := op.Responses[codeKey]
	if !ok {
		respSpec, ok = op.Responses["default"]
	}
	if !ok || respSpec == nil {
		return fmt.Errorf("status code %d is not documented for %s %s", resp.StatusCode, strings.ToUpper(method), tmpl)
	}

	resolvedResp, err := s.resolveResponseRef(respSpec)
	if err != nil {
		return fmt.Errorf("%s %s (%d): %w", strings.ToUpper(method), tmpl, resp.StatusCode, err)
	}

	if len(resolvedResp.Content) == 0 {
		return nil
	}

	ct := normalizeMediaType(resp.ContentType)
	if ct == "" {
		return fmt.Errorf("missing Content-Type header for %s %s (%d)", strings.ToUpper(method), tmpl, resp.StatusCode)
	}

	media, matchedType, ok := matchMediaType(resolvedResp.Content, ct)
	if !ok {
		return fmt.Errorf("unexpected Content-Type %q for %s %s (%d)", ct, strings.ToUpper(method), tmpl, resp.StatusCode)
	}
	if media == nil || media.Schema == nil {
		return nil
	}

	if !isJSONMediaType(matchedType) && !isJSONMediaType(ct) {
		return nil
	}

	val, err := decodeStrictJSON(resp.Body)
	if err != nil {
		return fmt.Errorf("%s %s (%d): invalid JSON body: %w", strings.ToUpper(method), tmpl, resp.StatusCode, err)
	}

	if err := s.validateValue(media.Schema, val, "$", make(map[string]bool)); err != nil {
		return fmt.Errorf("%s %s (%d) schema mismatch: %w", strings.ToUpper(method), tmpl, resp.StatusCode, err)
	}
	return nil
}

func (s *Spec) matchPath(reqPath string) (string, PathItem, bool) {
	cleaned := reqPath
	if idx := strings.IndexByte(cleaned, '?'); idx >= 0 {
		cleaned = cleaned[:idx]
	}
	if cleaned != "/" {
		cleaned = strings.TrimRight(cleaned, "/")
	}
	if item, ok := s.Paths[cleaned]; ok {
		return cleaned, item, true
	}

	reqSegs := splitPathSegments(cleaned)
	for _, pat := range s.compiled {
		if len(pat.segments) != len(reqSegs) {
			continue
		}
		matched := true
		for i, seg := range pat.segments {
			if isParamSegment(seg) {
				if reqSegs[i] == "" {
					matched = false
					break
				}
				continue
			}
			if seg != reqSegs[i] {
				matched = false
				break
			}
		}
		if matched {
			return pat.template, s.Paths[pat.template], true
		}
	}
	return "", nil, false
}

func (s *Spec) resolveResponseRef(r *ResponseSpec) (*ResponseSpec, error) {
	seen := make(map[string]bool)
	cur := r
	for cur != nil && cur.Ref != "" {
		if seen[cur.Ref] {
			return nil, fmt.Errorf("cyclic response $ref %q", cur.Ref)
		}
		seen[cur.Ref] = true
		const prefix = "#/components/responses/"
		if !strings.HasPrefix(cur.Ref, prefix) {
			return nil, fmt.Errorf("unsupported response $ref %q", cur.Ref)
		}
		name := strings.TrimPrefix(cur.Ref, prefix)
		target, ok := s.Components.Responses[name]
		if !ok || target == nil {
			return nil, fmt.Errorf("unresolved response $ref %q", cur.Ref)
		}
		cur = target
	}
	return cur, nil
}

func (s *Spec) resolveSchema(sc *Schema, activeRefs map[string]bool) (*Schema, bool, error) {
	if sc == nil {
		return nil, false, nil
	}
	nullable := sc.Nullable
	cur := sc
	localSeen := make(map[string]bool)
	for hop := 0; cur.Ref != ""; hop++ {
		if localSeen[cur.Ref] {
			return nil, false, fmt.Errorf("cyclic schema $ref %q", cur.Ref)
		}
		if hop > 0 && activeRefs[cur.Ref] {
			// Guard against recursive schema definition reached via a subsequent hop
			// on the same validation frame.
			return &Schema{}, nullable, nil
		}
		localSeen[cur.Ref] = true
		const prefix = "#/components/schemas/"
		if !strings.HasPrefix(cur.Ref, prefix) {
			return nil, false, fmt.Errorf("unsupported schema $ref %q", cur.Ref)
		}
		name := strings.TrimPrefix(cur.Ref, prefix)
		target, ok := s.Components.Schemas[name]
		if !ok || target == nil {
			return nil, false, fmt.Errorf("unresolved schema $ref %q", cur.Ref)
		}
		if target.Nullable {
			nullable = true
		}
		cur = target
	}
	return cur, nullable, nil
}

func normalizeMediaType(ct string) string {
	if idx := strings.IndexByte(ct, ';'); idx >= 0 {
		ct = ct[:idx]
	}
	return strings.ToLower(strings.TrimSpace(ct))
}

func matchMediaType(content map[string]*MediaType, ct string) (*MediaType, string, bool) {
	if m, ok := content[ct]; ok {
		return m, ct, true
	}
	for k, m := range content {
		if normalizeMediaType(k) == ct {
			return m, normalizeMediaType(k), true
		}
	}
	if strings.HasSuffix(ct, "+json") {
		if m, ok := content["application/json"]; ok {
			return m, "application/json", true
		}
	}
	if m, ok := content["*/*"]; ok {
		return m, "*/*", true
	}
	return nil, "", false
}

func isJSONMediaType(ct string) bool {
	return ct == "application/json" || ct == "text/json" || strings.HasSuffix(ct, "+json") || ct == "*/*"
}

func decodeStrictJSON(body []byte) (any, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, fmt.Errorf("empty body")
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return nil, err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, fmt.Errorf("unexpected trailing tokens after JSON value")
	}
	return val, nil
}

func (s *Spec) validateValue(sc *Schema, val any, path string, activeRefs map[string]bool) error {
	if sc == nil {
		return nil
	}
	refKey := sc.Ref
	if refKey != "" {
		if activeRefs[refKey] {
			return nil
		}
		activeRefs[refKey] = true
		defer delete(activeRefs, refKey)
	}

	resolved, nullable, err := s.resolveSchema(sc, activeRefs)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}

	if val == nil {
		if nullable || resolved.Type == "null" || s.anySubschemaAllowsNull(resolved, activeRefs) {
			return nil
		}
		expected := resolved.Type
		if expected == "" {
			expected = "non-null value"
		}
		return fmt.Errorf("%s: expected %s, got null", path, expected)
	}

	if len(resolved.AllOf) > 0 {
		for _, sub := range resolved.AllOf {
			if err := s.validateValue(sub, val, path, activeRefs); err != nil {
				return err
			}
		}
	}
	if len(resolved.OneOf) > 0 {
		matches := 0
		var firstErr error
		for _, sub := range resolved.OneOf {
			if err := s.validateValue(sub, val, path, activeRefs); err == nil {
				matches++
			} else if firstErr == nil {
				firstErr = err
			}
		}
		if matches != 1 {
			return fmt.Errorf("%s: expected exactly 1 oneOf match, got %d (first error: %v)", path, matches, firstErr)
		}
	}
	if len(resolved.AnyOf) > 0 {
		matched := false
		var firstErr error
		for _, sub := range resolved.AnyOf {
			if err := s.validateValue(sub, val, path, activeRefs); err == nil {
				matched = true
				break
			} else if firstErr == nil {
				firstErr = err
			}
		}
		if !matched {
			return fmt.Errorf("%s: matched none of anyOf schemas (first error: %v)", path, firstErr)
		}
	}

	if len(resolved.Enum) > 0 {
		if !matchesEnum(val, resolved.Enum) {
			return fmt.Errorf("%s: value %v is not in enum %v", path, formatJSONVal(val), resolved.Enum)
		}
	}

	switch resolved.Type {
	case "":
		// Untyped schema (e.g. ProblemDetails.additionalProperties: {} or combinator-only schema).
		return nil
	case "string":
		if _, ok := val.(string); !ok {
			return fmt.Errorf("%s: expected string, got %s", path, jsonTypeName(val))
		}
		return nil
	case "boolean":
		if _, ok := val.(bool); !ok {
			return fmt.Errorf("%s: expected boolean, got %s", path, jsonTypeName(val))
		}
		return nil
	case "integer":
		num, ok := val.(json.Number)
		if !ok {
			return fmt.Errorf("%s: expected integer, got %s", path, jsonTypeName(val))
		}
		if !isJSONInteger(num) {
			return fmt.Errorf("%s: expected integer, got non-integer number %s", path, num.String())
		}
		return nil
	case "number":
		num, ok := val.(json.Number)
		if !ok {
			return fmt.Errorf("%s: expected number, got %s", path, jsonTypeName(val))
		}
		if _, err := num.Float64(); err != nil {
			return fmt.Errorf("%s: invalid number %q: %w", path, num.String(), err)
		}
		return nil
	case "array":
		arr, ok := val.([]any)
		if !ok {
			return fmt.Errorf("%s: expected array, got %s", path, jsonTypeName(val))
		}
		if resolved.Items != nil {
			for idx, elem := range arr {
				elemPath := fmt.Sprintf("%s[%d]", path, idx)
				if err := s.validateValue(resolved.Items, elem, elemPath, make(map[string]bool)); err != nil {
					return err
				}
			}
		}
		return nil
	case "object":
		obj, ok := val.(map[string]any)
		if !ok {
			return fmt.Errorf("%s: expected object, got %s", path, jsonTypeName(val))
		}
		return s.validateObject(resolved, obj, path)
	default:
		return fmt.Errorf("%s: unsupported schema type %q", path, resolved.Type)
	}
}

func (s *Spec) validateObject(sc *Schema, obj map[string]any, path string) error {
	for _, req := range sc.Required {
		if _, exists := obj[req]; !exists {
			return fmt.Errorf("%s: missing required property %q", path, req)
		}
	}

	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		v := obj[k]
		propPath := path + "." + k
		if propSchema, ok := sc.Properties[k]; ok {
			if err := s.validateValue(propSchema, v, propPath, make(map[string]bool)); err != nil {
				return err
			}
			continue
		}
		if sc.AdditionalProperties != nil {
			if !sc.AdditionalProperties.Allowed {
				return fmt.Errorf("%s: unknown property %q is not allowed (additionalProperties: false)", path, k)
			}
			if sc.AdditionalProperties.Schema != nil {
				if err := s.validateValue(sc.AdditionalProperties.Schema, v, propPath, make(map[string]bool)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (s *Spec) anySubschemaAllowsNull(sc *Schema, activeRefs map[string]bool) bool {
	for _, sub := range append(append([]*Schema{}, sc.OneOf...), sc.AnyOf...) {
		resolved, nullable, err := s.resolveSchema(sub, activeRefs)
		if err != nil {
			continue
		}
		if nullable || resolved.Type == "null" {
			return true
		}
	}
	return false
}

func matchesEnum(val any, enumVals []any) bool {
	for _, ev := range enumVals {
		if jsonValuesEqual(val, ev) {
			return true
		}
	}
	return false
}

func jsonValuesEqual(a, b any) bool {
	an, aIsNum := a.(json.Number)
	bn, bIsNum := b.(json.Number)
	if aIsNum && bIsNum {
		return an.String() == bn.String()
	}
	return fmt.Sprintf("%T:%v", a, a) == fmt.Sprintf("%T:%v", b, b)
}

func isJSONInteger(num json.Number) bool {
	s := num.String()
	if strings.ContainsAny(s, ".eE") {
		if _, err := strconv.ParseInt(s, 10, 64); err == nil {
			return true
		}
		return false
	}
	_, err := strconv.ParseInt(s, 10, 64)
	return err == nil
}

func jsonTypeName(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case json.Number:
		if isJSONInteger(x) {
			return "integer"
		}
		return "number"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	default:
		return fmt.Sprintf("%T", v)
	}
}

func formatJSONVal(v any) string {
	if s, ok := v.(string); ok {
		return strconv.Quote(s)
	}
	return fmt.Sprintf("%v", v)
}
