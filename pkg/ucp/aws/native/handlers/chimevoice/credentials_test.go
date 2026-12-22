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

package chimevoice

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	awsretry "github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// requireFailure requires err to be a native.Failure with the outcome, caused by the request when client is true, and
// returns its message.
func requireFailure(t *testing.T, err error, outcome native.Outcome, client bool) string {
	t.Helper()
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, outcome, failure.Outcome)
	require.Equal(t, client, failure.ClientError)
	return failure.Message
}

// withoutPassword returns the credentials of a template with the password of each username in names left out, as
// UCP leaves out passwords it doesn't send. UCP fingerprints the whole Credentials array, so a deploy sends every
// password or none (see Test_Deploy_PasswordsSent); the handler's tests also cover a mix, which it handles the same.
func withoutPassword(properties map[string]any, names ...string) map[string]any {
	list := []any{}
	for _, item := range properties[credentialsProperty].([]any) {
		object := item.(map[string]any)
		name := object[usernameField].(string)
		if contains(names, name) {
			object = map[string]any{usernameField: name}
		}
		list = append(list, object)
	}
	return map[string]any{voiceConnectorIDProperty: properties[voiceConnectorIDProperty], credentialsProperty: list}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// update returns an update from current to desired that sends only the passwords of the usernames in sent. It builds
// the patch by hand; Test_Deploy_PasswordsSent checks the patch UCP builds.
func update(t *testing.T, identifier string, current map[string]any, desired map[string]any, sent ...string) native.UpdateRequest {
	t.Helper()
	unsent := []string{}
	for _, item := range desired[credentialsProperty].([]any) {
		if name := item.(map[string]any)[usernameField].(string); !contains(sent, name) {
			unsent = append(unsent, name)
		}
	}
	patch, err := jsondiff.Compare(current, withoutPassword(desired, unsent...))
	require.NoError(t, err)
	return native.UpdateRequest{Scope: native.RegionScope(region), Identifier: identifier, Current: current, Desired: desired, Patch: patch}
}

func Test_Identifier(t *testing.T) {
	h := newTracked(awsfake.NewCloudControl())
	id, err := h.Identifier(map[string]any{"Id": testVC + "|x"})
	require.NoError(t, err)
	require.Equal(t, testVC+"|x", id, "existing reads by Id")

	_, err = h.Identifier(map[string]any{"Id": testVC + "|x", voiceConnectorIDProperty: testVC, credentialsProperty: []any{map[string]any{usernameField: "ana"}}})
	requireFailure(t, err, native.OutcomeRejected, true)

	id, err = h.Identifier(creds(testVC, "ana", "secret-ana"))
	require.NoError(t, err)
	require.Empty(t, id, "the identifier holds a name UCP generates from the client token")

	for name, properties := range map[string]map[string]any{
		"no Voice Connector":                    creds("", "ana", "secret-ana"),
		"a Voice Connector with |":              creds("abc|def", "ana", "secret-ana"),
		"a Voice Connector ID AWS doesn't take": creds("BAD_ID", "ana", "secret-ana"),
		"no credentials":                        creds(testVC),
		"no username":                           creds(testVC, "", "secret-ana"),
		"no password":                           creds(testVC, "ana", ""),
		"a username listed twice":               creds(testVC, "ana", "secret-ana", "ana", "secret-other"),
		"a credential not a object":             {voiceConnectorIDProperty: testVC, credentialsProperty: []any{"ana"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := h.Identifier(properties)
			message := requireFailure(t, err, native.OutcomeRejected, true)
			require.NotContains(t, message, "secret")
		})
	}
	require.Empty(t, h.api.calls)
}

func Test_Create(t *testing.T) {
	ctx := t.Context()
	identifier := testVC + "|" + native.GenerateName(token)

	t.Run("one Put, which a list shows before it returns", func(t *testing.T) {
		h := newTracked(awsfake.NewCloudControl())
		got, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: creds(testVC, "ana", "secret-ana", "bo", "secret-bo"), ClientToken: token})
		require.NoError(t, err)
		require.Equal(t, identifier, got)
		require.Equal(t, []string{"PutVoiceConnectorTerminationCredentials", "ListVoiceConnectorTerminationCredentials", "ListVoiceConnectorTerminationCredentials", "ListVoiceConnectorTerminationCredentials"}, h.api.calls, "the first lists return the earlier usernames")
		props, err := h.Read(ctx, native.RegionScope(region), got)
		require.NoError(t, err)
		require.Equal(t, read(identifier, testVC, "ana", "bo"), props)
		require.Equal(t, "secret-bo", h.api.password(testVC, "bo"))

		again, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: creds(testVC, "ana", "secret-ana", "bo", "secret-bo"), ClientToken: token})
		require.NoError(t, err)
		require.Equal(t, identifier, again, "a create sent again finds the same resource")
	})

	t.Run("sent again before a delete, without passwords", func(t *testing.T) {
		h := newTracked(awsfake.NewCloudControl())
		got, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: withoutPassword(creds(testVC, "ana", "secret-ana"), "ana"), ClientToken: token})
		require.NoError(t, err)
		require.Equal(t, identifier, got)
		require.Empty(t, h.api.calls, "nothing can be sent without the passwords")
	})

	t.Run("no credentials", func(t *testing.T) {
		h := newTracked(awsfake.NewCloudControl())
		_, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: creds(testVC), ClientToken: token})
		requireFailure(t, err, native.OutcomeRejected, true)
		require.Empty(t, h.api.calls)
	})

	t.Run("some passwords missing", func(t *testing.T) {
		h := newTracked(awsfake.NewCloudControl())
		_, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: withoutPassword(creds(testVC, "ana", "secret-ana", "bo", "secret-bo"), "bo"), ClientToken: token})
		requireFailure(t, err, native.OutcomeRejected, true)
		require.Empty(t, h.api.calls)
	})

	t.Run("no such Voice Connector", func(t *testing.T) {
		h := newTracked(awsfake.NewCloudControl())
		got, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: creds(missingVC, "ana", "secret-ana"), ClientToken: token})
		requireFailure(t, err, native.OutcomeRejected, true)
		require.Empty(t, got, "a Voice Connector AWS doesn't have holds no credentials")
	})

	t.Run("a Voice Connector ID AWS doesn't take", func(t *testing.T) {
		h := newTracked(awsfake.NewCloudControl())
		got, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: creds("BAD_ID", "ana", "secret-ana"), ClientToken: token})
		requireFailure(t, err, native.OutcomeRejected, true)
		require.Empty(t, got)
		require.Empty(t, h.api.calls, "rejected before any call")
	})

	// AWS's API reference doesn't say a Put that fails applies none of its credentials, so the outcome of any other
	// client error is unknown, and the create keeps the identifier.
	t.Run("no termination settings", func(t *testing.T) {
		h := newTracked(awsfake.NewCloudControl())
		got, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: creds(noTerminationVC, "ana", "secret-ana"), ClientToken: token})
		requireFailure(t, err, native.OutcomeUnknown, true)
		require.Equal(t, noTerminationVC+"|"+native.GenerateName(token), got)
	})

	t.Run("a client error after AWS applied part of the Put", func(t *testing.T) {
		h := newTracked(awsfake.NewCloudControl())
		h.api.failer.FailOn(0, badRequest("Could not put termination credentials"), true)
		got, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: creds(testVC, "ana", "secret-ana"), ClientToken: token})
		requireFailure(t, err, native.OutcomeUnknown, true)
		require.Equal(t, identifier, got)
		require.Equal(t, []string{"ana"}, h.api.usernames(testVC))
	})

	t.Run("more than 10 credentials", func(t *testing.T) {
		h := newTracked(awsfake.NewCloudControl())
		pairs := []string{}
		for _, name := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k"} {
			pairs = append(pairs, name, "secret-"+name)
		}
		_, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: creds(testVC, pairs...), ClientToken: token})
		message := requireFailure(t, err, native.OutcomeUnknown, true)
		require.Contains(t, message, "limits: 10")
	})

	t.Run("an error that repeats a password", func(t *testing.T) {
		h := newTracked(awsfake.NewCloudControl())
		h.api.errs["PutVoiceConnectorTerminationCredentials"] = invalid("Value 'secret-ana' at 'credentials.1.member.password' failed to satisfy constraint")
		_, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: creds(testVC, "ana", "secret-ana"), ClientToken: token})
		message := requireFailure(t, err, native.OutcomeUnknown, true)
		require.NotContains(t, message, "secret-ana")
		require.Contains(t, message, "credentials.1.member.password")
	})

	t.Run("an error that repeats passwords that contain or overlap others", func(t *testing.T) {
		h := newTracked(awsfake.NewCloudControl())
		h.api.errs["PutVoiceConnectorTerminationCredentials"] = invalid("Values 'prefix-RemainingSIPSecret42', 'abcXYZ', and 'prefix' were rejected")
		_, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: creds(testVC, "ana", "prefix", "bo", "prefix-RemainingSIPSecret42", "cy", "abc", "di", "cXYZ"), ClientToken: token})
		message := requireFailure(t, err, native.OutcomeUnknown, true)
		require.Equal(t, "Values '***', '***', and '***' were rejected", message[len(message)-len("Values '***', '***', and '***' were rejected"):])
		for _, part := range []string{"prefix", "Remaining", "Secret42", "abc", "XYZ"} {
			require.NotContains(t, message, part)
		}
	})

	t.Run("a Put no list shows", func(t *testing.T) {
		h := newTracked(awsfake.NewCloudControl())
		h.api.errs["ListVoiceConnectorTerminationCredentials"] = apiError(http.StatusTooManyRequests, "ThrottledClientException", "slow down")
		got, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: creds(testVC, "ana", "secret-ana"), ClientToken: token})
		message := requireFailure(t, err, native.OutcomeUnknown, false)
		require.Contains(t, message, "Deploy again")
		require.Contains(t, message, "ThrottledClientException")
		require.Equal(t, identifier, got, "AWS applied the Put, so UCP keeps the identifier")
		require.Equal(t, []string{"ana"}, h.api.usernames(testVC))
	})

	t.Run("a server error that repeats a password", func(t *testing.T) {
		h := newTracked(awsfake.NewCloudControl())
		h.api.errs["PutVoiceConnectorTerminationCredentials"] = apiError(http.StatusInternalServerError, "ServiceFailureException", "failed for secret-ana")
		_, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: creds(testVC, "ana", "secret-ana"), ClientToken: token})
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.Equal(t, native.OutcomeUnknown, failure.Outcome, "AWS may have applied it")
		require.NotContains(t, failure.Message, "secret-ana")
	})

	t.Run("a throttle that repeats a password", func(t *testing.T) {
		h := newTracked(awsfake.NewCloudControl())
		h.api.errs["PutVoiceConnectorTerminationCredentials"] = apiError(http.StatusTooManyRequests, "ThrottledClientException", "slow down for secret-ana")
		got, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: creds(testVC, "ana", "secret-ana"), ClientToken: token})
		require.Empty(t, got, "AWS throttled the Put, so it set no credentials")
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.True(t, failure.Throttled)
		require.False(t, failure.ClientError)
		require.Equal(t, native.OutcomeRejected, failure.Outcome)
		require.NotContains(t, failure.Message, "secret-ana")
	})
}

