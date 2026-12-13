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

package handlers

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/require"
)

// Test_EveryLateHandlerRunsTheSuite checks that every handler whose AWS may show a create late
// (native.Options.CreateVisibility) runs the shared suite, which runs the cases for that window whenever a handler
// declares one: its package's tests have Test_Suite_<handler type>, which calls nativetest.Run.
func Test_EveryLateHandlerRunsTheSuite(t *testing.T) {
	late := 0
	for _, h := range All(aws.Config{}) {
		if h.Options().CreateVisibility == 0 {
			continue
		}
		late++
		typ := reflect.TypeOf(h).Elem()
		name := "Test_Suite_" + typ.Name()
		calls, ok := suiteCalls(t, filepath.Base(typ.PkgPath()), name, "Run")
		require.True(t, ok, "AWS may show a create of %s late, so its package needs %s, which calls nativetest.Run", h.TypeName(), name)
		require.Positive(t, calls, "%s must call nativetest.Run", name)
	}
	require.NotZero(t, late, "no handler sets CreateVisibility")
}
