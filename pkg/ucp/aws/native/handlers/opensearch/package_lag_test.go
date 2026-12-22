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
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/opensearch"
	"github.com/aws/aws-sdk-go-v2/service/opensearch/types"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
)

// Test_Package_LooksOnce checks that a create's Progress of a package or association, and Find, read AWS once when
// AWS doesn't list the resource yet: Progress returns ErrNotFound and Find returns none, and UCP looks again. A read
// that fails, even with an error that wraps ErrNotFound, returns its error.
func Test_Package_LooksOnce(t *testing.T) {
	findRequest := native.CreateRequest{Scope: native.RegionScope(pkgRegion), Properties: withProps(dictionaryTemplate(), map[string]any{"PackageSource": nil})}
	t.Run("package", func(t *testing.T) {
		h, api := newPackageHandler()
		api.listLag = 3
		id, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(pkgRegion), Properties: dictionaryTemplate()})
		require.NoError(t, err)

		api.calls = map[string]int{}
		_, err = h.Progress(t.Context(), native.RegionScope(pkgRegion), id, native.OperationCreate)
		require.ErrorIs(t, err, native.ErrNotFound)
		require.Equal(t, 1, api.calls["DescribePackages"])

		api.calls = map[string]int{}
		found, err := h.Find(t.Context(), findRequest)
		require.NoError(t, err)
		require.Empty(t, found)
		require.Equal(t, 1, api.calls["DescribePackages"])
	})
	t.Run("association", func(t *testing.T) {
		h, api := newAssociationHandler()
		api.listLag = 3
		id, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(pkgRegion), Properties: pluginTemplate})
		require.NoError(t, err)

		api.calls = map[string]int{}
		_, err = h.Progress(t.Context(), native.RegionScope(pkgRegion), id, native.OperationCreate)
		require.ErrorIs(t, err, native.ErrNotFound)
		require.Equal(t, 1, api.calls["ListPackagesForDomain"])
	})
	t.Run("read fails", func(t *testing.T) {
		h, api := newPackageHandler()
		api.errs["DescribePackages"] = errors.New("describe down")
		_, err := h.Progress(t.Context(), native.RegionScope(pkgRegion), "F999999999", native.OperationCreate)
		require.ErrorContains(t, err, "describe down")
		require.NotErrorIs(t, err, native.ErrNotFound)

		found, err := h.Find(t.Context(), findRequest)
		require.ErrorContains(t, err, "describe down")
		require.NotErrorIs(t, err, native.ErrNotFound)
		require.Empty(t, found)

		a, assocAPI := newAssociationHandler()
		assocAPI.errs["ListPackagesForDomain"] = errors.New("list down")
		_, err = a.Progress(t.Context(), native.RegionScope(pkgRegion), "logs|F999999999", native.OperationCreate)
		require.ErrorContains(t, err, "list down")
		require.NotErrorIs(t, err, native.ErrNotFound)

		h, api = newPackageHandler()
		createPackage(t, h, dictionaryTemplate())
		stsNotFound := fmt.Errorf("%w: sts lost the account", native.ErrNotFound)
		api.errs["GetCallerIdentity"] = stsNotFound
		found, err = h.Find(t.Context(), findRequest)
		require.ErrorIs(t, err, stsNotFound, "an error that wraps ErrNotFound isn't taken as no package")
		require.Empty(t, found)
	})
}

// pkgOmit is a package API that leaves fields out of what DescribePackages and ListPackagesForDomain return, which the
// docs mark optional.
type pkgOmit struct {
	*pkgFake
	pkg   func(p *types.PackageDetails)
	assoc func(d *types.DomainPackageDetails)
}

func (o pkgOmit) DescribePackages(ctx context.Context, in *opensearch.DescribePackagesInput, opts ...func(*opensearch.Options)) (*opensearch.DescribePackagesOutput, error) {
	out, err := o.pkgFake.DescribePackages(ctx, in, opts...)
	if err == nil && o.pkg != nil {
		out.PackageDetailsList = slices.Clone(out.PackageDetailsList)
		for i := range out.PackageDetailsList {
			o.pkg(&out.PackageDetailsList[i])
		}
	}
	return out, err
}

