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

package schemas

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"
)

func TestLoad(t *testing.T) {
	all, err := Load()
	require.NoError(t, err)
	for _, name := range []string{"GCP.Storage/Bucket", "GCP.PubSub/Topic", "GCP.PubSub/Subscription"} {
		s, ok := all[strings.ToLower(name)]
		require.True(t, ok, name)
		require.Equal(t, name, s.TypeName)
		require.Equal(t, []string{"/properties/name"}, s.PrimaryIdentifier)
	}
	require.Equal(t, MaskInBody, all["gcp.pubsub/topic"].API.Update.Mask)
	require.Equal(t, "60s", all["gcp.pubsub/topic"].API.WaitAfterCreate)
}

func TestLoadFS_Invalid(t *testing.T) {
	cases := map[string]string{
		"no identifier":  `{"typeName":"GCP.X/Y","properties":{},"api":{"host":"h","resourcePath":"x/{name}","collectionPath":"x"}}`,
		"no name":        `{"typeName":"GCP.X/Y","properties":{},"primaryIdentifier":["/properties/name"],"api":{"host":"h","resourcePath":"x","collectionPath":"x"}}`,
		"bad mask":       `{"typeName":"GCP.X/Y","properties":{},"primaryIdentifier":["/properties/name"],"api":{"host":"h","resourcePath":"x/{name}","collectionPath":"x","update":{"mask":"header"}}}`,
		"bad wait":       `{"typeName":"GCP.X/Y","properties":{},"primaryIdentifier":["/properties/name"],"api":{"host":"h","resourcePath":"x/{name}","collectionPath":"x","waitAfterCreate":"soon"}}`,
		"no collection":  `{"typeName":"GCP.X/Y","properties":{},"primaryIdentifier":["/properties/name"],"api":{"host":"h","resourcePath":"x/{name}"}}`,
		"path not props": `{"typeName":"GCP.X/Y","properties":{},"primaryIdentifier":["/name"],"api":{"host":"h","resourcePath":"x/{name}","collectionPath":"x"}}`,
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := LoadFS(fstest.MapFS{"types/a.json": {Data: []byte(data)}}, "types")
			require.Error(t, err)
		})
	}
}
