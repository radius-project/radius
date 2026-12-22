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

package opensearch

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/ratelimit"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/opensearch"
	"github.com/aws/aws-sdk-go-v2/service/opensearch/types"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// pkgHTTP is an HTTP client that answers each request with the next of its answers: a connection error, or a
// response with a status, an error type, and a body.
type pkgHTTP struct {
	answers []pkgAnswer
	calls   int
}

type pkgAnswer struct {
	err       error
	status    int
	errorType string
	body      string
}

func (c *pkgHTTP) Do(req *http.Request) (*http.Response, error) {
	a := c.answers[min(c.calls, len(c.answers)-1)]
	c.calls++
	if a.err != nil {
		return nil, a.err
	}
	header := http.Header{"Content-Type": []string{"application/json"}}
	if a.errorType != "" {
		header.Set("X-Amzn-Errortype", a.errorType)
	}
	return &http.Response{StatusCode: a.status, Header: header, Body: io.NopCloser(bytes.NewReader([]byte(a.body))), Request: req}, nil
}

// sdkPackageAPI returns the real SDK client, with its default retries, answering with answers.
func sdkPackageAPI(answers ...pkgAnswer) (*opensearch.Client, *pkgHTTP) {
	c := &pkgHTTP{answers: answers}
	return opensearch.New(opensearch.Options{Region: pkgRegion, Credentials: aws.AnonymousCredentials{}, HTTPClient: c}), c
}

// Test_Package_NoSDKRetry checks that the SDK doesn't send a change again on its own after a connection error, because
// a first attempt that reached AWS would make a retried create fail with ResourceAlreadyExistsException, which reads as
// a create AWS rejected, and a retried update or association import the file or deploy the domain again.
func Test_Package_NoSDKRetry(t *testing.T) {
	reset := pkgAnswer{err: errors.New("read tcp 10.0.0.1:443: connection reset by peer")}
	exists := pkgAnswer{status: http.StatusConflict, errorType: "ResourceAlreadyExistsException", body: `{"message":"exists"}`}
	client, c := sdkPackageAPI(reset, exists)
	h := NewPackage(client, newPkgFake(awsfake.NewCloudControl()))
	_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(pkgRegion), Properties: dictionaryTemplate()})
	require.Equal(t, 1, c.calls, "the SDK sent the create again")
	var failure *native.Failure
	require.False(t, errors.As(err, &failure), "AWS may have taken the create, so it isn't rejected: %v", err)

	described := pkgAnswer{status: http.StatusOK, body: `{"PackageDetailsList":[{"PackageID":"F123456789","PackageStatus":"AVAILABLE","AvailablePackageVersion":"v1"}]}`}
	client, c = sdkPackageAPI(described, reset, described)
	h = NewPackage(client, newPkgFake(awsfake.NewCloudControl()))
	err = h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(pkgRegion), Identifier: "F123456789", Desired: dictionaryTemplate()})
	require.Error(t, err)
	require.Equal(t, 2, c.calls, "the SDK sent the update again")

	client, c = sdkPackageAPI(pkgAnswer{status: http.StatusOK, body: `{"DomainPackageDetailsList":[]}`}, reset, described)
	a := NewPackageAssociation(client)
	_, err = a.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(pkgRegion), Properties: map[string]any{"DomainName": "logs", "PackageID": "F123456789"}})
	require.Error(t, err)
	require.Equal(t, 2, c.calls, "the SDK sent the association again")
}

