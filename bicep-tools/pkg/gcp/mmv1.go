package gcp

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// Product is the subset of a Magic Modules product.yaml that the generator reads.
type Product struct {
	Name     string           `yaml:"name"`
	Versions []ProductVersion `yaml:"versions"`
}

// ProductVersion is one API version of a product.
type ProductVersion struct {
	Name    string `yaml:"name"`
	BaseURL string `yaml:"base_url"`
}

// Resource is the subset of a Magic Modules resource definition that the generator reads.
type Resource struct {
	Name             string     `yaml:"name"`
	MinVersion       string     `yaml:"min_version"`
	BaseURL          string     `yaml:"base_url"`
	SelfLink         string     `yaml:"self_link"`
	CreateURL        string     `yaml:"create_url"`
	UpdateURL        string     `yaml:"update_url"`
	DeleteURL        string     `yaml:"delete_url"`
	CreateVerb       string     `yaml:"create_verb"`
	UpdateVerb       string     `yaml:"update_verb"`
	DeleteVerb       string     `yaml:"delete_verb"`
	UpdateMask       bool       `yaml:"update_mask"`
	Immutable        bool       `yaml:"immutable"`
	CollectionURLKey string     `yaml:"collection_url_key"`
	Async            *Async     `yaml:"async"`
	Properties       []Property `yaml:"properties"`
}

// Async describes how a resource's mutations complete.
type Async struct {
	Type      string         `yaml:"type"`
	Operation map[string]any `yaml:"operation"`
}

// Property is one field of a Magic Modules resource.
type Property struct {
	Name         string     `yaml:"name"`
	APIName      string     `yaml:"api_name"`
	Type         string     `yaml:"type"`
	Description  string     `yaml:"description"`
	Required     bool       `yaml:"required"`
	Output       bool       `yaml:"output"`
	Immutable    bool       `yaml:"immutable"`
	Sensitive    bool       `yaml:"sensitive"`
	WriteOnly    bool       `yaml:"write_only"`
	IgnoreRead   bool       `yaml:"ignore_read"`
	URLParamOnly bool       `yaml:"url_param_only"`
	Exclude      bool       `yaml:"exclude"`
	MinVersion   string     `yaml:"min_version"`
	EnumValues   []string   `yaml:"enum_values"`
	ItemType     *Property  `yaml:"item_type"`
	ValueType    *Property  `yaml:"value_type"`
	Properties   []Property `yaml:"properties"`
}

// key is the property's name in REST request and response bodies.
func (p *Property) key() string {
	if p.APIName != "" {
		return p.APIName
	}
	return p.Name
}

// included reports whether the property is part of the GA REST body.
func (p *Property) included() bool {
	return !p.Exclude && !p.URLParamOnly && (p.MinVersion == "" || p.MinVersion == "ga")
}

// Convert builds the Radius schema of a resource. Magic Modules parameters are
// left out: they are URL values, and the project and location come from the
// deployment scope.
func Convert(product *Product, resource *Resource, typeName, apiVersion string) (*Schema, error) {
	baseURL, err := gaBaseURL(product)
	if err != nil {
		return nil, err
	}
	if resource.MinVersion != "" && resource.MinVersion != "ga" {
		return nil, fmt.Errorf("%s is only available in the %s API", resource.Name, resource.MinVersion)
	}

	c := &converter{immutable: resource.Immutable}
	properties := map[string]*JSONSchema{}
	var required []string
	for i := range resource.Properties {
		p := &resource.Properties[i]
		if !p.included() {
			continue
		}
		schema, err := c.property(p, "/properties/"+p.key(), true)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", resource.Name, err)
		}
		properties[p.key()] = schema
		// The name is the resource's identifier, which a template always sets.
		if p.Required && !p.Output && p.key() != "name" {
			required = append(required, p.key())
		}
	}

	if _, ok := properties["name"]; !ok {
		return nil, fmt.Errorf("%s has no name property", resource.Name)
	}

	api, err := restAPI(baseURL, resource)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", resource.Name, err)
	}

	return &Schema{
		TypeName:             typeName,
		APIVersion:           apiVersion,
		Properties:           properties,
		Required:             required,
		CreateOnlyProperties: c.createOnly,
		ReadOnlyProperties:   c.readOnly,
		WriteOnlyProperties:  c.writeOnly,
		PrimaryIdentifier:    []string{"/properties/name"},
		ServerAssignedName:   slices.Contains(c.readOnly, "/properties/name"),
		API:                  api,
	}, nil
}

type converter struct {
	immutable  bool
	createOnly []string
	readOnly   []string
	writeOnly  []string
}

