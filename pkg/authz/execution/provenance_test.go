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
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/stretchr/testify/require"
)

const (
	testController = "radius-controller.radius-system.svc"
	testCluster    = "cluster-a"
	testOwned      = "/planes/radius/local/resourcegroups/dev/providers/applications.core/containers/web"
)

func testProvenance() Provenance {
	return Provenance{
		ClusterID: testCluster,
		Namespace: NamespaceKey{Name: "team-a", UID: "11111111-1111-4111-8111-111111111111"},
		Source: ObjectKey{Group: "radapp.io", Kind: "Deployment", Namespace: "team-a", Name: "web",
			UID: "22222222-2222-4222-8222-222222222222"},
		Owners: []ObjectKey{{Group: "source.toolkit.fluxcd.io", Kind: "GitRepository", Namespace: "team-a", Name: "repo",
			UID: "33333333-3333-4333-8333-333333333333"}},
		Snapshot: &SourceSnapshot{Generation: 2, SpecDigest: "sha256:" + strings.Repeat("a", 64)},
		Audit:    &SourceAudit{GitURL: "https://example.com/repo.git", Revision: "main", Path: "./app"},
	}
}

func TestProvenanceValidate(t *testing.T) {
	t.Parallel()
	require.NoError(t, testProvenance().Validate())
	minimal := testProvenance()
	minimal.Owners, minimal.Snapshot, minimal.Audit = nil, nil, nil
	require.NoError(t, minimal.Validate(), "owners, snapshot and audit are optional")
	core := testProvenance()
	core.Owners = []ObjectKey{{Kind: "ConfigMap", Namespace: "team-a", Name: "cfg", UID: uuid.NewString()}}
	require.NoError(t, core.Validate(), "the core API group is empty")

	for name, change := range map[string]func(*Provenance){
		"no cluster":            func(p *Provenance) { p.ClusterID = "" },
		"cluster with spaces":   func(p *Provenance) { p.ClusterID = "cluster a" },
		"uppercase namespace":   func(p *Provenance) { p.Namespace.Name = "Team-A" },
		"no namespace UID":      func(p *Provenance) { p.Namespace.UID = "" },
		"uppercase UID":         func(p *Provenance) { p.Source.UID = "AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA" },
		"non-UUID UID":          func(p *Provenance) { p.Source.UID = "web" },
		"uppercase group":       func(p *Provenance) { p.Source.Group = "Radapp.io" },
		"lowercase kind":        func(p *Provenance) { p.Source.Kind = "deployment" },
		"uppercase name":        func(p *Provenance) { p.Source.Name = "Web" },
		"source elsewhere":      func(p *Provenance) { p.Source.Namespace = "team-b" },
		"cluster-scoped source": func(p *Provenance) { p.Source.Namespace = "" },
		"source is namespace":   func(p *Provenance) { p.Source.UID = p.Namespace.UID },
		"owner repeats source":  func(p *Provenance) { p.Owners[0].UID = p.Source.UID },
		"owner repeats owner":   func(p *Provenance) { p.Owners = append(p.Owners, p.Owners[0]) },
		"owner without UID":     func(p *Provenance) { p.Owners[0].UID = "" },
		"empty snapshot":        func(p *Provenance) { p.Snapshot = &SourceSnapshot{} },
		"negative generation":   func(p *Provenance) { p.Snapshot.Generation = -1 },
		"bad spec digest":       func(p *Provenance) { p.Snapshot.SpecDigest = "sha256:abc" },
		"bad resource version":  func(p *Provenance) { p.Snapshot.ResourceVersion = "1 2" },
		"control character":     func(p *Provenance) { p.Audit.Path = "./app\n" },
		"oversized audit":       func(p *Provenance) { p.Audit.GitURL = strings.Repeat("a", maxAuditLength+1) },
		"oversized owner chain": func(p *Provenance) {
			for range MaxOwnerChain {
				p.Owners = append(p.Owners, ObjectKey{Group: "g.io", Kind: "Owner", Namespace: "team-a", Name: "o", UID: uuid.NewString()})
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := testProvenance()
			change(&p)
			require.ErrorIs(t, p.Validate(), &database.ErrInvalid{})
		})
	}
}

