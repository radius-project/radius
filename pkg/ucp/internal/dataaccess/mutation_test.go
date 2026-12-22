// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"context"
	"errors"
	"strings"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/stretchr/testify/require"
)

const resourceID = "/planes/radius/local/resourceGroups/team/providers/Contoso.Test/widgets/widget"

func TestCheckMutation(t *testing.T) {
	catalog, err := authorization.NewCatalog([]authorization.Registration{
		{Type: "Contoso.Test/widgets", Actions: []string{"restart"}},
		{Type: "UCP.Internal/executionRecords"},
		{Type: "UCP.Internal/executionOperations"},
	})
	require.NoError(t, err)

	tests := []struct {
		name     string
		action   string
		resource string
		target   string
		mutation Mutation
		allowed  bool
	}{
		{"write saves", "Contoso.Test/widgets/write", resourceID, resourceID, SaveResource, true},
		{"write updates provisioning", "Contoso.Test/widgets/write", resourceID, resourceID, SetProvisioningState, true},
		{"write cannot delete", "Contoso.Test/widgets/write", resourceID, resourceID, DeleteResource, false},
		{"delete deletes", "Contoso.Test/widgets/delete", resourceID, resourceID, DeleteResource, true},
		{"delete updates provisioning", "Contoso.Test/widgets/delete", resourceID, resourceID, SetProvisioningState, true},
		{"delete cannot replace", "Contoso.Test/widgets/delete", resourceID, resourceID, SaveResource, false},
		{"delete updates cleanup inventory", "Contoso.Test/widgets/delete", resourceID, resourceID, UpdateCleanupInventory, true},
		{"write cannot update cleanup inventory", "Contoso.Test/widgets/write", resourceID, resourceID, UpdateCleanupInventory, false},
		{"cleanup inventory is exact target", "Contoso.Test/widgets/delete", resourceID, resourceID + "2", UpdateCleanupInventory, false},
		{"case insensitive", "contoso.test/WIDGETS/WRITE", resourceID, strings.ToUpper(resourceID), SaveResource, true},
		{"unicode fold target", "Contoso.Test/widgets/write", resourceID, strings.Replace(resourceID, "/widgets/", "/widgetſ/", 1), SaveResource, false},
		{"unicode fold action", "Contoso.Test/widgetſ/write", resourceID, resourceID, SaveResource, false},
		{"other resource", "Contoso.Test/widgets/write", resourceID, resourceID + "2", SaveResource, false},
		{"other scope", "Contoso.Test/widgets/write", resourceID, strings.Replace(resourceID, "/team/", "/other/", 1), SaveResource, false},
		{"status is not target", "Contoso.Test/widgets/write", resourceID, "/planes/radius/local/providers/Contoso.Test/locations/local/operationstatuses/status", SaveResource, false},
		{"child is not target", "Contoso.Test/widgets/write", resourceID, resourceID + "/children/child", SaveResource, false},
		{"registered custom action", "Contoso.Test/widgets/restart/action", resourceID, resourceID, SaveResource, false},
		{"read cannot save", "Contoso.Test/widgets/read", resourceID, resourceID, SaveResource, false},
		{"unknown action", "Contoso.Test/widgets/update", resourceID, resourceID, SaveResource, false},
		{"wildcard action", "Contoso.Test/widgets/*", resourceID, resourceID, SaveResource, false},
		{"wrong action type", "Applications.Core/containers/write", resourceID, resourceID, SaveResource, false},
		{"unknown type", "Contoso.Unknown/widgets/write", strings.Replace(resourceID, "Contoso.Test", "Contoso.Unknown", 1), strings.Replace(resourceID, "Contoso.Test", "Contoso.Unknown", 1), SaveResource, false},
		{"execution record", execution.RecordType + "/write", execution.RootScope + "/providers/" + execution.RecordType + "/record", execution.RootScope + "/providers/" + execution.RecordType + "/record", SaveResource, false},
		{"execution operation", execution.OperationType + "/delete", execution.RootScope + "/providers/" + execution.OperationType + "/operation", execution.RootScope + "/providers/" + execution.OperationType + "/operation", DeleteResource, false},
		{"collection", "Contoso.Test/widgets/write", strings.TrimSuffix(resourceID, "/widget"), strings.TrimSuffix(resourceID, "/widget"), SaveResource, false},
		{"scope", "System.Resources/resourceGroups/write", "/planes/radius/local/resourceGroups/team", "/planes/radius/local/resourceGroups/team", SaveResource, false},
		{"empty resource", "Contoso.Test/widgets/write", "", "", SaveResource, false},
		{"unknown mutation", "Contoso.Test/widgets/write", resourceID, resourceID, Mutation(99), false},
		{"zero mutation", "Contoso.Test/widgets/write", resourceID, resourceID, Mutation(0), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			approval := execution.OperationApproval{
				ResourceID: tt.resource, Action: tt.action,
				AssignedComponent: "dynamic-rp.radius-system.svc",
				InputHash:         execution.InputHashPrefix + strings.Repeat("a", 64),
			}
			before := approval
			err := CheckMutation(catalog, approval, tt.target, tt.mutation)
			require.Equal(t, before, approval)
			if tt.allowed {
				require.NoError(t, err)
				return
			}
			require.Equal(t, tt.target, denialCode(t, err, v1.CodeGrantScopeExceeded))
		})
	}
}

type failingRegistrations struct{}

func (failingRegistrations) RegisteredType(context.Context, string) (string, error) {
	return "", errors.New("database unavailable")
}

func TestCheckMutationRegistrationLookupFailureIsUnavailable(t *testing.T) {
	base, err := authorization.NewCatalog(nil)
	require.NoError(t, err)
	catalog := base.WithRegisteredTypes(failingRegistrations{})
	id := strings.Replace(resourceID, "Contoso.Test", "Contoso.Runtime", 1)
	approval := execution.OperationApproval{
		ResourceID: id, Action: "Contoso.Runtime/widgets/write",
		AssignedComponent: "dynamic-rp.radius-system.svc",
		InputHash:         execution.InputHashPrefix + strings.Repeat("a", 64),
	}
	err = CheckMutation(catalog, approval, id, SaveResource)
	require.Equal(t, id, denialCode(t, err, v1.CodeAuthorizationUnavailable))
}

func TestCheckMutationRejectsIncompleteDependenciesAndBinding(t *testing.T) {
	catalog, err := authorization.NewCatalog([]authorization.Registration{{Type: "Contoso.Test/widgets"}})
	require.NoError(t, err)
	approval := execution.OperationApproval{
		ResourceID: resourceID, Action: "Contoso.Test/widgets/write",
		AssignedComponent: "dynamic-rp.radius-system.svc",
		InputHash:         execution.InputHashPrefix + strings.Repeat("a", 64),
	}
	denialCode(t, CheckMutation(nil, approval, resourceID, SaveResource), v1.CodeAuthorizationUnavailable)
	for _, change := range []func(*execution.OperationApproval){
		func(a *execution.OperationApproval) { a.InputHash = "" },
		func(a *execution.OperationApproval) { a.AssignedComponent = "" },
		func(a *execution.OperationApproval) { a.ResourceID = resourceID + "/../widget" },
	} {
		copy := approval
		change(&copy)
		denialCode(t, CheckMutation(catalog, copy, copy.ResourceID, SaveResource), v1.CodeGrantScopeExceeded)
	}
}
