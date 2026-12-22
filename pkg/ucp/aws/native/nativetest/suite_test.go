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
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/aws/schemas"
	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativefake"
	"github.com/radius-project/radius/pkg/ucp/aws/records"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

// Test_Suite_NativeType runs the suite for a fake handler of a type that has a CloudFormation type. Its identifier
// is its name, which UCP generates when the template leaves it out, and its read returns the password, as some service
// APIs return secrets. Its API also serves another product, its update makes one call per change, and AWS returns
// EngineVersion and Tier in another form: Tier by the schema's propertyTransform, and EngineVersion by the handler's
// rule.
func Test_Suite_NativeType(t *testing.T) {
	cluster := func(changes map[string]any) map[string]any {
		properties := map[string]any{"Name": "app-cluster", "Engine": "docdb", "EngineVersion": "5.0", "Size": 1, "Tier": "standard", "MasterUserPassword": "p@ss-one"}
		for k, v := range changes {
			if v == nil {
				delete(properties, k)
			} else {
				properties[k] = v
			}
		}
		return properties
	}
	Run(t, Suite{
		TypeName: "AWS::Test::Cluster",
		Schema: `{
			"typeName": "AWS::Test::Cluster",
			"properties": {"Name": {"type": "string", "minLength": 1, "maxLength": 16, "pattern": "^[a-z][a-z0-9-]*$"}},
			"primaryIdentifier": ["/properties/Name"],
			"createOnlyProperties": ["/properties/Name", "/properties/Engine"],
			"writeOnlyProperties": ["/properties/MasterUserPassword"],
			"propertyTransform": {"/properties/Tier": "$uppercase(Tier)"}
		}`,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			h := nativefake.New("AWS::Test::Cluster", store)
			h.Opts.List = native.ListRegion
			h.Opts.NameProperty = "Name"
			h.Opts.Equivalent = func(path string, template any, aws any) bool {
				return path == "EngineVersion" && aws == fmt.Sprint(template)+".0"
			}
			h.Waits = 2
			h.CreateOnly = []string{"Name", "Engine"}
			// Longer than a request waits, so every case also runs with a 409 for a create AWS doesn't show yet.
			h.Opts.CreateVisibility = time.Minute
			h.ReturnsWriteOnly = true
			h.ProductProperty, h.Product = "Engine", "docdb"
			h.Opts.ReadyTimeout = time.Hour
			return h
		},
		Busy:               busyFake,
		IdentifierProperty: "Name",
		WriteOnly:          []string{"MasterUserPassword"},
		Properties:         cluster(nil),
		Identifier:         "app-cluster",
		Changed:            cluster(map[string]any{"Size": 2}),
		ChangedWriteOnly:   cluster(map[string]any{"MasterUserPassword": "p@ss-two"}),
		Removable:          "Tier",
		CreateOnlyChange:   cluster(map[string]any{"Engine": "mongo"}),
		OtherForm:          map[string]any{"EngineVersion": "5.0.0", "Tier": "STANDARD"},
		OtherProduct: func(store *awsfake.CloudControl, identifier string) {
			store.Put("AWS::Test::Cluster", identifier, map[string]any{"Name": identifier, "Engine": "aurora-postgresql"})
		},
		MultiCall: cluster(map[string]any{"Size": 3, "Description": "three calls", "Tier": nil}),
		Calls:     3,
		FailCall: func(handler native.Handler, call int, err error) {
			handler.(*nativefake.Handler).FailOn(call, err)
		},
	})
}

// busyFake makes every start call of a nativefake handler report a busy parent until the returned function runs.
func busyFake(handler native.Handler, store *awsfake.CloudControl, properties map[string]any) func() {
	fake, ok := handler.(*nativefake.Handler)
	if !ok {
		fake = handler.(partOf).Handler
	}
	fake.SetBusy(-1)
	return func() { fake.SetBusy(0) }
}