func TestCheckSourceBinding(t *testing.T) {
	t.Parallel()
	p := testProvenance()
	controller := Approval{Submitter: testController, Provenance: &p}
	legacy := Approval{Submitter: "bicep-de.radius-system.svc"}
	require.NoError(t, CheckSourceBinding(controller, testController, testCluster))
	require.NoError(t, CheckSourceBinding(legacy, testController, testCluster))
	require.NoError(t, CheckSourceBinding(legacy, "", ""))

	other := testProvenance()
	other.ClusterID = "cluster-b"
	malformed := testProvenance()
	malformed.Namespace.UID = "x"
	for name, tc := range map[string]struct {
		approval            Approval
		controller, cluster string
	}{
		"controller without provenance": {Approval{Submitter: testController}, testController, testCluster},
		"malformed provenance":          {Approval{Submitter: testController, Provenance: &malformed}, testController, testCluster},
		"other cluster":                 {Approval{Submitter: testController, Provenance: &other}, testController, testCluster},
		"no controller configured":      {controller, "", ""},
		"no cluster configured":         {controller, testController, ""},
		"other submitter":               {Approval{Submitter: "bicep-de.radius-system.svc", Provenance: &p}, testController, testCluster},
		"delete-only legacy record":     {Approval{Submitter: "bicep-de.radius-system.svc", DeleteOnly: true}, testController, testCluster},
	} {
		require.ErrorIs(t, CheckSourceBinding(tc.approval, tc.controller, tc.cluster), &database.ErrInvalid{}, name)
	}
}

func deleteOnly() Approval {
	p := testProvenance()
	return Approval{
		Subject: "principal:v1:alice", Submitter: testController, Application: "/app", Environment: "/env",
		TemplateDigest: "sha256:delete", Provenance: &p, DeleteOnly: true,
		Actions: []string{"Applications.Core/containers/delete"}, Targets: []string{testOwned},
		Bounds: []ActionTarget{{Action: "Applications.Core/containers/delete", Target: testOwned}},
		Routes: []ActionTarget{{Action: "Applications.Core/containers/delete", Target: testOwned}},
	}
}

func TestValidateRootInput(t *testing.T) {
	t.Parallel()
	hash := InputHashPrefix + strings.Repeat("a", 64)
	pinned := func() Approval {
		a := rootApproval()
		p := testProvenance()
		a.Submitter, a.Provenance, a.RootInputHash = testController, &p, hash
		return a
	}
	require.NoError(t, ValidateRootInput(rootApproval()), "an approval without a root input")
	require.NoError(t, ValidateRootInput(pinned()))
	for name, change := range map[string]func(*Approval){
		"legacy hash":   func(a *Approval) { a.RootInputHash = "sha256:" + strings.Repeat("a", 64) },
		"no provenance": func(a *Approval) { a.Provenance = nil },
		"delete-only":   func(a *Approval) { a.DeleteOnly = true },
		"nested":        func(a *Approval) { a.ParentRecordID = "11111111-1111-4111-8111-111111111111" },
	} {
		a := pinned()
		change(&a)
		require.ErrorIs(t, ValidateRootInput(a), &database.ErrInvalid{}, name)
	}
}

func TestValidateDirect(t *testing.T) {
	t.Parallel()
	direct := func() Approval {
		pair := ActionTarget{Action: "Applications.Core/containers/write", Target: testOwned}
		return Approval{
			Subject: "principal:v1:alice", Submitter: "applications-rp.radius-system.svc", Direct: true,
			Actions: []string{pair.Action}, Targets: []string{pair.Target}, Bounds: []ActionTarget{pair}, Routes: []ActionTarget{pair},
		}
	}
	require.NoError(t, ValidateDirect(rootApproval()), "a deployment approval")
	require.NoError(t, ValidateDirect(direct()))
	for name, change := range map[string]func(*Approval){
		"second bound":               func(a *Approval) { a.Bounds = append(a.Bounds, ActionTarget{Action: "x/y/write", Target: "/t"}) },
		"no route":                   func(a *Approval) { a.Routes = nil },
		"other action":               func(a *Approval) { a.Actions = []string{"Applications.Core/containers/delete"} },
		"other target":               func(a *Approval) { a.Targets = []string{"/other"} },
		"application":                func(a *Approval) { a.Application = "/app" },
		"template":                   func(a *Approval) { a.TemplateDigest = "sha256:x" },
		"bodies":                     func(a *Approval) { a.Bodies = []ApprovedBody{{}} },
		"nested":                     func(a *Approval) { a.ParentRecordID = "11111111-1111-4111-8111-111111111111" },
		"delete-only":                func(a *Approval) { a.DeleteOnly = true },
		"nested deploy":              func(a *Approval) { a.NestedDeployment = "/d" },
		"root input":                 func(a *Approval) { a.RootInputHash = InputHashPrefix + strings.Repeat("a", 64) },
		"property reads":             func(a *Approval) { a.PropertyReferences = []PropertyReference{{}} },
		"expansion digest":           func(a *Approval) { a.ExpansionDigest = "sha256:x" },
		"kubernetes namespaces":      func(a *Approval) { a.KubernetesNamespaces = []string{"dev"} },
		"planned azure environments": func(a *Approval) { a.PlannedAzureEnvironments = []string{"/e"} },
		"provider request":           func(a *Approval) { a.ProviderRequest = &ProviderRequest{Kind: ProviderRequestRecipe} },
	} {
		a := direct()
		change(&a)
		require.ErrorIs(t, ValidateDirect(a), &database.ErrInvalid{}, name)
	}
}

