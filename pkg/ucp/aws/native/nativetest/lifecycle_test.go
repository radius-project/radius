/*
Copyright 2023 The Radius Authors.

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

package nativetest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	awsretry "github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativefake"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

// errFailNow stops a Lifecycle run that fakeTB failed, as testing.T's FailNow does.
var errFailNow = errors.New("FailNow")

// fakeTB is a testing.TB that records failures and cleanups instead of failing the real test, so a test can check
// what a failed Lifecycle run leaves behind.
type fakeTB struct {
	testing.TB
	ctx      context.Context
	cancel   context.CancelFunc
	failed   bool
	errors   []string
	cleanups []func()
}

func newFakeTB(t *testing.T) *fakeTB {
	ctx, cancel := context.WithCancel(t.Context())
	return &fakeTB{TB: t, ctx: ctx, cancel: cancel}
}

func (f *fakeTB) Helper()                           {}
func (f *fakeTB) Context() context.Context          { return f.ctx }
func (f *fakeTB) Failed() bool                      { return f.failed }
func (f *fakeTB) Cleanup(fn func())                 { f.cleanups = append(f.cleanups, fn) }
func (f *fakeTB) Logf(format string, args ...any)   {}
func (f *fakeTB) Fatalf(format string, args ...any) { f.Errorf(format, args...); f.FailNow() }
func (f *fakeTB) FailNow()                          { f.failed = true; panic(errFailNow) }

func (f *fakeTB) Errorf(format string, args ...any) {
	f.failed = true
	f.errors = append(f.errors, fmt.Sprintf(format, args...))
}

// run runs fn as a test body, then cancels the context and runs the cleanups last first, as the testing package does.
func (f *fakeTB) run(fn func()) {
	func() {
		defer func() {
			if r := recover(); r != nil && r != errFailNow {
				panic(r)
			}
		}()
		fn()
	}()
	f.cancel()
	for _, cleanup := range slices.Backward(f.cleanups) {
		cleanup()
	}
}

// doneOnDelete reports every delete as done at once, though AWS still has the resource.
type doneOnDelete struct {
	*nativefake.Handler
}

func (d doneOnDelete) Progress(ctx context.Context, scope cloudresource.Scope, identifier string, op native.Operation) (native.Progress, error) {
	if op == native.OperationDelete {
		return native.Progress{Done: true}, nil
	}
	return d.Handler.Progress(ctx, scope, identifier, op)
}

// createFails makes Create return its identifier with err, after the create reached AWS, or before it when reached is
// false, as a handler does for a create AWS applied partly or rejected.
type createFails struct {
	*nativefake.Handler
	err     error
	reached bool
}

func (c createFails) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	if c.reached {
		if _, err := c.Handler.Create(ctx, request); err != nil {
			return "", err
		}
	}
	return "app", c.err
}

// showsLate reads as not found for the first hidden Read, Progress, and Delete calls, though AWS has the resource, as
// AWS's reads of a new resource can lag its create.
type showsLate struct {
	*nativefake.Handler
	hidden *int
}

func (s showsLate) stillHidden() bool {
	if *s.hidden == 0 {
		return false
	}
	*s.hidden--
	return true
}

func (s showsLate) Read(ctx context.Context, scope cloudresource.Scope, identifier string) (map[string]any, error) {
	if s.stillHidden() {
		return nil, native.ErrNotFound
	}
	return s.Handler.Read(ctx, scope, identifier)
}

func (s showsLate) Progress(ctx context.Context, scope cloudresource.Scope, identifier string, op native.Operation) (native.Progress, error) {
	if s.stillHidden() {
		return native.Progress{}, native.ErrNotFound
	}
	return s.Handler.Progress(ctx, scope, identifier, op)
}

func (s showsLate) Delete(ctx context.Context, scope cloudresource.Scope, identifier string) error {
	if s.stillHidden() {
		return native.ErrNotFound
	}
	return s.Handler.Delete(ctx, scope, identifier)
}

// tokenDeleteShowsLate sends a delete token, and its first hidden DeleteWithToken calls find no resource though AWS has
// it, as AWS's reads of a new resource can lag its create. It counts DeleteToken calls and records each delete's token.
type tokenDeleteShowsLate struct {
	native.Handler
	hidden   *int
	prepared *int
	tokens   *[]string
}

func (d tokenDeleteShowsLate) DeleteToken(ctx context.Context, scope cloudresource.Scope, identifier string) (string, error) {
	*d.prepared++
	return d.Handler.(native.DeletePreparer).DeleteToken(ctx, scope, identifier)
}

func (d tokenDeleteShowsLate) DeleteWithToken(ctx context.Context, scope cloudresource.Scope, identifier string, token string) error {
	*d.tokens = append(*d.tokens, token)
	if *d.hidden > 0 {
		*d.hidden--
		return native.ErrNotFound
	}
	return d.Handler.(native.DeletePreparer).DeleteWithToken(ctx, scope, identifier, token)
}

// firstDeleteFails reports the first delete as failed while AWS is still deleting the resource.
type firstDeleteFails struct {
	*nativefake.Handler
	failed *bool
}

func (d firstDeleteFails) Progress(ctx context.Context, scope cloudresource.Scope, identifier string, op native.Operation) (native.Progress, error) {
	if op == native.OperationDelete && !*d.failed {
		*d.failed = true
		return native.Progress{Done: true, Failure: &native.Failure{Message: "AWS reported the delete as failed"}}, nil
	}
	return d.Handler.Progress(ctx, scope, identifier, op)
}

func Test_Lifecycle_Cleanup(t *testing.T) {
	const typeName = "AWS::Test::Recorded"
	newRun := func(t *testing.T, recording bool) (Lifecycle, *nativefake.Handler, *awsfake.CloudControl) {
		file := filepath.Join(t.TempDir(), "cassette.json")
		if recording {
			t.Setenv(awsreplay.RecordEnv, "1")
		} else {
			t.Setenv(awsreplay.RecordEnv, "")
			require.NoError(t, os.WriteFile(file, []byte(`{"source": "recorded", "interactions": []}`), 0o600))
		}
		store := awsfake.NewCloudControl()
		store.Identifiers[typeName] = "Name"
		h := nativefake.New(typeName, store)
		l := Lifecycle{Handler: h, Session: awsreplay.New(t, file), Properties: map[string]any{"Name": "app"}, Poll: time.Millisecond, settle: 50 * time.Millisecond}
		return l, h, store
	}
	deletes := func(h *nativefake.Handler) int {
		n := 0
		for _, c := range h.Calls() {
			if c.Method == "Delete" {
				n++
			}
		}
		return n
	}

	t.Run("a failed recording deletes the resource in cleanup", func(t *testing.T) {
		l, h, store := newRun(t, true)
		f := newFakeTB(t)
		l.Between = func() { f.Fatalf("boom") }
		f.run(func() { l.Run(f) })
		require.True(t, f.failed)
		require.Equal(t, 1, deletes(h))
		require.Zero(t, store.Count(typeName))
	})

	t.Run("a partly applied create is deleted in cleanup", func(t *testing.T) {
		// A client fault after the SDK retried the create, whose earlier attempt may have made the resource.
		var exists *smithy.OperationError
		require.ErrorAs(t, nativefake.ClientError("AlreadyExistsFault", "already exists"), &exists)
		retried := &smithy.OperationError{ServiceID: exists.ServiceID, OperationName: exists.OperationName, Err: &awsretry.MaxAttemptsError{Attempt: 3, Err: exists.Err}}
		for _, err := range []error{&native.Failure{Message: "partly applied", Outcome: native.OutcomePartial}, errors.New("the response was lost"), retried} {
			l, h, store := newRun(t, true)
			l.Handler = createFails{Handler: h, err: err, reached: true}
			f := newFakeTB(t)
			f.run(func() { l.Run(f) })
			require.True(t, f.failed)
			require.Equal(t, 1, deletes(h), err.Error())
			require.Zero(t, store.Count(typeName), err.Error())
		}
	})

	t.Run("a rejected create leaves a resource of the same name alone", func(t *testing.T) {
		for _, err := range []error{&native.Failure{Message: "already exists", ClientError: true, Outcome: native.OutcomeRejected}, nativefake.ClientError("AlreadyExistsFault", "already exists")} {
			l, h, store := newRun(t, true)
			store.Put(typeName, "app", map[string]any{"Name": "app"})
			l.Handler = createFails{Handler: h, err: err}
			f := newFakeTB(t)
			f.run(func() { l.Run(f) })
			require.True(t, f.failed)
			require.Empty(t, f.cleanups, err.Error())
			require.Zero(t, deletes(h), err.Error())
			require.Equal(t, 1, store.Count(typeName), err.Error())
		}
	})

	t.Run("SkipDelete leaves a partly applied create", func(t *testing.T) {
		l, h, store := newRun(t, true)
		l.SkipDelete = true
		l.Handler = createFails{Handler: h, err: &native.Failure{Message: "partly applied", Outcome: native.OutcomePartial}, reached: true}
		f := newFakeTB(t)
		f.run(func() { l.Run(f) })
		require.Empty(t, f.cleanups)
		require.Equal(t, 1, store.Count(typeName))
	})

	t.Run("a delete AWS reports as failed while still deleting is waited for, not sent again", func(t *testing.T) {
		l, h, store := newRun(t, true)
		failed := false
		l.Handler = firstDeleteFails{Handler: h, failed: &failed}
		f := newFakeTB(t)
		f.run(func() { l.Run(f) })
		require.True(t, f.failed)
		require.Len(t, f.errors, 1, f.errors)
		require.Equal(t, 1, deletes(h))
		require.Zero(t, store.Count(typeName))
	})

	t.Run("a delete AWS stopped is sent again with the same token", func(t *testing.T) {
		l, h, store := newRun(t, true)
		h.Failures[native.OperationDelete] = &native.Failure{Message: "the final snapshot failed"}
		l.Handler = h.DeleteTokens()
		f := newFakeTB(t)
		l.Between = func() { f.Cleanup(func() { delete(h.Failures, native.OperationDelete) }) }
		f.run(func() { l.Run(f) })
		require.True(t, f.failed)
		require.Len(t, f.errors, 1, f.errors)
		require.Equal(t, 2, deletes(h))
		require.Equal(t, 1, h.Copies(), "the second delete reuses the first one's token")
		require.Zero(t, store.Count(typeName))
	})

	t.Run("a delete that finds nothing is sent again with the same token", func(t *testing.T) {
		l, h, store := newRun(t, true)
		hidden, prepared, tokens := 3, 0, []string{}
		l.Handler = tokenDeleteShowsLate{Handler: h.DeleteTokens(), hidden: &hidden, prepared: &prepared, tokens: &tokens}
		l.settle = time.Minute
		f := newFakeTB(t)
		l.Between = func() { f.Fatalf("boom") }
		f.run(func() { l.Run(f) })
		require.Len(t, f.errors, 1, f.errors)
		require.Equal(t, 1, prepared, "cleanup gets one delete token")
		require.Len(t, tokens, 4)
		for _, token := range tokens {
			require.Equal(t, tokens[0], token, "every delete sends the first one's token")
		}
		require.Equal(t, 1, h.Copies())
		require.Zero(t, store.Count(typeName))
	})

	t.Run("a successful recording deletes once", func(t *testing.T) {
		l, h, store := newRun(t, true)
		f := newFakeTB(t)
		f.run(func() { l.Run(f) })
		require.False(t, f.failed, f.errors)
		require.Equal(t, 1, deletes(h))
		require.Zero(t, store.Count(typeName))
	})

	t.Run("a cleanup delete that fails says so", func(t *testing.T) {
		l, h, store := newRun(t, true)
		f := newFakeTB(t)
		l.Between = func() {
			h.Errors["Delete"] = errors.New("throttled")
			f.Fatalf("boom")
		}
		f.run(func() { l.Run(f) })
		require.Len(t, f.errors, 2)
		require.Contains(t, f.errors[1], "failed to delete app after the recording failed")
		require.Equal(t, 1, store.Count(typeName))
	})

	t.Run("a cleanup delete that AWS reports as failed says so", func(t *testing.T) {
		l, h, _ := newRun(t, true)
		f := newFakeTB(t)
		l.Between = func() {
			h.Failures[native.OperationDelete] = &native.Failure{Message: "the cluster has deletion protection"}
			f.Fatalf("boom")
		}
		f.run(func() { l.Run(f) })
		require.Len(t, f.errors, 2)
		require.Contains(t, f.errors[1], "deletion protection")
	})

	t.Run("a cleanup that can't read the delete's progress says so", func(t *testing.T) {
		l, h, _ := newRun(t, true)
		f := newFakeTB(t)
		l.Between = func() {
			h.Errors["Progress"] = errors.New("unavailable")
			f.Fatalf("boom")
		}
		f.run(func() { l.Run(f) })
		require.Len(t, f.errors, 2)
		require.Contains(t, f.errors[1], "unavailable")
		require.Equal(t, 15*time.Second, Lifecycle{}.poll(), "the default poll interval")
	})

	t.Run("a resource AWS shows late is still deleted in cleanup", func(t *testing.T) {
		l, h, store := newRun(t, true)
		hidden := 3
		l.Handler = showsLate{Handler: h, hidden: &hidden}
		f := newFakeTB(t)
		f.run(func() { l.Run(f) })
		require.Len(t, f.errors, 1, "only the create's progress read fails")
		require.Zero(t, hidden)
		require.Zero(t, store.Count(typeName))
	})

	t.Run("a create that made nothing ends cleanup after the settle time", func(t *testing.T) {
		l, h, store := newRun(t, true)
		l.Handler = createFails{Handler: h, err: errors.New("the response was lost")}
		f := newFakeTB(t)
		start := time.Now()
		f.run(func() { l.Run(f) })
		elapsed := time.Since(start)
		require.Len(t, f.errors, 1, f.errors)
		require.Greater(t, deletes(h), 1, "cleanup checks again before it concludes there is nothing")
		require.GreaterOrEqual(t, elapsed, l.settle)
		require.Less(t, elapsed, l.settle+5*time.Second)
		require.Zero(t, store.Count(typeName))
		require.Equal(t, cleanupSettle, Lifecycle{}.settleTime(), "the default settle time")
	})

	t.Run("a cleanup delete AWS reports as done while it still has the resource says so", func(t *testing.T) {
		l, h, store := newRun(t, true)
		l.Handler = doneOnDelete{h}
		f := newFakeTB(t)
		l.Between = func() { f.Fatalf("boom") }
		f.run(func() { l.Run(f) })
		require.Len(t, f.errors, 2)
		require.Contains(t, f.errors[1], "AWS still has the resource")
		require.Equal(t, 1, deletes(h))
		require.Equal(t, 1, store.Count(typeName))
	})

	t.Run("the cleanup stops at its bound", func(t *testing.T) {
		l, _, _ := newRun(t, true)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := l.Handler.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(awsreplay.Region), Properties: l.Properties, ClientToken: "token"})
		require.NoError(t, err)
		require.ErrorIs(t, l.cleanup(ctx, "missing", false, ""), context.Canceled, "a cleanup that ends before the settle time doesn't conclude there is nothing")
		require.ErrorIs(t, l.cleanup(ctx, "app", false, ""), context.Canceled)
	})

	t.Run("a cleanup whose bound ends while it waits past the settle time says so", func(t *testing.T) {
		l, _, _ := newRun(t, true)
		l.Poll = 100 * time.Millisecond
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()
		require.ErrorIs(t, l.cleanup(ctx, "missing", false, ""), context.DeadlineExceeded)
	})

	t.Run("SkipDelete leaves the resource", func(t *testing.T) {
		l, h, store := newRun(t, true)
		l.SkipDelete = true
		f := newFakeTB(t)
		l.Between = func() { f.Fatalf("boom") }
		f.run(func() { l.Run(f) })
		require.Zero(t, deletes(h))
		require.Equal(t, 1, store.Count(typeName))
	})

	t.Run("a replay registers no cleanup", func(t *testing.T) {
		l, h, _ := newRun(t, false)
		f := newFakeTB(t)
		l.Between = func() { f.Fatalf("boom") }
		f.run(func() { l.Run(f) })
		require.Empty(t, f.cleanups)
		require.Zero(t, deletes(h))
	})
}

// Test_Lifecycle_ReadTypes checks that a replay fails when Read returns a value whose type doesn't match the schema of
// a hand-written type, as it does for a native one.
func Test_Lifecycle_ReadTypes(t *testing.T) {
	const typeName = "AWS::Chime::VoiceConnectorTermination"
	t.Setenv(awsreplay.RecordEnv, "")
	file := filepath.Join(t.TempDir(), "cassette.json")
	require.NoError(t, os.WriteFile(file, []byte(`{"source": "recorded", "interactions": []}`), 0o600))
	store := awsfake.NewCloudControl()
	store.Identifiers[typeName] = "VoiceConnectorId"
	h := nativefake.New(typeName, store)
	l := Lifecycle{Handler: h, Session: awsreplay.New(t, file), Poll: time.Millisecond}

	store.Put(typeName, "vc1", map[string]any{"VoiceConnectorId": "vc1", "Termination": map[string]any{"CpsLimit": 1}})
	l.read(t, t.Context(), "vc1")

	store.Put(typeName, "vc1", map[string]any{"VoiceConnectorId": "vc1", "Termination": map[string]any{"CpsLimit": "one"}})
	f := newFakeTB(t)
	f.run(func() { l.read(f, f.Context(), "vc1") })
	require.True(t, f.failed, "Termination.CpsLimit is an integer in the hand-written schema")
}

// stsHandler is a handler of AWS::SES::EmailIdentityPolicy whose every method calls STS GetCallerIdentity through
// the session's config, so a test sees which credentials each phase of a Lifecycle runs with.
type stsHandler struct {
	api     *sts.Client
	methods []string
}

func (h *stsHandler) call(ctx context.Context, method string) error {
	h.methods = append(h.methods, method)
	_, err := h.api.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	return err
}

func (h *stsHandler) TypeName() string        { return "AWS::SES::EmailIdentityPolicy" }
func (h *stsHandler) Options() native.Options { return native.Options{} }

func (h *stsHandler) Read(ctx context.Context, scope cloudresource.Scope, identifier string) (map[string]any, error) {
	return map[string]any{"EmailIdentity": "a@example.com", "PolicyName": "p", "Policy": "{}"}, h.call(ctx, "Read")
}

func (h *stsHandler) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	return "a@example.com|p", h.call(ctx, "Create")
}

func (h *stsHandler) Update(ctx context.Context, request native.UpdateRequest) error {
	return h.call(ctx, "Update")
}

func (h *stsHandler) Delete(ctx context.Context, scope cloudresource.Scope, identifier string) error {
	return h.call(ctx, "Delete")
}

func (h *stsHandler) List(ctx context.Context, scope cloudresource.Scope) ([]native.Resource, error) {
	return nil, h.call(ctx, "List")
}

func (h *stsHandler) Progress(ctx context.Context, scope cloudresource.Scope, identifier string, op native.Operation) (native.Progress, error) {
	if err := h.call(ctx, "Progress "+string(op)); err != nil || op != native.OperationDelete {
		return native.Progress{Done: true}, err
	}
	return native.Progress{}, native.ErrNotFound
}

// Test_Lifecycle_Scopes records a lifecycle against a fake AWS, and checks that each phase calls AWS with credentials
// that allow only what the schema lists for it, and that Between calls AWS as the recording identity.
func Test_Lifecycle_Scopes(t *testing.T) {
	var mu sync.Mutex
	var keys []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(b))
		w.Header().Set("Content-Type", "text/xml")
		if form.Get("Action") == "GetFederationToken" {
			// The phase is the one change the policy allows, or read.
			phase := "READ"
			for _, op := range []string{"CREATE", "UPDATE", "DELETE"} {
				if strings.Contains(form.Get("Policy"), "ses:"+strings.ToUpper(op[:1])+strings.ToLower(op[1:])+"EmailIdentityPolicy") {
					phase = op
				}
			}
			_, _ = fmt.Fprintf(w, `<GetFederationTokenResponse><GetFederationTokenResult><Credentials><AccessKeyId>ASIA%s</AccessKeyId>`+
				`<SecretAccessKey>s</SecretAccessKey><SessionToken>t</SessionToken><Expiration>2099-01-01T00:00:00Z</Expiration></Credentials>`+
				`<FederatedUser><Arn>arn:aws:sts::999988887777:federated-user/radius-recording</Arn><FederatedUserId>999988887777:radius-recording</FederatedUserId></FederatedUser>`+
				`</GetFederationTokenResult></GetFederationTokenResponse>`, phase)
			return
		}
		key, _, _ := strings.Cut(strings.TrimPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential="), "/")
		mu.Lock()
		keys = append(keys, key)
		mu.Unlock()
		_, _ = w.Write([]byte(`<GetCallerIdentityResponse><GetCallerIdentityResult><Arn>arn:aws:iam::999988887777:user/me</Arn>` +
			`<UserId>AIDAME</UserId><Account>999988887777</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`))
	}))
	defer server.Close()
	for name, value := range map[string]string{
		awsreplay.RecordEnv: "1", awsreplay.RoleEnv: "", "AWS_ENDPOINT_URL": server.URL, "AWS_ACCESS_KEY_ID": "AKIABASE",
		"AWS_SECRET_ACCESS_KEY": "secret", "AWS_SESSION_TOKEN": "", "AWS_PROFILE": "",
		"AWS_CONFIG_FILE": filepath.Join(t.TempDir(), "none"), "AWS_SHARED_CREDENTIALS_FILE": filepath.Join(t.TempDir(), "none"),
	} {
		t.Setenv(name, value)
	}

	s := awsreplay.New(t, filepath.Join(t.TempDir(), "cassette.json"))
	h := &stsHandler{api: sts.NewFromConfig(s.Config(t.Context()))}
	properties := map[string]any{"EmailIdentity": "a@example.com", "PolicyName": "p", "Policy": "{}"}
	Lifecycle{
		Handler: h, Session: s, Properties: properties, Update: properties, Poll: time.Millisecond,
		Between: func() { require.NoError(t, h.call(t.Context(), "Between")) },
	}.Run(t)

	got := []string{}
	for i, method := range h.methods {
		got = append(got, method+" "+keys[i+1])
	}
	require.Equal(t, []string{
		"Create ASIACREATE", "Progress CREATE ASIACREATE", "Read ASIAREAD", "Between AKIABASE",
		"Update ASIAUPDATE", "Progress UPDATE ASIAUPDATE", "Read ASIAREAD",
		"Delete ASIADELETE", "Progress DELETE ASIADELETE",
	}, got, "the first call is Config's read of the recording identity")
}

// lateHandler is a fake handler whose create progress doesn't find the resource for its first misses reads, as AWS
// may not show a new resource at once.
type lateHandler struct {
	*nativefake.Handler
	misses int
	reads  *int
}

func (h lateHandler) Progress(ctx context.Context, scope cloudresource.Scope, identifier string, op native.Operation) (native.Progress, error) {
	if op == native.OperationCreate {
		*h.reads++
		if *h.reads <= h.misses {
			return native.Progress{}, native.ErrNotFound
		}
	}
	return h.Handler.Progress(ctx, scope, identifier, op)
}

// Test_Lifecycle_CreateVisibility checks that a lifecycle reads a create's progress again while the handler's
// CreateVisibility says AWS may not show the resource yet, and fails once that window passes.
func Test_Lifecycle_CreateVisibility(t *testing.T) {
	const typeName = "AWS::Test::Late"
	run := func(t *testing.T, misses int, window time.Duration) (*fakeTB, int) {
		t.Setenv(awsreplay.RecordEnv, "")
		file := filepath.Join(t.TempDir(), "cassette.json")
		require.NoError(t, os.WriteFile(file, []byte(`{"source": "recorded", "interactions": []}`), 0o600))
		store := awsfake.NewCloudControl()
		store.Identifiers[typeName] = "Name"
		fake := nativefake.New(typeName, store)
		fake.Opts.CreateVisibility = window
		reads := 0
		l := Lifecycle{Handler: lateHandler{Handler: fake, misses: misses, reads: &reads}, Session: awsreplay.New(t, file), Properties: map[string]any{"Name": "app"}, Poll: time.Second}
		f := newFakeTB(t)
		f.run(func() { l.Run(f) })
		return f, reads
	}

	f, reads := run(t, 3, 5*time.Second)
	require.False(t, f.failed, f.errors)
	require.Equal(t, 4, reads, "three reads miss the resource, and the fourth finds it")

	f, reads = run(t, 10, 3*time.Second)
	require.True(t, f.failed, "a create that AWS still doesn't show after the window fails")
	require.Equal(t, 4, reads, "one read, then one for each second of the window")

	f, reads = run(t, 1, 0)
	require.True(t, f.failed, "a handler without CreateVisibility takes the first miss as the answer")
	require.Equal(t, 1, reads)
}