// settingSuite returns the suite for a fake handler of an account or region setting with no CloudFormation type, whose
// metadata sets onDelete and identityScope. A reset sets the setting to resetTo, or removes it when resetTo is nil.
func settingSuite(onDelete schemas.OnDelete, scope schemas.IdentityScope, resetTo map[string]any) Suite {
	const typeName = "AWS::Test::Setting"
	return Suite{
		TypeName:    typeName,
		HandWritten: true,
		Schema: `{
			"typeName": "AWS::Test::Setting",
			"properties": {"Id": {"type": "string"}, "MinimumLength": {"type": "integer"}, "RequireSymbols": {"type": "boolean"}},
			"primaryIdentifier": ["/properties/Id"],
			"createOnlyProperties": ["/properties/Id"],
			"handlers": {
				"create": {"permissions": ["test:PutSetting"]},
				"read": {"permissions": ["test:GetSetting"]},
				"update": {"permissions": ["test:PutSetting"]},
				"delete": {"permissions": ["test:DeleteSetting"]}
			}
		}`,
		Metadata: fmt.Sprintf(`{"typeName": %q, "identityScope": %q, "onDelete": %q}`, typeName, scope, onDelete),
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			h := nativefake.New(typeName, store)
			h.CreateOnly = []string{"Id"}
			h.ResetTo = resetTo
			h.Opts.ReadyTimeout = time.Hour
			return h
		},
		Busy:               busyFake,
		IdentifierProperty: "Id",
		Properties:         map[string]any{"Id": "default", "MinimumLength": 12, "RequireSymbols": true},
		Identifier:         "default",
		Changed:            map[string]any{"Id": "default", "MinimumLength": 14, "RequireSymbols": true},
		Removable:          "RequireSymbols",
		ResetTo:            resetTo,
		// MinimumLength is lowered outside Radius.
		ChangedOutside: &ChangedOutside{
			Properties: map[string]any{"Id": "default", "MinimumLength": 12, "RequireSymbols": true},
			Change: func(stored map[string]any) map[string]any {
				stored["MinimumLength"] = 6
				return stored
			},
			Restored: func(stored map[string]any) bool { return fmt.Sprint(stored["MinimumLength"]) == "12" },
		},
	}
}

// Test_Suite_Settings runs the suite for a setting with each onDelete value, with account and region identity scopes.
func Test_Suite_Settings(t *testing.T) {
	tests := []struct {
		name     string
		onDelete schemas.OnDelete
		scope    schemas.IdentityScope
		resetTo  map[string]any
	}{
		{"reset to a default", schemas.OnDeleteReset, schemas.IdentityScopeAccount, map[string]any{"Id": "default", "MinimumLength": 8}},
		{"reset to absent", schemas.OnDeleteReset, schemas.IdentityScopeRegion, nil},
		{"nothing", schemas.OnDeleteNothing, schemas.IdentityScopeAccount, nil},
		{"leave", schemas.OnDeleteLeave, schemas.IdentityScopeRegion, nil},
		{"reject", schemas.OnDeleteReject, schemas.IdentityScopeAccount, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			Run(t, settingSuite(tt.onDelete, tt.scope, tt.resetTo))
		})
	}
}

// Test_Suite_AlwaysPresent runs the suite for a setting AWS always has, at its default until a deploy changes it, and
// back at the default after a delete resets it. The first deploy takes it over and updates it.
func Test_Suite_AlwaysPresent(t *testing.T) {
	defaults := map[string]any{"Id": "default", "MinimumLength": 8}
	suite := settingSuite(schemas.OnDeleteReset, schemas.IdentityScopeAccount, defaults)
	settings := suite.NewHandler
	suite.NewHandler = func(store *awsfake.CloudControl) native.Handler {
		store.Put(suite.TypeName, "default", defaults)
		return settings(store)
	}
	suite.AlwaysPresent = true
	Run(t, suite)
}

// partOf is a fake handler of a resource that is part of something AWS has before any deploy, such as the running
// state of an EC2 instance. UCP calls Create only when a read finds nothing, and then AWS has nothing it can create.
type partOf struct {
	*nativefake.Handler
}

func (h partOf) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	return "", &native.Failure{Message: "AWS has no such instance", ClientError: true, Outcome: native.OutcomeRejected}
}

