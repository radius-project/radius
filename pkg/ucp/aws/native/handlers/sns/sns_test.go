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

package sns

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sns"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	region = "us-west-2"

	// testName is the name of the application the tests create, testIdentifier and testARN name it on APNs, and
	// testTopic and otherTopic are topics its events go to.
	testName       = "my-app"
	testIdentifier = "APNS|" + testName
	testARN        = "arn:aws:sns:us-west-2:123456789012:app/APNS/" + testName
	testTopic      = "arn:aws:sns:us-west-2:123456789012:events"
	otherTopic     = "arn:aws:sns:us-west-2:123456789012:other-events"
)

func readFile(t *testing.T, file string) string {
	b, err := os.ReadFile("../../../../../aws/schemas/handwritten/" + file)
	require.NoError(t, err)
	return string(b)
}

// newHandler returns a handler that doesn't wait, with a fake backed by store.
func newHandler(store *awsfake.CloudControl) (*PlatformApplication, *fakeAPI) {
	api := newFakeAPI(store)
	h := NewPlatformApplication(api)
	h.wait = noWait
	return h, api
}

// application returns the template of an APNs application with token credentials, changed by change.
func application(change func(map[string]any)) map[string]any {
	out := map[string]any{
		"Platform":              "APNS",
		"Name":                  testName,
		"PlatformPrincipal":     "ABC123DEFG",
		"PlatformCredential":    "signing-key",
		"ApplePlatformTeamID":   "ABCDE12345",
		"ApplePlatformBundleID": "com.example.app",
		"EventEndpointCreated":  testTopic,
	}
	if change != nil {
		change(out)
	}
	return out
}

func Test_Suite_PlatformApplication(t *testing.T) {
	nativetest.Run(t, nativetest.Suite{
		TypeName:    platformApplicationType,
		Schema:      readFile(t, "aws-sns-platformapplication.json"),
		Metadata:    readFile(t, "aws-sns-platformapplication.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			h, _ := newHandler(store)
			return h
		},
		WriteOnly:  []string{"PlatformCredential", "PlatformPrincipal"},
		Properties: application(nil),
		Identifier: testIdentifier,
		Changed: application(func(p map[string]any) {
			p["EventEndpointCreated"] = otherTopic
			p["EventEndpointDeleted"] = testTopic
		}),
		ChangedWriteOnly: application(func(p map[string]any) { p["PlatformCredential"] = "new-signing-key" }),
		Removable:        "EventEndpointCreated",
		CreateOnlyChange: application(func(p map[string]any) { p["Platform"] = "APNS_SANDBOX" }),
		IdentifierProperties: func(identifier string) map[string]any {
			platform, name, _ := strings.Cut(identifier, "|")
			return map[string]any{"Platform": platform, "Name": name}
		},
		// A name the identifier can't hold, such as one with "/", would name another ARN. AWS can't take an empty
		// credential, and UCP never reads one, so an update to an empty credential would read as unchanged.
		Invalid: []map[string]any{
			application(func(p map[string]any) { p["Name"] = "a/b" }),
			application(func(p map[string]any) { p["PlatformCredential"] = "" }),
			application(func(p map[string]any) { p["PlatformPrincipal"] = "" }),
		},
		InvalidUpdate: []map[string]any{
			application(func(p map[string]any) { p["PlatformCredential"] = "" }),
			application(func(p map[string]any) { p["PlatformPrincipal"] = "" }),
		},
		SameResource: []map[string]any{application(func(p map[string]any) { p["EventEndpointCreated"] = otherTopic })},
		API:          platformApplicationAPI,
	})
}

// update returns the update from current, a read, to desired, with the patch UCP computes: it leaves out read-only
// values, and write-only values whose fingerprints are unchanged, unless secrets changed.
func update(t *testing.T, current map[string]any, desired map[string]any, secretsChanged bool) native.UpdateRequest {
	t.Helper()
	from := maps.Clone(current)
	for _, readOnly := range []string{arnProperty, "Enabled", "AuthenticationMethod", "AppleCertificateExpirationDate"} {
		delete(from, readOnly)
	}
	to := desired
	if !secretsChanged {
		to = withoutWriteOnly(desired)
	}
	patch, err := jsondiff.Compare(from, to)
	require.NoError(t, err)
	return native.UpdateRequest{Scope: native.RegionScope(region), Identifier: testIdentifier, Current: current, Desired: desired, Patch: patch}
}

