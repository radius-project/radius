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

package resource_test

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"
	backoff "github.com/sethvargo/go-retry"
	"github.com/stretchr/testify/require"
)

func TestTerraformCloudAzureReadinessProbe(t *testing.T) {
	for i, method := range []string{http.MethodPut, http.MethodHead, http.MethodDelete} {
		t.Run("permission propagation on "+method, func(t *testing.T) {
			t.Parallel()
			var requests []string
			denied := false
			exists := false
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests = append(requests, r.Method+" "+r.URL.Path)
				if r.Method == method && !denied {
					denied = true
					w.Header().Set("x-ms-error-code", "AuthorizationPermissionMismatch")
					w.WriteHeader(http.StatusForbidden)
					return
				}
				switch r.Method {
				case http.MethodPut:
					exists = true
					w.WriteHeader(http.StatusCreated)
				case http.MethodHead:
					if !exists {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					w.WriteHeader(http.StatusOK)
				case http.MethodDelete:
					exists = false
					w.WriteHeader(http.StatusAccepted)
				default:
					w.WriteHeader(http.StatusMethodNotAllowed)
				}
			}))
			defer server.Close()
			client, err := azblob.NewClientWithNoCredential(server.URL, &azblob.ClientOptions{
				Retry: policy.RetryOptions{MaxRetries: -1},
			})
			require.NoError(t, err)
			err = probeAzureBlobAccess(t.Context(), client, "tfstate")
			require.True(t, bloberror.HasCode(err, bloberror.AuthorizationPermissionMismatch), "probe must not pass before %s access is ready", method)
			firstRequests := len(requests)
			require.NoError(t, probeAzureBlobAccess(t.Context(), client, "tfstate"))
			path := " /tfstate/" + azureReadinessProbeKey
			expected := []string{http.MethodPut + path, http.MethodHead + path, http.MethodDelete + path}
			require.Equal(t, expected, requests[firstRequests:])
			require.Equal(t, expected[:i+1], requests[:firstRequests], "stop at the denied operation")
			require.False(t, exists, "successful readiness must remove the probe blob")
		})
	}
}

func TestTerraformCloudAzureReadinessErrors(t *testing.T) {
	type readinessCase struct {
		name       string
		err        error
		retry      bool
		credential bool
	}
	tests := []readinessCase{
		{"propagating permission", &azcore.ResponseError{StatusCode: 403, ErrorCode: "AuthorizationPermissionMismatch"}, true, false},
		{"propagating authorization", &azcore.ResponseError{StatusCode: 403, ErrorCode: "AuthorizationFailure"}, true, false},
		{"invalid authentication", &azcore.ResponseError{StatusCode: 403, ErrorCode: "AuthenticationFailed"}, false, false},
		{"unknown forbidden", &azcore.ResponseError{StatusCode: 403, ErrorCode: "do-not-log"}, false, false},
		{"not found", &azcore.ResponseError{StatusCode: 404}, false, false},
		{"invalid request", &azcore.ResponseError{StatusCode: 400}, false, false},
		{"not authenticated", &azcore.ResponseError{StatusCode: 401}, false, false},
		{"non-retryable server error", &azcore.ResponseError{StatusCode: 501}, false, false},
		{"new account DNS", &net.DNSError{IsNotFound: true, Name: "do-not-log"}, true, false},
		{"temporary DNS", &net.DNSError{IsTemporary: true}, true, false},
		{"DNS timeout", &net.DNSError{IsTimeout: true}, true, false},
		{"permanent DNS error", &net.DNSError{Err: "do-not-log"}, false, false},
		{"wrapped connection refused", &url.Error{Op: "Get", URL: "do-not-log", Err: &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}}, true, false},
		{"connection reset", &net.OpError{Op: "read", Err: syscall.ECONNRESET}, true, false},
		{"network timeout", &net.OpError{Op: "read", Err: syscall.ETIMEDOUT}, true, false},
		{"EOF", io.EOF, true, false},
		{"certificate failure", x509.UnknownAuthorityError{}, false, false},
		{"other failure", errors.New("do-not-log"), false, false},
		{"credential unavailable", azidentity.NewCredentialUnavailableError("do-not-log AADSTS700016"), true, true},
		{"wrapped credential unavailable", fmt.Errorf("probe: %w", azidentity.NewCredentialUnavailableError("do-not-log")), true, true},
		{"authentication failed", &azidentity.AuthenticationFailedError{}, true, true},
		{"canceled", fmt.Errorf("do-not-log: %w", context.Canceled), false, false},
		{"deadline", fmt.Errorf("do-not-log: %w", context.DeadlineExceeded), false, false},
	}
	for _, status := range []int{408, 429, 500, 502, 503, 504} {
		tests = append(tests, readinessCase{
			name:  fmt.Sprintf("retryable HTTP %d", status),
			err:   &azcore.ResponseError{StatusCode: status},
			retry: true,
		})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			classification := azureBlobReadinessError(tt.err)
			require.Equal(t, tt.retry, classification.retry)
			require.Equal(t, tt.credential, classification.credential)
			require.NotEmpty(t, classification.observation)
			require.NotContains(t, classification.observation, "do-not-log")
		})
	}
}

