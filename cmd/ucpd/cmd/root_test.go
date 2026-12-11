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

package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/components/queue/queueprovider"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

const (
	publishedMessage = "Published the non-enforce execution mode latch"
	closedMessage    = "Execution APIs stay closed"
)

// startupConfig stops ucpd at its queue check, which runs after the mode
// fence publication and before UCP serves.
func startupConfig(mode, database string) string {
	return fmt.Sprintf(`environment:
  name: test
  roleLocation: global
server:
  port: 0
  pathBase: /apis/api.ucp.dev/v1alpha3
databaseProvider:
%s
queueProvider:
  provider: unsupported
logging:
  level: info
  json: true
authorization:
  mode: %s
%s`, database, mode, providerRevocation(mode, database))
}

// providerRevocation returns the revocation checks enforce mode requires.
func providerRevocation(mode, database string) string {
	if mode != "enforce" {
		return ""
	}
	revocation := `providerRevocation:
  kubernetes:
    storeNamespace: radius-system
    serviceAccounts:
      - namespace: radius-system
        name: applications-rp
`
	if strings.Contains(database, "provider: postgresql") {
		revocation += `  postgresql:
    roles:
      - applications_rp
`
	}
	return revocation
}

// runUCPD runs the real ucpd command with configYAML and returns everything it
// wrote to stderr, where its configured logger writes. It clears the logger
// environment overrides so the JSON Info settings in configYAML apply.
func runUCPD(t *testing.T, configYAML string) (string, error) {
	t.Helper()
	t.Setenv(ucplog.LogLevel, "")
	t.Setenv(ucplog.LogProfile, "")
	path := filepath.Join(t.TempDir(), "ucp.yaml")
	require.NoError(t, os.WriteFile(path, []byte(configYAML), 0600))

	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	output := make(chan string)
	go func() {
		data, _ := io.ReadAll(reader)
		output <- string(data)
	}()
	stderr := os.Stderr
	os.Stderr = writer
	rootCmd.SetArgs([]string{"--config-file", path})
	runErr := rootCmd.ExecuteContext(t.Context())
	os.Stderr = stderr
	require.NoError(t, writer.Close())
	return <-output, runErr
}

// latchToken returns the token of the single log entry with message.
func latchToken(t *testing.T, output, message string) string {
	t.Helper()
	var tokens []string
	scanner := bufio.NewScanner(strings.NewReader(output))
	for scanner.Scan() {
		var entry struct {
			Message string `json:"message"`
			Token   string `json:"token"`
		}
		if json.Unmarshal(scanner.Bytes(), &entry) == nil && strings.HasPrefix(entry.Message, message) {
			tokens = append(tokens, entry.Token)
		}
	}
	require.Len(t, tokens, 1, "exactly one %q entry in:\n%s", message, output)
	_, err := uuid.Parse(tokens[0])
	require.NoError(t, err, "the entry carries the latch token")
	return tokens[0]
}

// TestRootLogsPublishedLatch runs the real command: its startup log must carry
// the latch token, which the operator needs to resume enforce mode.
func TestRootLogsPublishedLatch(t *testing.T) {
	for _, mode := range []string{"off", "dryRun"} {
		t.Run(mode, func(t *testing.T) {
			output, err := runUCPD(t, startupConfig(mode, "  provider: inmemory"))
			require.ErrorIs(t, err, queueprovider.ErrUnsupportedQueueProvider, "startup stops after the publication")
			latchToken(t, output, publishedMessage)
		})
	}
}

// isolatedSchemaURL creates a schema that only this test uses, with the UCP
// resources table, and returns rawURL with its search_path. The PostgreSQL
// store tests share TEST_POSTGRES_URL and delete every row of the default
// resources table between cases, which would remove the latch between the two
// commands. Cleanup drops only this schema.
func isolatedSchemaURL(t *testing.T, rawURL string) string {
	t.Helper()
	ddl, err := os.ReadFile(filepath.Join("..", "..", "..", "deploy", "init-db", "db.sql.txt"))
	require.NoError(t, err)

	schema := "ucpd_latch_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	quoted := `"` + schema + `"`
	admin, err := pgxpool.New(t.Context(), rawURL)
	require.NoError(t, err)
	t.Cleanup(admin.Close)
	_, err = admin.Exec(t.Context(), "CREATE SCHEMA "+quoted)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
		defer cancel()
		_, err := admin.Exec(ctx, "DROP SCHEMA "+quoted+" CASCADE")
		require.NoError(t, err)
	})

	parsed, err := url.Parse(rawURL)
	require.NoError(t, err)
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()

	pool, err := pgxpool.New(t.Context(), parsed.String())
	require.NoError(t, err)
	defer pool.Close()
	_, err = pool.Exec(t.Context(), string(ddl))
	require.NoError(t, err)
	return parsed.String()
}

// TestRootLogsPersistedLatchOnEnforceStartup publishes a latch from an Off
// ucpd into a PostgreSQL schema of its own, then starts an Enforce ucpd that
// must report the same unconfirmed token.
func TestRootLogsPersistedLatchOnEnforceStartup(t *testing.T) {
	// You can get the right value for this by running the command: make db-init
	url := os.Getenv("TEST_POSTGRES_URL")
	if url == "" {
		t.Skip("TEST_POSTGRES_URL is not set.")
	}
	t.Setenv("UCP_TEST_POSTGRES_URL", isolatedSchemaURL(t, url))
	database := "  provider: postgresql\n  postgresql:\n    url: ${UCP_TEST_POSTGRES_URL}"

	output, err := runUCPD(t, startupConfig("off", database))
	require.ErrorIs(t, err, queueprovider.ErrUnsupportedQueueProvider, "startup stops after the publication")
	token := latchToken(t, output, publishedMessage)

	output, err = runUCPD(t, startupConfig("enforce", database))
	require.ErrorIs(t, err, queueprovider.ErrUnsupportedQueueProvider)
	require.Equal(t, token, latchToken(t, output, closedMessage), "the enforce startup reports the persisted latch")
}
