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

package controller

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
)

func TestBaseControllerStore(t *testing.T) {
	direct := inmemory.NewClient()

	base := NewBaseAsyncController(Options{DatabaseClient: direct, ResourceType: "A/b"})
	store, err := base.Store(t.Context())
	require.NoError(t, err)
	require.Same(t, direct, store)

	base = NewBaseAsyncController(Options{DatabaseClient: direct, ResourceType: "A/b", DataAccess: &dataaccess.Resolver{Mode: authz.ModeOff, Direct: direct}})
	store, err = base.Store(t.Context())
	require.NoError(t, err)
	require.Same(t, direct, store)

	base = NewBaseAsyncController(Options{DatabaseClient: direct, ResourceType: "A/b", DataAccess: &dataaccess.Resolver{Mode: authz.ModeEnforce, Direct: direct}})
	store, err = base.Store(t.Context())
	require.Nil(t, store, "a missing held operation must not fall back to the direct store")
	var denied *authz.DeniedError
	require.True(t, errors.As(err, &denied))
}
