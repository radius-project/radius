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
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/opensearch"
	"github.com/aws/aws-sdk-go-v2/service/opensearch/types"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
)

// Test_Package_ListLag checks that a create, and a DELETE after a lost create, find a package AWS doesn't list for a
// few reads after it made it.
func Test_Package_ListLag(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		h, api := newPackageHandler()
		api.listLag = 3
		id, err := h.Create(t.Context(), native.CreateRequest{Region: pkgRegion, Properties: dictionaryTemplate()})
		require.NoError(t, err)
		require.Nil(t, pkgWait(t, h, id, native.OperationCreate).Failure)
	})
	t.Run("delete after a lost create", func(t *testing.T) {
		h, api := newPackageHandler()
		api.listLag = 3
		out, err := api.CreatePackage(t.Context(), &opensearch.CreatePackageInput{
			PackageName: aws.String("dictionary"), PackageType: types.PackageTypeTxtDictionary,
			PackageSource: &types.PackageSource{S3BucketName: aws.String(pkgBucket), S3Key: aws.String("synonyms.txt")},
		})
		require.NoError(t, err)
		template := withProps(dictionaryTemplate(), map[string]any{"PackageSource": nil})
		found, err := h.Find(t.Context(), native.CreateRequest{Region: pkgRegion, Properties: template})
		require.NoError(t, err)
		require.Equal(t, aws.ToString(out.PackageDetails.PackageID), found, "a DELETE must not take the lost create as never made")
	})
}

// Test_PackageAssociation_ListLag checks that a create, and a DELETE after a lost create, which UCP reads with the
// create's Progress, find an association AWS doesn't list for a few reads after it made it.
func Test_PackageAssociation_ListLag(t *testing.T) {
	h, api := newAssociationHandler()
	api.listLag = 3
	id, err := h.Create(t.Context(), native.CreateRequest{Region: pkgRegion, Properties: pluginTemplate})
	require.NoError(t, err)
	require.Nil(t, pkgWait(t, h, id, native.OperationCreate).Failure)

	_, err = api.AssociatePackage(t.Context(), &opensearch.AssociatePackageInput{DomainName: aws.String("logs"), PackageID: aws.String(license),
		PrerequisitePackageIDList: []string{plugin}})
	require.NoError(t, err)
	p, err := h.Progress(t.Context(), pkgRegion, "logs|"+license, native.OperationCreate)
	require.NoError(t, err, "a DELETE must not take the lost create as never made")
	require.False(t, p.Done)
}

// pkgWithoutWait returns h, which waits with noWait.
func pkgWithoutWait[H interface{ setWait(pause) }](h H) H {
	h.setWait(noWait)
	return h
}

func (h *Package) setWait(p pause)            { h.wait = p }
func (h *PackageAssociation) setWait(p pause) { h.wait = p }

// pkgPauses records the pauses of a handler, so a test can check how long it waited without waiting.
type pkgPauses []time.Duration

func (p *pkgPauses) wait(_ context.Context, d time.Duration) { *p = append(*p, d) }