// Test_Package_FindMismatchKeepsNoID checks that Find, and an association create that finds an association with
// other values, return no identifier with their error, because UCP keeps an identifier returned with an error, and a
// later DELETE would delete what it names. An empty prerequisite list AWS returns is a value, not a missing one.
func Test_Package_FindMismatchKeepsNoID(t *testing.T) {
	h, _ := newPackageHandler()
	pluginPackage := map[string]any{"PackageName": "plugin", "PackageType": "ZIP-PLUGIN", "PackageSource": source("plugin.zip")}
	createPackage(t, h, withProps(pluginPackage, map[string]any{"EngineVersion": "OpenSearch_2.15"}))
	createPackage(t, h, withProps(pluginPackage, map[string]any{"EngineVersion": "OpenSearch_2.17"}))
	id, err := h.Find(t.Context(), native.CreateRequest{Scope: native.RegionScope(pkgRegion), Properties: map[string]any{"PackageName": "plugin", "PackageType": "ZIP-PLUGIN"}})
	require.ErrorContains(t, err, "match the interrupted create")
	require.Empty(t, id)

	a, aapi := newAssociationHandler()
	aapi.echoOptional = true
	createAssociation(t, a, pluginTemplate)
	createAssociation(t, a, licenseTemplate)
	id, err = a.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(pkgRegion), Properties: map[string]any{"DomainName": "logs", "PackageID": license}})
	requirePkgRejectedBefore(t, err, "other PrerequisitePackageIDList")
	require.Empty(t, id)

	createAssociation(t, a, map[string]any{"DomainName": "logs", "PackageID": "F111111111", "PrerequisitePackageIDList": []any{}})
	_, err = a.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(pkgRegion), Properties: map[string]any{
		"DomainName": "logs", "PackageID": "F111111111", "PrerequisitePackageIDList": []any{plugin},
	}})
	requirePkgRejectedBefore(t, err, "other PrerequisitePackageIDList")
}

// requirePkgUnresolvedOwner checks that err says Radius can't tell who owns the package id, and is neither a rejected
// failure nor not found, so UCP keeps the record of a lost create instead of taking it as never made.
func requirePkgUnresolvedOwner(t *testing.T, err error, id string) {
	t.Helper()
	require.ErrorContains(t, err, "can't tell")
	require.ErrorContains(t, err, id)
	require.NotErrorIs(t, err, native.ErrNotFound)
	var failure *native.Failure
	if errors.As(err, &failure) {
		require.NotEqual(t, native.OutcomeRejected, failure.Outcome)
	}
}

// Test_Package_FindOwner checks that Find takes a package as another owner's only when PackageOwner is another
// account ID. AWS doesn't document PackageOwner's format and marks it optional, so a package without one, or with
// another form, is unresolved: Find fails, and a DELETE after a lost create keeps the record instead of leaving the
// package in AWS.
func Test_Package_FindOwner(t *testing.T) {
	for name, tc := range map[string]struct {
		owner any
		found bool
	}{
		"own account":        {owner: pkgAccount, found: true},
		"another account":    {owner: "210987654321"},
		"missing":            {owner: nil},
		"empty":              {owner: ""},
		"another form":       {owner: "arn:aws:iam::" + pkgAccount + ":root"},
		"account-like token": {owner: "12345678901"},
	} {
		t.Run(name, func(t *testing.T) {
			h, api := newPackageHandler()
			id := createPackage(t, h, dictionaryTemplate())
			p := api.store.Resource(packageType, id)
			if tc.owner == nil {
				delete(p, "PackageOwner")
			} else {
				p["PackageOwner"] = tc.owner
			}
			api.store.Put(packageType, id, p)
			template := withProps(dictionaryTemplate(), map[string]any{"PackageSource": nil})
			found, err := h.Find(t.Context(), native.CreateRequest{Scope: native.RegionScope(pkgRegion), Properties: template})
			switch {
			case tc.found:
				require.NoError(t, err)
				require.Equal(t, id, found)
			case tc.owner == "210987654321":
				require.NoError(t, err)
				require.Empty(t, found)
			default:
				requirePkgUnresolvedOwner(t, err, id)
				require.Empty(t, found)
			}
		})
	}
}

