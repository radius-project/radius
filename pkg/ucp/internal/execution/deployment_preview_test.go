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
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/require"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
	pt "github.com/radius-project/radius/pkg/ucp/internal/execution/preflight/preflighttest"
)

type previewErrorBody struct {
	data   string
	closed bool
}

func (b *previewErrorBody) Read(p []byte) (int, error) {
	if b.data == "" {
		return 0, io.EOF
	}
	n := copy(p, b.data)
	b.data = b.data[n:]
	if b.data == "" {
		return n, io.ErrUnexpectedEOF
	}
	return n, nil
}

func (b *previewErrorBody) Close() error {
	b.closed = true
	return nil
}

func TestPeekBodyPreservesReadError(t *testing.T) {
	for _, limit := range []int64{4096, 10} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			body := &previewErrorBody{data: deploymentBody}
			req := deploymentRequest(t.Context(), deploymentTarget, "")
			req.Body = body
			prefix, ok := peekBody(req, limit)
			require.False(t, ok)
			require.Equal(t, deploymentBody[:min(len(deploymentBody), int(limit+1))], string(prefix))
			replayed, err := io.ReadAll(req.Body)
			require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			require.Equal(t, deploymentBody, string(replayed))
			remainder, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			require.Empty(t, remainder, "captured error is returned only once")
			require.NoError(t, req.Body.Close())
			require.True(t, body.closed)
		})
	}
}

func TestDeploymentPreviewPreservesTransferError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, err := io.Copy(io.Discard, req.Body)
		if err != nil {
			http.Error(w, "incomplete body", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun} {
		t.Run(string(mode), func(t *testing.T) {
			_, runtime := deploymentRuntime(t)
			runtime.options.ComponentMode = mode
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPut,
				server.URL+deploymentTarget+"?api-version="+deploymentAPIVersion,
				&previewErrorBody{data: deploymentBody})
			require.NoError(t, err)
			out, response := runtime.BindProxyRequest(req, req.URL.EscapedPath())
			require.Nil(t, response)
			require.EqualValues(t, 0, out.ContentLength, "unknown body length uses chunked transfer")
			res, err := server.Client().Do(out)
			if res != nil {
				require.NoError(t, res.Body.Close())
			}
			require.ErrorIs(t, err, io.ErrUnexpectedEOF, "transfer must fail, response=%v", res)
		})
	}
}

// dryRun reports the result enforce would return for the checks it makes
// before issuing, and forwards the request unchanged without preflight.
func TestDeploymentApprovalDryRunReportsBindingChecks(t *testing.T) {
	for _, tc := range []struct {
		name    string
		change  func(*authorityFixture, *Runtime, *http.Request) string
		code    string
		enforce int
	}{
		{"owner is not the submitter", func(_ *authorityFixture, r *Runtime, req *http.Request) string {
			r.options.Router = &routerFake{owners: map[string]string{"microsoft.resources/deployments": testOwner}}
			return req.URL.EscapedPath()
		}, v1.CodeGrantScopeExceeded, http.StatusForbidden},
		{"noncanonical escaped path", func(_ *authorityFixture, _ *Runtime, req *http.Request) string {
			return strings.Replace(req.URL.EscapedPath(), "/deployments/app", "/deployments/%61pp", 1)
		}, v1.CodeOperationInputMismatch, http.StatusConflict},
		{"extra query", func(_ *authorityFixture, _ *Runtime, req *http.Request) string {
			req.URL.RawQuery += "&x=y"
			return req.URL.EscapedPath()
		}, v1.CodeOperationInputMismatch, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, mode := range []authz.Mode{authz.ModeEnforce, authz.ModeDryRun} {
				f, r := deploymentRuntime(t)
				r.options.ComponentMode = mode
				var logs []string
				ctx := logr.NewContext(requestHeaderContext(t, t.Context(), "alice"), funcr.NewJSON(func(entry string) { logs = append(logs, entry) }, funcr.Options{}))
				req := deploymentRequest(ctx, deploymentTarget, deploymentBody)
				escaped := tc.change(f, r, req)
				out, response := r.BindProxyRequest(req, escaped)
				require.Zero(t, f.evaluations, "%s: nothing is preflighted", mode)
				if mode == authz.ModeEnforce {
					requireHTTPCode(t, applyResponse(t, response), tc.enforce, tc.code)
					continue
				}

				require.Nil(t, response)
				require.Same(t, req, out)
				forwarded, err := io.ReadAll(out.Body)
				require.NoError(t, err)
				require.Equal(t, deploymentBody, string(forwarded))
				require.Empty(t, storedRecords(t, f.store))
				joined := strings.Join(logs, "\n")
				require.Contains(t, joined, `"wouldIssue":false`)
				require.Contains(t, joined, `"code":"`+tc.code+`"`)
			}
		})
	}
}