func Test_ReadScoped(t *testing.T) {
	store := awsfake.NewCloudControl()
	h := newTracked(store)
	ctx := t.Context()
	identifier, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: creds(testVC, "ana", "secret-ana", "bo", "secret-bo"), ClientToken: token})
	require.NoError(t, err)
	store.Put(outsideType, testVC, creds(testVC, outsider, "secret-outsider"))

	props, err := h.Read(ctx, native.RegionScope(region), identifier)
	require.NoError(t, err)
	require.Equal(t, read(identifier, testVC, "ana", "bo", outsider), props, "a read without a record returns every username")

	props, err = h.ReadScoped(ctx, native.RegionScope(region), identifier, []map[string]any{creds(testVC, "Ana", "x", "bo", "x"), creds(testVC, "zed", "x")})
	require.NoError(t, err)
	require.Equal(t, read(identifier, testVC, "bo"), props, "usernames are case sensitive, so Ana isn't ana")

	props, err = h.ReadScoped(ctx, native.RegionScope(region), identifier, []map[string]any{creds(testVC, "zed", "x")})
	require.NoError(t, err)
	require.Equal(t, read(identifier, testVC), props, "the Voice Connector has none of the managed usernames, which a list may not show yet")
	_, err = h.ReadScoped(ctx, native.RegionScope(region), identifier, []map[string]any{{voiceConnectorIDProperty: testVC, credentialsProperty: []any{}}})
	require.ErrorIs(t, err, native.ErrNotFound, "managed lists no username")
	_, err = h.Read(ctx, native.RegionScope(region), missingVC+"|x")
	require.ErrorIs(t, err, native.ErrNotFound, "no such Voice Connector")

	props, err = h.ReadScoped(ctx, native.RegionScope(region), "id-1", []map[string]any{{credentialsProperty: []any{}}, creds(testVC, "ana", "x")})
	require.NoError(t, err)
	require.Equal(t, testVC, props[voiceConnectorIDProperty], "an identifier without a Voice Connector takes it from the managed properties")

	_, err = h.Read(ctx, native.RegionScope(region), "id-1")
	requireFailure(t, err, native.OutcomeRejected, true)

	_, err = h.Read(ctx, native.RegionScope(region), "BAD|x")
	requireReadError(t, err, validationCode)

	t.Run("a throttled list is an error UCP retries, not a failure", func(t *testing.T) {
		h.api.errs["ListVoiceConnectorTerminationCredentials"] = apiError(http.StatusTooManyRequests, "ThrottledClientException", "slow down")
		defer delete(h.api.errs, "ListVoiceConnectorTerminationCredentials")
		_, err := h.ReadScoped(ctx, native.RegionScope(region), identifier, []map[string]any{creds(testVC, "ana", "x")})
		requireReadError(t, err, "ThrottledClientException")
	})
}

