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

package reconciler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	kubeauthz "github.com/radius-project/radius/pkg/authz/kubernetes"
	"github.com/radius-project/radius/pkg/recipes"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
)

// maxIssueResponseBytes bounds a UCP issuance response.
const maxIssueResponseBytes = 64 << 10

// SourceIssuer asks UCP to issue a single-use execution record bound to one
// exact deployment PUT from a live DeploymentTemplate. UCP re-verifies the
// caller, the source and the namespace mapping; the request names a source
// and carries the PUT, never authority.
type SourceIssuer interface {
	IssueSource(ctx context.Context, request kubeauthz.SourceIssueRequest) (kubeauthz.SourceIssueResponse, error)
}

// SourceIssueError is a UCP issuance refusal. Status and Code come from UCP's
// response; a transport failure is returned unwrapped instead.
type SourceIssueError struct {
	Status  int
	Code    string
	Message string
}

func (e *SourceIssueError) Error() string {
	return fmt.Sprintf("UCP refused the execution record (%d %s): %s", e.Status, e.Code, e.Message)
}

// issueReason maps an issuance error to the stable authorization reason the
// template condition reports. Errors other than a UCP refusal are unavailable.
func issueReason(err error) string {
	refusal, ok := errors.AsType[*SourceIssueError](err)
	switch {
	case !ok:
		return v1.CodeAuthorizationUnavailable
	case refusal.Code == v1.CodeExecutionRecordNotActive, refusal.Code == v1.CodeSourceDeleting,
		refusal.Code == recipes.RecipeCleanupInventoryUnavailable:
		return refusal.Code
	case refusal.Status == http.StatusForbidden || refusal.Status == http.StatusUnauthorized || refusal.Status == http.StatusBadRequest:
		return v1.CodeAuthorizationFailed
	default:
		return v1.CodeAuthorizationUnavailable
	}
}

// NewSourceIssuer returns an issuer for UCP at endpoint, UCP's base URL
// including its path base. The client must authenticate as the controller.
func NewSourceIssuer(endpoint string, client *http.Client) (SourceIssuer, error) {
	base, err := ucpEndpoint(endpoint, client)
	if err != nil {
		return nil, fmt.Errorf("source issuer %w", err)
	}
	return &httpSourceIssuer{url: base + kubeauthz.SourceIssuePath + "?api-version=" + kubeauthz.SourceIssueAPIVersion, client: client, timeout: sourceIssueTimeout}, nil
}

// sourceIssueTimeout bounds one issuance, deletion or prune request so a stalled UCP
// cannot hold a reconcile; DryRun previews then continue on the compatibility path.
const sourceIssueTimeout = 30 * time.Second

type httpSourceIssuer struct {
	url     string
	client  *http.Client
	timeout time.Duration
}

// IssueSource sends one issuance request. It is not retried here: a lost
// response may have issued a record, and the reconciler issues a new one on
// its next attempt instead of reusing an unknown outcome.
func (i *httpSourceIssuer) IssueSource(ctx context.Context, request kubeauthz.SourceIssueRequest) (kubeauthz.SourceIssueResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, i.timeout)
	defer cancel()
	var issued kubeauthz.SourceIssueResponse
	if err := postUCP(ctx, i.client, i.url, "execution record", request, &issued); err != nil {
		return kubeauthz.SourceIssueResponse{}, err
	}
	return issued, nil
}

// SourceDeleter asks UCP to advance the deletion of one terminating
// DeploymentTemplate. UCP reads the live source, revokes its work and
// deletes only outputs it recorded for that exact source; the request names
// the source and never lists outputs.
type SourceDeleter interface {
	DeleteSource(ctx context.Context, request kubeauthz.SourceDeleteRequest) (kubeauthz.SourceDeleteResponse, error)
}

// NewSourceDeleter returns a deleter for UCP at endpoint, UCP's base URL
// including its path base. The client must authenticate as the controller.
func NewSourceDeleter(endpoint string, client *http.Client) (SourceDeleter, error) {
	base, err := ucpEndpoint(endpoint, client)
	if err != nil {
		return nil, fmt.Errorf("source deleter %w", err)
	}
	return &httpSourceDeleter{url: base + kubeauthz.SourceDeletePath + "?api-version=" + kubeauthz.SourceIssueAPIVersion, client: client, timeout: sourceIssueTimeout}, nil
}

type httpSourceDeleter struct {
	url     string
	client  *http.Client
	timeout time.Duration
}