// Identifier returns Id in lowercase, as AWS stores it, and rejects a template whose MinimumLength isn't a number
// before any AWS call.
func (h partOf) Identifier(properties map[string]any) (string, error) {
	if _, ok := properties["MinimumLength"].(float64); !ok {
		return "", &native.Failure{Message: "MinimumLength must be a number", ClientError: true, Outcome: native.OutcomeRejected}
	}
	id, _ := properties["Id"].(string)
	return strings.ToLower(id), nil
}

// Test_Suite_CreateFails runs the suite for a resource that is part of something AWS has before any deploy, which the
// first deploy takes over, and whose create fails.
func Test_Suite_CreateFails(t *testing.T) {
	suite := settingSuite(schemas.OnDeleteNothing, schemas.IdentityScopeRegion, nil)
	settings := suite.NewHandler
	suite.NewHandler = func(store *awsfake.CloudControl) native.Handler {
		store.Put(suite.TypeName, "default", map[string]any{"Id": "default", "MinimumLength": 8})
		return partOf{settings(store).(*nativefake.Handler)}
	}
	suite.AlwaysPresent, suite.CreateFails = true, true
	// AWS has the resource before the deploy, so a rejected template leaves AWS with one, not none.
	suite.Invalid = []map[string]any{{"Id": "default", "MinimumLength": "twelve"}}
	// AWS stores Id in lowercase, so a template in another case names the same resource, and a delete leaves it.
	suite.Schema = strings.Replace(suite.Schema, `"primaryIdentifier"`, `"propertyTransform": {"/properties/Id": "$lowercase(Id)"}, "primaryIdentifier"`, 1)
	suite.SameResource = []map[string]any{{"Id": "Default", "MinimumLength": 12, "RequireSymbols": true}}
	Run(t, suite)
}

// acceptance is a fake handler whose create accepts a request from another account: once the resource it accepted
// is gone, AWS has no request to accept, so a create of the same identifier fails.
type acceptance struct {
	*nativefake.Handler
	accepted map[string]bool
}

func (h acceptance) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	id, _ := request.Properties["Id"].(string)
	if h.accepted[id] {
		return "", &native.Failure{Message: "AWS has no request to accept", ClientError: true, Outcome: native.OutcomeRejected}
	}
	h.accepted[id] = true
	return h.Handler.Create(ctx, request)
}

// Test_Suite_CreateFails_Acceptance checks that a deploy after an acceptance AWS shows late is deleted outside Radius
// gets 400 and removes the record, once the window in which AWS may not show the acceptance passes.
func Test_Suite_CreateFails_Acceptance(t *testing.T) {
	suite := settingSuite(schemas.OnDeleteDelete, schemas.IdentityScopeRegion, nil)
	settings := suite.NewHandler
	accepted := map[string]bool{}
	suite.NewHandler = func(store *awsfake.CloudControl) native.Handler {
		h := settings(store).(*nativefake.Handler)
		h.Opts.Recovery = native.RecoverByIdentifier
		h.Opts.CreateVisibility = time.Minute
		return acceptance{Handler: h, accepted: accepted}
	}
	suite.CreateFails = true
	suite.deletedOutsideRadius(t)
}

// assignedSchema is the schema of a type whose identifier, Id, AWS assigns.
func assignedSchema(typeName string) string {
	return `{
		"typeName": "` + typeName + `",
		"primaryIdentifier": ["/properties/Id"],
		"readOnlyProperties": ["/properties/Id"],
		"writeOnlyProperties": ["/properties/SharedKey"]
	}`
}

// assignedSuite returns the suite for a fake handler of a type whose identifier AWS assigns, which finds a lost create
// as recovery says.
func assignedSuite(typeName string, recovery native.Recovery) Suite {
	return Suite{
		TypeName: typeName,
		Schema:   assignedSchema(typeName),
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			h := nativefake.New(typeName, store)
			h.Opts.Recovery = recovery
			h.Opts.List = native.ListRegion
			h.Waits = 1
			return h
		},
		IdentifierProperty: "Id",
		WriteOnly:          []string{"SharedKey"},
		Properties:         map[string]any{"Description": "vpn", "Size": 1, "SharedKey": "k3y-one"},
		Changed:            map[string]any{"Description": "vpn", "Size": 2, "SharedKey": "k3y-one"},
		ChangedWriteOnly:   map[string]any{"Description": "vpn", "Size": 1, "SharedKey": "k3y-two"},
		Removable:          "Description",
	}
}