// requireRejected requires err to be a client failure AWS applied none of, whose message contains text.
func requireRejected(t *testing.T, err error, text string) {
	t.Helper()
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.ClientError)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
	require.Contains(t, failure.Message, text)
}

// withoutWriteOnly returns properties without the write-only values, as UCP gives an update's Current.
func withoutWriteOnly(properties map[string]any) map[string]any {
	out := maps.Clone(properties)
	for _, secret := range secretAttributes {
		delete(out, secret)
	}
	return out
}

func Test_PlatformApplication_Read(t *testing.T) {
	h, api := newHandler(awsfake.NewCloudControl())
	ctx := t.Context()
	_, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: application(nil)})
	require.NoError(t, err)

	got, err := h.Read(ctx, native.RegionScope(region), testIdentifier)
	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"Platform":               "APNS",
		"Name":                   testName,
		"PlatformApplicationArn": testARN,
		"ApplePlatformTeamID":    "ABCDE12345",
		"ApplePlatformBundleID":  "com.example.app",
		"EventEndpointCreated":   testTopic,
		"Enabled":                "true",
		"AuthenticationMethod":   "Token",
	}, got, "a read has no credentials")

	t.Run("an attribute the type doesn't have is left out", func(t *testing.T) {
		props, _ := api.store.Read(platformApplicationType, testIdentifier)
		props["SomeNewSecret"] = "secret"
		api.store.Put(platformApplicationType, testIdentifier, props)
		got, err := h.Read(ctx, native.RegionScope(region), testIdentifier)
		require.NoError(t, err)
		require.NotContains(t, got, "SomeNewSecret")
	})

	t.Run("a cleared feedback role AWS returns as empty is left out", func(t *testing.T) {
		props, _ := api.store.Read(platformApplicationType, testIdentifier)
		props["SuccessFeedbackRoleArn"] = ""
		api.store.Put(platformApplicationType, testIdentifier, props)
		got, err := h.Read(ctx, native.RegionScope(region), testIdentifier)
		require.NoError(t, err)
		require.NotContains(t, got, "SuccessFeedbackRoleArn")
	})

	t.Run("an identifier that isn't a platform and a name is rejected before any call", func(t *testing.T) {
		api.calls = nil
		for _, identifier := range []string{testName, "APNS|a/b", "apns|" + testName, "APNS|"} {
			_, err := h.Read(ctx, native.RegionScope(region), identifier)
			requireRejected(t, err, "Platform and Name")
		}
		require.Empty(t, api.calls)
	})

	t.Run("an error is returned as it is, so waiting for an operation AWS applied doesn't fail it", func(t *testing.T) {
		api.errs["ListPlatformApplications"] = apiError(http.StatusBadRequest, "Throttling", "Rate exceeded")
		defer delete(api.errs, "ListPlatformApplications")
		_, err := h.Progress(ctx, native.RegionScope(region), testIdentifier, native.OperationCreate)
		require.ErrorContains(t, err, "Rate exceeded")
		var failure *native.Failure
		require.False(t, errors.As(err, &failure))
	})

	t.Run("a missing application is not found", func(t *testing.T) {
		_, err := h.Read(ctx, native.RegionScope(region), "GCM|missing")
		require.ErrorIs(t, err, native.ErrNotFound)
	})
}

func Test_PlatformApplication_CreateWaitsForRead(t *testing.T) {
	h, api := newHandler(awsfake.NewCloudControl())
	ctx := t.Context()
	identifier, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: application(nil)})
	require.NoError(t, err)
	require.Equal(t, testIdentifier, identifier)
	require.Equal(t, staleReads+1, count(api.calls, "ListPlatformApplications"), "the create reads until a read finds the application")

	progress, err := h.Progress(ctx, native.RegionScope(region), identifier, native.OperationCreate)
	require.NoError(t, err)
	require.True(t, progress.Done)
}

