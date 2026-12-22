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

package redshift

import (
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/redshift"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// The recordings need a provisioned cluster, RADIUS_REC_CLUSTER, a domain name, RADIUS_REC_DOMAIN, and two ACM
// certificates for the domain, RADIUS_REC_CERTIFICATE and RADIUS_REC_CERTIFICATE2. The cassettes are written from the
// API reference until a recording replaces them.

// Test_Replay_CustomDomainAssociation associates a domain with a cluster, changes its certificate, and removes it,
// against AWS's responses. Each change leaves the cluster modifying for a while. The certificate change loses its
// response after it took effect, so the update fails with an unknown outcome, and the next reads show the change.
func Test_Replay_CustomDomainAssociation(t *testing.T) {
	s := awsreplay.New(t, "testdata/customdomainassociation.json")
	api := redshift.NewFromConfig(s.Config(t.Context()))
	properties := map[string]any{
		"ClusterIdentifier":          s.Input("RADIUS_REC_CLUSTER"),
		"CustomDomainName":           s.Input("RADIUS_REC_DOMAIN"),
		"CustomDomainCertificateArn": s.Input("RADIUS_REC_CERTIFICATE"),
	}
	update := map[string]any{
		"ClusterIdentifier":          properties["ClusterIdentifier"],
		"CustomDomainName":           properties["CustomDomainName"],
		"CustomDomainCertificateArn": s.Input("RADIUS_REC_CERTIFICATE2"),
	}
	nativetest.Lifecycle{
		Handler:    NewCustomDomainAssociation(api),
		Session:    s,
		Properties: properties,
		Update:     update,
		LoseUpdate: "ModifyCustomDomainAssociation",
		UpdateFailed: func(t testing.TB, err error) {
			require.False(t, errors.As(err, new(*native.Failure)), "AWS may have applied the change, so the outcome is unknown: %v", err)
			require.False(t, errors.As(err, new(*native.NotReady)))
			require.ErrorContains(t, err, "InternalFailure")
		},
		Poll: 15 * time.Second,
	}.Run(t)
}

// Test_Replay_CustomDomainAssociationRejected associates a domain with a certificate AWS doesn't take for it. AWS
// answers 400 with CustomCnameAssociationFault while the cluster is free, so UCP answers 400 and drops the record.
func Test_Replay_CustomDomainAssociationRejected(t *testing.T) {
	s := awsreplay.New(t, "testdata/customdomainassociationrejected.json")
	api := redshift.NewFromConfig(s.Config(t.Context()))
	id, err := NewCustomDomainAssociation(api).Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(awsreplay.Region), Properties: map[string]any{
		"ClusterIdentifier":          s.Input("RADIUS_REC_CLUSTER"),
		"CustomDomainName":           s.Input("RADIUS_REC_DOMAIN"),
		"CustomDomainCertificateArn": s.Input("RADIUS_REC_CERTIFICATE"),
	}})
	require.Empty(t, id, "AWS made nothing")
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.ClientError)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
	require.Contains(t, failure.Message, domainFault)
}