// Test_Package_UpdateAfterOutsideUpdate checks that an update whose package someone else updated after UCP saved its
// state still imports the template's file, and waits for its own version, instead of taking the other one as its own.
func Test_Package_UpdateAfterOutsideUpdate(t *testing.T) {
	h, api := newPackageHandler()
	id := createPackage(t, h, dictionaryTemplate())
	request := packageUpdate(t, h, id, withProps(dictionaryTemplate(), map[string]any{"PackageSource": source("synonyms-2.txt")}))
	state, err := h.UpdateState(t.Context(), native.RegionScope(pkgRegion), id, nil)
	require.NoError(t, err)
	request.State = state

	// Outside Radius, someone imports another file, and AWS is still importing it.
	_, err = api.UpdatePackage(t.Context(), &opensearch.UpdatePackageInput{PackageID: aws.String(id), PackageSource: &types.PackageSource{
		S3BucketName: aws.String(pkgBucket), S3Key: aws.String("stopwords.txt"),
	}})
	require.NoError(t, err)
	for range 2 {
		_, err := h.Read(t.Context(), native.RegionScope(pkgRegion), id)
		require.NoError(t, err)
	}
	requirePkgConflict(t, h.Update(t.Context(), request), "still importing")
	require.Equal(t, 1, api.calls["UpdatePackage"])

	// Once it is done, the update imports the template's file and waits for that version.
	require.NoError(t, settlePackages(t.Context(), api))
	require.NoError(t, h.Update(t.Context(), request))
	require.Equal(t, 2, api.calls["UpdatePackage"])
	p, err := h.UpdateProgress(t.Context(), native.RegionScope(pkgRegion), id, state)
	require.NoError(t, err)
	require.False(t, p.Done, "the outside version isn't this update's")
	require.Nil(t, waitUpdate(t, h, id, state).Failure)
	require.Equal(t, source("synonyms-2.txt"), api.store.Resource(packageType, id)["PackageSource"])
}

// Test_Package_UpdateReplacedOutside checks that an update another one replaced before UCP saw it finish fails, so
// UCP doesn't record the template's file as what AWS has.
func Test_Package_UpdateReplacedOutside(t *testing.T) {
	h, api := newPackageHandler()
	id := createPackage(t, h, dictionaryTemplate())
	request := packageUpdate(t, h, id, withProps(dictionaryTemplate(), map[string]any{"PackageSource": source("synonyms-2.txt")}))
	state, err := h.UpdateState(t.Context(), native.RegionScope(pkgRegion), id, nil)
	require.NoError(t, err)
	request.State = state
	require.NoError(t, h.Update(t.Context(), request))
	require.NoError(t, settlePackages(t.Context(), api))
	_, err = api.UpdatePackage(t.Context(), &opensearch.UpdatePackageInput{PackageID: aws.String(id), PackageSource: &types.PackageSource{
		S3BucketName: aws.String(pkgBucket), S3Key: aws.String("stopwords.txt"),
	}})
	require.NoError(t, err)
	require.NoError(t, settlePackages(t.Context(), api))

	p, err := h.UpdateProgress(t.Context(), native.RegionScope(pkgRegion), id, state)
	require.NoError(t, err)
	require.True(t, p.Done)
	require.NotNil(t, p.Failure)
	require.Contains(t, p.Failure.Message, "another update")
}

// Test_Package_HistoryFails checks that an update sent again, and the wait for an update, fail when AWS can't list the
// package's versions, and that the update sends nothing then.
func Test_Package_HistoryFails(t *testing.T) {
	h, api := newPackageHandler()
	id := createPackage(t, h, dictionaryTemplate())
	request := packageUpdate(t, h, id, withProps(dictionaryTemplate(), map[string]any{"PackageSource": source("synonyms-2.txt")}))
	state, err := h.UpdateState(t.Context(), native.RegionScope(pkgRegion), id, nil)
	require.NoError(t, err)
	request.State = state
	require.NoError(t, h.Update(t.Context(), request))
	require.NoError(t, settlePackages(t.Context(), api))

	api.errs["GetPackageVersionHistory"] = errors.New("history down")
	requirePkgRejectedBefore(t, h.Update(t.Context(), request), "history down")
	_, err = h.UpdateProgress(t.Context(), native.RegionScope(pkgRegion), id, state)
	require.ErrorContains(t, err, "history down")
	require.Equal(t, 1, api.calls["UpdatePackage"])
}

// pkgHistoryTimes is a package API whose version history leaves out or repeats CreatedAt, which the docs make optional.
// With noVersions, it also leaves out the versions and update times, which the docs make optional too: PackageVersion
// in the history, and AvailablePackageVersion and LastUpdatedAt in DescribePackages.
type pkgHistoryTimes struct {
	*pkgFake
	edit       func(list []types.PackageVersionHistory)
	noVersions bool
}

func (p pkgHistoryTimes) GetPackageVersionHistory(ctx context.Context, in *opensearch.GetPackageVersionHistoryInput, opts ...func(*opensearch.Options)) (*opensearch.GetPackageVersionHistoryOutput, error) {
	out, err := p.pkgFake.GetPackageVersionHistory(ctx, in, opts...)
	if err == nil {
		out.PackageVersionHistoryList = slices.Clone(out.PackageVersionHistoryList)
		if p.noVersions {
			for i := range out.PackageVersionHistoryList {
				out.PackageVersionHistoryList[i].PackageVersion = nil
			}
		}
		if p.edit != nil {
			p.edit(out.PackageVersionHistoryList)
		}
	}
	return out, err
}