func Test_PlatformApplication_Update(t *testing.T) {
	ctx := t.Context()
	// withRate is a template that keeps the sample rate the application is created with, changed by change.
	withRate := func(change func(map[string]any)) map[string]any {
		return application(func(p map[string]any) {
			p[sampleRateAttribute] = "50"
			if change != nil {
				change(p)
			}
		})
	}
	setup := func(t *testing.T) (*PlatformApplication, *fakeAPI, map[string]any) {
		h, api := newHandler(awsfake.NewCloudControl())
		_, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: withRate(nil)})
		require.NoError(t, err)
		current, err := h.Read(ctx, native.RegionScope(region), testIdentifier)
		require.NoError(t, err)
		api.calls = nil
		return h, api, current
	}

	t.Run("a removed topic is cleared", func(t *testing.T) {
		h, _, current := setup(t)
		require.NoError(t, h.Update(ctx, update(t, current, withRate(func(p map[string]any) { delete(p, "EventEndpointCreated") }), false)))
		got, err := h.Read(ctx, native.RegionScope(region), testIdentifier)
		require.NoError(t, err)
		require.NotContains(t, got, "EventEndpointCreated")
	})

	t.Run("a removed sample rate is rejected before any call", func(t *testing.T) {
		h, api, current := setup(t)
		err := h.Update(ctx, update(t, current, application(nil), false))
		requireRejected(t, err, sampleRateAttribute)
		require.Empty(t, api.calls)
	})

	t.Run("a changed bundle ID sends the unchanged secrets with it", func(t *testing.T) {
		h, api, current := setup(t)
		desired := withRate(func(p map[string]any) { p["ApplePlatformBundleID"] = "com.example.other" })
		require.NoError(t, h.Update(ctx, update(t, current, desired, false)), "AWS takes the bundle ID only with the other credentials")
		props, _ := api.store.Read(platformApplicationType, testIdentifier)
		require.Equal(t, "com.example.other", props["ApplePlatformBundleID"])
		require.Contains(t, api.calls, "SetPlatformApplicationAttributes")
	})

	t.Run("a changed topic sends no credentials", func(t *testing.T) {
		h, api, current := setup(t)
		props, _ := api.store.Read(platformApplicationType, testIdentifier)
		props["PlatformCredential"] = "rotated-outside-the-template"
		api.store.Put(platformApplicationType, testIdentifier, props)
		require.NoError(t, h.Update(ctx, update(t, current, withRate(func(p map[string]any) { p["EventEndpointCreated"] = otherTopic }), false)))
		props, _ = api.store.Read(platformApplicationType, testIdentifier)
		require.Equal(t, "rotated-outside-the-template", props["PlatformCredential"], "only the topic is sent")
		require.Equal(t, otherTopic, props["EventEndpointCreated"])
	})

	t.Run("certificate credentials replace token credentials", func(t *testing.T) {
		h, _, current := setup(t)
		desired := withRate(func(p map[string]any) {
			delete(p, "ApplePlatformTeamID")
			delete(p, "ApplePlatformBundleID")
			p["PlatformPrincipal"] = "certificate"
			p["PlatformCredential"] = "private-key"
		})
		require.NoError(t, h.Update(ctx, update(t, current, desired, true)))
		got, err := h.Read(ctx, native.RegionScope(region), testIdentifier)
		require.NoError(t, err)
		require.Equal(t, "Certificate", got["AuthenticationMethod"], "the update waits until a read shows the new credentials")
		require.NotContains(t, got, "ApplePlatformTeamID")
	})

	t.Run("an update that changes nothing AWS stores makes no call", func(t *testing.T) {
		h, api, current := setup(t)
		require.NoError(t, h.Update(ctx, update(t, current, withRate(nil), false)))
		require.Empty(t, api.calls)
	})

	t.Run("an empty value AWS doesn't have is no change", func(t *testing.T) {
		h, api, current := setup(t)
		desired := withRate(func(p map[string]any) {
			p["EventEndpointDeleted"] = ""
			p["SuccessFeedbackRoleArn"] = ""
		})
		require.NoError(t, h.Update(ctx, update(t, current, desired, false)))
		require.Empty(t, api.calls, "Read leaves out empty values, so every deploy has them in its patch")
	})

	t.Run("an empty team ID AWS doesn't have doesn't resend the credentials", func(t *testing.T) {
		h, api := newHandler(awsfake.NewCloudControl())
		gcm := map[string]any{"Platform": "GCM", "Name": testName, "PlatformCredential": "key", "ApplePlatformTeamID": ""}
		_, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: gcm})
		require.NoError(t, err)
		current, err := h.Read(ctx, native.RegionScope(region), "GCM|"+testName)
		require.NoError(t, err)
		api.calls = nil
		request := update(t, current, gcm, false)
		request.Identifier = "GCM|" + testName
		require.NoError(t, h.Update(ctx, request))
		require.Empty(t, api.calls)
	})

	t.Run("an empty value clears what AWS has", func(t *testing.T) {
		h, api, current := setup(t)
		require.NoError(t, h.Update(ctx, update(t, current, withRate(func(p map[string]any) { p["EventEndpointCreated"] = "" }), false)))
		props, _ := api.store.Read(platformApplicationType, testIdentifier)
		require.NotContains(t, props, "EventEndpointCreated")
	})

	t.Run("an empty credential is rejected before any call", func(t *testing.T) {
		for _, secret := range secretAttributes {
			h, api, current := setup(t)
			err := h.Update(ctx, update(t, current, withRate(func(p map[string]any) { p[secret] = "" }), true))
			requireRejected(t, err, secret)
			require.Empty(t, api.calls)
		}
	})

	t.Run("a credential the template leaves out stays as AWS has it", func(t *testing.T) {
		for _, secret := range secretAttributes {
			h, api, current := setup(t)
			// The other secret's fingerprint is unchanged, and UCP never reads a secret, so the patch is empty.
			require.NoError(t, h.Update(ctx, update(t, current, withRate(func(p map[string]any) { delete(p, secret) }), false)))
			require.Empty(t, api.calls)
		}
	})

	t.Run("an empty principal of a GCM application, which has none, is no change", func(t *testing.T) {
		h, api := newHandler(awsfake.NewCloudControl())
		gcm := map[string]any{"Platform": "GCM", "Name": testName, "PlatformCredential": "key"}
		_, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: gcm})
		require.NoError(t, err)
		current, err := h.Read(ctx, native.RegionScope(region), "GCM|"+testName)
		require.NoError(t, err)
		api.calls = nil
		gcm["PlatformPrincipal"] = ""
		request := update(t, current, gcm, false)
		request.Identifier = "GCM|" + testName
		request.Patch = jsondiff.Patch{{Type: jsondiff.OperationAdd, Path: "/PlatformPrincipal", Value: ""}}
		require.NoError(t, h.Update(ctx, request))
		require.Empty(t, api.calls)
	})

	t.Run("an update of a missing application is not found", func(t *testing.T) {
		h, api, current := setup(t)
		api.store.Remove(platformApplicationType, testIdentifier)
		api.stale = map[string]*stale{}
		err := h.Update(ctx, update(t, current, withRate(func(p map[string]any) { p["EventEndpointCreated"] = otherTopic }), false))
		require.ErrorIs(t, err, native.ErrNotFound)
	})

	t.Run("an update of an application deleted after the list is not found", func(t *testing.T) {
		h, api, current := setup(t)
		api.errs["SetPlatformApplicationAttributes"] = notFound()
		err := h.Update(ctx, update(t, current, withRate(func(p map[string]any) { p["EventEndpointCreated"] = otherTopic }), false))
		require.ErrorIs(t, err, native.ErrNotFound)
	})
}

