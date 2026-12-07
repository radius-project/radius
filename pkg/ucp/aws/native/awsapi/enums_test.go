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

package awsapi

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/codebuild"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/medialive"
	medialivetypes "github.com/aws/aws-sdk-go-v2/service/medialive/types"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
)

// tagged is a template struct a handler decodes into, with a json tag and an embedded struct.
type tagged struct {
	Level medialivetypes.LogLevel `json:"level"`
	embedded
}

type embedded struct {
	Class medialivetypes.ChannelClass
}

func Test_Decode_EmptyEnum(t *testing.T) {
	logLevels := "set one of DEBUG, DISABLED, ERROR, INFO, WARNING"
	for name, tc := range map[string]struct {
		properties map[string]any
		out        any
		message    string
	}{
		"top-level enum": {
			properties: map[string]any{"Name": "app", "LogLevel": ""},
			out:        &medialive.UpdateChannelInput{},
			message:    "LogLevel can't be empty: " + logLevels,
		},
		"name in another case": {
			properties: map[string]any{"loglevel": ""},
			out:        &medialive.UpdateChannelInput{},
			message:    "loglevel can't be empty: " + logLevels,
		},
		"enum in an object": {
			properties: map[string]any{"InputSpecification": map[string]any{"Codec": "AVC", "Resolution": ""}},
			out:        &medialive.CreateChannelInput{},
			message:    "InputSpecification/Resolution can't be empty: set one of HD, SD, UHD",
		},
		"enum in an object in a list": {
			properties: map[string]any{"AuthenticationOptions": []any{map[string]any{"Type": ""}}},
			out:        &ec2.CreateClientVpnEndpointInput{},
			message:    "AuthenticationOptions/*/Type can't be empty: set one of certificate-authentication, directory-service-authentication, federated-authentication",
		},
		"enum in an object in a list of lists": {
			properties: map[string]any{"FilterGroups": []any{[]any{map[string]any{"Type": "EVENT", "Pattern": "PUSH"}, map[string]any{"Type": "", "Pattern": "main"}}}},
			out:        &codebuild.CreateWebhookInput{},
			message:    "FilterGroups/*/*/Type can't be empty: set one of ACTOR_ACCOUNT_ID, BASE_REF, COMMIT_MESSAGE, EVENT, FILE_PATH, HEAD_REF, ORGANIZATION_NAME, RELEASE_NAME, REPOSITORY_NAME, TAG_NAME, WORKFLOW_NAME",
		},
		"json tag": {
			properties: map[string]any{"level": ""},
			out:        &tagged{},
			message:    "level can't be empty: " + logLevels,
		},
		"embedded struct": {
			properties: map[string]any{"Class": ""},
			out:        &tagged{},
			message:    "Class can't be empty: set one of SINGLE_PIPELINE, STANDARD",
		},
		"the first of two, by name": {
			properties: map[string]any{"LogLevel": "", "ChannelClass": ""},
			out:        &medialive.CreateChannelInput{},
			message:    "ChannelClass can't be empty: set one of SINGLE_PIPELINE, STANDARD",
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := Decode(tc.properties, tc.out)
			var failure *native.Failure
			require.ErrorAs(t, err, &failure)
			require.Equal(t, tc.message, failure.Message)
			require.True(t, failure.ClientError)
			require.Equal(t, native.OutcomeRejected, failure.Outcome, "nothing reached AWS")
		})
	}
}

func Test_Decode_EnumValues(t *testing.T) {
	for name, properties := range map[string]map[string]any{
		"enum omitted":                  {"Name": "app"},
		"enum set":                      {"LogLevel": "INFO", "InputSpecification": map[string]any{"Resolution": "HD"}},
		"empty string not enum":         {"Name": "", "RoleArn": ""},
		"empty list item":               {"ChannelSecurityGroups": []any{""}},
		"empty item of a list of lists": {"Destinations": []any{map[string]any{"LogicalInterfaceNames": []any{""}}}},
		"not a field":                   {"Unknown": ""},
	} {
		t.Run(name, func(t *testing.T) {
			in := &medialive.CreateChannelInput{}
			require.NoError(t, Decode(properties, in))
		})
	}
	in := &medialive.CreateChannelInput{}
	require.NoError(t, Decode(map[string]any{"LogLevel": "INFO", "Name": ""}, in))
	require.Equal(t, medialivetypes.LogLevelInfo, in.LogLevel)
	require.Equal(t, "", *in.Name, "an empty string reaches AWS")
}

func Test_Empty(t *testing.T) {
	var failure *native.Failure
	require.ErrorAs(t, Empty("Visibility", "set PUBLIC_READ or PRIVATE"), &failure)
	require.Equal(t, "Visibility can't be empty: set PUBLIC_READ or PRIVATE", failure.Message)
	require.True(t, failure.ClientError)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
}

func Test_EmptyEnum(t *testing.T) {
	var failure *native.Failure
	require.ErrorAs(t, EmptyEnum[medialivetypes.ChannelClass]("ChannelClass"), &failure)
	require.Equal(t, "ChannelClass can't be empty: set one of SINGLE_PIPELINE, STANDARD", failure.Message)
	require.True(t, failure.ClientError)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
}

func Test_DecodeUnchecked(t *testing.T) {
	in := &medialive.CreateChannelInput{}
	require.NoError(t, DecodeUnchecked(map[string]any{"LogLevel": "", "Name": "app"}, in))
	require.Equal(t, medialivetypes.LogLevel(""), in.LogLevel, "the SDK leaves it out, as before Decode rejected it")
	require.Equal(t, "app", *in.Name)
}

func Test_CheckEnums(t *testing.T) {
	require.NoError(t, CheckEnums(map[string]any{"LogLevel": "INFO", "Name": ""}, &medialive.UpdateChannelInput{}))
	require.ErrorContains(t, CheckEnums(map[string]any{"LogLevel": ""}, &medialive.UpdateChannelInput{}), "LogLevel can't be empty")
	require.ErrorContains(t, CheckEnums(map[string]any{"LogLevel": ""}, medialive.UpdateChannelInput{}), "LogLevel can't be empty", "a struct that isn't a pointer")
}
