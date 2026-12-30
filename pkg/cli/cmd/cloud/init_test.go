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


package cloud

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func Test_BrowserCheck(t *testing.T) {
	tests := []struct {
		name   string
		header http.Header
		body   string
		want   bool
	}{
		{"challenge header", http.Header{"Cdn-Challenge": {"true"}}, "", true},
		{"html with a script", http.Header{"Content-Type": {"text/html"}}, "<html><SCRIPT src=x></script>", true},
		{"plain refusal", http.Header{"Content-Type": {"text/plain"}}, "forbidden", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, browserCheck(&http.Response{Header: tt.header}, []byte(tt.body)))
		})
	}
}