func Test_PlatformApplication_Delete(t *testing.T) {
	h, api := newHandler(awsfake.NewCloudControl())
	ctx := t.Context()
	_, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: application(nil)})
	require.NoError(t, err)

	require.NoError(t, h.Delete(ctx, native.RegionScope(region), testIdentifier))
	progress, err := h.Progress(ctx, native.RegionScope(region), testIdentifier, native.OperationDelete)
	require.NoError(t, err)
	require.False(t, progress.Done, "a read right after the delete still finds the application")
	require.Equal(t, "deleted", progress.Waiting)
	for range staleReads {
		_, err = h.Progress(ctx, native.RegionScope(region), testIdentifier, native.OperationDelete)
	}
	require.ErrorIs(t, err, native.ErrNotFound)

	require.ErrorIs(t, h.Delete(ctx, native.RegionScope(region), testIdentifier), native.ErrNotFound, "a delete of a deleted application finishes")
	_, ok := api.store.Read(platformApplicationType, testIdentifier)
	require.False(t, ok)
}

func Test_PlatformApplication_List(t *testing.T) {
	h, api := newHandler(awsfake.NewCloudControl())
	ctx := t.Context()
	for _, name := range []string{"a", "b", "c"} {
		_, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: map[string]any{"Platform": "GCM", "Name": name, "PlatformCredential": "key"}})
		require.NoError(t, err)
	}
	resources, err := h.List(ctx, native.RegionScope(region))
	require.NoError(t, err)
	identifiers := []string{}
	for _, r := range resources {
		identifiers = append(identifiers, r.Identifier)
		require.NotContains(t, r.Properties, "PlatformCredential")
	}
	require.Equal(t, []string{"GCM|a", "GCM|b", "GCM|c"}, identifiers, "every page")

	api.errs["ListPlatformApplications"] = apiError(http.StatusForbidden, "AuthorizationError", "denied")
	_, err = h.List(ctx, native.RegionScope(region))
	requireRejected(t, err, "denied")
}