// requireReadError requires err, from a read, to be AWS's error with code as the SDK returns it, not a native.Failure,
// which the worker would take from Progress as the operation's end.
func requireReadError(t *testing.T, err error, code string) {
	t.Helper()
	require.ErrorContains(t, err, code)
	var failure *native.Failure
	require.False(t, errors.As(err, &failure), "%v", err)
	require.False(t, errors.Is(err, native.ErrNotFound))
}

func Test_Update(t *testing.T) {
	ctx := t.Context()
	setup := func(t *testing.T) (*tracked, string) {
		h := newTracked(awsfake.NewCloudControl())
		identifier, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: creds(testVC, "ana", "secret-ana", "bo", "secret-bo"), ClientToken: token})
		require.NoError(t, err)
		h.api.calls = nil
		return h, identifier
	}
	puts := func(h *tracked) []string {
		out := []string{}
		for _, call := range h.api.calls {
			if call != "ListVoiceConnectorTerminationCredentials" {
				out = append(out, call)
			}
		}
		return out
	}

	t.Run("deletes come first, then one Put of new usernames and sent passwords", func(t *testing.T) {
		h, identifier := setup(t)
		desired := creds(testVC, "bo", "secret-bo-2", "cy", "secret-cy")
		require.NoError(t, h.Update(ctx, update(t, identifier, read(identifier, testVC, "ana", "bo"), desired, "bo", "cy")))
		require.Equal(t, []string{"DeleteVoiceConnectorTerminationCredentials", "PutVoiceConnectorTerminationCredentials"}, puts(h))
		require.Equal(t, []string{"bo", "cy"}, h.api.usernames(testVC))
		require.Equal(t, "secret-bo-2", h.api.password(testVC, "bo"))
	})

	t.Run("an unsent password isn't sent", func(t *testing.T) {
		h, identifier := setup(t)
		desired := creds(testVC, "ana", "secret-ana", "bo", "secret-bo", "cy", "secret-cy")
		require.NoError(t, h.Update(ctx, update(t, identifier, read(identifier, testVC, "ana", "bo"), desired, "cy")))
		require.Equal(t, []string{"PutVoiceConnectorTerminationCredentials"}, puts(h))
		require.Equal(t, []string{"ana", "bo", "cy"}, h.api.usernames(testVC))
	})

	t.Run("a username AWS doesn't list is sent, even when the patch lines it up with another", func(t *testing.T) {
		h, identifier := setup(t)
		require.NoError(t, h.DeleteScoped(ctx, native.RegionScope(region), identifier, []map[string]any{creds(testVC, "ana", "x")}))
		h.api.calls = nil
		// AWS lists bo only, so the patch turns bo's item into ana's and adds bo's item, without unsent passwords.
		desired := creds(testVC, "ana", "secret-ana", "bo", "secret-bo")
		require.NoError(t, h.Update(ctx, update(t, identifier, read(identifier, testVC, "bo"), desired)))
		require.Equal(t, []string{"PutVoiceConnectorTerminationCredentials"}, puts(h))
		require.Equal(t, []string{"ana", "bo"}, h.api.usernames(testVC))
	})

	owns := func(usernames ...string) []string { return usernames }
	// owned returns the usernames failure says the alias owns, each once, sorted.
	owned := func(t *testing.T, err error) []string {
		t.Helper()
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		out := []string{}
		for _, set := range failure.Owned {
			out = append(out, usernamesOf(set)...)
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	before := []map[string]any{read("", testVC, "ana", "bo")}

	t.Run("a delete AWS rejects is rejected, and the alias owns what it did", func(t *testing.T) {
		h, identifier := setup(t)
		h.api.errs["DeleteVoiceConnectorTerminationCredentials"] = badRequest("no")
		request := update(t, identifier, read(identifier, testVC, "ana", "bo"), creds(testVC, "bo", "secret-bo", "cy", "secret-cy"), "bo", "cy")
		request.Owned = before
		err := h.Update(ctx, request)
		requireFailure(t, err, native.OutcomeRejected, true)
		require.Equal(t, owns("ana", "bo"), owned(t, err))
		require.Equal(t, []string{"DeleteVoiceConnectorTerminationCredentials"}, puts(h))
	})

	t.Run("a delete whose response is lost isn't confirmed, so the alias still owns the username", func(t *testing.T) {
		h, identifier := setup(t)
		h.api.errs["DeleteVoiceConnectorTerminationCredentials"] = apiError(http.StatusInternalServerError, "ServiceFailureException", "failed")
		request := update(t, identifier, read(identifier, testVC, "ana", "bo"), creds(testVC, "bo", "secret-bo", "cy", "secret-cy"), "bo", "cy")
		request.Owned = before
		err := h.Update(ctx, request)
		requireFailure(t, err, native.OutcomeUnknown, false)
		require.Equal(t, owns("ana", "bo"), owned(t, err), "the Put never ran, so cy isn't the alias's")
		require.Equal(t, []string{"DeleteVoiceConnectorTerminationCredentials"}, puts(h))
	})

	t.Run("a throttled delete is rejected, and not the request's fault", func(t *testing.T) {
		h, identifier := setup(t)
		h.api.errs["DeleteVoiceConnectorTerminationCredentials"] = apiError(http.StatusTooManyRequests, "ThrottledClientException", "slow down")
		request := update(t, identifier, read(identifier, testVC, "ana", "bo"), creds(testVC, "bo", "secret-bo", "cy", "secret-cy"), "bo", "cy")
		request.Owned = before
		err := h.Update(ctx, request)
		requireFailure(t, err, native.OutcomeRejected, false)
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.True(t, failure.Throttled)
		require.Contains(t, failure.Message, "AWS limited the rate of calls")
		require.Equal(t, owns("ana", "bo"), owned(t, err))
		require.Equal(t, []string{"DeleteVoiceConnectorTerminationCredentials"}, puts(h))
	})

	t.Run("a Put after a delete", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			err    error
			client bool
			owned  []string
		}{
			{"finds no Voice Connector, so only the delete applied", notFoundError("Could not find VoiceConnector"), true, owns("bo")},
			{"fails with a client error, which may have applied part of it", badRequest("no"), true, owns("bo", "cy")},
			{"fails with a server error", apiError(http.StatusInternalServerError, "ServiceFailureException", "failed"), false, owns("bo", "cy")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h, identifier := setup(t)
				h.api.errs["PutVoiceConnectorTerminationCredentials"] = tc.err
				request := update(t, identifier, read(identifier, testVC, "ana", "bo"), creds(testVC, "bo", "secret-bo", "cy", "secret-cy"), "bo", "cy")
				request.Owned = before
				err := h.Update(ctx, request)
				requireFailure(t, err, native.OutcomePartial, tc.client)
				require.Equal(t, tc.owned, owned(t, err), "AWS confirmed the delete of ana")
				require.Equal(t, []string{"DeleteVoiceConnectorTerminationCredentials", "PutVoiceConnectorTerminationCredentials"}, puts(h))
			})
		}
	})

	t.Run("a Put that sends the password of a username AWS already lists doesn't make it the alias's", func(t *testing.T) {
		h, identifier := setup(t)
		h.api.errs["PutVoiceConnectorTerminationCredentials"] = apiError(http.StatusInternalServerError, "ServiceFailureException", "failed")
		// The alias owns bo. ana is in AWS outside Radius, and the template lists it.
		request := update(t, identifier, read(identifier, testVC, "ana", "bo"), creds(testVC, "ana", "secret-ana-2", "bo", "secret-bo", "cy", "secret-cy"), "ana", "bo", "cy")
		request.Owned = []map[string]any{read("", testVC, "bo")}
		err := h.Update(ctx, request)
		requireFailure(t, err, native.OutcomeUnknown, false)
		require.Equal(t, owns("bo", "cy"), owned(t, err))
	})

	t.Run("a Put AWS doesn't authorize is rejected, so the alias doesn't own its usernames", func(t *testing.T) {
		h, identifier := setup(t)
		h.api.errs["PutVoiceConnectorTerminationCredentials"] = apiError(http.StatusForbidden, "ForbiddenException", "denied")
		request := update(t, identifier, read(identifier, testVC, "ana", "bo"), creds(testVC, "ana", "secret-ana", "bo", "secret-bo", "cy", "secret-cy"), "ana", "bo", "cy")
		request.Owned = before
		err := h.Update(ctx, request)
		requireFailure(t, err, native.OutcomeRejected, true)
		require.Equal(t, owns("ana", "bo"), owned(t, err))
	})

	t.Run("a delete no list shows yet is confirmed by AWS's answer", func(t *testing.T) {
		h, identifier := setup(t)
		h.api.errs["ListVoiceConnectorTerminationCredentials"] = apiError(http.StatusTooManyRequests, "ThrottledClientException", "slow down")
		request := update(t, identifier, read(identifier, testVC, "ana", "bo"), creds(testVC, "bo", "secret-bo"), "bo")
		request.Owned = before
		err := h.Update(ctx, request)
		requireFailure(t, err, native.OutcomePartial, false)
		require.Equal(t, owns("bo"), owned(t, err), "AWS answered the delete with success, which confirms it")
		require.Equal(t, []string{"DeleteVoiceConnectorTerminationCredentials"}, puts(h), "the Put waits for the next deploy")
	})

	t.Run("a Put no list shows after a delete is partly applied", func(t *testing.T) {
		h, identifier := setup(t)
		api := h.api
		h.wait = func(context.Context, time.Duration) {
			if contains(api.calls, "PutVoiceConnectorTerminationCredentials") {
				api.errs["ListVoiceConnectorTerminationCredentials"] = apiError(http.StatusTooManyRequests, "ThrottledClientException", "slow down")
			}
		}
		request := update(t, identifier, read(identifier, testVC, "ana", "bo"), creds(testVC, "bo", "secret-bo", "cy", "secret-cy"), "bo", "cy")
		request.Owned = before
		err := h.Update(ctx, request)
		requireFailure(t, err, native.OutcomePartial, false)
		require.Equal(t, owns("bo", "cy"), owned(t, err))
	})

	t.Run("a Put that fails with a client error alone is unknown", func(t *testing.T) {
		h, identifier := setup(t)
		h.api.errs["PutVoiceConnectorTerminationCredentials"] = badRequest("no")
		err := h.Update(ctx, update(t, identifier, read(identifier, testVC, "ana", "bo"), creds(testVC, "ana", "secret-ana-2", "bo", "secret-bo"), "ana", "bo"))
		requireFailure(t, err, native.OutcomeUnknown, true)
	})

	t.Run("a template without a password", func(t *testing.T) {
		h, identifier := setup(t)
		err := h.Update(ctx, native.UpdateRequest{Scope: native.RegionScope(region), Identifier: identifier, Current: read(identifier, testVC, "ana"), Desired: withoutPassword(creds(testVC, "ana", "x"), "ana")})
		requireFailure(t, err, native.OutcomeRejected, true)
		require.Empty(t, h.api.calls)
	})

	t.Run("an identifier with no Voice Connector", func(t *testing.T) {
		h, _ := setup(t)
		err := h.Update(ctx, native.UpdateRequest{Scope: native.RegionScope(region), Identifier: "id-1", Current: map[string]any{}, Desired: map[string]any{}})
		requireFailure(t, err, native.OutcomeRejected, true)
		require.Empty(t, h.api.calls)
	})

	t.Run("a patch that doesn't apply", func(t *testing.T) {
		h, identifier := setup(t)
		err := h.Update(ctx, native.UpdateRequest{Scope: native.RegionScope(region), Identifier: identifier, Current: read(identifier, testVC, "ana"), Desired: creds(testVC, "ana", "x"), Patch: jsondiff.Patch{{Type: jsondiff.OperationRemove, Path: "/Missing/0"}}})
		requireFailure(t, err, native.OutcomeRejected, false)
		require.True(t, strings.HasPrefix(err.Error(), "UCP's update doesn't apply to the credentials AWS has: "), err.Error())
		require.Empty(t, h.api.calls)
	})
}