func TestTerraformCloudAzureReadinessPolling(t *testing.T) {
	t.Run("transient errors then ready", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			start := time.Now()
			attempts := 0
			err := waitForAzureBlobAccess(ctx, func(context.Context) error {
				attempts++
				switch attempts {
				case 1:
					return &net.DNSError{IsNotFound: true}
				case 2:
					return &azcore.ResponseError{StatusCode: 403, ErrorCode: "AuthorizationPermissionMismatch"}
				default:
					return nil
				}
			})
			require.NoError(t, err)
			require.Equal(t, 3, attempts)
			require.Equal(t, 10*time.Second, time.Since(start))
		})
	})
	t.Run("permanent failure is immediate and redacted", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			attempts := 0
			err := waitForAzureBlobAccess(t.Context(), func(context.Context) error {
				attempts++
				return &azcore.ResponseError{StatusCode: 400, ErrorCode: "do-not-log"}
			})
			require.ErrorContains(t, err, "HTTP 400")
			require.NotContains(t, err.Error(), "do-not-log")
			require.Equal(t, 1, attempts)
			require.Zero(t, time.Since(start))
		})
	})
	t.Run("credential failures are retried then reported with the Entra code", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			attempts := 0
			err := waitForAzureBlobAccess(ctx, func(context.Context) error {
				attempts++
				return azidentity.NewCredentialUnavailableError("do-not-log AADSTS700016")
			})
			require.ErrorContains(t, err, "credential acquisition failed (AADSTS700016)")
			require.NotContains(t, err.Error(), "do-not-log")
			// Bounded, so a real misconfiguration does not consume the whole propagation budget.
			require.Equal(t, azureCredentialRetries+1, attempts)
		})
	})
	t.Run("a transient credential failure still succeeds", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			attempts := 0
			err := waitForAzureBlobAccess(ctx, func(context.Context) error {
				attempts++
				if attempts == 1 {
					return azidentity.NewCredentialUnavailableError("do-not-log")
				}
				return nil
			})
			require.NoError(t, err)
			require.Equal(t, 2, attempts)
		})
	})
	t.Run("deadline preserves last observation", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			start := time.Now()
			attempts := 0
			err := waitForAzureBlobAccess(ctx, func(context.Context) error {
				attempts++
				return &azcore.ResponseError{StatusCode: 429}
			})
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.ErrorContains(t, err, "HTTP 429")
			require.Equal(t, 3, attempts)
			require.Equal(t, 12*time.Second, time.Since(start))
		})
	})
	for _, phase := range []string{"before probe", "between probes", "in flight"} {
		t.Run("cancellation "+phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if phase == "before probe" {
					cancel()
				} else {
					go func() {
						time.Sleep(2 * time.Second)
						cancel()
					}()
				}
				attempts := 0
				err := waitForAzureBlobAccess(ctx, func(ctx context.Context) error {
					attempts++
					if phase == "in flight" {
						<-ctx.Done()
						return fmt.Errorf("do-not-log: %w", ctx.Err())
					}
					return &azcore.ResponseError{StatusCode: 503}
				})
				require.ErrorIs(t, err, context.Canceled)
				require.NotContains(t, err.Error(), "do-not-log")
				if phase == "before probe" {
					require.Zero(t, attempts)
				} else {
					require.Equal(t, 1, attempts)
				}
			})
		})
	}
	t.Run("already expired deadline does not probe", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
			defer cancel()
			err := waitForAzureBlobAccess(ctx, func(context.Context) error {
				t.Fatal("probe must not run after deadline")
				return nil
			})
			require.ErrorIs(t, err, context.DeadlineExceeded)
		})
	})
}

