//go:build !windows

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

package helm

import (
	"context"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/radius-project/radius/pkg/ucp/providerrevocation"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v4/pkg/chart/common"
	valuesutil "helm.sh/helm/v4/pkg/chart/common/util"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	"helm.sh/helm/v4/pkg/engine"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

// These tests run the chart's rendered init-db.sh against a real PostgreSQL server; the rendered
// chart itself is covered by the helm unittest suites in deploy/Chart/tests.

const insertResource = `INSERT INTO resources (id, original_id, resource_type, root_scope, routing_scope, etag, resource_data)
	VALUES ($1, $1, 't', 'r', 's', 'e', '{}') ON CONFLICT (id) DO NOTHING`

// TestChartPostgresRoleIsolation proves each component role reaches only its own database.
func TestChartPostgresRoleIsolation(t *testing.T) {
	db := newInitDB(t)
	// Earlier charts made each role own its database with ALL privileges; reconciliation must revoke them.
	for role := range db.passwords {
		db.adminExec(t, db.maindb(), "ALTER DATABASE "+role+" OWNER TO "+role+"; GRANT ALL PRIVILEGES ON DATABASE "+role+" TO "+role)
		db.adminExec(t, role, "GRANT ALL PRIVILEGES ON TABLE resources TO "+role)
	}
	// The postStart hook reruns the script on every start, so it must be idempotent.
	db.run(t, "allowed", "--reconcile")
	for role := range db.passwords {
		own := db.mustConnect(t, role, role)
		mustWriteResource(t, own, role)
		for _, statement := range []string{"CREATE DATABASE escalation", "CREATE ROLE escalation", "TRUNCATE resources", "DROP TABLE resources",
			"CREATE TABLE escalation (id int)", "CREATE SCHEMA escalation", "ALTER SCHEMA public RENAME TO escalation"} {
			_, err := own.Exec(t.Context(), statement)
			requirePostgresDenied(t, err, role+": "+statement)
		}
		var superuser bool
		require.NoError(t, own.QueryRow(t.Context(), "SELECT rolsuper FROM pg_roles WHERE rolname = current_user").Scan(&superuser))
		require.False(t, superuser, role)

		// template1 admits every role, so the role must not own the database it could drop from there.
		_, err := db.mustConnect(t, role, "template1").Exec(t.Context(), "DROP DATABASE "+role)
		requirePostgresDenied(t, err, role+": DROP DATABASE")
		for other := range db.passwords {
			if other != role {
				db.requireConnectDenied(t, role, other)
			}
		}
		_, err = pgx.Connect(t.Context(), db.url(url.UserPassword(role, "wrong-"+db.password(role)), role))
		require.Error(t, err, "%s: another password must not sign in", role)
	}
}

// TestChartPostgresProviderLoginRevocation proves enforce mode leaves no provider write path in
// PostgreSQL, that UCP's own role can observe the revocation, and that leaving enforce restores it.
func TestChartPostgresProviderLoginRevocation(t *testing.T) {
	db := newInitDB(t)
	providers := []string{"applications_rp", "dynamic_rp"}
	check := &providerrevocation.PostgreSQLCheck{DB: db.mustConnect(t, "ucp", "ucp"), Roles: providers}
	// Sessions opened while off or dryRun allowed provider logins, as an old pod would hold.
	held := map[string]*pgx.Conn{}
	for _, role := range providers {
		held[role] = db.mustConnect(t, role, role)
	}
	require.ErrorIs(t, check.Verify(t.Context()), providerrevocation.ErrNotRevoked)

	db.run(t, "revoked", "--reconcile")
	require.NoError(t, check.Verify(t.Context()), "UCP sees the revocation once init-db.sh returns")
	db.mustConnect(t, "ucp", "ucp")
	for _, role := range providers {
		_, err := held[role].Exec(t.Context(), insertResource, "revoked")
		require.Error(t, err, "%s: a session opened before revocation must be ended", role)
		_, err = db.connect(role, role)
		var pgErr *pgconn.PgError
		require.True(t, errors.As(err, &pgErr), "%s: %v", role, err)
		require.Equal(t, "28000", pgErr.Code, "%s: login must be refused: %s", role, pgErr.Message)

		// UCP's data-access backends sign in as ucp, so the ucp role serves the provider stores.
		mediated := db.mustConnect(t, "ucp", role)
		mustWriteResource(t, mediated, "ucp in "+role)
		_, err = mediated.Exec(t.Context(), "TRUNCATE resources")
		requirePostgresDenied(t, err, "ucp in "+role+": TRUNCATE")
	}

	db.run(t, "allowed", "--reconcile")
	for _, role := range providers {
		db.mustConnect(t, role, role)
		db.requireConnectDenied(t, "ucp", role)
	}
	require.ErrorIs(t, check.Verify(t.Context()), providerrevocation.ErrNotRevoked)
}

// TestChartPostgresRollbackToLegacyChart upgrades from the chart before per-component credentials
// and rolls back. The old chart never reruns its script on an existing volume, and its clients sign
// in with the shared POSTGRES_PASSWORD, so off and dryRun must leave that password in place. Enforce
// replaces it, and switching back to off restores it.
func TestChartPostgresRollbackToLegacyChart(t *testing.T) {
	db := newInitDB(t)
	roles := []string{"ucp", "applications_rp", "dynamic_rp"}
	for _, role := range roles {
		db.adminExec(t, db.maindb(), "DROP DATABASE "+role+" WITH (FORCE)")
	}
	db.adminExec(t, db.maindb(), "DROP OWNED BY "+strings.Join(roles, ", ")+"; DROP ROLE "+strings.Join(roles, ", "))
	legacy, err := filepath.Abs("testdata/init-db-legacy.sh")
	require.NoError(t, err)
	db.runScript(t, legacy, "allowed")

	shared, _ := db.admin.User.Password()
	legacyClients := func(stage string, written ...string) {
		t.Helper()
		for _, role := range roles {
			conn, err := pgx.Connect(t.Context(), db.url(url.UserPassword(role, shared), role))
			require.NoError(t, err, "%s: the old chart's client must sign in %s", role, stage)
			mustWriteResource(t, conn, role+" "+stage)
			_, err = conn.Exec(t.Context(), insertResource, stage)
			require.NoError(t, err, "%s %s", role, stage)
			for _, id := range written {
				var found bool
				require.NoError(t, conn.QueryRow(t.Context(), "SELECT EXISTS (SELECT FROM resources WHERE id = $1)", id).Scan(&found))
				require.True(t, found, "%s: row %s written earlier must survive %s", role, id, stage)
			}
			_ = conn.Close(t.Context())
		}
	}
	legacyClients("before the upgrade")

	db.run(t, "allowed", "--reconcile")
	legacyClients("after an upgrade in off mode", "before the upgrade")
	// helm rollback restores the old StatefulSet, which has no postStart hook, so nothing reruns.
	legacyClients("after the rollback", "before the upgrade", "after an upgrade in off mode")

	db.run(t, "revoked", "--reconcile")
	for _, role := range roles {
		conn, err := pgx.Connect(t.Context(), db.url(url.UserPassword(role, shared), role))
		if err == nil {
			_ = conn.Close(t.Context())
		}
		require.Error(t, err, "%s: enforce must not accept the shared superuser password", role)
	}
	db.run(t, "allowed", "--reconcile")
	legacyClients("after switching from enforce to off", "after the rollback")
}

// initDB runs the chart's rendered init-db.sh against a real PostgreSQL server.
type initDB struct {
	admin     *url.URL
	bash      string
	psql      string
	script    string
	passwords map[string]string
	// login is the provider login setting of the last run; off and dryRun use the shared password.
	login string
}

// newInitDB renders init-db.sh and runs it with provider logins allowed, or skips the test when
// TEST_POSTGRES_ADMIN_URL, psql or bash 4 is missing.
func newInitDB(t *testing.T) *initDB {
	t.Helper()
	adminURL := os.Getenv("TEST_POSTGRES_ADMIN_URL")
	if adminURL == "" {
		t.Skip("TEST_POSTGRES_ADMIN_URL is not set.")
	}
	psql, err := exec.LookPath("psql")
	if err != nil {
		t.Skip("psql is not on PATH.")
	}
	// The script runs in the PostgreSQL image, whose bash supports associative arrays.
	bash, err := exec.LookPath("bash")
	require.NoError(t, err)
	version, err := exec.CommandContext(t.Context(), bash, "-c", "echo ${BASH_VERSINFO[0]}").Output()
	require.NoError(t, err)
	if major, _ := strconv.Atoi(strings.TrimSpace(string(version))); major < 4 {
		t.Skipf("init-db.sh needs bash 4 or later; %s is version %s.", bash, strings.TrimSpace(string(version)))
	}
	parsed, err := url.Parse(adminURL)
	require.NoError(t, err)

	chart, err := loader.Load("../../../deploy/Chart")
	require.NoError(t, err)
	values := copyValues(chart.Values)
	require.NoError(t, unstructured.SetNestedField(values, true, "database", "enabled"))
	renderValues, err := valuesutil.ToRenderValues(chart, values,
		common.ReleaseOptions{Name: radiusReleaseName, Namespace: "radius-system", IsInstall: true}, common.DefaultCapabilities)
	require.NoError(t, err)
	rendered, err := engine.Render(chart, renderValues)
	require.NoError(t, err)
	var initdb corev1.ConfigMap
	require.NoError(t, yaml.Unmarshal([]byte(rendered["radius/templates/database/configmap-initdb.yaml"]), &initdb))
	script := filepath.Join(t.TempDir(), "init-db.sh")
	require.NoError(t, os.WriteFile(script, []byte(initdb.Data["init-db.sh"]), 0o700))
	db := &initDB{admin: parsed, bash: bash, psql: psql, script: script,
		passwords: map[string]string{"ucp": "ucpSecret1", "applications_rp": "appsSecret2", "dynamic_rp": "dynamicSecret3"}}
	db.run(t, "allowed")
	return db
}

// run executes the script with the provider login setting the statefulset renders for a mode.
func (db *initDB) run(t *testing.T, login string, args ...string) {
	t.Helper()
	db.runScript(t, db.script, login, args...)
	db.login = login
}

// runScript runs script with the environment the database StatefulSet provides.
func (db *initDB) runScript(t *testing.T, script, login string, args ...string) {
	t.Helper()
	password, _ := db.admin.User.Password()
	command := exec.CommandContext(t.Context(), db.bash, append([]string{script}, args...)...)
	command.Env = append(os.Environ(),
		"PATH="+filepath.Dir(db.psql)+":"+os.Getenv("PATH"),
		"PGHOST="+db.admin.Hostname(), "PGPORT="+db.admin.Port(), "PGPASSWORD="+password,
		"POSTGRES_USER="+db.admin.User.Username(), "POSTGRES_DB="+db.maindb(), "POSTGRES_PASSWORD="+password,
		"UCP_DATABASE_PASSWORD="+db.passwords["ucp"],
		"APPLICATIONS_RP_DATABASE_PASSWORD="+db.passwords["applications_rp"],
		"DYNAMIC_RP_DATABASE_PASSWORD="+db.passwords["dynamic_rp"],
		"RADIUS_PROVIDER_DATABASE_LOGIN="+login)
	output, err := command.CombinedOutput()
	require.NoError(t, err, string(output))
}

// adminExec runs sql as the superuser in database.
func (db *initDB) adminExec(t *testing.T, database, sql string) {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), db.url(db.admin.User, database))
	require.NoError(t, err)
	defer func() { _ = conn.Close(context.WithoutCancel(t.Context())) }()
	_, err = conn.Exec(t.Context(), sql)
	require.NoError(t, err, sql)
}

