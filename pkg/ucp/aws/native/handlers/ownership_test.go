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
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
)

// ownershipModes are the modes of a type whose template can choose how a deploy treats the members of the parent, by
// type name. Its ownership test runs nativetest.RunOwnership once per mode.
var ownershipModes = map[string][]string{
	// MutationType APPEND adds the template's admins; without it, the template replaces every admin.
	"AWS::LakeFormation::DataLakeSettings": {"APPEND", "REPLACE"},
}

// Test_EveryScopedHandlerRunsOwnership checks that every handler whose resource is some members of a parent
// (native.ScopedReader), which UCP tracks the ownership of, runs the ownership suite: its package's tests have
// Test_Ownership_<handler type>, which calls nativetest.RunOwnership once for each mode of ownershipModes.
func Test_EveryScopedHandlerRunsOwnership(t *testing.T) {
	scoped := 0
	for _, h := range All(aws.Config{}) {
		if _, ok := h.(native.ScopedReader); !ok {
			continue
		}
		scoped++
		typ := reflect.TypeOf(h).Elem()
		name := "Test_Ownership_" + typ.Name()
		calls, ok := suiteCalls(t, filepath.Base(typ.PkgPath()), name, "RunOwnership")
		require.True(t, ok, "%s tracks which members of a parent the alias owns, so its package needs %s, which calls nativetest.RunOwnership", h.TypeName(), name)
		modes := max(1, len(ownershipModes[h.TypeName()]))
		require.GreaterOrEqual(t, calls, modes, "%s calls nativetest.RunOwnership %d times, but %s has %d modes", name, calls, h.TypeName(), modes)
	}
	require.NotZero(t, scoped, "no handler is native.ScopedReader")
}

// suiteCalls returns how many calls of the nativetest function suite the test function name in the handler package
// dir makes, directly or through the package's own functions it calls, and false when the package has no such function.
func suiteCalls(t *testing.T, dir string, name string, suite string) (int, bool) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	fset := token.NewFileSet()
	funcs := map[string]*ast.FuncDecl{}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(dir, entry.Name()), nil, 0)
		require.NoError(t, err)
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil {
				funcs[fn.Name.Name] = fn
			}
		}
	}
	fn, ok := funcs[name]
	if !ok {
		return 0, false
	}
	seen := map[string]bool{}
	var count func(fn *ast.FuncDecl) int
	count = func(fn *ast.FuncDecl) int {
		if seen[fn.Name.Name] || fn.Body == nil {
			return 0
		}
		seen[fn.Name.Name] = true
		calls := 0
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			switch f := call.Fun.(type) {
			case *ast.SelectorExpr:
				if pkg, ok := f.X.(*ast.Ident); ok && pkg.Name == "nativetest" && f.Sel.Name == suite {
					calls++
				}
			case *ast.Ident:
				if local, ok := funcs[f.Name]; ok {
					calls += count(local)
				}
			}
			return true
		})
		return calls
	}
	return count(fn), true
}
