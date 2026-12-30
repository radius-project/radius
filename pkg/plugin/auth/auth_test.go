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

package auth

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// A cloud whose API signs each request gets an access key and a secret key, and an apiKey header with the secret key.
var signing = Credential{Kind: "apiKey", Auth: "apiKey", Fields: []string{"access_key", "secret_key"},
	APIKey: &APIKey{Header: "X-Auth-Token", Field: "secret_key"}, Send: []string{"access_key", "secret_key"}}

func Test_Tokens_SendsTheFieldsItsKindNames(t *testing.T) {
	tokens := &Tokens{Credentials: []Credential{signing}}
	ctx := WithCredential(context.Background(), &Stored{Kind: "apiKey", Data: map[string]string{"access_key": "SCWXXX", "secret_key": "s3cret", "other": "x"}})

	header, value, err := tokens.Header(ctx)
	require.NoError(t, err)
	require.Equal(t, "X-Auth-Token", header)
	require.Equal(t, "s3cret", value)
	fields, err := tokens.Sent(ctx)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"access_key": "SCWXXX", "secret_key": "s3cret"}, fields, "only the fields the kind sends")

	// A credential with only a key, as before, sends nothing more.
	single := &Tokens{Credentials: []Credential{{Kind: "apiKey", Auth: "apiKey", Fields: []string{"key"}, APIKey: &APIKey{Header: "X-Auth-Token"}}}}
	fields, err = single.Sent(WithCredential(context.Background(), &Stored{Kind: "apiKey", Data: map[string]string{"key": "k"}}))
	require.NoError(t, err)
	require.Nil(t, fields)

	// A test's static token stands in for each field.
	fields, err = (&Tokens{Credentials: []Credential{signing}, Ambient: "fake"}).Sent(context.Background())
	require.NoError(t, err)
	require.Equal(t, map[string]string{"access_key": "fake", "secret_key": "fake"}, fields)
}

func Test_Credential_SendAndMissing(t *testing.T) {
	require.NoError(t, signing.Validate())
	bad := signing
	bad.Send = []string{"password"}
	require.ErrorContains(t, bad.Validate(), "sends the field password")
	require.Equal(t, []string{"access_key"}, signing.Missing(map[string]string{"secret_key": "s"}))
}

// A field is secret unless the kind says otherwise, and the field that holds the key can't be marked otherwise.
func Test_Credential_Secret(t *testing.T) {
	require.Equal(t, []string{"access_key", "secret_key"}, signing.Secret())
	public := signing
	public.NotSecret = []string{"access_key"}
	require.NoError(t, public.Validate())
	require.Equal(t, []string{"secret_key"}, public.Secret())

	for _, tt := range []struct {
		name      string
		c         Credential
		notSecret string
		want      string
	}{
		{"not a field", signing, "password", "isn't one of its fields"},
		{"the API key", Credential{Kind: "k", Auth: "apiKey", APIKey: &APIKey{Header: "X-Key"}, Fields: []string{"key", "id"}}, "key", "holds the key"},
		{"the token", Credential{Kind: "t", Auth: "staticToken", Fields: []string{"token"}}, "token", "holds the key"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := tt.c
			c.NotSecret = []string{tt.notSecret}
			require.ErrorContains(t, c.Validate(), tt.want)
		})
	}
}
