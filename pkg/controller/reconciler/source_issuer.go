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
	case refusal.Code == v1.CodeExecutionRecordNotActive:
		return v1.CodeExecutionRecordNotActive
	case refusal.Status == http.StatusForbidden || refusal.Status == http.StatusUnauthorized || refusal.Status == http.StatusBadRequest:
		return v1.CodeAuthorizationFailed
	default:
		return v1.CodeAuthorizationUnavailable
	}
}

// NewSourceIssuer returns an issuer for UCP at endpoint, UCP's base URL
// including its path base. The client must authenticate as the controller.
func NewSourceIssuer(endpoint string, client *http.Client) (SourceIssuer, error) {
	base, err := url.Parse(strings.TrimSuffix(endpoint, "/"))
	if err != nil || base.Scheme == "" || base.Host == "" || base.RawQuery != "" || base.Fragment != "" {
		return nil, fmt.Errorf("source issuer requires an absolute UCP endpoint")
	}
	if client == nil {
		return nil, fmt.Errorf("source issuer requires an HTTP client")
	}
	return &httpSourceIssuer{url: base.String() + kubeauthz.SourceIssuePath + "?api-version=" + kubeauthz.SourceIssueAPIVersion, client: client, timeout: sourceIssueTimeout}, nil
}

// sourceIssueTimeout bounds one issuance request so a stalled UCP cannot hold
// a reconcile; DryRun previews then continue on the compatibility path.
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
	body, err := json.Marshal(request)
	if err != nil {
		return kubeauthz.SourceIssueResponse{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, i.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, i.url, bytes.NewReader(body))
	if err != nil {
		return kubeauthz.SourceIssueResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := i.client.Do(req)
	if err != nil {
		return kubeauthz.SourceIssueResponse{}, fmt.Errorf("request execution record: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxIssueResponseBytes+1))
	if err != nil || len(data) > maxIssueResponseBytes {
		return kubeauthz.SourceIssueResponse{}, fmt.Errorf("read execution record response: unreadable or too large")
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
		return kubeauthz.SourceIssueResponse{}, refusal
	}
	var issued kubeauthz.SourceIssueResponse
	if err := json.Unmarshal(data, &issued); err != nil {
		return kubeauthz.SourceIssueResponse{}, fmt.Errorf("decode execution record response: %w", err)
	}
	return issued, nil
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