func TestTerraformCloudRadiusCleanup(t *testing.T) {
	for _, status := range []int{0, 404, 403, 409} {
		t.Run(fmt.Sprintf("HTTP %d", status), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
				defer cancel()
				attempts := 0
				err := deleteRadiusAfterUpdate(ctx, func(context.Context) error {
					attempts++
					if status == 0 {
						return nil
					}
					return &azcore.ResponseError{StatusCode: status}
				})
				switch status {
				case 0, 404:
					require.NoError(t, err)
					require.Equal(t, 1, attempts)
				case 403:
					require.Error(t, err)
					require.Equal(t, 1, attempts)
				case 409:
					require.ErrorIs(t, err, context.DeadlineExceeded)
					require.ErrorContains(t, err, "409")
					require.Equal(t, 3, attempts)
				}
			})
		})
	}
	t.Run("Updating finishes before cleanup deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			attempts := 0
			err := deleteRadiusAfterUpdate(ctx, func(context.Context) error {
				attempts++
				if attempts < 3 {
					return &azcore.ResponseError{StatusCode: 409}
				}
				return nil
			})
			require.NoError(t, err)
			require.Equal(t, 3, attempts)
		})
	})
	t.Run("canceled cleanup does not delete", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := deleteRadiusAfterUpdate(ctx, func(context.Context) error {
			t.Fatal("delete must not run after cancellation")
			return nil
		})
		require.ErrorIs(t, err, context.Canceled)
	})
}

func TestTerraformCloudAzureSharedStateStorage(t *testing.T) {
	t.Parallel()
	env := func(group, account string) func(string) string {
		return func(key string) string {
			return map[string]string{azureStateResourceGroupEnv: group, azureStateAccountEnv: account}[key]
		}
	}
	t.Run("unset uses a per-run account", func(t *testing.T) {
		shared, err := azureSharedStateStorageFromEnv(env("", ""))
		require.NoError(t, err)
		require.Nil(t, shared)
	})
	for name, group := range map[string]string{
		"shortest group": "r", "group punctuation": "rg-functest_shared.1(a)", "longest group": strings.Repeat("g", 90),
		"purge prefix not at start": "rg-radtest-shared",
	} {
		t.Run(name, func(t *testing.T) {
			shared, err := azureSharedStateStorageFromEnv(env(group, "functeststate01"))
			require.NoError(t, err)
			require.Equal(t, &azureSharedStateStorage{resourceGroup: group, account: "functeststate01"}, shared)
		})
	}
	tests := []struct {
		name, group, account, message string
	}{
		{"group missing", "", "functeststate01", azureStateResourceGroupEnv + " is required"},
		{"account missing", "rg-functest", "", azureStateAccountEnv + " is required"},
		{"account uppercase", "rg-functest", "FunctestState", azureStateAccountEnv},
		{"account too short", "rg-functest", "ab", azureStateAccountEnv},
		{"account too long", "rg-functest", strings.Repeat("a", 25), azureStateAccountEnv},
		{"account URL", "rg-functest", "acct.blob.core.windows.net", azureStateAccountEnv},
		{"group with space", "rg functest", "functeststate01", azureStateResourceGroupEnv},
		{"group with slash", "rg/functest", "functeststate01", azureStateResourceGroupEnv},
		{"group ending in period", "rg-functest.", "functeststate01", azureStateResourceGroupEnv},
		{"group too long", strings.Repeat("g", 91), "functeststate01", azureStateResourceGroupEnv},
		{"group purged as radtest", "radtest-shared", "functeststate01", "scheduled purge deletes"},
		{"group purged as samplestest", "samplestest-shared", "functeststate01", "scheduled purge deletes"},
		{"group purged as tfrg", "tfrgshared", "functeststate01", "scheduled purge deletes"},
		{"group purged in other case", "RadTest-Shared", "functeststate01", "scheduled purge deletes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := azureSharedStateStorageFromEnv(env(tt.group, tt.account))
			require.ErrorContains(t, err, tt.message)
			for _, value := range []string{tt.group, tt.account} {
				if value != "" {
					require.NotContains(t, err.Error(), value, "errors must not echo configured values")
				}
			}
		})
	}
}