func (o pkgOmit) ListPackagesForDomain(ctx context.Context, in *opensearch.ListPackagesForDomainInput, opts ...func(*opensearch.Options)) (*opensearch.ListPackagesForDomainOutput, error) {
	out, err := o.pkgFake.ListPackagesForDomain(ctx, in, opts...)
	if err == nil && o.assoc != nil {
		out.DomainPackageDetailsList = slices.Clone(out.DomainPackageDetailsList)
		for i := range out.DomainPackageDetailsList {
			o.assoc(&out.DomainPackageDetailsList[i])
		}
	}
	return out, err
}

// Test_Package_OmittedFields checks that a package or association AWS lists without a field it is matched by isn't
// taken as another one, or as none: Find, a read by ID, and the association's reads fail instead, so UCP keeps the
// record of a lost create rather than leaving the resource in AWS.
func Test_Package_OmittedFields(t *testing.T) {
	plugin := map[string]any{"PackageName": "plugin", "PackageType": "ZIP-PLUGIN", "EngineVersion": "OpenSearch_2.15", "PackageSource": source("plugin.zip")}
	for name, omit := range map[string]func(p *types.PackageDetails){
		"PackageID":     func(p *types.PackageDetails) { p.PackageID = nil },
		"PackageName":   func(p *types.PackageDetails) { p.PackageName = nil },
		"PackageType":   func(p *types.PackageDetails) { p.PackageType = "" },
		"EngineVersion": func(p *types.PackageDetails) { p.EngineVersion = nil },
	} {
		t.Run("Find without "+name, func(t *testing.T) {
			api := newPkgFake(awsfake.NewCloudControl())
			createPackage(t, NewPackage(api, api), plugin)
			h := NewPackage(pkgOmit{pkgFake: api, pkg: omit}, api)
			found, err := h.Find(t.Context(), native.CreateRequest{Scope: native.RegionScope(pkgRegion), Properties: withProps(plugin, map[string]any{"PackageSource": nil})})
			require.ErrorContains(t, err, "can't tell")
			require.NotErrorIs(t, err, native.ErrNotFound)
			require.Empty(t, found)
		})
	}

	t.Run("read without PackageID", func(t *testing.T) {
		api := newPkgFake(awsfake.NewCloudControl())
		id := createPackage(t, NewPackage(api, api), dictionaryTemplate())
		h := NewPackage(pkgOmit{pkgFake: api, pkg: func(p *types.PackageDetails) { p.PackageID = nil }}, api)
		_, err := h.Read(t.Context(), native.RegionScope(pkgRegion), id)
		require.ErrorContains(t, err, "PackageID")
		require.NotErrorIs(t, err, native.ErrNotFound)
		_, err = h.Progress(t.Context(), native.RegionScope(pkgRegion), id, native.OperationDelete)
		require.NotErrorIs(t, err, native.ErrNotFound, "a delete isn't done while AWS may still have the package")
	})

	t.Run("association without PackageID", func(t *testing.T) {
		api := newPkgFake(awsfake.NewCloudControl())
		id := createAssociation(t, NewPackageAssociation(api), pluginTemplate)
		h := NewPackageAssociation(pkgOmit{pkgFake: api, assoc: func(d *types.DomainPackageDetails) { d.PackageID = nil }})
		_, err := h.Progress(t.Context(), native.RegionScope(pkgRegion), id, native.OperationCreate)
		require.ErrorContains(t, err, "PackageID")
		require.NotErrorIs(t, err, native.ErrNotFound)
		_, err = h.Progress(t.Context(), native.RegionScope(pkgRegion), id, native.OperationDelete)
		require.NotErrorIs(t, err, native.ErrNotFound)
	})
}
