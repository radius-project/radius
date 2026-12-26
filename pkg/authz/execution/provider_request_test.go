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
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/stretchr/testify/require"
)

func testDeclaration() RecipeDeclaration {
	return RecipeDeclaration{
		Environment:  "/planes/radius/local/resourceGroups/rg/providers/Applications.Core/environments/env",
		ResourceType: "Applications.Datastores/redisCaches",
		Name:         "default",
		TemplatePath: "ghcr.io/radius-project/recipes/redis:latest",
		Digest:       "sha256:" + strings.Repeat("a", 64),
	}
}

func TestRecipeHeader(t *testing.T) {
	t.Parallel()
	value, err := testDeclaration().MarshalHeader()
	require.NoError(t, err)
	parsed, err := ParseRecipeHeader(value)
	require.NoError(t, err)
	require.Equal(t, testDeclaration(), parsed)

	for name, value := range map[string]string{
		"empty":         "",
		"missing field": strings.Replace(value, "name=default&", "", 1),
		"extra field":   value + "&extra=x",
		"repeated":      value + "&name=other",
		"reordered":     strings.Replace(value, "digest=", "zz=", 1),
		"bad digest":    strings.Replace(value, "sha256%3A", "md5%3A", 1),
		"too large":     value + strings.Repeat("a", maxRecipeHeaderBytes),
	} {
		_, err := ParseRecipeHeader(value)
		require.Error(t, err, name)
	}
	// A noncanonical encoding of the same fields is rejected.
	_, err = ParseRecipeHeader(strings.Replace(value, "%2F", "/", 1))
	require.Error(t, err)

	empty := testDeclaration()
	empty.TemplatePath = " "
	_, err = empty.MarshalHeader()
	require.Error(t, err)
}

// providerChild returns a provider-request child of recordB for kind.
func providerChild(kind ProviderRequestKind) Approval {
	a := rootApproval()
	a.ParentRecordID = recordB
	a.ProviderRequest = &ProviderRequest{Kind: kind, Component: "applications-rp.radius-system.svc", OperationID: "op", Resource: testPath}
	a.TemplateDigest = "sha256:" + strings.Repeat("b", 64)
	a.ExpansionDigest = ""
	a.PropertyReferences = nil
	a.Bodies = nil
	// A recipe may write what the parent never planned.
	a.Actions = []string{"Applications.Core/containers/delete"}
	a.Targets = []string{otherPath}
	a.Bounds = []ActionTarget{{Action: "Applications.Core/containers/delete", Target: otherPath}}
	a.Routes = a.Bounds
	a.Recipe = &RecipeReference{Reference: approvedRecipe, Checksum: "sha256:" + strings.Repeat("c", 64)}
	if kind == ProviderRequestManagedSecret {
		a.Recipe = nil
		a.Actions = []string{ManagedSecretWriteAction}
		a.Bounds = []ActionTarget{{Action: ManagedSecretWriteAction, Target: otherPath}}
		a.Routes = a.Bounds
	}
	return a
}