func (p pkgHistoryTimes) DescribePackages(ctx context.Context, in *opensearch.DescribePackagesInput, opts ...func(*opensearch.Options)) (*opensearch.DescribePackagesOutput, error) {
	out, err := p.pkgFake.DescribePackages(ctx, in, opts...)
	if err == nil && p.noVersions {
		out.PackageDetailsList = slices.Clone(out.PackageDetailsList)
		for i := range out.PackageDetailsList {
			out.PackageDetailsList[i].AvailablePackageVersion = nil
			out.PackageDetailsList[i].LastUpdatedAt = nil
		}
	}
	return out, err
}

// Test_Package_UpdateHistoryTimes checks how an update ends when the version history leaves out or repeats CreatedAt.
// When AWS reports the package's current version and the update's version, they show the update is done, whatever the
// times. Without them, an update is done only when its version is the newest; a version without CreatedAt, or with
// the same one, leaves that unknown, so the update keeps waiting, until UCP's timeout, rather than failing as replaced.
func Test_Package_UpdateHistoryTimes(t *testing.T) {
	edits := map[string]func(list []types.PackageVersionHistory){
		"other version without CreatedAt": func(list []types.PackageVersionHistory) { list[0].CreatedAt = nil },
		"other version at the same time":  func(list []types.PackageVersionHistory) { list[0].CreatedAt = list[len(list)-1].CreatedAt },
		"own version without CreatedAt":   func(list []types.PackageVersionHistory) { list[len(list)-1].CreatedAt = nil },
		"no CreatedAt at all": func(list []types.PackageVersionHistory) {
			for i := range list {
				list[i].CreatedAt = nil
			}
		},
	}
	start := func(t *testing.T, api *pkgFake, h *Package) (string, string) {
		id := createPackage(t, h, dictionaryTemplate())
		request := packageUpdate(t, h, id, withProps(dictionaryTemplate(), map[string]any{"PackageSource": source("synonyms-2.txt")}))
		state, err := h.UpdateState(t.Context(), native.RegionScope(pkgRegion), id, nil)
		require.NoError(t, err)
		request.State = state
		require.NoError(t, h.Update(t.Context(), request))
		require.NoError(t, settlePackages(t.Context(), api))
		return id, state
	}
	for name, edit := range edits {
		t.Run("versions/"+name, func(t *testing.T) {
			api := newPkgFake(awsfake.NewCloudControl())
			h := NewPackage(pkgHistoryTimes{pkgFake: api, edit: edit}, api)
			id, state := start(t, api, h)
			p, err := h.UpdateProgress(t.Context(), native.RegionScope(pkgRegion), id, state)
			require.NoError(t, err)
			require.True(t, p.Done, "the current version is the update's")
			require.Nil(t, p.Failure)
		})
		t.Run("no versions/"+name, func(t *testing.T) {
			api := newPkgFake(awsfake.NewCloudControl())
			h := NewPackage(pkgHistoryTimes{pkgFake: api, edit: edit, noVersions: true}, api)
			id, state := start(t, api, h)
			for range 5 {
				p, err := h.UpdateProgress(t.Context(), native.RegionScope(pkgRegion), id, state)
				require.NoError(t, err)
				require.False(t, p.Done, "the history can't show the update's version is the newest, or that another replaced it: %+v", p)
			}
		})
	}
	t.Run("no versions/newest", func(t *testing.T) {
		api := newPkgFake(awsfake.NewCloudControl())
		h := NewPackage(pkgHistoryTimes{pkgFake: api, noVersions: true}, api)
		id, state := start(t, api, h)
		p, err := h.UpdateProgress(t.Context(), native.RegionScope(pkgRegion), id, state)
		require.NoError(t, err)
		require.True(t, p.Done)
		require.Nil(t, p.Failure)
	})
	t.Run("no versions/replaced", func(t *testing.T) {
		api := newPkgFake(awsfake.NewCloudControl())
		h := NewPackage(pkgHistoryTimes{pkgFake: api, noVersions: true}, api)
		id, state := start(t, api, h)
		_, err := api.UpdatePackage(t.Context(), &opensearch.UpdatePackageInput{PackageID: aws.String(id), PackageSource: &types.PackageSource{
			S3BucketName: aws.String(pkgBucket), S3Key: aws.String("stopwords.txt"),
		}})
		require.NoError(t, err)
		require.NoError(t, settlePackages(t.Context(), api))
		p, err := h.UpdateProgress(t.Context(), native.RegionScope(pkgRegion), id, state)
		require.NoError(t, err)
		require.True(t, p.Done)
		require.NotNil(t, p.Failure)
		require.Contains(t, p.Failure.Message, "another update")
	})
}

