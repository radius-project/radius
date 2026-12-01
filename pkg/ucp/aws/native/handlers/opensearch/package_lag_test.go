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
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/opensearch"
	"github.com/aws/aws-sdk-go-v2/service/opensearch/types"
	"github.com/stretchr/testify/require"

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

// pkgNoWait is a pause that doesn't wait.
func pkgNoWait(context.Context, time.Duration) {}

// pkgWithoutWait returns h, which waits with pkgNoWait.
func pkgWithoutWait[H interface{ setWait(pkgPause) }](h H) H {
	h.setWait(pkgNoWait)
	return h
}

func (h *Package) setWait(p pkgPause)            { h.wait = p }
func (h *PackageAssociation) setWait(p pkgPause) { h.wait = p }

// pkgPauses records the pauses of a handler, so a test can check how long it waited without waiting.
type pkgPauses []time.Duration

func (p *pkgPauses) wait(_ context.Context, d time.Duration) { *p = append(*p, d) }

// total returns how long the pauses add up to.
func (p pkgPauses) total() time.Duration {
	var total time.Duration
	for _, d := range p {
		total += d
	}
	return total
}

// Test_ListLag_NeverListed checks that a create's Progress, and Find, stop after about 20 seconds of reads when AWS
// never lists the resource: Progress returns ErrNotFound, so UCP sends the create again or a DELETE removes the record,
// and Find returns none. A read that fails, or a context that ends, stops them at once.
func Test_ListLag_NeverListed(t *testing.T) {
	requireBound := func(t *testing.T, pauses pkgPauses, reads int) {
		t.Helper()
		require.Equal(t, pkgConfirmReads, reads)
		require.Len(t, pauses, pkgConfirmReads-1)
		require.Equal(t, 18*time.Second, pauses.total())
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
	})
}
