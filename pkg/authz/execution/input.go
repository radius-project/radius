/*
Copyright 2026 The Radius Authors.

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

package execution

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// InputHashPrefix versions the canonical input algorithm. Stored hashes without
// this exact prefix and 64 lowercase hex digits are legacy and fail closed.
const InputHashPrefix = "input:v2:sha256:"

const (
	inputDomain        = "radius.execution.input/v2"
	maxJSONDepth       = 128
	maxInlineJSONBytes = 64
)

// ErrInvalidInput reports routed input that has no single canonical encoding.
var ErrInvalidInput = errors.New("invalid canonical execution input")

var (
	inputHash     = regexp.MustCompile(`^` + regexp.QuoteMeta(InputHashPrefix) + `[0-9a-f]{64}$`)
	componentName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?\.[a-z0-9]([-a-z0-9]*[a-z0-9])?\.svc$`)
	apiVersion    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]*$`)
	recipeDigest  = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	writeMethods  = []string{http.MethodPut, http.MethodPatch, http.MethodPost, http.MethodDelete}
)

// Input is the complete routed input bound to an operation. Path is the escaped
// resource path with any configured UCP path base removed; the query must have
// carried only APIVersion, plus force=true on a DELETE. Headers bind conditional writes, body interpretation,
// and effective system metadata; binding metadata does not assert its provenance.
// Empty Body means no body, which differs from "null".
// Recipe is the exact pinned recipe queued work runs; nil means the work has no
// recipe. Present recipes must pin immutable content.
type Input struct {
	Method      string
	Path        string
	APIVersion  string
	IfMatch     string
	IfNoneMatch string
	ContentType string
	SystemData  string
	Body        []byte
	Recipe      *RecipeReference
	// RecipeParameters contains the fully resolved effective recipe parameters,
	// including environment overrides. Nil means there are no parameters.
	RecipeParameters []byte
	// Force is a DELETE's force=true query parameter, which makes the provider
	// skip its provisioning-state check. It is bound only when set, so the
	// hash of every input without it is unchanged.
	Force bool
}

// ValidComponentName reports whether name is a canonical <service>.<namespace>.svc identity.
func ValidComponentName(name string) bool { return componentName.MatchString(name) }

// ValidInputHash reports whether hash uses the current canonical input format.
func ValidInputHash(hash string) bool { return inputHash.MatchString(hash) }

// SupportsInputMethod reports whether an executable route has a bound input.
func SupportsInputMethod(method string) bool { return slices.Contains(writeMethods, method) }

// InputFromRequest reads the input a receiver actually received. It removes
// pathBase exactly, rejects any query other than one literal api-version,
// optionally followed by force=true on a DELETE in the form the client encodes
// it ("api-version=<v>&force=true"), reads
// at most maxBody bytes, and restores req.Body for the handler. HTTP requests
// carry no recipe, so Recipe is nil.
func InputFromRequest(req *http.Request, pathBase string, maxBody int64) (Input, error) {
	if req == nil || req.URL == nil || maxBody < 0 || maxBody == math.MaxInt64 || req.URL.Fragment != "" || req.URL.RawFragment != "" {
		return Input{}, invalidInput("request is incomplete")
	}
	path, ok := strings.CutPrefix(req.URL.EscapedPath(), pathBase)
	if !ok || (req.URL.RawPath != "" && req.URL.RawPath != req.URL.Path) {
		return Input{}, invalidInput("request path is outside the routed base or escaped")
	}
	query, err := url.ParseQuery(req.URL.RawQuery)
	values := query["api-version"]
	force := req.Method == http.MethodDelete && len(query) == 2 && slices.Equal(query["force"], []string{"true"})
	literal := "api-version=" + strings.Join(values, "")
	if force {
		literal += "&force=true"
	}
	if err != nil || (len(query) != 1 && !force) || len(values) != 1 || req.URL.RawQuery != literal {
		return Input{}, invalidInput("request query must contain exactly one literal api-version, and force=true only on a DELETE")
	}
	for _, header := range []string{"If-Match", "If-None-Match", "Content-Type", "X-Ms-Arm-Resource-System-Data"} {
		if len(req.Header.Values(header)) > 1 {
			return Input{}, invalidInput("request has repeated bound headers")
		}
	}
	var body []byte
	if req.Body != nil {
		body, err = io.ReadAll(io.LimitReader(req.Body, maxBody+1))
		_ = req.Body.Close()
		if err != nil {
			return Input{}, fmt.Errorf("%w: read request body: %w", ErrInvalidInput, err)
		}
		if int64(len(body)) > maxBody {
			return Input{}, invalidInput("request body exceeds the configured limit")
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
	}
	return Input{Method: req.Method, Path: path, APIVersion: values[0],
		IfMatch: req.Header.Get("If-Match"), IfNoneMatch: req.Header.Get("If-None-Match"),
		ContentType: req.Header.Get("Content-Type"), SystemData: req.Header.Get("X-Ms-Arm-Resource-System-Data"), Body: body,
		Force: force}, nil
}

// Hash returns the versioned SHA-256 of the canonical input. Each field is
// length-prefixed after a domain separator, so field boundaries are unambiguous.
func (in Input) Hash() (string, error) {
	fields, err := in.canonicalFields()
	if err != nil {
		return "", err
	}
	return hashFields(fields), nil
}

func hashFields(fields []inputField) string {
	h := sha256.New()
	writeLengthPrefixed(h, inputDomain)
	for _, field := range fields {
		for _, value := range field.values {
			writeLengthPrefixed(h, value)
		}
	}
	return InputHashPrefix + hex.EncodeToString(h.Sum(nil))
}

// inputFieldDomain separates field digests from the input hash.
const inputFieldDomain = "radius.execution.input-field/v1"

// inputFieldDigestLength is the number of hex digits kept of each field
// digest: 16 bits, enough to tell which fields changed. A collision only omits
// that field from a diagnostic.
const inputFieldDigestLength = 4

// InputFieldDigests maps each bound input field name to a truncated digest of
// its canonical value. It is diagnostic only: UCP stores it with an operation
// so a mismatched claim or receipt can name the fields that differ.
// Authorization never depends on it; the input hash alone decides. A
// sensitive field records only whether it is present, never a digest.
type InputFieldDigests map[string]string

type inputField struct {
	name   string
	values []string
	// sensitive marks a field that can carry secrets, such as a body or
	// recipe parameters. An unkeyed digest of it alone would let anyone who
	// reads the operation test guesses of its value, so it has none.
	sensitive bool
}

// canonicalFields validates in and returns its canonical field values in hash
// order. Hash and FieldDigests both use it, so they cannot disagree.
func (in Input) canonicalFields() ([]inputField, error) {
	if !SupportsInputMethod(in.Method) {
		return nil, invalidInput("method must be an uppercase write method")
	}
	if err := validatePath(in.Path); err != nil {
		return nil, err
	}
	if !apiVersion.MatchString(in.APIVersion) {
		return nil, invalidInput("api-version is invalid")
	}
	if in.Force && in.Method != http.MethodDelete {
		return nil, invalidInput("force applies only to a DELETE")
	}
	bodyKind, body := "absent", []byte(nil)
	if len(in.Body) > 0 {
		canonical, err := CanonicalJSON(in.Body)
		if err != nil {
			return nil, err
		}
		bodyKind, body = "json", canonical
	}
	recipeKind, recipe := "absent", RecipeReference{}
	if in.Recipe != nil {
		recipeKind, recipe = "present", *in.Recipe
		if err := recipe.Validate(); err != nil {
			return nil, err
		}
	}
	parametersKind, parameters := "absent", []byte(nil)
	if in.RecipeParameters != nil {
		if in.Recipe == nil {
			return nil, invalidInput("recipe parameters require a pinned recipe")
		}
		var err error
		parameters, err = CanonicalJSON(in.RecipeParameters)
		if err != nil {
			return nil, err
		}
		parametersKind = "json"
	}
	fields := []inputField{
		{"method", []string{in.Method}, false},
		{"path", []string{in.Path}, false},
		{"apiVersion", []string{in.APIVersion}, false},
		{"ifMatch", []string{in.IfMatch}, false},
		{"ifNoneMatch", []string{in.IfNoneMatch}, false},
		{"contentType", []string{in.ContentType}, false},
		{"systemData", []string{in.SystemData}, false},
		{"body", []string{bodyKind, string(body)}, true},
		{"recipe", []string{recipeKind, recipe.Reference, recipe.Version, recipe.Checksum}, false},
		{"recipeParameters", []string{parametersKind, string(parameters)}, true},
	}
	// force is appended only when set: an input without it hashes exactly as
	// it did before force was bound, and the extra length-prefixed values keep
	// the two encodings distinct.
	if in.Force {
		fields = append(fields, forceInputField)
	}
	return fields, nil
}

// forceInputField is the canonical field of a forced delete.
var forceInputField = inputField{"force", []string{"force", "true"}, false}

// BoundForce reports whether UCP bound op to a forced delete. UCP stores op's
// field digests from the same canonical fields as its input hash, and the
// force field only when force is set. An operation stored before field
// digests were recorded reports false.
func BoundForce(op *Operation) bool {
	if op == nil {
		return false
	}
	digest, ok := op.InputFields["force"]
	return ok && digest == forceInputField.digest()
}

// FieldDigests returns the truncated digest of each canonical input field. It
// fails for input that Hash rejects.
func (in Input) FieldDigests() (InputFieldDigests, error) {
	fields, err := in.canonicalFields()
	if err != nil {
		return nil, err
	}
	digests := make(InputFieldDigests, len(fields))
	for _, field := range fields {
		digests[field.name] = field.digest()
	}
	return digests, nil
}

// digest returns the field's truncated digest, or for a sensitive field its
// kind: "absent" or "json".
func (f inputField) digest() string {
	if f.sensitive {
		return f.values[0]
	}
	h := sha256.New()
	writeLengthPrefixed(h, inputFieldDomain)
	writeLengthPrefixed(h, f.name)
	for _, value := range f.values {
		writeLengthPrefixed(h, value)
	}
	return hex.EncodeToString(h.Sum(nil))[:inputFieldDigestLength]
}

// SensitiveInputField stands in for every sensitive input field (the body and
// the recipe parameters) in MismatchedInputFields.
const SensitiveInputField = "sensitiveInput"

// MismatchedInputFields names, in hash order, the non-sensitive fields of in
// that differ from the input op was bound to, followed by SensitiveInputField
// when in carries a sensitive field or no non-sensitive field differs. That
// entry depends only on the caller's own input and on what the named fields
// already reveal, so no sequence of requests can learn which sensitive field
// differs, or whether one does. It returns nil when the input hash matches,
// when op has no stored field digests, for example an operation stored before
// they were recorded, or when in is not a valid input.
func MismatchedInputFields(op *Operation, in Input) []string {
	if op == nil || len(op.InputFields) == 0 {
		return nil
	}
	fields, err := in.canonicalFields()
	if err != nil || hashFields(fields) == op.Approval.InputHash {
		return nil
	}
	var names []string
	sensitive, forced := false, false
	for _, field := range fields {
		forced = forced || field.name == "force"
		if field.sensitive {
			sensitive = sensitive || field.digest() != "absent"
		} else if op.InputFields[field.name] != field.digest() {
			names = append(names, field.name)
		}
	}
	// force is bound only when set, so in lacks it when op was bound with it.
	if _, ok := op.InputFields["force"]; ok && !forced {
		names = append(names, "force")
	}
	if sensitive || len(names) == 0 {
		names = append(names, SensitiveInputField)
	}
	return names
}

func writeLengthPrefixed(w io.Writer, value string) {
	_, _ = fmt.Fprintf(w, "%d:", len(value))
	_, _ = io.WriteString(w, value)
}

// Validate requires an immutable OCI digest or a versioned module and checksum.
func (r RecipeReference) Validate() error {
	if !utf8.ValidString(r.Reference) || !utf8.ValidString(r.Version) || !utf8.ValidString(r.Checksum) {
		return invalidInput("recipe reference is not valid UTF-8")
	}
	reference, digest, pinned := strings.Cut(r.Reference, "@")
	if pinned && reference != "" && recipeDigest.MatchString(digest) {
		return nil
	}
	if !pinned && r.Reference != "" && r.Version != "" && recipeDigest.MatchString(r.Checksum) {
		return nil
	}
	return invalidInput("recipe reference must pin immutable content")
}

// BindInput builds the UCP-owned operation approval for routed work. UCP must
// derive every argument from trusted routing, never from the caller.
func BindInput(resourceID, action, assignedComponent string, in Input) (OperationApproval, error) {
	hash, err := in.Hash()
	if err != nil {
		return OperationApproval{}, err
	}
	approval := OperationApproval{ResourceID: resourceID, Action: action, AssignedComponent: assignedComponent, InputHash: hash}
	return approval, approval.Validate()
}

// Validate rejects incomplete, noncanonical or legacy operation bindings.
func (a OperationApproval) Validate() error {
	if strings.TrimSpace(a.Action) == "" {
		return invalidInput("operation action is required")
	}
	if !ValidComponentName(a.AssignedComponent) {
		return invalidInput("assigned component must be canonical")
	}
	if !ValidInputHash(a.InputHash) {
		return invalidInput("operation input hash is missing or uses a legacy format")
	}
	return validatePath(a.ResourceID)
}

func validatePath(path string) error {
	if !strings.HasPrefix(path, "/") || len(path) < 2 {
		return invalidInput("resource path must be absolute")
	}
	for _, segment := range strings.Split(path[1:], "/") {
		if segment == "" || segment == "." || segment == ".." {
			return invalidInput("resource path has an empty or dot segment")
		}
	}
	for i := 0; i < len(path); i++ {
		if c := path[i]; c <= ' ' || c >= 0x7f || strings.IndexByte(`%?#\`, c) >= 0 {
			return invalidInput("resource path has an escaped, reserved or non-ASCII character")
		}
	}
	return nil
}

func invalidInput(message string) error { return fmt.Errorf("%w: %s", ErrInvalidInput, message) }

// CanonicalJSON returns one encoding for an RFC 8259 JSON value: object keys
// sorted by Unicode simple-folded keys, preserving input order among aliases
// that Go's JSON struct decoder treats as the same field. It removes
// insignificant whitespace, uses minimal string escapes,
// and preserves numeric token spelling because provider decoders distinguish it.
// It rejects duplicate keys
// (compared after unescaping), invalid UTF-8, unpaired surrogates, a byte order
// mark, trailing data, and nesting deeper than 128.
func CanonicalJSON(data []byte) ([]byte, error) {
	p := &jsonParser{data: data}
	p.space()
	value, err := p.value(0)
	if err != nil {
		return nil, err
	}
	p.space()
	if p.pos != len(p.data) {
		return nil, p.fail("trailing data")
	}
	var out bytes.Buffer
	value.writeTo(&out)
	return out.Bytes(), nil
}

type jsonValue struct {
	kind     byte
	scalar   []byte
	members  []jsonMember
	elements []jsonValue
}

type jsonMember struct {
	key    string
	folded string
	value  jsonValue
}

func (v jsonValue) writeTo(out *bytes.Buffer) {
	switch v.kind {
	case '{':
		out.WriteByte('{')
		for i, member := range v.members {
			if i > 0 {
				out.WriteByte(',')
			}
			writeString(out, member.key)
			out.WriteByte(':')
			member.value.writeTo(out)
		}
		out.WriteByte('}')
	case '[':
		out.WriteByte('[')
		for i, element := range v.elements {
			if i > 0 {
				out.WriteByte(',')
			}
			element.writeTo(out)
		}
		out.WriteByte(']')
	default:
		out.Write(v.scalar)
	}
}

type jsonParser struct {
	data []byte
	pos  int
}

func (p *jsonParser) fail(message string) error {
	return fmt.Errorf("%w: JSON %s at byte %d", ErrInvalidInput, message, p.pos)
}

func (p *jsonParser) space() {
	for p.pos < len(p.data) && strings.IndexByte(" \t\n\r", p.data[p.pos]) >= 0 {
		p.pos++
	}
}

func (p *jsonParser) consume(literal string) bool {
	if bytes.HasPrefix(p.data[p.pos:], []byte(literal)) {
		p.pos += len(literal)
		return true
	}
	return false
}

func (p *jsonParser) value(depth int) (jsonValue, error) {
	if p.pos >= len(p.data) {
		return jsonValue{}, p.fail("value expected")
	}
	switch p.data[p.pos] {
	case '{':
		return p.object(depth + 1)
	case '[':
		return p.array(depth + 1)
	}
	var out bytes.Buffer
	if err := p.scalar(&out); err != nil {
		return jsonValue{}, err
	}
	return jsonValue{scalar: out.Bytes()}, nil
}

func (p *jsonParser) scalar(out *bytes.Buffer) error {
	if p.pos >= len(p.data) {
		return p.fail("value expected")
	}
	switch c := p.data[p.pos]; {
	case c == '"':
		s, err := p.str()
		if err != nil {
			return err
		}
		writeString(out, s)
		return nil
	case c == '-' || c >= '0' && c <= '9':
		return p.number(out)
	}
	for _, literal := range []string{"true", "false", "null"} {
		if p.consume(literal) {
			out.WriteString(literal)
			return nil
		}
	}
	return p.fail("invalid value")
}

func (p *jsonParser) object(depth int) (jsonValue, error) {
	if depth > maxJSONDepth {
		return jsonValue{}, p.fail("nesting too deep")
	}
	p.pos++
	value := jsonValue{kind: '{'}
	keys := map[string]struct{}{}
	p.space()
	if !p.consume("}") {
		for {
			p.space()
			if p.pos >= len(p.data) || p.data[p.pos] != '"' {
				return jsonValue{}, p.fail("object key expected")
			}
			key, err := p.str()
			if err != nil {
				return jsonValue{}, err
			}
			if _, duplicate := keys[key]; duplicate {
				return jsonValue{}, p.fail("duplicate object key")
			}
			keys[key] = struct{}{}
			p.space()
			if !p.consume(":") {
				return jsonValue{}, p.fail("colon expected")
			}
			p.space()
			member, err := p.value(depth)
			if err != nil {
				return jsonValue{}, err
			}
			value.members = append(value.members, jsonMember{key: key, folded: foldJSONKey(key), value: member})
			p.space()
			if p.consume("}") {
				break
			}
			if !p.consume(",") {
				return jsonValue{}, p.fail("comma expected")
			}
		}
	}
	slices.SortStableFunc(value.members, func(a, b jsonMember) int {
		return strings.Compare(a.folded, b.folded)
	})
	return value, nil
}

// foldJSONKey uses the same Unicode simple-fold equivalence as encoding/json.
func foldJSONKey(key string) string {
	return strings.Map(func(r rune) rune {
		minimum := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			if next < minimum {
				minimum = next
			}
		}
		return minimum
	}, key)
}

func (p *jsonParser) array(depth int) (jsonValue, error) {
	if depth > maxJSONDepth {
		return jsonValue{}, p.fail("nesting too deep")
	}
	p.pos++
	value := jsonValue{kind: '['}
	p.space()
	if p.consume("]") {
		return value, nil
	}
	var scalars bytes.Buffer
	flush := func() {
		if scalars.Len() > 0 {
			value.elements = append(value.elements, jsonValue{scalar: scalars.Bytes()})
			scalars = bytes.Buffer{}
		}
	}
	for {
		p.space()
		if p.pos < len(p.data) && (p.data[p.pos] == '{' || p.data[p.pos] == '[') {
			start := p.pos
			element, err := p.value(depth)
			if err != nil {
				return jsonValue{}, err
			}
			// Inline small containers without retaining a node for each one.
			if p.pos-start <= maxInlineJSONBytes {
				if scalars.Len() > 0 {
					scalars.WriteByte(',')
				}
				element.writeTo(&scalars)
			} else {
				flush()
				value.elements = append(value.elements, element)
			}
		} else {
			if scalars.Len() > 0 {
				scalars.WriteByte(',')
			}
			if err := p.scalar(&scalars); err != nil {
				return jsonValue{}, err
			}
		}
		p.space()
		if p.consume("]") {
			flush()
			return value, nil
		}
		if !p.consume(",") {
			return jsonValue{}, p.fail("comma expected")
		}
	}
}

func (p *jsonParser) str() (string, error) {
	p.pos++
	var b strings.Builder
	for {
		if p.pos >= len(p.data) {
			return "", p.fail("unterminated string")
		}
		c := p.data[p.pos]
		switch {
		case c == '"':
			p.pos++
			return b.String(), nil
		case c < 0x20:
			return "", p.fail("control character in string")
		case c == '\\':
			r, err := p.escape()
			if err != nil {
				return "", err
			}
			b.WriteRune(r)
		default:
			r, size := utf8.DecodeRune(p.data[p.pos:])
			if r == utf8.RuneError && size <= 1 {
				return "", p.fail("invalid UTF-8")
			}
			b.WriteRune(r)
			p.pos += size
		}
	}
}

func (p *jsonParser) escape() (rune, error) {
	if p.pos+1 >= len(p.data) {
		return 0, p.fail("incomplete escape")
	}
	p.pos += 2
	switch p.data[p.pos-1] {
	case '"':
		return '"', nil
	case '\\':
		return '\\', nil
	case '/':
		return '/', nil
	case 'b':
		return '\b', nil
	case 'f':
		return '\f', nil
	case 'n':
		return '\n', nil
	case 'r':
		return '\r', nil
	case 't':
		return '\t', nil
	case 'u':
	default:
		return 0, p.fail("unknown escape")
	}
	r, err := p.hex4()
	if err != nil {
		return 0, err
	}
	if utf16.IsSurrogate(r) {
		if r >= 0xdc00 || !p.consume(`\u`) {
			return 0, p.fail("unpaired surrogate")
		}
		low, err := p.hex4()
		if err != nil {
			return 0, err
		}
		if r = utf16.DecodeRune(r, low); r == utf8.RuneError {
			return 0, p.fail("unpaired surrogate")
		}
	}
	return r, nil
}

func (p *jsonParser) hex4() (rune, error) {
	if p.pos+4 > len(p.data) {
		return 0, p.fail("incomplete unicode escape")
	}
	v, err := strconv.ParseUint(string(p.data[p.pos:p.pos+4]), 16, 16)
	if err != nil {
		return 0, p.fail("invalid unicode escape")
	}
	p.pos += 4
	return rune(v), nil
}

// number validates JSON number grammar without erasing decoder-visible spelling.
func (p *jsonParser) number(out *bytes.Buffer) error {
	tokenStart := p.pos
	p.consume("-")
	start := p.pos
	digits := func() int {
		n := 0
		for p.pos < len(p.data) && p.data[p.pos] >= '0' && p.data[p.pos] <= '9' {
			p.pos++
			n++
		}
		return n
	}
	if n := digits(); n == 0 || n > 1 && p.data[start] == '0' {
		return p.fail("invalid number")
	}
	if p.consume(".") {
		if digits() == 0 {
			return p.fail("invalid number fraction")
		}
	}
	if p.pos < len(p.data) && (p.data[p.pos] == 'e' || p.data[p.pos] == 'E') {
		p.pos++
		if !p.consume("-") {
			p.consume("+")
		}
		exponentStart := p.pos
		if digits() == 0 {
			return p.fail("invalid number exponent")
		}
		text := strings.TrimLeft(string(p.data[exponentStart:p.pos]), "0")
		if len(text) > 9 {
			return p.fail("number exponent out of range")
		}
	}
	out.Write(p.data[tokenStart:p.pos])
	return nil
}

func writeString(out *bytes.Buffer, s string) {
	const hexDigits = "0123456789abcdef"
	out.WriteByte('"')
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case '"', '\\':
			out.WriteByte('\\')
			out.WriteByte(c)
		case '\b':
			out.WriteString(`\b`)
		case '\f':
			out.WriteString(`\f`)
		case '\n':
			out.WriteString(`\n`)
		case '\r':
			out.WriteString(`\r`)
		case '\t':
			out.WriteString(`\t`)
		default:
			if c < 0x20 {
				out.WriteString(`\u00`)
				out.WriteByte(hexDigits[c>>4])
				out.WriteByte(hexDigits[c&0xf])
			} else {
				out.WriteByte(c)
			}
		}
	}
	out.WriteByte('"')
}