func TestTerraformCloudAzurePurgedResourceGroupPrefixes(t *testing.T) {
	t.Parallel()
	workflow, err := os.ReadFile("../../../../../.github/workflows/purge-azure-test-resources.yaml")
	require.NoError(t, err)
	matches := regexp.MustCompile(`=~ \^"([^"]+)"`).FindAllSubmatch(workflow, -1)
	require.NotEmpty(t, matches, "purge workflow must select resource groups by prefix")
	for _, match := range matches {
		prefix := string(match[1])
		require.True(t, azurePurgedResourceGroup.MatchString(prefix+"shared"),
			"the shared state group must not be allowed a prefix the purge deletes: %s", prefix)
	}
}

func TestTerraformCloudAzureStateContainerName(t *testing.T) {
	t.Parallel()
	script, err := os.ReadFile("../../../../../.github/scripts/purge-terraform-state-containers.sh")
	require.NoError(t, err)
	match := regexp.MustCompile(`(?m)^readonly CONTAINER_PATTERN='([^']+)'$`).FindSubmatch(script)
	require.NotNil(t, match, "purge script must declare CONTAINER_PATTERN")
	purged := regexp.MustCompile(string(match[1]))
	// Azure container names: 3 to 63 lowercase letters, digits and single hyphens.
	valid := regexp.MustCompile(`^[a-z0-9](?:[a-z0-9]|-[a-z0-9]){2,62}$`)
	first, second := azureStateContainerName(), azureStateContainerName()
	require.NotEqual(t, first, second)
	for _, name := range []string{first, second} {
		require.Regexp(t, valid, name)
		require.True(t, purged.MatchString(name), "the scheduled purge must recognize %s", name)
	}
}