// Test_Package_UpdateResendWithoutVersions checks that an update sent again finds its version in the history even
// when AWS leaves out the package's version and update time, which the docs make optional, so it doesn't import the
// file a second time.
func Test_Package_UpdateResendWithoutVersions(t *testing.T) {
	api := newPkgFake(awsfake.NewCloudControl())
	h := NewPackage(pkgHistoryTimes{pkgFake: api, noVersions: true}, api)
	id := createPackage(t, h, dictionaryTemplate())
	request := packageUpdate(t, h, id, withProps(dictionaryTemplate(), map[string]any{"PackageSource": source("synonyms-2.txt")}))
	state, err := h.UpdateState(t.Context(), native.RegionScope(pkgRegion), id, nil)
	require.NoError(t, err)
	request.State = state
	require.NoError(t, h.Update(t.Context(), request))
	require.NoError(t, settlePackages(t.Context(), api))
	require.NoError(t, h.Update(t.Context(), request))
	require.Equal(t, 1, api.calls["UpdatePackage"], "the update reached AWS, so sending it again changes nothing")
}

// Test_Suite_PackageEmptyDescription runs the suite with an empty description, which AWS returns empty or not at all,
// so its redeploy cases check that an unchanged template changes nothing.
func Test_Suite_PackageEmptyDescription(t *testing.T) {
	properties := withProps(dictionaryTemplate(), map[string]any{"PackageDescription": ""})
	nativetest.Run(t, nativetest.Suite{
		TypeName:    packageType,
		Schema:      readSchemaFile(t, "aws-opensearchservice-package.json"),
		Metadata:    readSchemaFile(t, "aws-opensearchservice-package.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			api := newPkgFake(store)
			return NewPackage(api, api)
		},
		IdentifierProperty: "PackageID",
		WriteOnly:          []string{"PackageSource", "PackageConfiguration", "PackageEncryptionOptions", "PackageVendingOptions"},
		Properties:         properties,
		Changed:            withProps(properties, map[string]any{"PackageDescription": "Synonyms"}),
		API:                packageAPI,
	})
}

// Test_Package_LengthsCountCharacters checks that the handler and the fake count characters, not UTF-8 bytes, against
// the documented length limits, as Smithy's length trait does, using a two-byte character at each limit.
func Test_Package_LengthsCountCharacters(t *testing.T) {
	limits := map[string]struct {
		limit int
		set   func(properties map[string]any, value string)
	}{
		"PackageDescription": {1024, func(p map[string]any, v string) { p["PackageDescription"] = v }},
		"S3Key": {1024, func(p map[string]any, v string) {
			p["PackageSource"] = map[string]any{"S3BucketName": pkgBucket, "S3Key": v}
		}},
		"S3BucketName": {63, func(p map[string]any, v string) {
			p["PackageSource"] = map[string]any{"S3BucketName": v, "S3Key": "synonyms.txt"}
		}},
		"KmsKeyIdentifier": {500, func(p map[string]any, v string) {
			p["PackageEncryptionOptions"] = map[string]any{"EncryptionEnabled": true, "KmsKeyIdentifier": v}
		}},
	}
	for name, l := range limits {
		t.Run(name, func(t *testing.T) {
			h, api := newPackageHandler()
			at := withProps(dictionaryTemplate(), nil)
			l.set(at, strings.Repeat("é", l.limit))
			// The fake has no S3 object with such a name, so only the create call is checked, not the import.
			_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(pkgRegion), Properties: at})
			require.NoError(t, err)

			over := withProps(dictionaryTemplate(), map[string]any{"PackageName": "other"})
			l.set(over, strings.Repeat("é", l.limit+1))
			_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(pkgRegion), Properties: over})
			requirePkgRejectedBefore(t, err, name)

			in, err := packageInput(withProps(over, nil))
			require.Error(t, err)
			require.Nil(t, in)
			sdk := &opensearch.CreatePackageInput{}
			require.NoError(t, awsapi.Decode(over, sdk))
			_, err = api.CreatePackage(t.Context(), sdk)
			require.ErrorContains(t, err, name, "the fake rejects it as AWS does")
		})
	}

	api := newPkgFake(awsfake.NewCloudControl())
	h := NewPackage(api, api)
	id := createPackage(t, h, dictionaryTemplate())
	for n, wantErr := range map[int]bool{160: false, 161: true} {
		_, err := api.UpdatePackage(t.Context(), &opensearch.UpdatePackageInput{
			PackageID: aws.String(id), CommitMessage: aws.String(strings.Repeat("é", n)),
			PackageSource: &types.PackageSource{S3BucketName: aws.String(pkgBucket), S3Key: aws.String("synonyms-2.txt")},
		})
		if wantErr {
			require.ErrorContains(t, err, "CommitMessage")
		} else {
			require.NoError(t, err)
			require.NoError(t, settlePackages(t.Context(), api))
		}
	}
}