// DeleteSource advances the lifecycle one step. Only a 200 response that
// reports Released lets the controller remove its finalizer; every error,
// including 404 and a timeout, keeps it.
func (d *httpSourceDeleter) DeleteSource(ctx context.Context, request kubeauthz.SourceDeleteRequest) (kubeauthz.SourceDeleteResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, d.timeout)
	defer cancel()
	var out kubeauthz.SourceDeleteResponse
	if err := postUCP(ctx, d.client, d.url, "source deletion", request, &out); err != nil {
		return kubeauthz.SourceDeleteResponse{}, err
	}
	return out, nil
}

// SourcePruner asks UCP for the recorded outputs a live DeploymentTemplate's
// latest successful deployment no longer declares. UCP reports them and
// deletes none yet. UCP derives that set from its own inventory and records;
// the request names the source and never lists outputs.
type SourcePruner interface {
	PruneSource(ctx context.Context, request kubeauthz.SourcePruneRequest) (kubeauthz.SourcePruneResponse, error)
}

// NewSourcePruner returns a pruner for UCP at endpoint, UCP's base URL
// including its path base. The client must authenticate as the controller.
func NewSourcePruner(endpoint string, client *http.Client) (SourcePruner, error) {
	base, err := ucpEndpoint(endpoint, client)
	if err != nil {
		return nil, fmt.Errorf("source pruner %w", err)
	}
	return &httpSourcePruner{url: base + kubeauthz.SourcePrunePath + "?api-version=" + kubeauthz.SourceIssueAPIVersion, client: client, timeout: sourceIssueTimeout}, nil
}

type httpSourcePruner struct {
	url     string
	client  *http.Client
	timeout time.Duration
}

// PruneSource advances the prune one step. Only a 200 response that reports
// Pruned lets the controller drop outputs from status; every error keeps them.
func (p *httpSourcePruner) PruneSource(ctx context.Context, request kubeauthz.SourcePruneRequest) (kubeauthz.SourcePruneResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	var out kubeauthz.SourcePruneResponse
	if err := postUCP(ctx, p.client, p.url, "output prune", request, &out); err != nil {
		return kubeauthz.SourcePruneResponse{}, err
	}
	return out, nil
}

func ucpEndpoint(endpoint string, client *http.Client) (string, error) {
	base, err := url.Parse(strings.TrimSuffix(endpoint, "/"))
	if err != nil || base.Scheme == "" || base.Host == "" || base.RawQuery != "" || base.Fragment != "" {
		return "", fmt.Errorf("requires an absolute UCP endpoint")
	}
	if client == nil {
		return "", fmt.Errorf("requires an HTTP client")
	}
	return base.String(), nil
}

// postUCP sends one JSON request for subject to a controller route. A non-200
// response is a *SourceIssueError carrying UCP's error code.
func postUCP(ctx context.Context, client *http.Client, target, subject string, request, response any) error {
	body, err := json.Marshal(request)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("request %s: %w", subject, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxIssueResponseBytes+1))
	if err != nil || len(data) > maxIssueResponseBytes {
		return fmt.Errorf("read %s response: unreadable or too large", subject)
	}
	if resp.StatusCode != http.StatusOK {
		refusal := &SourceIssueError{Status: resp.StatusCode, Code: v1.CodeAuthorizationUnavailable, Message: http.StatusText(resp.StatusCode)}
		var envelope v1.ErrorResponse
		if json.Unmarshal(data, &envelope) == nil && envelope.Error != nil {
			if envelope.Error.Code != "" {
				refusal.Code = envelope.Error.Code
			}
			if envelope.Error.Message != "" {
				refusal.Message = envelope.Error.Message
			}
		}
		return refusal
	}
	if err := json.Unmarshal(data, response); err != nil {
		return fmt.Errorf("decode %s response: %w", subject, err)
	}
	return nil
}

// rawDeploymentClient sends an approved deployment PUT byte for byte.
type rawDeploymentClient interface {
	CreateOrUpdateRaw(ctx context.Context, resourceID, apiVersion string, body []byte, header http.Header) (sdkclients.Poller[sdkclients.ClientCreateOrUpdateResponse], error)
}

// sourceDeploymentPut is the exact PUT presented for issuance and then sent.
type sourceDeploymentPut struct {
	resourceID string
	body       []byte
}

func (p sourceDeploymentPut) issueRequest(source kubeauthz.SourceIssueSource) kubeauthz.SourceIssueRequest {
	return kubeauthz.SourceIssueRequest{Source: source, Request: kubeauthz.SourceIssueInput{
		Method: http.MethodPut, Path: p.resourceID, APIVersion: kubeauthz.SourceDeploymentAPIVersion,
		ContentType: "application/json", Body: p.body,
	}}
}

// recordHeader carries only the record. The record is single use, so the
// PUT never carries an attempt or envelope header.
func recordHeader(recordID string) http.Header {
	return http.Header{kubeauthz.RecordHeader: {recordID}}
}
