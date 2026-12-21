// Package gcp implements schema-driven GCP resource handlers.
package gcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

const longRunning = "google.longrunning"

var segment = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._~+%-]*$`)
var variable = regexp.MustCompile(`\{([a-z]+)\}`)

// Overrides adapts services whose request bodies don't follow the AIP defaults.
// By default, Create sends the resource as the body (with the id query
// parameter when set) and Update sends the changed fields as the body, with
// the mask in updateMaskQueryParameter when set (AIP-134).
type Overrides struct {
	CreateBody func(identity string, properties map[string]any) map[string]any
	UpdateBody func(scope cloudresource.Scope, identity string, properties map[string]any) map[string]any
}

// ResourceOverrides bridges the request formats of the built-in services.
func ResourceOverrides(typeName string) Overrides {
	switch typeName {
	case "GCP.Storage/Bucket":
		return Overrides{CreateBody: func(identity string, properties map[string]any) map[string]any {
			body := make(map[string]any, len(properties)+1)
			maps.Copy(body, properties)
			body["name"] = identity
			return body
		}}
	case "GCP.PubSub/Topic", "GCP.PubSub/Subscription":
		// Pub/Sub v1 predates AIP-134: patch takes {"<kind>": resource,
		// "updateMask": "..."} in the body, so these schemas omit
		// updateMaskQueryParameter.
		field := strings.ToLower(strings.TrimPrefix(typeName, "GCP.PubSub/"))
		return Overrides{UpdateBody: func(scope cloudresource.Scope, identity string, properties map[string]any) map[string]any {
			resource := make(map[string]any, len(properties)+1)
			maps.Copy(resource, properties)
			resource["name"] = "projects/" + scope.Values["project"] + "/" + field + "s/" + identity
			return map[string]any{field: resource, "updateMask": strings.Join(cloudresource.SortedFields(properties), ",")}
		}}
	default:
		return Overrides{}
	}
}

// Handler calls the GCP REST API described by a resource schema.
type Handler struct {
	typeName  string
	api       cloudresource.RESTAPI
	base      url.URL
	client    http.Client
	overrides Overrides
}

var _ cloudresource.Handler = (*Handler)(nil)

// New builds a handler. The endpoint override must come from trusted operator
// configuration. The HTTP client carries authentication, if required.
func New(schema cloudresource.Schema, client *http.Client, endpoint string, overrides Overrides) (*Handler, error) {
	if schema.API == nil || schema.TypeName == "" || client == nil {
		return nil, errors.New("resource type, REST binding, and HTTP client are required")
	}
	api := *schema.API
	if api.CreateMethod != http.MethodPost && api.CreateMethod != http.MethodPut {
		return nil, errors.New("REST binding must create with POST or PUT")
	}
	if api.CreatePath == "" || api.GetPath == "" || api.DeletePath == "" {
		return nil, errors.New("create, get, and delete paths are required")
	}
	if api.LROStyle != "" && api.LROStyle != longRunning {
		return nil, fmt.Errorf("unsupported long-running operation style %q", api.LROStyle)
	}
	baseURL := api.BaseURL
	if endpoint != "" {
		baseURL = endpoint
	}
	base, err := url.Parse(baseURL)
	if err != nil || base.Hostname() == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" ||
		(base.Scheme != "https" && !(endpoint != "" && base.Scheme == "http")) {
		return nil, errors.New("invalid GCP REST endpoint")
	}
	safeClient := *client
	safeClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Handler{typeName: schema.TypeName, api: api, base: *base, client: safeClient, overrides: overrides}, nil
}

// TypeName returns the resource type in the schema.
func (h *Handler) TypeName() string { return h.typeName }

// Options reports list support and uses the default polling interval.
func (h *Handler) Options() cloudresource.Options {
	return cloudresource.Options{CanList: h.api.ListPath != ""}
}

// Read returns the observed resource properties.
func (h *Handler) Read(ctx context.Context, scope cloudresource.Scope, identity string) (map[string]any, error) {
	var result map[string]any
	err := h.request(ctx, scope, identity, http.MethodGet, h.api.GetPath, nil, nil, &result)
	return result, err
}

// Create starts provisioning the resource.
func (h *Handler) Create(ctx context.Context, scope cloudresource.Scope, request cloudresource.CreateRequest) (cloudresource.Progress, error) {
	query := url.Values{}
	if h.api.IDQueryParameter != "" && request.Identity != "" {
		query.Set(h.api.IDQueryParameter, request.Identity)
	}
	body := request.Properties
	if body == nil {
		body = map[string]any{}
	}
	if h.overrides.CreateBody != nil {
		body = h.overrides.CreateBody(request.Identity, body)
	}
	return h.mutate(ctx, scope, request.Identity, h.api.CreateMethod, h.api.CreatePath, query, body)
}

// Update patches only the fields in the request.
func (h *Handler) Update(ctx context.Context, scope cloudresource.Scope, request cloudresource.UpdateRequest) (cloudresource.Progress, error) {
	if h.api.PatchPath == "" {
		return cloudresource.Progress{}, &cloudresource.Failure{Reason: "resource type does not support updates", ClientError: true}
	}
	query := url.Values{}
	if h.api.UpdateMaskQuery != "" {
		query.Set(h.api.UpdateMaskQuery, strings.Join(cloudresource.SortedFields(request.Properties), ","))
	}
	body := request.Properties
	if h.overrides.UpdateBody != nil {
		body = h.overrides.UpdateBody(scope, request.Identity, body)
	}
	return h.mutate(ctx, scope, request.Identity, http.MethodPatch, h.api.PatchPath, query, body)
}

// Delete starts deletion of the resource.
func (h *Handler) Delete(ctx context.Context, scope cloudresource.Scope, identity string) (cloudresource.Progress, error) {
	return h.mutate(ctx, scope, identity, http.MethodDelete, h.api.DeletePath, nil, nil)
}

// List returns the provider's resources in the given scope.
func (h *Handler) List(ctx context.Context, scope cloudresource.Scope) ([]cloudresource.Resource, error) {
	if !h.Options().CanList {
		return nil, errors.New("resource type does not support listing")
	}
	query := url.Values{}
	var resources []cloudresource.Resource
	for {
		var page map[string]json.RawMessage
		if err := h.request(ctx, scope, "", http.MethodGet, h.api.ListPath, query, nil, &page); err != nil {
			return nil, err
		}
		if items := page[h.api.ListField]; items != nil {
			var properties []map[string]any
			if err := json.Unmarshal(items, &properties); err != nil {
				return nil, fmt.Errorf("decoding GCP list: %w", err)
			}
			for _, item := range properties {
				identity := responseIdentity(item)
				if identity == "" {
					return nil, errors.New("GCP list item has no identity")
				}
				resources = append(resources, cloudresource.Resource{Identity: identity, Properties: item})
			}
		}
		var next string
		if token := page["nextPageToken"]; token != nil {
			if err := json.Unmarshal(token, &next); err != nil {
				return nil, fmt.Errorf("decoding GCP page token: %w", err)
			}
		}
		if next == "" {
			return resources, nil
		}
		if next == query.Get("pageToken") {
			return nil, errors.New("GCP returned the same page token twice")
		}
		query.Set("pageToken", next)
	}
}

// Progress polls a Google long-running operation by its resource name.
func (h *Handler) Progress(ctx context.Context, scope cloudresource.Scope, op cloudresource.PendingOperation) (cloudresource.Progress, error) {
	if h.api.LROStyle != longRunning || op.Token == "" {
		return cloudresource.Progress{}, errors.New("missing GCP operation token or polling binding")
	}
	for _, part := range strings.Split(op.Token, "/") {
		if !segment.MatchString(part) {
			return cloudresource.Progress{}, errors.New("invalid GCP operation name")
		}
	}
	var result operation
	path := "/" + strings.Trim(hVersion(h.api.GetPath), "/") + "/" + op.Token
	if err := h.request(ctx, scope, "", http.MethodGet, path, nil, nil, &result); err != nil {
		// A missing operation is not evidence that its target was deleted.
		if errors.Is(err, cloudresource.ErrNotFound) {
			return cloudresource.Progress{}, errors.New("GCP operation no longer exists")
		}
		return cloudresource.Progress{}, err
	}
	return result.progress(op.Identity)
}

func hVersion(path string) string {
	version, _, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	return version
}

type operation struct {
	Name     string              `json:"name"`
	Done     bool                `json:"done"`
	Response map[string]any      `json:"response"`
	Error    *struct{ Code int } `json:"error"`
}

func (o operation) progress(identity string) (cloudresource.Progress, error) {
	if o.Error != nil {
		return cloudresource.Progress{}, &cloudresource.Failure{Reason: fmt.Sprintf("GCP operation failed with code %d", o.Error.Code), Identity: identity}
	}
	if !o.Done && o.Name == "" {
		return cloudresource.Progress{}, errors.New("GCP did not return an operation name")
	}
	if identity == "" {
		identity = responseIdentity(o.Response)
	}
	return cloudresource.Progress{Done: o.Done, Token: o.Name, Identity: identity, Properties: o.Response}, nil
}

func (h *Handler) mutate(ctx context.Context, scope cloudresource.Scope, identity, method, path string, query url.Values, body map[string]any) (cloudresource.Progress, error) {
	if h.api.LROStyle == longRunning {
		var result operation
		if err := h.request(ctx, scope, identity, method, path, query, body, &result); err != nil {
			return cloudresource.Progress{}, err
		}
		return result.progress(identity)
	}
	var properties map[string]any
	if err := h.request(ctx, scope, identity, method, path, query, body, &properties); err != nil {
		return cloudresource.Progress{}, err
	}
	if identity == "" {
		identity = responseIdentity(properties)
	}
	return cloudresource.Progress{Done: true, Identity: identity, Properties: properties}, nil
}

func responseIdentity(properties map[string]any) string {
	name, _ := properties["name"].(string)
	return name[strings.LastIndex(name, "/")+1:]
}

func (h *Handler) request(ctx context.Context, scope cloudresource.Scope, identity, method, path string, query url.Values, payload map[string]any, output any) error {
	project, location := scope.Values["project"], scope.Values["location"]
	if scope.Plane != "gcp" || !segment.MatchString(project) || !segment.MatchString(location) ||
		(identity != "" && !segment.MatchString(identity)) {
		return &cloudresource.Failure{Reason: "invalid GCP scope or resource identity", ClientError: true}
	}
	bindings := map[string]string{"{project}": project, "{location}": location, "{name}": identity}
	missing := false
	path = variable.ReplaceAllStringFunc(path, func(key string) string {
		value := bindings[key]
		missing = missing || value == ""
		return value
	})
	if missing || !strings.HasPrefix(path, "/") || strings.ContainsAny(path, "{}?#") {
		return &cloudresource.Failure{Reason: "could not bind the GCP request path", ClientError: true}
	}
	if query == nil {
		query = url.Values{}
	}
	if h.api.ProjectQuery != "" && (method == http.MethodPost || path == h.api.ListPath) {
		query.Set(h.api.ProjectQuery, project)
	}
	target := h.base
	target.Path = strings.TrimSuffix(target.Path, "/") + path
	target.RawPath = ""
	target.RawQuery = query.Encode()
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("encoding GCP request: %w", err)
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, target.String(), body)
	if err != nil {
		return fmt.Errorf("building GCP request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return fmt.Errorf("sending GCP request: %w", err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return cloudresource.ErrNotFound
	case resp.StatusCode == http.StatusConflict:
		return cloudresource.ErrConflict
	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		return &cloudresource.Failure{Reason: fmt.Sprintf("GCP returned HTTP %d", resp.StatusCode), ClientError: true}
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return fmt.Errorf("GCP returned HTTP %d", resp.StatusCode)
	case resp.StatusCode == http.StatusNoContent:
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(output); err != nil {
		return fmt.Errorf("decoding GCP response: %w", err)
	}
	return nil
}