// sdkRetryingPackageAPI returns the real SDK client, with the SDK's standard retries and no backoff, and attempts
// recorded as handlers.All records them, answering with answers.
func sdkRetryingPackageAPI(answers ...pkgAnswer) (*opensearch.Client, *pkgHTTP) {
	c := &pkgHTTP{answers: answers}
	return opensearch.New(opensearch.Options{
		Region: pkgRegion, Credentials: aws.AnonymousCredentials{}, HTTPClient: c,
		APIOptions: []func(*middleware.Stack) error{awsapi.RecordAttempts},
		Retryer: retry.NewStandard(func(o *retry.StandardOptions) {
			o.Backoff = retry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 0, nil })
			o.RateLimiter = ratelimit.None
		}),
	}), c
}

// Test_Package_ConflictAfterRetry checks that a ConflictException the SDK got only after an earlier attempt that may
// have reached AWS is an unknown outcome, not a busy package or domain that applied nothing: the first attempt of the
// delete or dissociation may have started it.
func Test_Package_ConflictAfterRetry(t *testing.T) {
	failed := pkgAnswer{status: http.StatusInternalServerError, errorType: "InternalException", body: `{"message":"internal error"}`}
	conflict := pkgAnswer{status: http.StatusConflict, errorType: "ConflictException", body: `{"message":"the package is being deleted"}`}
	requireUnknown := func(t *testing.T, err error, c *pkgHTTP) {
		t.Helper()
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.False(t, failure.Conflict, "%v", err)
		require.Equal(t, native.OutcomeUnknown, failure.Outcome, "%v", err)
		require.Equal(t, 3, c.calls, "the read, the first attempt, and the retry")
	}

	described := pkgAnswer{status: http.StatusOK, body: `{"PackageDetailsList":[{"PackageID":"F123456789","PackageStatus":"AVAILABLE"}]}`}
	client, c := sdkRetryingPackageAPI(described, failed, conflict)
	requireUnknown(t, NewPackage(client, nil).Delete(t.Context(), native.RegionScope(pkgRegion), "F123456789"), c)

	listed := pkgAnswer{status: http.StatusOK, body: `{"DomainPackageDetailsList":[{"DomainName":"logs","PackageID":"F123456789","DomainPackageStatus":"ACTIVE"}]}`}
	client, c = sdkRetryingPackageAPI(listed, failed, conflict)
	requireUnknown(t, NewPackageAssociation(client).Delete(t.Context(), native.RegionScope(pkgRegion), "logs|F123456789"), c)

	// A conflict AWS answered at once is still busy.
	client, _ = sdkRetryingPackageAPI(described, conflict)
	requirePkgConflict(t, NewPackage(client, nil).Delete(t.Context(), native.RegionScope(pkgRegion), "F123456789"), "dependsOn")
	client, _ = sdkRetryingPackageAPI(listed, conflict)
	requirePkgConflict(t, NewPackageAssociation(client).Delete(t.Context(), native.RegionScope(pkgRegion), "logs|F123456789"), "dependsOn")
}