// Test_Suite_Resend runs the suite for a type whose API takes an idempotency token: UCP finds a lost create by
// sending it again with the record's client token.
func Test_Suite_Resend(t *testing.T) {
	Run(t, assignedSuite("AWS::Test::Endpoint", native.RecoverByResend))
}

// Test_Suite_Search runs the suite for a type whose API takes no idempotency token: the handler tags the create with
// the record's client token and finds a lost create by that tag.
func Test_Suite_Search(t *testing.T) {
	Run(t, assignedSuite("AWS::Test::Permission", native.RecoverBySearch))
}

// Test_Suite_ShowsCreatesLate runs the suite for fake handlers of types whose AWS lists or describes show a create a
// few seconds late (native.Options.CreateVisibility), for each way to find a lost create.
func Test_Suite_ShowsCreatesLate(t *testing.T) {
	for name, recovery := range map[string]native.Recovery{"Search": native.RecoverBySearch, "Resend": native.RecoverByResend} {
		// A request waits out the short window, and gets 409 within the long one.
		for _, window := range []time.Duration{10 * time.Second, time.Minute} {
			t.Run(fmt.Sprintf("%s %s", name, window), func(t *testing.T) {
				s := assignedSuite("AWS::Test::Late"+name, recovery)
				newHandler := s.NewHandler
				s.NewHandler = func(store *awsfake.CloudControl) native.Handler {
					h := newHandler(store).(*nativefake.Handler)
					h.Opts.CreateVisibility = window
					if window > time.Minute/2 {
						// Progress finds the create done at once, so a request that recovers it goes on to read it.
						h.Waits = 0
					}
					return h
				}
				Run(t, s)
			})
		}
	}
}

// Test_Suite_HandWrittenType runs the suite for a fake handler of a test-only type with no CloudFormation type. Its
// schema and metadata are files in testdata/handwritten, laid out as in pkg/aws/schemas/handwritten, so they load
// with the same rules. Its identifier values contain "|" and "/", so it has its own identifier encoding.
func Test_Suite_HandWrittenType(t *testing.T) {
	const typeName = "AWS::Test::Object"
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join("testdata", "handwritten", name))
		require.NoError(t, err)
		return string(data)
	}
	identifierOf := func(properties map[string]any) (string, error) {
		bucket, _ := properties["Bucket"].(string)
		key, _ := properties["Key"].(string)
		if bucket == "" || key == "" {
			return "", nil
		}
		// Like an S3 ARN, the identifier keeps "/" and "..", which UCP escapes only in resource IDs.
		return bucket + "/" + key, nil
	}
	properties := map[string]any{"Bucket": "app-assets", "Key": "config/../a|b.json", "ContentType": "application/json", "Body": "e30="}
	identifier, err := identifierOf(properties)
	require.NoError(t, err)
	Run(t, Suite{
		TypeName:    typeName,
		HandWritten: true,
		Schema:      read("aws-test-object.json"),
		Metadata:    read("aws-test-object.metadata.json"),
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			h := nativefake.New(typeName, store)
			h.IdentifierOf = identifierOf
			h.CreateOnly = []string{"Bucket", "Key"}
			h.Opts.List = native.ListRegion
			return h.Encoding()
		},
		WriteOnly:        []string{"Body"},
		Properties:       properties,
		Identifier:       identifier,
		Changed:          map[string]any{"Bucket": "app-assets", "Key": "config/../a|b.json", "ContentType": "text/plain", "Body": "e30="},
		ChangedWriteOnly: map[string]any{"Bucket": "app-assets", "Key": "config/../a|b.json", "ContentType": "application/json", "Body": "eyJhIjoxfQ=="},
		Removable:        "ContentType",
		CreateOnlyChange: map[string]any{"Bucket": "app-assets", "Key": "config/other.json", "ContentType": "application/json", "Body": "e30="},
	})
}