func Test_Delete(t *testing.T) {
	store := awsfake.NewCloudControl()
	h := newTracked(store)
	ctx := t.Context()
	identifier, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: creds(testVC, "ana", "secret-ana", "bo", "secret-bo"), ClientToken: token})
	require.NoError(t, err)
	store.Put(outsideType, testVC, creds(testVC, outsider, "secret-outsider"))

	require.ErrorContains(t, h.Delete(ctx, native.RegionScope(region), identifier), "DeleteScoped")
	require.ErrorIs(t, h.DeleteScoped(ctx, native.RegionScope(region), identifier, nil), native.ErrNotFound, "no managed properties lists no usernames")

	h.api.errs["DeleteVoiceConnectorTerminationCredentials"] = apiError(http.StatusServiceUnavailable, "ServiceUnavailableException", "down")
	err = h.DeleteScoped(ctx, native.RegionScope(region), identifier, []map[string]any{creds(testVC, "ana", "x", "bo", "x")})
	require.ErrorContains(t, err, "ServiceUnavailableException")
	require.False(t, errors.Is(err, native.ErrNotFound))
	delete(h.api.errs, "DeleteVoiceConnectorTerminationCredentials")

	h.api.calls = nil
	require.NoError(t, h.DeleteScoped(ctx, native.RegionScope(region), identifier, []map[string]any{creds(testVC, "ana", "x", "bo", "x")}))
	require.Equal(t, []string{"DeleteVoiceConnectorTerminationCredentials", "ListVoiceConnectorTerminationCredentials", "ListVoiceConnectorTerminationCredentials", "ListVoiceConnectorTerminationCredentials"}, h.api.calls, "the delete waits until a list no longer shows the usernames")
	require.Equal(t, []string{outsider}, h.api.usernames(testVC), "a credential added outside Radius stays")

	require.NoError(t, h.DeleteScoped(ctx, native.RegionScope(region), identifier, []map[string]any{creds(testVC, "ana", "x")}), "AWS deletes a username it doesn't have")
	require.ErrorIs(t, h.DeleteScoped(ctx, native.RegionScope(region), missingVC+"|x", []map[string]any{creds(missingVC, "ana", "x")}), native.ErrNotFound)
	requireFailure(t, h.DeleteScoped(ctx, native.RegionScope(region), "id-1", nil), native.OutcomeRejected, true)

	t.Run("a delete no list shows", func(t *testing.T) {
		h := newTracked(awsfake.NewCloudControl())
		identifier, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: creds(testVC, "ana", "secret-ana"), ClientToken: token})
		require.NoError(t, err)
		h.api.errs["ListVoiceConnectorTerminationCredentials"] = apiError(http.StatusTooManyRequests, "ThrottledClientException", "slow down")
		message := requireFailure(t, h.DeleteScoped(ctx, native.RegionScope(region), identifier, []map[string]any{creds(testVC, "ana", "x")}), native.OutcomeUnknown, false)
		require.Contains(t, message, "Deploy again")
		require.Empty(t, h.api.usernames(testVC), "AWS applied the delete")
	})

	t.Run("right after a Put whose response was lost", func(t *testing.T) {
		h := newTracked(awsfake.NewCloudControl())
		h.api.failer.FailOn(0, apiError(http.StatusInternalServerError, "ServiceFailureException", "lost"), true)
		_, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: creds(testVC, "ana", "secret-ana"), ClientToken: token})
		require.Error(t, err)
		// UCP sends the lost create again without passwords, then deletes. A list still misses ana.
		identifier, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: withoutPassword(creds(testVC, "ana", "x"), "ana"), ClientToken: token})
		require.NoError(t, err)
		require.NoError(t, h.DeleteScoped(ctx, native.RegionScope(region), identifier, []map[string]any{withoutPassword(creds(testVC, "ana", "x"), "ana")}))
		require.Empty(t, h.api.usernames(testVC), "the delete doesn't trust a list that misses the Put")
	})
}