// property converts a property to JSON Schema and records its lifecycle flags
// under the JSON Pointer ptr.
func (c *converter) property(p *Property, ptr string, topLevel bool) (*JSONSchema, error) {
	switch {
	case p.Output:
		c.readOnly = append(c.readOnly, ptr)
	case p.Immutable || (topLevel && c.immutable):
		c.createOnly = append(c.createOnly, ptr)
	}
	if p.Sensitive || p.WriteOnly || p.IgnoreRead {
		c.writeOnly = append(c.writeOnly, ptr)
	}

	schema, err := c.schema(p, ptr)
	if err != nil {
		return nil, fmt.Errorf("property %s: %w", p.key(), err)
	}
	schema.Description = description(p.Description)
	return schema, nil
}

// schema converts the type of a property, or of an array's items or a map's values.
func (c *converter) schema(p *Property, ptr string) (*JSONSchema, error) {
	switch p.Type {
	case "String", "ResourceRef", "Fingerprint":
		return &JSONSchema{Type: "string"}, nil
	case "Time":
		return &JSONSchema{Type: "string", Format: "date-time"}, nil
	case "Integer":
		return &JSONSchema{Type: "integer"}, nil
	case "Double":
		return &JSONSchema{Type: "number"}, nil
	case "Boolean":
		return &JSONSchema{Type: "boolean"}, nil
	case "Enum":
		return &JSONSchema{Type: "string", Enum: p.EnumValues}, nil
	case "KeyValueLabels", "KeyValuePairs", "KeyValueAnnotations":
		return &JSONSchema{Type: "object", AdditionalProperties: &JSONSchema{Type: "string"}}, nil
	case "NestedObject":
		return c.object(p.Properties, ptr)
	case "Array":
		if p.ItemType == nil {
			return nil, fmt.Errorf("array has no item_type")
		}
		items, err := c.schema(p.ItemType, ptr+"/*")
		if err != nil {
			return nil, err
		}
		return &JSONSchema{Type: "array", Items: items}, nil
	case "Map":
		if p.ValueType == nil {
			return nil, fmt.Errorf("map has no value_type")
		}
		values, err := c.schema(p.ValueType, ptr+"/*")
		if err != nil {
			return nil, err
		}
		return &JSONSchema{Type: "object", AdditionalProperties: values}, nil
	default:
		return nil, fmt.Errorf("unsupported type %q", p.Type)
	}
}

func (c *converter) object(properties []Property, ptr string) (*JSONSchema, error) {
	schema := &JSONSchema{Type: "object"}
	for i := range properties {
		p := &properties[i]
		if !p.included() {
			continue
		}
		child, err := c.property(p, ptr+"/"+p.key(), false)
		if err != nil {
			return nil, err
		}
		if schema.Properties == nil {
			schema.Properties = map[string]*JSONSchema{}
		}
		schema.Properties[p.key()] = child
		if p.Required && !p.Output {
			schema.Required = append(schema.Required, p.key())
		}
	}
	return schema, nil
}

func gaBaseURL(product *Product) (string, error) {
	for _, v := range product.Versions {
		if v.Name == "ga" {
			return v.BaseURL, nil
		}
	}
	return "", fmt.Errorf("product %s has no ga version", product.Name)
}

// restAPI derives REST paths the way Magic Modules does: create goes to the
// collection for POST and to the self link otherwise, and get, update and delete
// go to the self link unless the resource names its own URL. The base URL is the
// product's scheme and host, and paths start with the rest of the product's URL.
func restAPI(productURL string, r *Resource) (*RESTAPI, error) {
	base, err := url.Parse(productURL)
	if err != nil || base.Scheme == "" || base.Host == "" {
		return nil, fmt.Errorf("product base URL %q isn't an absolute URL", productURL)
	}
	prefix := "/" + strings.Trim(base.Path, "/") + "/"
	if prefix == "//" {
		prefix = "/"
	}
	r, err = withPathPrefix(r, prefix)
	if err != nil {
		return nil, err
	}
	baseURL := base.Scheme + "://" + base.Host

	collection, err := parseURL(r.BaseURL)
	if err != nil {
		return nil, err
	}
	selfLinkURL := r.SelfLink
	if selfLinkURL == "" {
		selfLinkURL = collection.path + "/{{name}}"
	}
	selfLink, err := parseURL(selfLinkURL)
	if err != nil {
		return nil, err
	}

	api := &RESTAPI{
		BaseURL:      baseURL,
		CreateMethod: orDefault(r.CreateVerb, "POST"),
		GetPath:      selfLink.path,
		ListPath:     collection.path,
		ListField:    r.CollectionURLKey,
	}
	if api.ListField == "" {
		api.ListField = plural(lowerFirst(r.Name))
	}

	createURL := r.CreateURL
	if createURL == "" && api.CreateMethod == "POST" {
		createURL = r.BaseURL
	} else if createURL == "" {
		createURL = selfLinkURL
	}
	create, err := parseURL(createURL)
	if err != nil {
		return nil, err
	}
	api.CreatePath = create.path
	api.IDQueryParameter = create.nameQuery

	switch verb := orDefault(r.UpdateVerb, "PUT"); {
	case r.Immutable:
	case verb == "PATCH":
		update, err := parseURL(orDefault(r.UpdateURL, selfLinkURL))
		if err != nil {
			return nil, err
		}
		api.PatchPath = update.path
		if r.UpdateMask {
			api.UpdateMaskQuery = "updateMask"
		}
	default:
		return nil, fmt.Errorf("unsupported update_verb %s; only PATCH is supported", verb)
	}

	if verb := orDefault(r.DeleteVerb, "DELETE"); verb != "DELETE" {
		return nil, fmt.Errorf("unsupported delete_verb %s", verb)
	}
	del, err := parseURL(orDefault(r.DeleteURL, selfLinkURL))
	if err != nil {
		return nil, err
	}
	api.DeletePath = del.path

	for _, u := range []parsedURL{collection, selfLink, create, del} {
		if u.projectQuery == "" {
			continue
		}
		if api.ProjectQuery != "" && api.ProjectQuery != u.projectQuery {
			return nil, fmt.Errorf("URLs pass the project in different query parameters %s and %s", api.ProjectQuery, u.projectQuery)
		}
		api.ProjectQuery = u.projectQuery
	}
	if selfLink.nameQuery != "" || del.nameQuery != "" || collection.nameQuery != "" {
		return nil, fmt.Errorf("only the create URL can pass the name as a query parameter")
	}

	if r.Async != nil && (r.Async.Type == "OpAsync" || (r.Async.Type == "" && r.Async.Operation != nil)) {
		api.LROStyle = LROStyleLongRunning
	}
	return api, nil
}

