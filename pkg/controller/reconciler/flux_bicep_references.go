// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package reconciler

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/radius-project/radius/pkg/cli/bicep"
	"github.com/radius-project/radius/pkg/cli/bicep/tools"
)

// bicepProcess serializes the Bicep CLI processes the controller starts. One process peaks at
// about 300Mi, and the chart's controller memory limit leaves room for only one.
var bicepProcess sync.Mutex

// BicepFileReferences asks the Bicep JSON-RPC server which files a compile of file reads: load*
// targets, modules, `using` targets and bicepconfig.json files. Registry modules and local
// extension paths in bicepconfig.json are not listed.
func BicepFileReferences(ctx context.Context, file string) ([]string, error) {
	binPath, err := tools.GetLocalFilepath(bicep.BicepEnvVar, "bicep")
	if err != nil {
		return nil, err
	}
	bicepProcess.Lock()
	defer bicepProcess.Unlock()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, binPath, "jsonrpc", "--stdio")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	// The server answers only while stdin is open, so stop it after reading the response.
	defer func() { _ = stdin.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	return bicepFileReferencesRPC(stdin, stdout, file)
}

// bicepFileReferencesRPC sends one bicep/getFileReferences request in Language Server Protocol
// framing and reads the response.
func bicepFileReferencesRPC(stdin io.Writer, stdout io.Reader, file string) ([]string, error) {
	// Marshaling a map of strings cannot fail.
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "bicep/getFileReferences", "params": map[string]string{"path": file},
	})
	if _, err := fmt.Fprintf(stdin, "Content-Length: %d\r\n\r\n%s", len(body), body); err != nil {
		return nil, err
	}
	reader := bufio.NewReader(stdout)
	length := -1
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return nil, err
		}
		if line = strings.TrimSpace(line); line == "" {
			break
		}
		if value, ok := strings.CutPrefix(line, "Content-Length:"); ok {
			if length, err = strconv.Atoi(strings.TrimSpace(value)); err != nil {
				return nil, err
			}
		}
	}
	if length < 0 || length > 16<<20 {
		return nil, errors.New("invalid bicep jsonrpc response length")
	}
	data := make([]byte, length)
	if _, err := io.ReadFull(reader, data); err != nil {
		return nil, err
	}
	var response struct {
		Result *struct {
			FilePaths []string `json:"filePaths"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return nil, err
	}
	if response.Error != nil || response.Result == nil {
		return nil, errors.New("bicep could not resolve the file references")
	}
	return response.Result.FilePaths, nil
}

// bicepLocalPaths returns the paths named by the module, import-from, using and extension declarations in a
// Bicep source; getFileReferences omits the ARM JSON files they can name. A path with an escape
// sequence or interpolation is returned as "", which the caller never confines. Registry
// references, which contain ":", are skipped. Callers also scan load* targets, where a match can
// only add a denial.
func bicepLocalPaths(source string) []string {
	s := bicepScanner{src: source}
	s.code(0, false)
	var paths []string
	for i, token := range s.tokens {
		var path bicepToken
		switch {
		case token.kind != 'i' || i+1 == len(s.tokens):
		case token.text == "from" || token.text == "using" || token.text == "extension":
			path = s.tokens[i+1]
		case token.text == "module" && i+2 < len(s.tokens) && s.tokens[i+1].kind == 'i':
			path = s.tokens[i+2]
		}
		switch {
		case path.kind == 'x':
			paths = append(paths, "")
		case path.kind == 's' && !strings.Contains(path.text, ":"):
			paths = append(paths, path.text)
		}
	}
	return paths
}

// bicepToken is an identifier ('i'), a string without escapes or interpolation ('s'), any other
// string ('x') or punctuation ('p').
type bicepToken struct {
	kind byte
	text string
}

// bicepScanner splits Bicep source into tokens, skipping comments and whitespace.
type bicepScanner struct {
	src    string
	tokens []bicepToken
}

// code scans code starting at i and returns the index after it. Nested code is a string
// interpolation, which ends at its unmatched closing brace.
func (s *bicepScanner) code(i int, nested bool) int {
	depth := 0
	for i < len(s.src) {
		rest := s.src[i:]
		switch c := rest[0]; {
		case strings.HasPrefix(rest, "//"):
			i += bicepSkip(rest, "\n")
		case strings.HasPrefix(rest, "/*"):
			i += bicepSkip(rest, "*/")
		case strings.HasPrefix(rest, "'''"):
			n := strings.Index(rest[3:], "'''")
			if n < 0 {
				return len(s.src)
			}
			s.tokens = append(s.tokens, bicepToken{'s', rest[3 : 3+n]})
			i += n + 6
		case c == '\'':
			i = s.str(i + 1)
		case c == '_' || 'a' <= c|0x20 && c|0x20 <= 'z':
			n := 1
			for n < len(rest) && (rest[n] == '_' || 'a' <= rest[n]|0x20 && rest[n]|0x20 <= 'z' || '0' <= rest[n] && rest[n] <= '9') {
				n++
			}
			s.tokens = append(s.tokens, bicepToken{'i', rest[:n]})
			i += n
		case nested && c == '}' && depth == 0:
			return i + 1
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
			i++
		default:
			if c == '{' {
				depth++
			} else if c == '}' {
				depth--
			}
			s.tokens = append(s.tokens, bicepToken{'p', rest[:1]})
			i++
		}
	}
	return i
}

// bicepSkip returns the length of a comment that starts rest and ends with end or the source.
func bicepSkip(rest, end string) int {
	if n := strings.Index(rest[2:], end); n >= 0 {
		return n + 2 + len(end)
	}
	return len(rest)
}

// str scans a single-quoted string whose content starts at i and returns the index after it.
func (s *bicepScanner) str(i int) int {
	start, index, kind := i, len(s.tokens), byte('s')
	s.tokens = append(s.tokens, bicepToken{})
	for i < len(s.src) {
		switch {
		case s.src[i] == '\\':
			kind, i = 'x', i+2
		case strings.HasPrefix(s.src[i:], "${"):
			kind, i = 'x', s.code(i+2, true)
		case s.src[i] == '\'':
			s.tokens[index] = bicepToken{kind, s.src[start:i]}
			return i + 1
		default:
			i++
		}
	}
	return len(s.src)
}