func Test_Redact(t *testing.T) {
	for _, tc := range []struct {
		name      string
		message   string
		passwords []string
		want      string
	}{
		{"a password inside another, shorter first", "got prefix-rest", []string{"prefix", "prefix-rest"}, "got ***"},
		{"a password inside another, longer first", "got prefix-rest", []string{"prefix-rest", "prefix"}, "got ***"},
		{"passwords that overlap", "got abcdef", []string{"abcd", "cdef"}, "got ***"},
		{"a password repeated", "aa1 and aa1", []string{"aa1"}, "*** and ***"},
		{"a password that overlaps itself", "xaaax", []string{"aa"}, "x***x"},
		{"passwords side by side", "onetwo!", []string{"one", "two"}, "***!"},
		{"no password, or an empty one", "nothing here", []string{""}, "nothing here"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			credentials := []credential{}
			for _, p := range tc.passwords {
				credentials = append(credentials, credential{username: "u", password: p})
			}
			require.Equal(t, tc.want, redact(tc.message, credentials))
		})
	}
}

func Test_Settle(t *testing.T) {
	never := func([]string) bool { return false }

	t.Run("a change no list shows", func(t *testing.T) {
		h := newTracked(awsfake.NewCloudControl())
		err := h.settle(t.Context(), region, testVC, never)
		message := requireFailure(t, err, native.OutcomeUnknown, false)
		require.Contains(t, message, "Deploy again")
		require.Len(t, h.api.calls, confirmReads)
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.False(t, failure.Throttled)
	})

	t.Run("lists AWS throttles", func(t *testing.T) {
		h := newTracked(awsfake.NewCloudControl())
		h.api.errs["ListVoiceConnectorTerminationCredentials"] = apiError(http.StatusTooManyRequests, "ThrottledClientException", "slow down")
		err := h.settle(t.Context(), region, testVC, func([]string) bool { return true })
		message := requireFailure(t, err, native.OutcomeUnknown, false)
		require.Contains(t, message, "ThrottledClientException")
		require.Len(t, h.api.calls, confirmReads)
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.True(t, failure.Throttled, "UCP answers a throttled last list with 429")
	})

	t.Run("lists that keep failing", func(t *testing.T) {
		h := newTracked(awsfake.NewCloudControl())
		h.api.errs["ListVoiceConnectorTerminationCredentials"] = apiError(http.StatusServiceUnavailable, "ServiceUnavailableException", "down")
		err := h.settle(t.Context(), region, testVC, func([]string) bool { return true })
		message := requireFailure(t, err, native.OutcomeUnknown, false)
		require.Contains(t, message, "The last list failed")
		require.Contains(t, message, "ServiceUnavailableException")
		require.Len(t, h.api.calls, confirmReads)
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.False(t, failure.Throttled)
	})

	t.Run("a Voice Connector AWS no longer has lists no usernames", func(t *testing.T) {
		h := newTracked(awsfake.NewCloudControl())
		require.NoError(t, h.settle(t.Context(), region, missingVC, func(present []string) bool { return len(present) == 0 }))
		require.Len(t, h.api.calls, 1)
	})

	t.Run("the context ends", func(t *testing.T) {
		h := newTracked(awsfake.NewCloudControl())
		ctx, cancel := context.WithCancel(t.Context())
		h.wait = func(context.Context, time.Duration) { cancel() }
		message := requireFailure(t, h.settle(ctx, region, testVC, never), native.OutcomeUnknown, false)
		require.Contains(t, message, context.Canceled.Error())
		require.Len(t, h.api.calls, 1)
	})
}