// These helper tests need neither TestOptions nor cloud/Kubernetes credentials.
func TestTerraformCloudStateHelpers(t *testing.T) {
	t.Run("key identity and prefix", func(t *testing.T) {
		resource := "/planes/radius/local/resourceGroups/test/providers/Test.CloudBackend/stateResource/a"
		key := expectedCloudStateKey("e2e", "env", "app", resource)
		require.Regexp(t, `^e2e/[0-9a-f]{40}\.tfstate$`, key)
		require.Equal(t, key, expectedCloudStateKey("e2e", "ENV", "APP", strings.ToUpper(resource)))
		require.NotEqual(t, key, expectedCloudStateKey("e2e", "env", "app", resource+"b"))
		require.NotEqual(t, key, expectedCloudStateKey("e2e", "other-env", "app", resource))
		require.NotEqual(t, key, expectedCloudStateKey("e2e", "env", "other-app", resource))
		require.Equal(t, "custom/nested/"+strings.TrimPrefix(key, "e2e/"), expectedCloudStateKey("custom/nested", "env", "app", resource))
	})
	t.Run("parse without exposing state", func(t *testing.T) {
		body := []byte(`{"version":4,"lineage":"lineage-a","serial":2,"resources":[{"mode":"managed","type":"aws_s3_bucket","instances":[{"attributes":{"id":"bucket-a","tags":{"revision":"two"},"secret":"do-not-log"}}]}]}`)
		state, err := decodeCloudState(body)
		require.NoError(t, err)
		require.Equal(t, 4, state.Version)
		require.Equal(t, uint64(2), state.Serial)
		require.Equal(t, "bucket-a", state.Resources[0].Instances[0].Attributes.ID)
		require.Equal(t, "two", state.Resources[0].Instances[0].Attributes.Tags["revision"])
		_, err = decodeCloudState([]byte(`{"serial":"do-not-log"}`))
		require.EqualError(t, err, "invalid Terraform state JSON (content redacted)")
		empty, err := decodeCloudState([]byte(`{"version":4,"lineage":"lineage-a","serial":3,"resources":[]}`))
		require.NoError(t, err)
		require.Zero(t, len(empty.Resources))
		require.NotEqual(t, state.digest, empty.digest)
	})
	t.Run("bounded read", func(t *testing.T) {
		_, err := readCloudStateBody(io.NopCloser(strings.NewReader(strings.Repeat("x", 1024*1024+1))))
		require.ErrorContains(t, err, "exceeds")
	})
	t.Run("principal token errors are redacted", func(t *testing.T) {
		for _, token := range []string{"do-not-log", "header.!.signature", "header." + base64.RawURLEncoding.EncodeToString([]byte(`{"oid":"do-not-log"}`)) + ".signature"} {
			_, err := azureTokenPrincipal(token)
			require.Error(t, err)
			require.NotContains(t, err.Error(), "do-not-log")
		}
		objectID := "9e5c389d-996e-4724-a3d6-c7a9bcd2f1a8"
		payload := base64.RawURLEncoding.EncodeToString([]byte(`{"oid":"` + objectID + `"}`))
		principal, err := azureTokenPrincipal("header." + payload + ".signature")
		require.NoError(t, err)
		require.Equal(t, objectID, principal)
	})
}