func (db *initDB) maindb() string { return strings.TrimPrefix(db.admin.Path, "/") }

func (db *initDB) url(user *url.Userinfo, database string) string {
	target := *db.admin
	target.User, target.Path = user, "/"+database
	return target.String()
}

// password returns role's password: its own in enforce mode, otherwise the shared superuser password.
func (db *initDB) password(role string) string {
	if db.login == "revoked" {
		return db.passwords[role]
	}
	password, _ := db.admin.User.Password()
	return password
}

func (db *initDB) connect(role, database string) (*pgx.Conn, error) {
	return pgx.Connect(context.Background(), db.url(url.UserPassword(role, db.password(role)), database))
}

// mustConnect connects as role and closes the connection when the test ends.
func (db *initDB) mustConnect(t *testing.T, role, database string) *pgx.Conn {
	t.Helper()
	conn, err := db.connect(role, database)
	require.NoError(t, err, "%s connecting to %s", role, database)
	t.Cleanup(func() { _ = conn.Close(context.WithoutCancel(t.Context())) })
	return conn
}

func (db *initDB) requireConnectDenied(t *testing.T, role, database string) {
	t.Helper()
	conn, err := db.connect(role, database)
	if err == nil {
		_ = conn.Close(t.Context())
	}
	requirePostgresDenied(t, err, role+" connecting to "+database)
}

// mustWriteResource inserts and deletes a row in resources.
func mustWriteResource(t *testing.T, conn *pgx.Conn, message string) {
	t.Helper()
	_, err := conn.Exec(t.Context(), insertResource, "isolation")
	require.NoError(t, err, message)
	_, err = conn.Exec(t.Context(), `DELETE FROM resources WHERE id = 'isolation'`)
	require.NoError(t, err, message)
}

func requirePostgresDenied(t *testing.T, err error, message string) {
	t.Helper()
	var pgErr *pgconn.PgError
	require.True(t, errors.As(err, &pgErr), "%s: expected a PostgreSQL error, got %v", message, err)
	// 42501 insufficient_privilege covers CONNECT, CREATE, TRUNCATE and DROP denial.
	require.Equal(t, "42501", pgErr.Code, "%s: %s", message, pgErr.Message)
}
