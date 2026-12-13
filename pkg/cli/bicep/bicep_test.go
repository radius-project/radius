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

package bicep

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/radius-project/radius/pkg/cli/bicep/tools"
	"github.com/stretchr/testify/require"
)

type countingTransport struct {
	calls             int
	failFirstTransfer bool
}

func (transport *countingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	transport.calls++
	if transport.failFirstTransfer && transport.calls == 1 {
		return nil, errors.New("connection reset")
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader("incorrect release asset")),
		Header:     make(http.Header),
	}, nil
}

func TestDownloadBicepDoesNotRetryChecksumFailure(t *testing.T) {
	for _, failFirstTransfer := range []bool{false, true} {
		name := "checksum mismatch"
		if failFirstTransfer {
			name = "retry transfer failure then stop on checksum mismatch"
		}
		t.Run(name, func(t *testing.T) {
			filename := filepath.Join(t.TempDir(), "bicep")
			require.NoError(t, os.WriteFile(filename, []byte("previous binary"), 0o755))
			t.Setenv(BicepEnvVar, filename)
			transport := &countingTransport{failFirstTransfer: failFirstTransfer}
			previousClient := http.DefaultClient
			http.DefaultClient = &http.Client{Transport: transport}
			t.Cleanup(func() { http.DefaultClient = previousClient })

			err := DownloadBicep()
			require.ErrorIs(t, err, tools.ErrChecksum)
			wantCalls := 1
			if failFirstTransfer {
				wantCalls++
			}
			require.Equal(t, wantCalls, transport.calls)
			contents, err := os.ReadFile(filename)
			require.NoError(t, err)
			require.Equal(t, "previous binary", string(contents))
		})
	}
}