func TestDeploymentApprovalRegisteredVersions(t *testing.T) {
	for _, version := range []string{"2020-10-01", "2022-09-01", "2025-04-01"} {
		for _, mode := range []authz.Mode{authz.ModeEnforce, authz.ModeDryRun} {
			t.Run(version+"/"+string(mode), func(t *testing.T) {
				f, r := deploymentRuntime(t)
				server := pfEngine(t, pfOperations, nil)
				r.options.Work = pfResolver(t, server, *f.now)
				r.options.ComponentMode = mode
				var logs []string
				ctx := logr.NewContext(requestHeaderContext(t, t.Context(), "alice"), funcr.NewJSON(func(entry string) { logs = append(logs, entry) }, funcr.Options{}))
				body := pfBody("s1")
				req := pfRequest(body).WithContext(ctx)
				req.URL.RawQuery = "api-version=" + version
				out, response := bindProxy(r, req)
				supported := version == "2020-10-01"
				if mode == authz.ModeEnforce {
					if supported {
						require.Nil(t, response)
						require.NotNil(t, routedOp(out))
						require.Len(t, storedRecords(t, f.store), 1)
					} else {
						require.Nil(t, out)
						w := applyResponse(t, response)
						requireHTTPCode(t, w, http.StatusBadRequest, v1.CodeInvalid)
						require.Contains(t, w.Body.String(), "api-version=2020-10-01")
					}

				} else {
					require.Nil(t, response)
					require.Same(t, req, out)
					require.Nil(t, routedOp(out))
					forwarded, err := io.ReadAll(out.Body)
					require.NoError(t, err)
					require.Equal(t, body, forwarded)
					joined := strings.Join(logs, "\n")
					if supported {
						require.Contains(t, joined, `"wouldIssue":true`)
					} else {
						require.Contains(t, joined, `"wouldIssue":false`)
						require.Contains(t, joined, `"code":"`+v1.CodeInvalid+`"`)
					}
				}
				if supported {
					require.Len(t, server.Requests(), 1)
				} else {
					require.Empty(t, server.Requests(), "version rejection never calls preflight")
				}
				if !supported || mode == authz.ModeDryRun {
					require.Empty(t, storedRecords(t, f.store))
				}
			})
		}
	}
}

func TestDeploymentApprovalRejectsUnresolvedSecretWriteTypes(t *testing.T) {
	for _, resource := range []struct {
		typ        string
		properties string
		refPath    string
		secret     string
		blocked    bool
	}{
		{"Applications.Core/gateways", `{"tls":{"certificateFrom":"` + pfSecret + `"}}`, "properties.tls.certificateFrom", pfSecret, true},
		{"Radius.Core/bicepSettings", `{"registryAuthentications":{"registry.example":{"basicAuthSecretId":"` + pfScope + `/providers/Radius.Security/secrets/registry"}}}`, "properties.registryAuthentications['registry.example'].basicAuthSecretId", pfScope + "/providers/Radius.Security/secrets/registry", true},
		{"Radius.Core/terraformSettings", `{"terraformrc":{"credentials":{"registry.example":{"secret":"` + pfScope + `/providers/Radius.Security/secrets/registry"}}}}`, "properties.terraformrc.credentials['registry.example'].secret", pfScope + "/providers/Radius.Security/secrets/registry", true},
		{"Applications.Core/containers", `{}`, "", "", false},
	} {
		for _, shape := range []string{"property", "no reported property", "nested mixed case"} {
			for _, mode := range []authz.Mode{authz.ModeEnforce, authz.ModeDryRun} {
				t.Run(resource.typ+"/"+shape+"/"+string(mode), func(t *testing.T) {
					f, r := deploymentRuntime(t)
					r.options.ComponentMode = mode
					typ := resource.typ
					if shape == "nested mixed case" {
						typ = strings.ToUpper(typ)
					}
					target := pfScope + "/providers/" + typ + "/example"
					write := pt.Op(preflight.KindWrite, target)
					if shape != "no reported property" && resource.secret != "" {
						write.References = []pt.Reference{pt.Prop(resource.refPath, resource.secret)}
					}
					ops := pfOperations()
					if shape == "nested mixed case" {
						nested := pt.Op(preflight.KindNestedDeployment, pfScope+"/providers/Microsoft.Resources/deployments/settings")
						nested.Children = []pt.Operation{write}
						ops = append(ops, nested)
					} else {
						ops = append(ops, write)
					}
					server := pfEngine(t, func() []pt.Operation { return ops }, nil)
					r.options.Work = pfResolver(t, server, *f.now)
					var logs []string
					ctx := logr.NewContext(requestHeaderContext(t, t.Context(), "alice"), funcr.NewJSON(func(entry string) { logs = append(logs, entry) }, funcr.Options{}))
					body := fmt.Sprintf(`{"properties":{"mode":"Incremental","template":{"resources":[{"type":%q,"apiVersion":"2023-10-01-preview","name":"example","properties":%s}]}}}`, typ, resource.properties)
					req := pfRequest([]byte(body)).WithContext(ctx)
					out, response := bindProxy(r, req)
					require.Len(t, server.Requests(), 1, "the concrete expansion reached admission")
					if mode == authz.ModeEnforce {
						if resource.blocked {
							require.Nil(t, out)
							w := applyResponse(t, response)
							requireHTTPCode(t, w, http.StatusBadRequest, v1.CodeInvalid)
							require.Contains(t, w.Body.String(), ErrUnboundCredentialWrite.Error())
							require.NotContains(t, w.Body.String(), resource.secret)
						} else {
							require.Nil(t, response)
							require.NotNil(t, routedOp(out))
						}
					} else {
						require.Nil(t, response)
						require.Same(t, req, out)
						require.Nil(t, routedOp(out))
						forwarded, err := io.ReadAll(out.Body)
						require.NoError(t, err)
						require.Equal(t, body, string(forwarded))
						joined := strings.Join(logs, "\n")
						if resource.blocked {
							require.Contains(t, joined, `"wouldIssue":false`)
							require.Contains(t, joined, `"code":"`+v1.CodeInvalid+`"`)
						} else {
							require.Contains(t, joined, `"wouldIssue":true`)
						}
					}
					for _, kind := range []string{model.RecordType, model.OperationType, deploymentApprovalType} {
						count := 0
						require.NoError(t, f.store.each(t.Context(), kind, func(database.Object) error {
							count++
							return nil
						}))
						if resource.blocked || mode == authz.ModeDryRun {
							require.Zero(t, count, "no %s is persisted", kind)
						} else {
							require.Equal(t, 1, count, kind)
						}
					}
				})
			}
		}
	}
}