func TestValidateDeleteOnly(t *testing.T) {
	t.Parallel()
	require.NoError(t, ValidateDeleteOnly(deleteOnly()))
	require.NoError(t, ValidateDeleteOnly(rootApproval()), "other records are not delete-only")
	for name, change := range map[string]func(*Approval){
		"no provenance": func(a *Approval) { a.Provenance = nil },
		"recipe":        func(a *Approval) { a.Recipe = &RecipeReference{Reference: approvedRecipe} },
		"no bounds":     func(a *Approval) { a.Bounds = nil },
		"write action":  func(a *Approval) { a.Actions = append(a.Actions, writeAction) },
		"write bound": func(a *Approval) {
			a.Bounds = append(a.Bounds, ActionTarget{Action: "Applications.Core/containers/write", Target: testOwned})
		},
	} {
		a := deleteOnly()
		change(&a)
		require.ErrorIs(t, ValidateDeleteOnly(a), &database.ErrInvalid{}, name)
	}
	require.True(t, IsDeleteAction("Applications.Core/containers/delete"))
	require.False(t, IsDeleteAction("Applications.Core/containers/deleteAll"))

	// A cloud delete also bounds the plane-wide credential use it needs, and
	// nothing else.
	const (
		bucket   = "/planes/aws/aws/accounts/1/regions/r/providers/aws.s3/bucket/b"
		awsUse   = "System.AWS/credentials/use/action"
		azureUse = "System.Azure/credentials/use/action"
	)
	cloud := func() Approval {
		a := deleteOnly()
		a.Actions = append(a.Actions, "aws.s3/bucket/delete", awsUse)
		a.Bounds = append(a.Bounds, ActionTarget{Action: "aws.s3/bucket/delete", Target: bucket},
			ActionTarget{Action: awsUse, Target: "/planes/aws/aws"})
		return a
	}
	require.NoError(t, ValidateDeleteOnly(cloud()))
	for name, change := range map[string]func(*Approval){
		"use without a delete on its plane": func(a *Approval) {
			a.Actions = append(a.Actions, azureUse)
			a.Bounds = append(a.Bounds, ActionTarget{Action: azureUse, Target: "/planes/azure/azure"})
		},
		"use on another target": func(a *Approval) {
			a.Bounds = append(a.Bounds, ActionTarget{Action: awsUse, Target: bucket})
		},
		"use on another plane": func(a *Approval) {
			a.Bounds = append(a.Bounds, ActionTarget{Action: awsUse, Target: "/planes/azure/azure"})
		},
		"other credential action": func(a *Approval) {
			a.Actions = append(a.Actions, "System.AWS/credentials/write")
		},
	} {
		a := cloud()
		change(&a)
		require.ErrorIs(t, ValidateDeleteOnly(a), &database.ErrInvalid{}, name)
	}
	noDelete := deleteOnly()
	noDelete.Actions = append(noDelete.Actions, awsUse)
	noDelete.Bounds = append(noDelete.Bounds, ActionTarget{Action: awsUse, Target: "/planes/aws/aws"})
	require.ErrorIs(t, ValidateDeleteOnly(noDelete), &database.ErrInvalid{}, "credential use needs a cloud delete")
}

func TestValidateNarrowingKeepsProvenance(t *testing.T) {
	t.Parallel()
	parentApproval := rootApproval()
	p := testProvenance()
	parentApproval.Submitter, parentApproval.Provenance = testController, &p
	expires := time.Unix(100, 0).UTC()
	parent := &Record{ID: uuid.NewString(), Approval: parentApproval, ExpiresAt: expires}

	child := narrowed(parent.ID, parentApproval)
	copied := testProvenance()
	child.Provenance = &copied
	require.NoError(t, ValidateNarrowing(parent, child, expires), "an equal copy is accepted")

	for name, change := range map[string]func(*Approval){
		"dropped":     func(a *Approval) { a.Provenance = nil },
		"other UID":   func(a *Approval) { a.Provenance.Source.UID = uuid.NewString() },
		"snapshot":    func(a *Approval) { a.Provenance.Snapshot = &SourceSnapshot{Generation: 9} },
		"owners":      func(a *Approval) { a.Provenance.Owners = nil },
		"delete-only": func(a *Approval) { a.DeleteOnly = true },
	} {
		c := narrowed(parent.ID, parentApproval)
		cp := testProvenance()
		c.Provenance = &cp
		change(&c)
		require.ErrorIs(t, ValidateNarrowing(parent, c, expires), &database.ErrInvalid{}, name)
	}
	legacy := &Record{ID: uuid.NewString(), Approval: rootApproval(), ExpiresAt: expires}
	c := narrowed(legacy.ID, rootApproval())
	c.Provenance = &copied
	require.ErrorIs(t, ValidateNarrowing(legacy, c, expires), &database.ErrInvalid{}, "a child cannot add provenance")
}