// Test_Suite_DeleteToken runs the suite for a type whose delete takes a copy, like a final snapshot, named by a delete
// token UCP saves on the record before the first delete call. A retried delete sends the same token and takes no
// second copy.
func Test_Suite_DeleteToken(t *testing.T) {
	var handler *nativefake.Handler
	suite := assignedSuite("AWS::Test::Snapshotted", native.RecoverByResend)
	suite.NewHandler = func(store *awsfake.CloudControl) native.Handler {
		handler = nativefake.New("AWS::Test::Snapshotted", store)
		handler.Opts.Recovery = native.RecoverByResend
		handler.Waits = 1
		return handler.DeleteTokens()
	}
	Run(t, suite)

	t.Run("one copy for a retried delete", func(t *testing.T) {
		suite.deleteTokenRetry(t)
		require.Equal(t, 1, handler.Copies())
	})
}

// waitsToDelete is a fake handler whose delete AWS refuses, with a 409 that says when to delete again, until the
// suite's clock passes until.
type waitsToDelete struct {
	*nativefake.Handler
	until time.Time
}

func (h waitsToDelete) Delete(ctx context.Context, scope cloudresource.Scope, identifier string) error {
	if records.Now().Before(h.until) {
		return &native.Failure{Message: "AWS is busy. Delete again in 300 seconds.", Conflict: true, Outcome: native.OutcomeRejected}
	}
	return h.Handler.Delete(ctx, scope, identifier)
}

// Test_RemoveEventually_WaitsAsAsked checks that the suite's delete after an interrupted create moves its clock
// ahead by the wait a 409 asks for, as a caller waits, so a type whose delete AWS refuses for longer than the suite's
// attempts take still finishes.
func Test_RemoveEventually_WaitsAsAsked(t *testing.T) {
	suite := settingSuite(schemas.OnDeleteDelete, schemas.IdentityScopeRegion, nil)
	settings := suite.NewHandler
	suite.NewHandler = func(store *awsfake.CloudControl) native.Handler {
		return waitsToDelete{Handler: settings(store).(*nativefake.Handler), until: records.Now().Add(300 * time.Second)}
	}
	h := suite.newHarness(t)
	h.deploy(suite.Properties)
	h.removeEventually()
	h.requireRemoved(nil)
}

// Test_Suite_Scoped runs the suite for a type whose resource is some members of a parent, like users a template adds
// to an IAM group. Members added outside Radius stay through a take-over, an update, and a delete, and an update that
// fails while it removes members keeps every member it may still have to remove.
func Test_Suite_Scoped(t *testing.T) {
	scopedSuite(t, func(h *nativefake.Handler) native.Handler { return h.Scoped("Users") })
}

// scopedTokens is a handler whose resource is some members of a parent and that also sends a delete token, which a
// delete of the members must not use in place of DeleteScoped.
type scopedTokens struct {
	scopedHandler
	tokens native.DeletePreparer
}

type scopedHandler interface {
	native.Handler
	native.ScopedReader
	native.ScopedDeleter
}

func (s scopedTokens) DeleteToken(ctx context.Context, scope cloudresource.Scope, identifier string) (string, error) {
	return s.tokens.DeleteToken(ctx, scope, identifier)
}

// FailOn fails a call of the scoped handler, as nativefake.Handler.FailOn does.
func (s scopedTokens) FailOn(call int, err error) {
	s.scopedHandler.(interface{ FailOn(int, error) }).FailOn(call, err)
}

func (s scopedTokens) DeleteWithToken(ctx context.Context, scope cloudresource.Scope, identifier string, token string) error {
	return s.tokens.DeleteWithToken(ctx, scope, identifier, token)
}

