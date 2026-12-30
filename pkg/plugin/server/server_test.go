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

package server

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/plugin/protocol"
	"github.com/radius-project/radius/pkg/plugin/rest"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

func Test_CallContext_GivesGoCodeTheCredentialFields(t *testing.T) {
	ctx := callContext(context.Background(), &protocol.Call{AccessToken: "s3cret", AuthHeader: "X-Auth-Token",
		CredentialFields: map[string]string{"access_key": "SCWXXX"}})
	value, err := rest.CredentialField(ctx, "access_key")
	require.NoError(t, err)
	require.Equal(t, "SCWXXX", value)

	_, err = rest.CredentialField(ctx, "secret_key")
	var credential *cloudresource.CredentialError
	require.ErrorAs(t, err, &credential)
	require.NotContains(t, err.Error(), "SCWXXX")
}

func Test_CallContext_GivesTheHandlerTheRadiusOnlyProperties(t *testing.T) {
	ctx := callContext(context.Background(), &protocol.Call{RadiusOnlyJson: []byte(`{"allowStoppingForUpdate":true}`)})
	require.Equal(t, map[string]any{"allowStoppingForUpdate": true}, cloudresource.RadiusOnly(ctx))
	require.Empty(t, cloudresource.RadiusOnly(callContext(context.Background(), &protocol.Call{})))
}