func testOutput() OwnedOutput {
	return OwnedOutput{
		ID: OwnedOutputID(testOwned), ResourceID: testOwned, Origin: testProvenance().Ref(),
		Subject: "principal:v1:alice", Application: "/app", Environment: "/env",
		Evidence: CreationEvidence{RecordID: uuid.NewString(), OperationID: uuid.NewString(), AttemptID: uuid.NewString(),
			Generation: 1, Component: "applications-rp.radius-system.svc", PreparationID: uuid.NewString(), CreatedAt: time.Unix(1, 0).UTC()},
		FenceEpoch: 1,
	}
}

func TestOwnedOutputValidate(t *testing.T) {
	t.Parallel()
	require.NoError(t, testOutput().Validate())
	require.Equal(t, OwnedOutputID(testOwned), OwnedOutputID(testOwned), "IDs are deterministic")
	require.NotEqual(t, OwnedOutputID(testOwned), OwnedOutputID(testOwned+"2"))
	_, err := OwnedOutputKey(strings.ToUpper(testOwned))
	require.ErrorIs(t, err, &database.ErrInvalid{})
	_, err = OwnedOutputKey("relative/path")
	require.ErrorIs(t, err, &database.ErrInvalid{})

	for name, change := range map[string]func(*OwnedOutput){
		"uppercase resource":  func(o *OwnedOutput) { o.ResourceID = strings.ToUpper(o.ResourceID) },
		"mismatched ID":       func(o *OwnedOutput) { o.ID = uuid.NewString() },
		"bad origin":          func(o *OwnedOutput) { o.Origin.ClusterID = "" },
		"no subject":          func(o *OwnedOutput) { o.Subject = " " },
		"no record":           func(o *OwnedOutput) { o.Evidence.RecordID = "" },
		"no preparation":      func(o *OwnedOutput) { o.Evidence.PreparationID = "" },
		"invalid preparation": func(o *OwnedOutput) { o.Evidence.PreparationID = "not-a-uuid" },
		"no generation":       func(o *OwnedOutput) { o.Evidence.Generation = 0 },
		"noncanonical writer": func(o *OwnedOutput) { o.Evidence.Component = "Writer" },
		"no time":             func(o *OwnedOutput) { o.Evidence.CreatedAt = time.Time{} },
	} {
		o := testOutput()
		change(&o)
		require.ErrorIs(t, o.Validate(), &database.ErrInvalid{}, name)
	}
}

func TestInventoryReader(t *testing.T) {
	t.Parallel()
	db := inmemory.NewClient()
	save := func(o OwnedOutput) { saveOutput(t, db, o) }
	reader := NewInventoryReader(db)
	_, _, err := reader.GetOwnedOutput(t.Context(), testOwned)
	require.ErrorIs(t, err, &database.ErrNotFound{})

	out := testOutput()
	save(out)
	elsewhere := testOutput()
	elsewhere.ResourceID = testOwned + "2"
	elsewhere.ID = OwnedOutputID(elsewhere.ResourceID)
	elsewhere.Origin.Source.UID = uuid.NewString()
	save(elsewhere)

	got, etag, err := reader.GetOwnedOutput(t.Context(), testOwned)
	require.NoError(t, err)
	require.NotEmpty(t, etag)
	require.Equal(t, out, *got)
	listed, err := reader.ListOwnedOutputs(t.Context(), out.Origin)
	require.NoError(t, err)
	require.Equal(t, []OwnedOutput{out}, listed, "only exact origins are listed")

	// An entry for the same source UID under another reference is ambiguous.
	renamed := testOutput()
	renamed.ResourceID = testOwned + "3"
	renamed.ID = OwnedOutputID(renamed.ResourceID)
	renamed.Origin.Source.Name = "renamed"
	save(renamed)
	_, err = reader.ListOwnedOutputs(t.Context(), out.Origin)
	require.ErrorIs(t, err, &database.ErrInvalid{})
}
