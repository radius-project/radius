// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"

	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/stretchr/testify/require"
)

// A cloud resource a source record created is deleted from the inventory by
// its ID alone, after its environment is gone: the delete-only record plans
// the delete and bounds the credential use, and the user overlay checks only
// the credential use.
func TestDeriveDeleteOnlyCloudOutput(t *testing.T) {
	const bucket = "/planes/aws/aws/accounts/123456789012/regions/us-east-1/providers/aws.s3/bucket/b1"
	f, a, _ := newControllerFixture(t)
	f.plan.Requests = append(f.plan.Requests, Route{Method: http.MethodPut, Path: bucket})
	a.options.Environments = &fakeEnvironments{scope: CloudScope{AWS: "/planes/aws/aws/accounts/123456789012/regions/us-east-1"}}
	source := issueSource(t, a)
	w := claimOn(t, f.store, source, etagOf(t, f.store, source.ID), "aws.s3/bucket/write", bucket)
	w.prepare(t, f.store, bucket)
	_, err := f.store.RecordOwnedOutput(t.Context(), w.envelope, worker, w.attempt, bucket, w.preparationID, model.OutputScope{})
	require.NoError(t, err)
	_, err = f.store.RevokeNamespace(t.Context(), sourceCluster, sourceProvenance().Namespace,
		func(model.Approval) bool { return false })
	require.NoError(t, err)

	// The environment no longer exists.
	a.options.Environments = &fakeEnvironments{err: ErrEnvironmentNotFound}
	f.policyChecks = nil
	records, err := a.DeriveDeleteOnly(t.Context(), sourceProvenance())
	require.NoError(t, err)
	require.Len(t, records, 1)
	approval := records[0].Approval
	deletePair := model.ActionTarget{Action: "aws.s3/bucket/delete", Target: bucket}
	credential := model.ActionTarget{Action: "System.AWS/credentials/use/action", Target: "/planes/aws/aws"}
	require.Equal(t, []model.ActionTarget{deletePair}, approval.Routes)
	require.ElementsMatch(t, []model.ActionTarget{deletePair, credential}, approval.Bounds)
	require.Equal(t, DeleteOnlyDigest([]string{bucket}), approval.TemplateDigest, "the digest names the deleted resources only")
	require.Equal(t, []authorization.Check{{Permission: credential.Action, Target: credential.Target}}, f.policyChecks)
}

func TestAuthorityAzureLookupGate(t *testing.T) {
	deploymentWrite := authorization.Check{Permission: "Applications.Core/containers/write", Target: strings.ToLower(authorityTarget)}

	t.Run("user denies the deployment", func(t *testing.T) {
		f, a := newAuthorityFixture(t)
		environments := &fakeEnvironments{}
		a.options.Environments = environments
		f.azure, f.denied = true, true
		_, err := a.Issue(t.Context(), authorityRequest())
		requireAuthorityCode(t, err, v1.CodeAuthorizationFailed)
		require.Zero(t, f.azureLookups)
		require.Empty(t, environments.reads)
		require.Equal(t, []authorization.Check{deploymentWrite}, f.policyChecks)
	})

	// An authorized caller's lookup reads no environment: the credential,
	// not the environment's scope, limits which pairs the engine can use.
	t.Run("user allows the deployment", func(t *testing.T) {
		f, a := newAuthorityFixture(t)
		environments := &fakeEnvironments{err: errors.New("unexpected")}
		a.options.Environments = environments
		f.azure = true
		_, err := a.Issue(t.Context(), authorityRequest())
		require.NoError(t, err)
		require.Equal(t, 1, f.azureLookups)
		require.Empty(t, environments.reads)
	})

	// A nested deployment's caller is its parent's engine, which UCP already
	// authorized.
	t.Run("nested", func(t *testing.T) {
		f, a := newAuthorityFixture(t)
		parent := issueParent(t, f, a)
		environments := &fakeEnvironments{err: errors.New("unexpected")}
		a.options.Environments = environments
		f.azure = true
		_, err := a.IssueNested(t.Context(), parent.ID, authorityRequest())
		require.NoError(t, err)
		require.Equal(t, 1, f.azureLookups)
		require.Empty(t, environments.reads)
	})
}