// Test_Deploy_PasswordsSent deploys through UCP, with its real patch and fingerprints. UCP fingerprints the whole
// Credentials array, so a deploy that changes any credential sends every password the template sets, and the Put sets
// them all again. A deploy that changes nothing sends nothing.
func Test_Deploy_PasswordsSent(t *testing.T) {
	var h *tracked
	d := nativetest.NewDeployment(t, credentialsSuite(t, func(store *awsfake.CloudControl) native.Handler {
		h = newTracked(store)
		return h
	}))
	puts := func() [][]string {
		out := h.api.puts
		h.api.puts = nil
		return out
	}

	d.Deploy(creds(testVC, "ana", "secret-ana", "bo", "secret-bo"))
	require.Equal(t, [][]string{{"ana", "bo"}}, puts(), "the create sends both")

	d.Deploy(creds(testVC, "ana", "secret-ana", "bo", "secret-bo"))
	require.Empty(t, puts(), "an unchanged deploy sends nothing")

	d.Deploy(creds(testVC, "ana", "secret-ana-2", "bo", "secret-bo"))
	require.Equal(t, [][]string{{"ana", "bo"}}, puts(), "a changed password sends bo's unchanged one too")
	require.Equal(t, "secret-ana-2", h.api.password(testVC, "ana"))
	require.Equal(t, "secret-bo", h.api.password(testVC, "bo"))

	d.Deploy(creds(testVC, "ana", "secret-ana-2", "bo", "secret-bo", "cy", "secret-cy"))
	require.Equal(t, [][]string{{"ana", "bo", "cy"}}, puts(), "a new credential sends the others too")

	d.Deploy(creds(testVC, "ana", "secret-ana-2", "bo", "secret-bo", "cy", "secret-cy"))
	require.Empty(t, puts())

	d.Deploy(creds(testVC, "bo", "secret-bo", "cy", "secret-cy"))
	require.Equal(t, [][]string{{"bo", "cy"}}, puts(), "a removal deletes ana and sends the rest")
	require.Equal(t, []string{"bo", "cy"}, h.api.usernames(testVC))
}