func Test_PlatformAndName(t *testing.T) {
	for arn, want := range map[string][]string{
		"arn:aws:sns:us-west-2:123456789012:app/GCM/my-app":             {"GCM", "my-app"},
		"arn:aws-cn:sns:cn-north-1:123456789012:app/APNS_SANDBOX/a.b_c": {"APNS_SANDBOX", "a.b_c"},
		"arn:aws:sns:us-west-2:123456789012:topic":                      nil,
		"arn:aws:sns:us-west-2:123456789012:app/GCM":                    nil,
		"arn:aws:sns:us-west-2:123456789012:endpoint/GCM/my-app/1":      nil,
	} {
		platform, name, ok := platformAndName(arn)
		require.Equal(t, want != nil, ok, arn)
		if want != nil {
			require.Equal(t, want, []string{platform, name}, arn)
		}
	}
}

func count(calls []string, method string) int {
	n := 0
	for _, call := range calls {
		if call == method {
			n++
		}
	}
	return n
}

// requireUnknown requires err to be a failure whose outcome is unknown, which asks to deploy again and contains text.
// throttled is whether AWS throttled the last read, which UCP answers with 429.
func requireUnknown(t *testing.T, err error, throttled bool, text string) {
	t.Helper()
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.False(t, failure.ClientError)
	require.Equal(t, throttled, failure.Throttled)
	require.Equal(t, native.OutcomeUnknown, failure.Outcome)
	require.Contains(t, failure.Message, "Deploy again")
	require.Contains(t, failure.Message, text)
}

func Test_PlatformApplication_UnconfirmedChange(t *testing.T) {
	ctx := t.Context()

	t.Run("a create that reads keep failing to show is unknown", func(t *testing.T) {
		h, api := newHandler(awsfake.NewCloudControl())
		h.wait = func(context.Context, time.Duration) {
			api.errs["ListPlatformApplications"] = apiError(http.StatusBadRequest, "Throttling", "Rate exceeded")
		}
		identifier, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: application(nil)})
		requireUnknown(t, err, true, "Rate exceeded")
		require.Equal(t, testIdentifier, identifier, "UCP keeps the identifier of a create AWS accepted")
		require.Equal(t, confirmReads, count(api.calls, "ListPlatformApplications"))
	})

	t.Run("a create no read shows in time is unknown", func(t *testing.T) {
		h, api := newHandler(awsfake.NewCloudControl())
		reads := 0
		h.wait = func(context.Context, time.Duration) {
			// AWS keeps showing no application for longer than the handler waits.
			reads++
			api.stale[testIdentifier].reads = confirmReads
		}
		_, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: application(nil)})
		requireUnknown(t, err, false, "no read showed it")
		require.Equal(t, confirmReads-1, reads)
	})

	t.Run("a create whose context ends is unknown", func(t *testing.T) {
		h, _ := newHandler(awsfake.NewCloudControl())
		ctx, cancel := context.WithCancel(ctx)
		h.wait = func(context.Context, time.Duration) { cancel() }
		_, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: application(nil)})
		requireUnknown(t, err, false, "context canceled")
	})

	t.Run("an update no read shows in time is unknown", func(t *testing.T) {
		h, api := newHandler(awsfake.NewCloudControl())
		_, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: application(nil)})
		require.NoError(t, err)
		current, err := h.Read(ctx, native.RegionScope(region), testIdentifier)
		require.NoError(t, err)
		h.wait = func(context.Context, time.Duration) { api.stale[testIdentifier].reads = confirmReads }
		err = h.Update(ctx, update(t, current, application(func(p map[string]any) { p["EventEndpointCreated"] = otherTopic }), false))
		requireUnknown(t, err, false, "no read showed it")
	})
}