// Test_ListLag_NeverListed checks that a create's Progress, and Find, stop after 10 reads, 2 seconds apart, when AWS
// never lists the resource: Progress returns ErrNotFound, so UCP sends the create again or a DELETE removes the record,
// and Find returns none. A read that fails, even with an error that wraps ErrNotFound, or a context that ends, stops
// them at once.
func Test_ListLag_NeverListed(t *testing.T) {
	requireBound := func(t *testing.T, pauses pkgPauses, reads int) {
		t.Helper()
		require.Equal(t, 10, reads)
		require.Equal(t, pkgPauses(slices.Repeat([]time.Duration{2 * time.Second}, 9)), pauses)
	}
	t.Run("package", func(t *testing.T) {
		h, api := newPackageHandler()
		var pauses pkgPauses
		h.wait = pauses.wait
		_, err := h.Progress(t.Context(), pkgRegion, "F999999999", native.OperationCreate)
		require.ErrorIs(t, err, native.ErrNotFound)
		requireBound(t, pauses, api.calls["DescribePackages"])

		pauses, api.calls = nil, map[string]int{}
		found, err := h.Find(t.Context(), native.CreateRequest{Region: pkgRegion, Properties: withProps(dictionaryTemplate(), map[string]any{"PackageSource": nil})})
		require.NoError(t, err)
		require.Empty(t, found)
		requireBound(t, pauses, api.calls["DescribePackages"])

		pauses, api.calls = nil, map[string]int{}
		_, err = h.Progress(t.Context(), pkgRegion, "F999999999", native.OperationDelete)
		require.ErrorIs(t, err, native.ErrNotFound)
		require.Equal(t, 1, api.calls["DescribePackages"], "a delete is done once AWS no longer lists the package")
		require.Empty(t, pauses)
	})
	t.Run("association", func(t *testing.T) {
		h, api := newAssociationHandler()
		var pauses pkgPauses
		h.wait = pauses.wait
		_, err := h.Progress(t.Context(), pkgRegion, "logs|F999999999", native.OperationCreate)
		require.ErrorIs(t, err, native.ErrNotFound)
		requireBound(t, pauses, api.calls["ListPackagesForDomain"])

		pauses, api.calls = nil, map[string]int{}
		_, err = h.Progress(t.Context(), pkgRegion, "logs|F999999999", native.OperationDelete)
		require.ErrorIs(t, err, native.ErrNotFound)
		require.Equal(t, 1, api.calls["ListPackagesForDomain"])
		require.Empty(t, pauses)
	})
	t.Run("stops", func(t *testing.T) {
		h, api := newPackageHandler()
		ctx, cancel := context.WithCancel(t.Context())
		h.wait = func(context.Context, time.Duration) { cancel() }
		_, err := h.Progress(ctx, pkgRegion, "F999999999", native.OperationCreate)
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, 1, api.calls["DescribePackages"], "no read after the context ends")

		h, api = newPackageHandler()
		api.errs["DescribePackages"] = errors.New("describe down")
		_, err = h.Progress(t.Context(), pkgRegion, "F999999999", native.OperationCreate)
		require.ErrorContains(t, err, "describe down")
		require.Equal(t, 1, api.calls["DescribePackages"])

		api.calls = map[string]int{}
		_, err = h.Find(t.Context(), native.CreateRequest{Region: pkgRegion, Properties: withProps(dictionaryTemplate(), map[string]any{"PackageSource": nil})})
		require.ErrorContains(t, err, "describe down")
		require.NotErrorIs(t, err, native.ErrNotFound)
		require.Equal(t, 1, api.calls["DescribePackages"])

		h, api = newPackageHandler()
		createPackage(t, h, dictionaryTemplate())
		stsNotFound := fmt.Errorf("%w: sts lost the account", native.ErrNotFound)
		api.errs["GetCallerIdentity"] = stsNotFound
		api.calls = map[string]int{}
		found, err := h.Find(t.Context(), native.CreateRequest{Region: pkgRegion, Properties: withProps(dictionaryTemplate(), map[string]any{"PackageSource": nil})})
		require.ErrorIs(t, err, stsNotFound, "an error that wraps ErrNotFound isn't taken as no package")
		require.Empty(t, found)
		require.Equal(t, 1, api.calls["DescribePackages"])
		require.Equal(t, 1, api.calls["GetCallerIdentity"])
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
			createPackage(t, pkgWithoutWait(NewPackage(api, api)), plugin)
			h := pkgWithoutWait(NewPackage(pkgOmit{pkgFake: api, pkg: omit}, api))
			found, err := h.Find(t.Context(), native.CreateRequest{Region: pkgRegion, Properties: withProps(plugin, map[string]any{"PackageSource": nil})})
			require.ErrorContains(t, err, "can't tell")
			require.NotErrorIs(t, err, native.ErrNotFound)
			require.Empty(t, found)
		})
	}

	t.Run("read without PackageID", func(t *testing.T) {
		api := newPkgFake(awsfake.NewCloudControl())
		id := createPackage(t, pkgWithoutWait(NewPackage(api, api)), dictionaryTemplate())
		h := pkgWithoutWait(NewPackage(pkgOmit{pkgFake: api, pkg: func(p *types.PackageDetails) { p.PackageID = nil }}, api))
		_, err := h.Read(t.Context(), pkgRegion, id)
		require.ErrorContains(t, err, "PackageID")
		require.NotErrorIs(t, err, native.ErrNotFound)
		_, err = h.Progress(t.Context(), pkgRegion, id, native.OperationDelete)
		require.NotErrorIs(t, err, native.ErrNotFound, "a delete isn't done while AWS may still have the package")
	})

	t.Run("association without PackageID", func(t *testing.T) {
		api := newPkgFake(awsfake.NewCloudControl())
		id := createAssociation(t, pkgWithoutWait(NewPackageAssociation(api)), pluginTemplate)
		h := pkgWithoutWait(NewPackageAssociation(pkgOmit{pkgFake: api, assoc: func(d *types.DomainPackageDetails) { d.PackageID = nil }}))
		_, err := h.Progress(t.Context(), pkgRegion, id, native.OperationCreate)
		require.ErrorContains(t, err, "PackageID")
		require.NotErrorIs(t, err, native.ErrNotFound)
		_, err = h.Progress(t.Context(), pkgRegion, id, native.OperationDelete)
		require.NotErrorIs(t, err, native.ErrNotFound)
	})
}