// Test_Deploy_PutErrorKeepsTracking deploys through UCP a first create whose Put AWS answers with a client error after
// it applied a credential. AWS's API reference doesn't say a Put that fails applies none of its credentials, so UCP
// keeps the record, and a deploy after it finishes the create.
func Test_Deploy_PutErrorKeepsTracking(t *testing.T) {
	var h *tracked
	d := nativetest.NewDeployment(t, credentialsSuite(t, func(store *awsfake.CloudControl) native.Handler {
		h = newTracked(store)
		return h
	}))
	h.api.failer.FailOn(0, badRequest("Could not put termination credentials"), true)
	status, identifier := d.Put(creds(testVC, "ana", "secret-ana"))
	require.Equal(t, http.StatusBadRequest, status)
	require.Equal(t, []string{"ana"}, h.api.usernames(testVC), "AWS applied the credential")
	require.NotEmpty(t, identifier, "UCP keeps the record, so it still tracks the credential")

	d.Deploy(creds(testVC, "ana", "secret-ana"))
	require.Equal(t, "secret-ana", h.api.password(testVC, "ana"))
}

// Test_Deploy_FailedDeleteLeavesOutsideCredential checks that an update whose delete of a username AWS applied, but
// whose call failed, such as with a lost response or a throttle on the SDK's retry, claims none of the usernames it
// adds: cy was set outside Radius, so neither a delete of the alias nor a deploy that goes back to the last template
// removes it.
func Test_Deploy_FailedDeleteLeavesOutsideCredential(t *testing.T) {
	var throttle *smithy.OperationError
	require.ErrorAs(t, apiError(http.StatusTooManyRequests, "ThrottledClientException", "slow down"), &throttle)
	failures := map[string]struct {
		err    error
		status int
	}{
		"a lost response":        {apiError(http.StatusInternalServerError, "ServiceFailureException", "lost"), http.StatusInternalServerError},
		"a 503, then a throttle": {&smithy.OperationError{ServiceID: throttle.ServiceID, OperationName: throttle.OperationName, Err: &awsretry.MaxAttemptsError{Attempt: 2, Err: throttle.Err}}, http.StatusTooManyRequests},
	}
	last := creds(testVC, "ana", "secret-ana", "bo", "secret-bo")
	next := map[string]func(t *testing.T, d *nativetest.Deployment){
		"a delete of the alias": func(t *testing.T, d *nativetest.Deployment) {
			require.Contains(t, []int{http.StatusAccepted, http.StatusNoContent}, d.Delete())
		},
		"a deploy of the last template": func(t *testing.T, d *nativetest.Deployment) { d.Deploy(last) },
	}
	for failureName, failure := range failures {
		for nextName, then := range next {
			t.Run(failureName+", then "+nextName, func(t *testing.T) {
				var h *tracked
				var store *awsfake.CloudControl
				d := nativetest.NewDeployment(t, credentialsSuite(t, func(s *awsfake.CloudControl) native.Handler {
					h, store = newTracked(s), s
					return h
				}))
				d.Deploy(last)
				outside := store.Resource(outsideType, testVC)
				if outside == nil {
					outside = creds(testVC)
				}
				outside[credentialsProperty] = append(outside[credentialsProperty].([]any), map[string]any{usernameField: "cy", passwordField: "secret-outside"})
				store.Put(outsideType, testVC, outside)

				// The delete of ana takes effect in AWS, and then its call fails.
				h.api.failer.FailOn(0, failure.err, true)
				status, _ := d.Put(creds(testVC, "bo", "secret-bo", "cy", "secret-cy"))
				require.Equal(t, failure.status, status)
				require.NotContains(t, h.api.usernames(testVC), "ana", "AWS applied the delete")
				require.Equal(t, "secret-outside", h.api.password(testVC, "cy"), "the update never sent its Put")

				then(t, d)
				require.Contains(t, h.api.usernames(testVC), "cy", "Radius never claimed the credential set outside it")
				require.Equal(t, "secret-outside", h.api.password(testVC, "cy"))
			})
		}
	}
}