func TestValidateNarrowingProviderRequest(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	parent := &Record{ID: recordB, Approval: rootApproval(), Status: RecordActive, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	for _, kind := range []ProviderRequestKind{ProviderRequestRecipe, ProviderRequestManagedSecret} {
		require.NoError(t, ValidateNarrowing(parent, providerChild(kind), parent.ExpiresAt), kind)
	}
	// A recipe carries the Kubernetes namespaces of its own preflight.
	namespaced := providerChild(ProviderRequestRecipe)
	namespaced.KubernetesNamespaces = []string{"dev"}
	require.NoError(t, ValidateNarrowing(parent, namespaced, parent.ExpiresAt))

	// A recipe narrows a parent of several applications and environments to
	// one of each; a managed secret keeps the parent's scope.
	wide := *parent
	wide.Approval.Application, wide.Approval.Applications = "", []string{"/app", "/app2"}
	wide.Approval.Environment, wide.Approval.Environments = "", []string{"/env", "/env2"}
	owner := func(kind ProviderRequestKind, env, app string) Approval {
		a := providerChild(kind)
		a.Environment, a.Environments, a.Application, a.Applications = env, nil, app, nil
		return a
	}
	require.NoError(t, ValidateNarrowing(&wide, owner(ProviderRequestRecipe, "/env2", "/app"), parent.ExpiresAt))
	require.NoError(t, ValidateNarrowing(&wide, owner(ProviderRequestRecipe, "/env", ""), parent.ExpiresAt))
	for name, child := range map[string]Approval{
		"environment outside parent": owner(ProviderRequestRecipe, "/env3", "/app"),
		"application outside parent": owner(ProviderRequestRecipe, "/env", "/app3"),
		"no environment":             owner(ProviderRequestRecipe, "", "/app"),
		"managed secret":             owner(ProviderRequestManagedSecret, "/env", "/app"),
	} {
		require.ErrorIs(t, ValidateNarrowing(&wide, child, parent.ExpiresAt), &database.ErrInvalid{}, name)
	}
	// A recipe child keeps the parent's planned Azure environments that remain
	// in its narrowed scope, and only those.
	planned := func(parent []string, child ...string) error {
		p := wide
		p.Approval.PlannedAzureEnvironments = parent
		c := owner(ProviderRequestRecipe, "/env", "/app")
		c.PlannedAzureEnvironments = child
		return ValidateNarrowing(&p, c, p.ExpiresAt)
	}
	require.NoError(t, planned([]string{"/env2"}), "an unrelated planned environment is dropped")
	require.NoError(t, planned([]string{"/env", "/env2"}, "/env"), "the child's planned environment is kept")
	for name, err := range map[string]error{
		"keeps an unrelated planned environment": planned([]string{"/env2"}, "/env2"),
		"drops its own planned environment":      planned([]string{"/env", "/env2"}),
		"keeps every parent planned environment": planned([]string{"/env", "/env2"}, "/env", "/env2"),
		"plans what the parent did not":          planned(nil, "/env"),
	} {
		require.ErrorIs(t, err, &database.ErrInvalid{}, name)
	}

	for name, change := range map[string]func(*Approval){
		"subject":               func(a *Approval) { a.Subject = "principal:v1:bob" },
		"submitter":             func(a *Approval) { a.Submitter = "other.radius-system.svc" },
		"environment":           func(a *Approval) { a.Environment = "/env2" },
		"no provider":           func(a *Approval) { a.ProviderRequest.Component = "" },
		"provider is submitter": func(a *Approval) { a.ProviderRequest.Component = a.Submitter },
		"no operation":          func(a *Approval) { a.ProviderRequest.OperationID = "" },
		"no resource":           func(a *Approval) { a.ProviderRequest.Resource = "" },
		"unknown kind":          func(a *Approval) { a.ProviderRequest.Kind = "other" },
		"unpinned template":     func(a *Approval) { a.TemplateDigest = "sha256:template" },
		"unpinned recipe": func(a *Approval) {
			a.Recipe = &RecipeReference{Reference: "ghcr.io/r:latest", Checksum: a.Recipe.Checksum}
		},
		"no template checksum":    func(a *Approval) { a.Recipe.Checksum = "" },
		"no recipe":               func(a *Approval) { a.Recipe = nil },
		"unpinned expansion":      func(a *Approval) { a.ExpansionDigest = "sha256:x" },
		"provenance":              func(a *Approval) { a.Provenance = &Provenance{} },
		"delete only":             func(a *Approval) { a.DeleteOnly = true },
		"nested deployment":       func(a *Approval) { a.NestedDeployment = testPath },
		"root input":              func(a *Approval) { a.RootInputHash = InputHashPrefix + strings.Repeat("a", 64) },
		"no bounds":               func(a *Approval) { a.Bounds = nil },
		"route outside bounds":    func(a *Approval) { a.Routes = []ActionTarget{{Action: writeAction, Target: testPath}} },
		"actions not the summary": func(a *Approval) { a.Actions = append(a.Actions, writeAction) },
		"longer queue limit":      func(a *Approval) { d := 2 * time.Hour; a.QueueWaitLimit = &d },
	} {
		child := providerChild(ProviderRequestRecipe)
		change(&child)
		require.ErrorIs(t, ValidateNarrowing(parent, child, parent.ExpiresAt), &database.ErrInvalid{}, name)
	}
	require.ErrorIs(t, ValidateNarrowing(parent, providerChild(ProviderRequestRecipe), parent.ExpiresAt.Add(time.Second)), &database.ErrInvalid{}, "outlives parent")

	for name, change := range map[string]func(*Approval){
		"recipe": func(a *Approval) { a.Recipe = &RecipeReference{Reference: approvedRecipe} },
		"other action": func(a *Approval) {
			a.Bounds[0].Action = writeAction
			a.Routes = a.Bounds
			a.Actions = []string{writeAction}
		},
		"two secrets": func(a *Approval) {
			a.Bounds = append(a.Bounds, ActionTarget{Action: ManagedSecretWriteAction, Target: testPath})
			a.Routes, a.Targets = a.Bounds, []string{otherPath, testPath}
		},
		"bodies": func(a *Approval) {
			a.Bodies = []ApprovedBody{{Method: "PUT", Target: otherPath, Digest: "sha256:" + strings.Repeat("d", 64)}}
		},
		"kubernetes namespaces": func(a *Approval) { a.KubernetesNamespaces = []string{"dev"} },
	} {
		child := providerChild(ProviderRequestManagedSecret)
		change(&child)
		require.ErrorIs(t, ValidateNarrowing(parent, child, parent.ExpiresAt), &database.ErrInvalid{}, "managed secret: "+name)
	}

	// A recipe may not request another recipe, and a delete-only parent admits
	// no provider request.
	recipeParent := &Record{ID: recordB, Approval: providerChild(ProviderRequestRecipe), Status: RecordActive, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	recipeParent.Approval.ParentRecordID = ""
	another := providerChild(ProviderRequestRecipe)
	another.ProviderRequest.OperationID = "another"
	require.ErrorIs(t, ValidateNarrowing(recipeParent, another, parent.ExpiresAt), &database.ErrInvalid{})
	// A managed secret's provider may run the secret type's recipe.
	secretParent := &Record{ID: recordB, Approval: providerChild(ProviderRequestManagedSecret), Status: RecordActive, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	secretParent.Approval.ParentRecordID = ""
	require.NoError(t, ValidateNarrowing(secretParent, providerChild(ProviderRequestRecipe), parent.ExpiresAt))
	for name, change := range map[string]func(*Approval){
		"provenance":  func(a *Approval) { a.Provenance = &Provenance{} },
		"delete only": func(a *Approval) { a.DeleteOnly = true },
	} {
		p := &Record{ID: recordB, Approval: rootApproval(), Status: RecordActive, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
		change(&p.Approval)
		require.ErrorIs(t, ValidateNarrowing(p, providerChild(ProviderRequestRecipe), parent.ExpiresAt), &database.ErrInvalid{}, "parent "+name)
	}
	// Under a controller source's creation record, a provider request keeps
	// the source's provenance; under its delete-only record there is none.
	source := &Provenance{ClusterID: "cluster", Source: ObjectKey{Name: "app"}}
	for _, kind := range []ProviderRequestKind{ProviderRequestRecipe, ProviderRequestManagedSecret} {
		p := &Record{ID: recordB, Approval: rootApproval(), Status: RecordActive, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
		p.Approval.Provenance = source
		child := providerChild(kind)
		child.Provenance = &Provenance{ClusterID: "cluster", Source: ObjectKey{Name: "app"}}
		require.NoError(t, ValidateNarrowing(p, child, parent.ExpiresAt), kind)
		child.Provenance = &Provenance{ClusterID: "cluster", Source: ObjectKey{Name: "other"}}
		require.ErrorIs(t, ValidateNarrowing(p, child, parent.ExpiresAt), &database.ErrInvalid{}, "%s: other source", kind)
		child.Provenance = nil
		require.ErrorIs(t, ValidateNarrowing(p, child, parent.ExpiresAt), &database.ErrInvalid{}, "%s: dropped source", kind)
		p.Approval.DeleteOnly = true
		child.Provenance = source
		require.ErrorIs(t, ValidateNarrowing(p, child, parent.ExpiresAt), &database.ErrInvalid{}, "%s: delete-only parent", kind)
	}
	// Under a provider-request parent, an ordinary child keeps its request.
	child := recipeParent.Approval
	child.ParentRecordID = recordB
	require.NoError(t, ValidateNarrowing(recipeParent, child, parent.ExpiresAt))
	child.ProviderRequest = nil
	require.ErrorIs(t, ValidateNarrowing(recipeParent, child, parent.ExpiresAt), &database.ErrInvalid{})
}

func TestAttemptHeader(t *testing.T) {
	t.Parallel()
	proof := strings.Repeat("A", 43)
	attempt := Attempt{ID: uuid.NewString(), Generation: 7, Proof: proof}
	value, err := FormatAttemptHeader(attempt)
	require.NoError(t, err)
	require.Equal(t, "v=2;attemptId="+attempt.ID+";generation=7;proof="+proof, value)
	parsed, err := ParseAttemptHeader(value)
	require.NoError(t, err)
	require.Equal(t, attempt, parsed)

	for _, bad := range []string{
		"",
		"v=1;attemptId=" + attempt.ID + ";generation=7",
		"v=1;attemptId=" + attempt.ID + ";generation=7;proof=" + proof,
		"v=2;attemptId=" + attempt.ID + ";generation=7",
		"v=2;attemptId=" + attempt.ID + ";generation=7;proof=",
		"v=2;attemptId=" + attempt.ID + ";generation=7;proof=" + proof[:42],
		"v=2;attemptId=" + attempt.ID + ";generation=7;proof=" + proof[:42] + "B",
		"v=2;attemptId=" + attempt.ID + ";generation=7;proof=" + proof[:42] + "=",
		"v=2;attemptId=" + attempt.ID + ";generation=7;proof=" + proof + ";proof=" + proof,
		"attemptId=" + attempt.ID + ";generation=7;proof=" + proof,
		"v=3;attemptId=" + attempt.ID + ";generation=7;proof=" + proof,
		"v=2;generation=7;attemptId=" + attempt.ID + ";proof=" + proof,
		"v=2;proof=" + proof + ";attemptId=" + attempt.ID + ";generation=7",
		"v=2;attemptId=" + strings.ToUpper(attempt.ID) + ";generation=7;proof=" + proof,
		"v=2;attemptId=" + attempt.ID + ";generation=0;proof=" + proof,
		"v=2;attemptId=" + attempt.ID + ";generation=07;proof=" + proof,
		"v=2;attemptId=" + attempt.ID + ";generation=7;proof=" + proof + ";x=1",
		"v=2; attemptId=" + attempt.ID + ";generation=7;proof=" + proof,
	} {
		_, err := ParseAttemptHeader(bad)
		require.Error(t, err, bad)
	}
	_, err = FormatAttemptHeader(Attempt{ID: strings.ToUpper(attempt.ID), Generation: 1, Proof: proof})
	require.Error(t, err)
	_, err = FormatAttemptHeader(Attempt{ID: attempt.ID, Generation: 1})
	require.Error(t, err, "a proofless attempt has no canonical header")
}