func Test_PlatformApplication_CreateProgress(t *testing.T) {
	ctx := t.Context()

	t.Run("a lost create no list shows yet is not found after one read", func(t *testing.T) {
		h, api := newHandler(awsfake.NewCloudControl())
		_, err := api.CreatePlatformApplication(ctx, &sns.CreatePlatformApplicationInput{Name: aws.String(testName), Platform: aws.String("APNS"), Attributes: attributes(application(nil), credentialAttributes...)})
		require.NoError(t, err)
		api.calls = nil
		_, err = h.Progress(ctx, native.RegionScope(region), testIdentifier, native.OperationCreate)
		require.ErrorIs(t, err, native.ErrNotFound)
		require.Equal(t, []string{"ListPlatformApplications"}, api.calls, "Progress reads once")

		// Once the lists AWS lags by pass, Progress finds the application.
		api.stale[testIdentifier].reads = 0
		progress, err := h.Progress(ctx, native.RegionScope(region), testIdentifier, native.OperationCreate)
		require.NoError(t, err)
		require.True(t, progress.Done)
	})

	t.Run("a read that fails returns its error", func(t *testing.T) {
		h, api := newHandler(awsfake.NewCloudControl())
		api.errs["ListPlatformApplications"] = apiError(http.StatusBadRequest, "Throttling", "Rate exceeded")
		_, err := h.Progress(ctx, native.RegionScope(region), testIdentifier, native.OperationCreate)
		require.ErrorContains(t, err, "Rate exceeded")
		require.NotErrorIs(t, err, native.ErrNotFound)
		require.Equal(t, 1, count(api.calls, "ListPlatformApplications"))
	})
}

func Test_PlatformApplication_InvalidIdentifier(t *testing.T) {
	h, api := newHandler(awsfake.NewCloudControl())
	_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: application(func(p map[string]any) { p["Name"] = "a/b" })})
	requireRejected(t, err, "Platform and Name")
	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: application(func(p map[string]any) { delete(p, "Name") })})
	requireRejected(t, err, "Platform and Name")
	requireRejected(t, h.Delete(t.Context(), native.RegionScope(region), testName), "Platform and Name")
	require.Empty(t, api.calls)
}

func Test_PlatformApplication_EmptyCredentials(t *testing.T) {
	h, api := newHandler(awsfake.NewCloudControl())
	for _, platform := range platforms {
		template := func(credential string, principal string) map[string]any {
			return map[string]any{"Platform": platform, "Name": testName, "PlatformCredential": credential, "PlatformPrincipal": principal}
		}
		_, err := h.Identifier(template("", "principal"))
		requireRejected(t, err, "PlatformCredential")
		_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: template("", "principal")})
		requireRejected(t, err, "PlatformCredential")

		_, err = h.Identifier(template("key", ""))
		if platform == "GCM" {
			require.NoError(t, err, "GCM has no principal")
			continue
		}
		requireRejected(t, err, "PlatformPrincipal")
		_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: template("key", "")})
		requireRejected(t, err, "PlatformPrincipal")
	}
	require.Empty(t, api.calls)
}