func TestTerraformCloudAzureFederatedAssertion(t *testing.T) {
	t.Parallel()

	t.Run("requests a fresh token with the exchange audience", func(t *testing.T) {
		t.Parallel()
		var gotAudience, gotAuthorization string
		var calls int
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			gotAudience = r.URL.Query().Get("audience")
			gotAuthorization = r.Header.Get("Authorization")
			require.Equal(t, "keep", r.URL.Query().Get("existing"))
			_, _ = io.WriteString(w, `{"value":"fresh-token"}`)
		}))
		defer server.Close()

		assertion, err := azureFederatedAssertion(t.Context(), server.URL+"?existing=keep", "request-token")
		require.NoError(t, err)
		require.Equal(t, "fresh-token", assertion)
		require.Equal(t, azureEntraExchangeAudience, gotAudience)
		require.Equal(t, "Bearer request-token", gotAuthorization)
		require.Equal(t, 1, calls)
	})

	t.Run("each acquisition mints a new assertion", func(t *testing.T) {
		t.Parallel()
		var calls int
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			_, _ = fmt.Fprintf(w, `{"value":"token-%d"}`, calls)
		}))
		defer server.Close()

		first, err := azureFederatedAssertion(t.Context(), server.URL, "request-token")
		require.NoError(t, err)
		second, err := azureFederatedAssertion(t.Context(), server.URL, "request-token")
		require.NoError(t, err)
		require.Equal(t, "token-1", first)
		require.Equal(t, "token-2", second)
	})

	t.Run("failures are reported without leaking the response", func(t *testing.T) {
		t.Parallel()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "do-not-log")
		}))
		defer server.Close()

		_, err := azureFederatedAssertion(t.Context(), server.URL, "do-not-log")
		require.Error(t, err)
		require.Contains(t, err.Error(), "HTTP 403")
		require.NotContains(t, err.Error(), "do-not-log")
	})

	t.Run("transient failures are retried", func(t *testing.T) {
		t.Parallel()
		var calls int
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			if calls < 3 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = io.WriteString(w, `{"value":"fresh-token"}`)
		}))
		defer server.Close()

		assertion, err := azureFederatedAssertionWithBackoff(t.Context(), server.URL, "request-token",
			backoff.WithMaxRetries(2, backoff.NewConstant(time.Millisecond)))
		require.NoError(t, err)
		require.Equal(t, "fresh-token", assertion)
		require.Equal(t, 3, calls)
	})

	t.Run("the credential retries twice with 2 and 4 second waits", func(t *testing.T) {
		t.Parallel()
		var calls int
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer server.Close()

		start := time.Now()
		_, err := azureFederatedAssertion(t.Context(), server.URL, "request-token")
		require.ErrorContains(t, err, "HTTP 503")
		require.Equal(t, 3, calls)
		require.GreaterOrEqual(t, time.Since(start), 6*time.Second)
	})

	t.Run("retries stop after two", func(t *testing.T) {
		t.Parallel()
		var calls int
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer server.Close()

		_, err := azureFederatedAssertionWithBackoff(t.Context(), server.URL, "request-token",
			backoff.WithMaxRetries(2, backoff.NewConstant(time.Millisecond)))
		require.ErrorContains(t, err, "HTTP 502")
		require.Equal(t, 3, calls)
	})

	t.Run("permanent failures are not retried", func(t *testing.T) {
		t.Parallel()
		var calls int
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.WriteHeader(http.StatusForbidden)
		}))
		defer server.Close()

		_, err := azureFederatedAssertionWithBackoff(t.Context(), server.URL, "request-token",
			backoff.WithMaxRetries(2, backoff.NewConstant(time.Millisecond)))
		require.ErrorContains(t, err, "HTTP 403")
		require.Equal(t, 1, calls)
	})

	t.Run("an empty token is rejected", func(t *testing.T) {
		t.Parallel()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"value":""}`)
		}))
		defer server.Close()

		_, err := azureFederatedAssertion(t.Context(), server.URL, "request-token")
		require.ErrorContains(t, err, "contained no token")
	})

	t.Run("a malformed response is rejected without leaking the body", func(t *testing.T) {
		t.Parallel()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "do-not-log")
		}))
		defer server.Close()

		_, err := azureFederatedAssertion(t.Context(), server.URL, "request-token")
		require.Error(t, err)
		require.NotContains(t, err.Error(), "do-not-log")
	})
}

func TestTerraformCloudAzureCLIIdentity(t *testing.T) {
	t.Parallel()

	t.Run("reads the tenant and service principal", func(t *testing.T) {
		t.Parallel()
		tenant, client, err := azureCLIIdentity([]byte(`{
			"tenantId": "tenant-1",
			"user": {"name": "client-1", "type": "servicePrincipal"}
		}`))
		require.NoError(t, err)
		require.Equal(t, "tenant-1", tenant)
		require.Equal(t, "client-1", client)
	})

	t.Run("rejects a user login", func(t *testing.T) {
		t.Parallel()
		_, _, err := azureCLIIdentity([]byte(`{
			"tenantId": "tenant-1",
			"user": {"name": "someone@example.com", "type": "user"}
		}`))
		require.ErrorContains(t, err, "not a service principal")
	})

	t.Run("rejects an incomplete record", func(t *testing.T) {
		t.Parallel()
		_, _, err := azureCLIIdentity([]byte(`{"user": {"name": "", "type": "servicePrincipal"}}`))
		require.ErrorContains(t, err, "no tenant or service principal")
	})

	t.Run("a malformed record is rejected without leaking it", func(t *testing.T) {
		t.Parallel()
		_, _, err := azureCLIIdentity([]byte(`{"subscriptionId": "do-not-log"`))
		require.Error(t, err)
		require.NotContains(t, err.Error(), "do-not-log")
	})
}
