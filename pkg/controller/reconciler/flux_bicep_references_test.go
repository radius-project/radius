// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package reconciler

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/cli/bicep"
	"github.com/radius-project/radius/pkg/cli/bicep/tools"
	"github.com/stretchr/testify/require"
)

func TestBicepFileReferencesConfineCompile(t *testing.T) {
	if binPath, err := tools.GetLocalFilepath(bicep.BicepEnvVar, "bicep"); err != nil {
		t.Skip(err)
	} else if _, err := os.Stat(binPath); err != nil {
		t.Skip("bicep is not installed")
	}
	root := t.TempDir()
	artifact := filepath.Join(root, "artifact")
	arm := `{"$schema":"https://schema.management.azure.com/schemas/2019-04-01/deploymentTemplate.json#","contentVersion":"1.0.0.0","resources":[]}`
	for name, content := range map[string]string{
		"../secret.txt":           "secret",
		"../outside.json":         arm,
		"arm/inside.json":         arm,
		"modules/m.bicep":         "output o string = loadTextContent('../safe.bicep')\n",
		"modules/outside.bicep":   "module j '../../outside.json' = { name: 'j' }\n",
		"safe.bicep":              "module m 'modules/m.bicep' = {}\n",
		"main.bicep":              "var parent = '..'\noutput o string = loadTextContent('${parent}/secret.txt')\n",
		"inside-arm.bicep":        "module m 'arm/inside.json' = { name: 'm' }\n",
		"outside-arm.bicep":       "module m '../outside.json' = { name: 'm' }\n",
		"nested-arm.bicep":        "module n 'modules/outside.bicep' = { name: 'n' }\n",
		"arm/escaped.bicep":       `module m '../../outs\u{69}de.json' = { name: 'm' }` + "\n",
		"../bicepconfig.json":     "{}",
		"config-import.bicep":     "import * as c from '../bicepconfig.json'\n",
		"outside-import.bicep":    "import * as x from '../outside.json'\n",
		"outside-extension.bicep": "extension '../outside.json'\n",
	} {
		path := filepath.Join(artifact, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
		require.NoError(t, os.WriteFile(path, []byte(content), 0600))
	}

	r := &FluxController{Authorization: c9Authorization(t, authz.ModeEnforce), FileReferences: BicepFileReferences}
	for _, file := range []string{"safe.bicep", "inside-arm.bicep"} {
		require.NoError(t, r.confineFluxFile(t.Context(), c9Repo(), artifact, file), file)
	}
	// getFileReferences omits the ARM JSON module, import and extension files below.
	for _, file := range []string{"main.bicep", "outside-arm.bicep", "nested-arm.bicep", "arm/escaped.bicep", "outside-import.bicep", "outside-extension.bicep", "config-import.bicep"} {
		var denied *authz.DeniedError
		require.ErrorAs(t, r.confineFluxFile(t.Context(), c9Repo(), artifact, file), &denied, file)
		require.Equal(t, v1.CodeAuthorizationFailed, denied.Code)
	}
	_, err := BicepFileReferences(t.Context(), filepath.Join(artifact, "missing.bicep"))
	require.Error(t, err)
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }

func TestBicepFileReferencesErrors(t *testing.T) {
	t.Run("binary", func(t *testing.T) {
		t.Setenv(bicep.BicepEnvVar, filepath.Join(t.TempDir(), "missing"))
		_, err := BicepFileReferences(t.Context(), "main.bicep")
		require.Error(t, err)

		notExecutable := filepath.Join(t.TempDir(), "bicep")
		require.NoError(t, os.WriteFile(notExecutable, nil, 0o600))
		t.Setenv(bicep.BicepEnvVar, notExecutable)
		_, err = BicepFileReferences(t.Context(), "main.bicep")
		require.Error(t, err)
	})

	_, err := bicepFileReferencesRPC(failingWriter{}, strings.NewReader(""), "main.bicep")
	require.ErrorContains(t, err, "closed")

	frame := func(body string) string { return fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(body), body) }
	for name, response := range map[string]string{
		"eof":         "",
		"bad length":  "Content-Length: x\r\n\r\n",
		"no length":   "\r\n",
		"too long":    "Content-Length: 16777217\r\n\r\n",
		"short body":  "Content-Length: 5\r\n\r\n{}",
		"invalid":     frame("{"),
		"error":       frame(`{"error":{"message":"bad"}}`),
		"null result": frame(`{"result":null}`),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := bicepFileReferencesRPC(io.Discard, strings.NewReader(response), "main.bicep")
			require.Error(t, err)
		})
	}
	paths, err := bicepFileReferencesRPC(io.Discard, strings.NewReader("X-Other: 1\r\n"+frame(`{"result":{"filePaths":["a.bicep"]}}`)), "main.bicep")
	require.NoError(t, err)
	require.Equal(t, []string{"a.bicep"}, paths)
}

func TestBicepLocalPaths(t *testing.T) {
	for source, expected := range map[string][]string{
		"module m 'mods/a.json' = {}\nimport {v} from '../x.json'\nimport * as y from 'lib.bicep'\nextension './e.tgz'\nusing 'main.bicep'": {
			"mods/a.json", "../x.json", "lib.bicep", "./e.tgz", "main.bicep",
		},
		`// module m '../a.json'` + "\n" + `/* import {v} from '../b.json' */ var s = 'module m \'../c.json\''`: nil,
		`module m '../outs\u{69}de.json' = {}` + "\nimport {v} from 'a${b}.json'":                               {"", ""},
		"module m 'br/public:avm/x:1.0' = {}\nextension radius\nusing none\nvar from = '../x'\nmodule":          nil,
		"var x = '${{a: '}'}}.json'\nmodule m '''../ml.json''' = {}\nmodule n":                                  {"../ml.json"},
		"module m '''../a":   nil,
		`module m '../a\`:    nil,
		"/* module m '../a'": nil,
		"// module m '../a'": nil,
	} {
		require.Equal(t, expected, bicepLocalPaths(source), source)
	}
}