func Test_PlatformApplication_ErrorsHideSecrets(t *testing.T) {
	ctx := t.Context()
	// The principal is inside the credential, and the credential's end overlaps the start of a second principal.
	secrets := func(p map[string]any) {
		p["PlatformPrincipal"] = "KEY-ID"
		p["PlatformCredential"] = "prefix-KEY-ID-SigningSecret42"
	}
	echoed := "Invalid parameter: values 'prefix-KEY-ID-SigningSecret42' and 'KEY-ID' were rejected"
	requireHidden := func(t *testing.T, message string) {
		t.Helper()
		require.Contains(t, message, "values '***' and '***' were rejected")
		for _, part := range []string{"prefix", "KEY-ID", "SigningSecret42"} {
			require.NotContains(t, message, part)
		}
	}

	t.Run("a create AWS rejects", func(t *testing.T) {
		h, api := newHandler(awsfake.NewCloudControl())
		api.errs["CreatePlatformApplication"] = invalid("%s", echoed)
		_, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: application(secrets)})
		requireRejected(t, err, "were rejected")
		requireHidden(t, err.Error())
	})

	t.Run("a create AWS throttles", func(t *testing.T) {
		h, api := newHandler(awsfake.NewCloudControl())
		api.errs["CreatePlatformApplication"] = apiError(http.StatusTooManyRequests, "Throttled", echoed)
		_, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: application(secrets)})
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.True(t, failure.Throttled)
		require.False(t, failure.ClientError)
		require.Equal(t, native.OutcomeRejected, failure.Outcome)
		requireHidden(t, err.Error())
	})

	t.Run("a create that fails on AWS's side", func(t *testing.T) {
		h, api := newHandler(awsfake.NewCloudControl())
		api.errs["CreatePlatformApplication"] = &smithy.OperationError{ServiceID: "SNS", OperationName: "CreatePlatformApplication", Err: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusInternalServerError}},
			Err:      &smithy.GenericAPIError{Code: "InternalError", Message: echoed, Fault: smithy.FaultServer},
		}}
		identifier, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: application(secrets)})
		require.Equal(t, testIdentifier, identifier, "AWS may have created the application")
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.Equal(t, native.OutcomeUnknown, failure.Outcome)
		require.False(t, failure.ClientError)
		requireHidden(t, err.Error())
	})

	t.Run("an update AWS rejects", func(t *testing.T) {
		h, api := newHandler(awsfake.NewCloudControl())
		_, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: application(nil)})
		require.NoError(t, err)
		current, err := h.Read(ctx, native.RegionScope(region), testIdentifier)
		require.NoError(t, err)
		api.errs["SetPlatformApplicationAttributes"] = invalid("%s", echoed)
		err = h.Update(ctx, update(t, current, application(secrets), true))
		requireRejected(t, err, "were rejected")
		requireHidden(t, err.Error())
	})

	t.Run("an update of an application deleted meanwhile", func(t *testing.T) {
		h, api := newHandler(awsfake.NewCloudControl())
		_, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: application(nil)})
		require.NoError(t, err)
		current, err := h.Read(ctx, native.RegionScope(region), testIdentifier)
		require.NoError(t, err)
		api.errs["SetPlatformApplicationAttributes"] = apiError(http.StatusNotFound, notFoundCode, echoed)
		err = h.Update(ctx, update(t, current, application(secrets), true))
		require.ErrorIs(t, err, native.ErrNotFound)
		requireHidden(t, err.Error())
	})
}

func Test_Redact(t *testing.T) {
	for _, tc := range []struct {
		name    string
		message string
		secrets []string
		want    string
	}{
		{"a secret inside another, shorter first", "got prefix-rest", []string{"prefix", "prefix-rest"}, "got ***"},
		{"a secret inside another, longer first", "got prefix-rest", []string{"prefix-rest", "prefix"}, "got ***"},
		{"secrets that overlap", "got abcdef", []string{"abcd", "cdef"}, "got ***"},
		{"a secret repeated", "aa1 and aa1", []string{"aa1"}, "*** and ***"},
		{"a secret that overlaps itself", "xaaax", []string{"aa"}, "x***x"},
		{"secrets side by side", "onetwo!", []string{"one", "two"}, "***!"},
		{"no secret, or an empty one", "nothing here", []string{""}, "nothing here"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, redact(tc.message, tc.secrets...))
		})
	}
}