// Test_Suite_ScopedWithDeleteToken runs the suite for a type whose resource is some members of a parent and whose
// handler also sends a delete token. Every delete removes only the members the alias manages.
func Test_Suite_ScopedWithDeleteToken(t *testing.T) {
	scopedSuite(t, func(h *nativefake.Handler) native.Handler {
		return scopedTokens{scopedHandler: h.Scoped("Users").(scopedHandler), tokens: h.DeleteTokens().(native.DeletePreparer)}
	})
}

const membershipType = "AWS::Test::Membership"

// group returns a template that adds the users to the group admins.
func group(users ...string) map[string]any {
	list := []any{}
	for _, u := range users {
		list = append(list, u)
	}
	return map[string]any{"Group": "admins", "Users": list}
}

func scopedSuite(t *testing.T, wrap func(h *nativefake.Handler) native.Handler) {
	Run(t, scopedSuiteOf(wrap))
}

// Test_Ownership_Scoped checks which users of the group the alias owns after an update fails or UCP stops in it.
func Test_Ownership_Scoped(t *testing.T) {
	RunOwnership(t, Ownership{
		Suite:   scopedSuiteOf(func(h *nativefake.Handler) native.Handler { return h.Scoped("Users") }),
		Last:    group("ana", "bo"),
		Next:    group("bo", "outsider", "cy", "di"),
		Outside: "outsider",
		Resend:  group("bo", "cy"),
		Emptied: []map[string]any{group(), {"Group": "admins"}},
		Calls:   []MemberChange{{Removes: []string{"ana"}}, {Adds: []string{"cy"}}, {Adds: []string{"di"}}},
		Members: func(properties map[string]any) []string {
			out := []string{}
			users, _ := properties["Users"].([]any)
			for _, u := range users {
				out = append(out, u.(string))
			}
			return out
		},
		Add: func(store *awsfake.CloudControl, member string) {
			current := store.Resource(membershipType, "admins")
			if current == nil {
				current = group()
			}
			current["Users"] = append(current["Users"].([]any), member)
			store.Put(membershipType, "admins", current)
		},
		After: func(handler native.Handler, call int, fn func()) {
			handler.(interface{ AfterCall(int, func()) }).AfterCall(call, fn)
		},
		Fail: func(handler native.Handler, call int, err error, after bool) {
			fake := handler.(interface {
				FailOn(int, error)
				FailAfter(int, error)
			})
			if after {
				fake.FailAfter(call, err)
			} else {
				fake.FailOn(call, err)
			}
		},
	})
}

// Test_Ownership_StopBeforeSend deploys users ana and bo of a group, then updates to bo, cy, and di, but UCP stops
// after it saved that the alias owns di, the add it is about to send, and before it sends it. Someone then adds di
// outside Radius. UCP can't tell that the add never reached AWS, so the alias owns di, and a rollback removes it. This
// is the cost of saving each add before it is sent (see native.UpdateRequest.Checkpoint).
func Test_Ownership_StopBeforeSend(t *testing.T) {
	var fake *nativefake.Handler
	s := scopedSuiteOf(func(h *nativefake.Handler) native.Handler {
		fake = h
		return h.Scoped("Users")
	})
	h := s.newHarness(t)
	h.deploy(group("ana", "bo"))
	stop(t, h, func(fn func()) { fake.BeforeCall(2, fn) })
	fake.FailOn(2, errLost)
	resp := h.put(group("bo", "cy", "di"))
	require.GreaterOrEqual(t, resp.status, http.StatusBadRequest, resp.raw)
	o := Ownership{Members: func(properties map[string]any) []string { return awsapi.Strings(properties, "Users") }}
	require.ElementsMatch(t, []string{"bo", "cy", "di"}, o.saved(h), "the alias owns di, which UCP saved before it stopped")
	require.NotContains(t, awsapi.Strings(h.cc.Resource(membershipType, "admins"), "Users"), "di", "the add of di was never sent")

	current := h.cc.Resource(membershipType, "admins")
	current["Users"] = append(current["Users"].([]any), "di")
	h.cc.Put(membershipType, "admins", current)
	h.later()
	h.deployEventually(group("ana", "bo"))
	require.ElementsMatch(t, []any{"bo", "ana"}, h.cc.Resource(membershipType, "admins")["Users"], "the rollback removes di, added outside Radius")
}

