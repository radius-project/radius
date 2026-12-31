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

package licensemanager

import (
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/licensemanager"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// The recordings need an AMI, RADIUS_REC_AMI_ARN, in the form arn:aws:ec2:us-west-2::image/<ami-id>, and a license
// configuration, RADIUS_REC_LICENSE_CONFIGURATION_ARN. The rejected recording needs RADIUS_REC_GONE_AMI_ARN, an AMI
// deregistered after the license configuration was associated with it.

// Test_Replay_LicenseConfigurationAssociation associates a license configuration with an AMI, across accounts, and
// removes it, against AWS's responses. Every property is create-only, so there is no update step.
func Test_Replay_LicenseConfigurationAssociation(t *testing.T) {
	s := awsreplay.New(t, "testdata/licenseconfigurationassociation.json")
	api := licensemanager.NewFromConfig(s.Config(t.Context()))
	nativetest.Lifecycle{
		Handler: NewLicenseConfigurationAssociation(api, ec2.NewFromConfig(s.Config(t.Context()))),
		Session: s,
		Properties: map[string]any{
			"ResourceArn":             s.Input("RADIUS_REC_AMI_ARN"),
			"LicenseConfigurationArn": s.Input("RADIUS_REC_LICENSE_CONFIGURATION_ARN"),
			"AmiAssociationScope":     crossAccount,
		},
		Poll: 5 * time.Second,
	}.Run(t)
}

// Test_Replay_LicenseConfigurationAssociationRejected associates a license configuration with an AMI AWS doesn't
// have. AWS answers with InvalidParameterValueException, so UCP answers 400, and answers a read and a removal of it
// as not found. It then removes the association of a deregistered AMI, which AWS still lists and answers the removal
// of with InvalidParameterValueException. EC2 no longer lists the AMI, so a delete removes only the record.
func Test_Replay_LicenseConfigurationAssociationRejected(t *testing.T) {
	s := awsreplay.New(t, "testdata/licenseconfigurationassociationrejected.json")
	cfg := s.Config(t.Context())
	h := NewLicenseConfigurationAssociation(licensemanager.NewFromConfig(cfg), ec2.NewFromConfig(cfg))
	properties := map[string]any{"ResourceArn": testMissingAmi, "LicenseConfigurationArn": s.Input("RADIUS_REC_LICENSE_CONFIGURATION_ARN")}
	end := s.Scope(associationType, "create")
	id, err := h.Create(t.Context(), native.CreateRequest{Region: awsreplay.Region, Properties: properties})
	end()
	require.Empty(t, id, "AWS associated nothing")
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.ClientError)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
	require.Contains(t, failure.Message, invalidValue)

	identifier := testMissingAmi + "|" + properties["LicenseConfigurationArn"].(string)
	end = s.Scope(associationType, "delete")
	require.ErrorIs(t, h.Delete(t.Context(), awsreplay.Region, identifier), native.ErrNotFound)
	gone := s.Input("RADIUS_REC_GONE_AMI_ARN") + "|" + properties["LicenseConfigurationArn"].(string)
	_, err = h.Read(t.Context(), awsreplay.Region, gone)
	require.NoError(t, err, "AWS still lists the association of a deregistered AMI")
	require.ErrorIs(t, h.Delete(t.Context(), awsreplay.Region, gone), native.ErrNotFound)
	end()
}