// withPathPrefix returns a copy of the resource whose URLs start with prefix.
func withPathPrefix(r *Resource, prefix string) (*Resource, error) {
	if r.BaseURL == "" {
		return nil, fmt.Errorf("resource has no base_url")
	}
	c := *r
	for _, u := range []*string{&c.BaseURL, &c.SelfLink, &c.CreateURL, &c.UpdateURL, &c.DeleteURL} {
		if *u != "" {
			*u = prefix + strings.TrimPrefix(*u, "/")
		}
	}
	return &c, nil
}

type parsedURL struct {
	path         string
	projectQuery string
	nameQuery    string
}

var urlVariable = regexp.MustCompile(`\{\{(\w+)\}\}`)

// pathVariables maps Magic Modules URL variables to the contract's path variables.
var pathVariables = map[string]string{
	"project":  "{project}",
	"name":     "{name}",
	"location": "{location}",
	"region":   "{location}",
	"zone":     "{location}",
}

// parseURL converts a Magic Modules URL template to a contract path. The project
// and name can be query parameters; any other query parameter is an error, so
// an override has to decide what to do with it.
func parseURL(template string) (parsedURL, error) {
	path, rawQuery, _ := strings.Cut(template, "?")
	var result parsedURL
	var unknown []string
	result.path = urlVariable.ReplaceAllStringFunc(path, func(m string) string {
		v := urlVariable.FindStringSubmatch(m)[1]
		if replacement, ok := pathVariables[v]; ok {
			return replacement
		}
		unknown = append(unknown, v)
		return m
	})
	if len(unknown) > 0 {
		return parsedURL{}, fmt.Errorf("URL %s uses unsupported variables %v", template, unknown)
	}

	if rawQuery == "" {
		return result, nil
	}
	query, err := url.ParseQuery(rawQuery)
	if err != nil {
		return parsedURL{}, fmt.Errorf("URL %s: %w", template, err)
	}
	for key, values := range query {
		switch {
		case len(values) == 1 && values[0] == "{{project}}":
			result.projectQuery = key
		case len(values) == 1 && values[0] == "{{name}}":
			result.nameQuery = key
		default:
			return parsedURL{}, fmt.Errorf("URL %s has unsupported query parameter %s", template, key)
		}
	}
	return result, nil
}

func orDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	r := []rune(s)
	r[0] = unicode.ToLower(r[0])
	return string(r)
}

// plural follows the English rules Magic Modules uses for default collection keys.
func plural(s string) string {
	switch {
	case strings.HasSuffix(s, "y") && !strings.HasSuffix(s, "ey"):
		return strings.TrimSuffix(s, "y") + "ies"
	case strings.HasSuffix(s, "s"), strings.HasSuffix(s, "x"), strings.HasSuffix(s, "ch"), strings.HasSuffix(s, "sh"):
		return s + "es"
	default:
		return s + "s"
	}
}

// description unwraps the hard line breaks of a Magic Modules description. It
// keeps blank lines and the breaks before list items and indented lines.
func description(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	var b strings.Builder
	for i, line := range lines {
		if i > 0 {
			trimmed := strings.TrimSpace(line)
			previous := strings.TrimSpace(lines[i-1])
			if trimmed == "" || previous == "" || strings.HasPrefix(line, " ") ||
				strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* ") {
				b.WriteString("\n")
			} else {
				b.WriteString(" ")
			}
		}
		b.WriteString(strings.TrimRight(line, " "))
	}
	return b.String()
}