// Test_Stop_FrozenClock stops UCP between the calls of an update, and right after it reserves the record, while UCP's
// clock doesn't move, as on a clock too coarse to change between two saves. The stopped request must still fail to
// save, and leave the update reserved.
func Test_Stop_FrozenClock(t *testing.T) {
	for name, arm := range map[string]func(t *testing.T, h *harness, fake *nativefake.Handler){
		"between the calls of an update": func(t *testing.T, h *harness, fake *nativefake.Handler) {
			stop(t, h, func(fn func()) { fake.AfterCall(0, fn) })
		},
		"right after the reservation": func(t *testing.T, h *harness, fake *nativefake.Handler) {
			h.stopAfterReserve()
		},
	} {
		t.Run(name, func(t *testing.T) {
			var fake *nativefake.Handler
			h := scopedSuiteOf(func(f *nativefake.Handler) native.Handler {
				fake = f
				return f.Scoped("Users")
			}).newHarness(t)
			now := time.Now()
			t.Cleanup(func() { records.Now = time.Now })
			records.Now = func() time.Time { return now }
			h.deploy(group("ana", "bo"))
			arm(t, h, fake)
			resp := h.put(group("bo", "cy", "di"))
			require.GreaterOrEqual(t, resp.status, http.StatusBadRequest, resp.raw)
			require.Equal(t, records.OperationUpdate, h.record().Properties.PendingOperation, "the update is still reserved")
		})
	}
}

func scopedSuiteOf(wrap func(h *nativefake.Handler) native.Handler) Suite {
	const typeName = membershipType
	return Suite{
		TypeName: typeName,
		Schema: `{
			"typeName": "AWS::Test::Membership",
			"primaryIdentifier": ["/properties/Group"],
			"createOnlyProperties": ["/properties/Group"]
		}`,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			h := nativefake.New(typeName, store)
			h.Opts.Recovery = native.RecoverByResend
			h.CreateOnly = []string{"Group"}
			return wrap(h)
		},
		IdentifierProperty: "Group",
		Properties:         group("ana", "bo"),
		Identifier:         "admins",
		Changed:            group("bo", "cy"),
		CreateOnlyChange:   map[string]any{"Group": "readers", "Users": []any{"ana", "bo"}},
		MultiCall:          group("bo", "cy", "di"),
		Calls:              3,
		FailCall: func(handler native.Handler, call int, err error) {
			handler.(interface{ FailOn(int, error) }).FailOn(call, err)
		},
		Outside: func(store *awsfake.CloudControl, properties map[string]any) func() bool {
			id := fmt.Sprint(properties["Group"])
			current := store.Resource(typeName, id)
			if current == nil {
				current = map[string]any{"Group": id, "Users": []any{}}
			}
			current["Users"] = append(current["Users"].([]any), "outsider")
			store.Put(typeName, id, current)
			return func() bool {
				props := store.Resource(typeName, id)
				return props != nil && slices.Contains(props["Users"].([]any), any("outsider"))
			}
		},
	}
}

// Test_SchemaTypes checks the schema type check on each kind of definition it follows.
func Test_SchemaTypes(t *testing.T) {
	schema := map[string]any{
		"definitions": map[string]any{
			"Endpoint": map[string]any{"type": "object", "properties": map[string]any{"Port": map[string]any{"type": "string"}}},
		},
	}
	def := map[string]any{"type": "object", "properties": map[string]any{
		"Endpoint": map[string]any{"$ref": "#/definitions/Endpoint"},
		"Missing":  map[string]any{"$ref": "#/definitions/Missing"},
		"Ratio":    map[string]any{"type": "number"},
		"Size":     map[string]any{"type": "integer"},
		"Either":   map[string]any{"type": []any{"object", "string"}},
		"Enabled":  map[string]any{"type": "boolean"},
		"Names":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		"Labels":   map[string]any{"type": "object", "patternProperties": map[string]any{"^[a-z]+$": map[string]any{"type": "string"}}},
		"Untyped":  map[string]any{},
	}}
	value := map[string]any{
		"Endpoint": map[string]any{"Port": 27017.0},
		"Missing":  "x",
		"Ratio":    2.0,
		"Size":     1.5,
		"Either":   "text",
		"Enabled":  nil,
		"Names":    []any{"a", true},
		"Labels":   map[string]any{"team": 1.0, "Other": 1.0},
		"Untyped":  []any{},
		"Unknown":  "x",
	}
	mismatches := []string{}
	schemaTypes(schema, def, "", value, &mismatches)
	require.ElementsMatch(t, []string{
		"/Endpoint/Port: integer, but the schema says string",
		"/Missing: unknown $ref #/definitions/Missing",
		"/Size: number, but the schema says integer",
		"/Enabled: null, but the schema says boolean",
		"/Names/1: boolean, but the schema says string",
		"/Labels/team: integer, but the schema says string",
	}, mismatches)
	require.Equal(t, "func()", jsonType(func() {}))
}

// keyedSuite returns the suite for a type whose identifier is Bucket + "/" + Key, from the handler's own encoding,
// and whose name property is Key, which UCP generates when the template leaves it out. So the identifier holds the
// generated name but isn't the generated name.
func keyedSuite(typeName string, handWritten bool) Suite {
	identifierOf := func(properties map[string]any) (string, error) {
		bucket, _ := properties["Bucket"].(string)
		key, _ := properties["Key"].(string)
		if bucket == "" || key == "" {
			return "", nil
		}
		return bucket + "/" + key, nil
	}
	properties := map[string]any{"Bucket": "app-assets", "Key": "config/app.json", "ContentType": "application/json", "Body": "e30="}
	identifier, _ := identifierOf(properties)
	return Suite{
		TypeName:    typeName,
		HandWritten: handWritten,
		Schema: `{
			"typeName": "` + typeName + `",
			"properties": {
				"Bucket": {"type": "string"},
				"Key": {"type": "string", "minLength": 1, "maxLength": 1024},
				"ContentType": {"type": "string"},
				"Body": {"type": "string"}
			},
			"primaryIdentifier": ["/properties/Bucket", "/properties/Key"],
			"createOnlyProperties": ["/properties/Bucket", "/properties/Key"],
			"writeOnlyProperties": ["/properties/Body"],
			"handlers": {
				"create": {"permissions": ["test:PutObject"]},
				"read": {"permissions": ["test:GetObject"]},
				"update": {"permissions": ["test:PutObject"]},
				"delete": {"permissions": ["test:DeleteObject"]}
			}
		}`,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			h := nativefake.New(typeName, store)
			h.IdentifierOf = identifierOf
			h.CreateOnly = []string{"Bucket", "Key"}
			h.Opts.NameProperty = "Key"
			h.Waits = 1
			return h.Encoding()
		},
		IdentifierProperty: "Key",
		WriteOnly:          []string{"Body"},
		Properties:         properties,
		Identifier:         identifier,
		Changed:            map[string]any{"Bucket": "app-assets", "Key": "config/app.json", "ContentType": "text/plain", "Body": "e30="},
		ChangedWriteOnly:   map[string]any{"Bucket": "app-assets", "Key": "config/app.json", "ContentType": "application/json", "Body": "eyJhIjoxfQ=="},
		Removable:          "ContentType",
	}
}

// Test_Suite_GeneratedNameInIdentifier runs the suite for a hand-written type whose generated name is part of an
// encoded identifier.
func Test_Suite_GeneratedNameInIdentifier(t *testing.T) {
	Run(t, keyedSuite("AWS::Test::KeyedObject", true))
}

// Test_Suite_GeneratedNameInIdentifier_NativeType runs the same suite for a type with a CloudFormation type, so the
// switch between handlers also covers a generated name inside an encoded identifier.
func Test_Suite_GeneratedNameInIdentifier_NativeType(t *testing.T) {
	Run(t, keyedSuite("AWS::Test::KeyedItem", false))
}
