package database

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var dbEnvVars = []string{
	"DB_HOST", "DB_PORT", "DB_NAME", "DB_USERNAME", "DB_PASSWORD", "DB_PASSWORD_FILE",
	"DB_SCHEMA", "DB_SSL_MODE", "DB_SSL_ROOT_CERT", "DB_SSL_CERT", "DB_SSL_KEY",
	"DB_TARGET_SESSION_ATTRS", "DB_APPLICATION_NAME", "DB_CONNECT_TIMEOUT", "DB_QUERY_TIMEOUT",
	"DB_MAX_OPEN_CONNS", "DB_MAX_IDLE_CONNS", "DB_CONN_MAX_LIFETIME", "DB_CONN_MAX_IDLE_TIME",
	"DB_AUTO_MIGRATE", "DB_NODE_ID", "NODE_ID", "DB_WRITE_QUEUE_SIZE", "DB_WRITE_WORKERS",
	"DB_STORE_RAW_METADATA",
}

func clearDBEnv(t *testing.T) {
	t.Helper()
	for _, k := range dbEnvVars {
		t.Setenv(k, "")
	}
}

func TestLoadConfigDefaults(t *testing.T) {
	clearDBEnv(t)

	cfg, err := LoadConfig()
	require.NoError(t, err)

	assert.Equal(t, "localhost", cfg.Host)
	assert.Equal(t, "5432", cfg.Port)
	assert.Equal(t, "siprec", cfg.Database)
	assert.Equal(t, "siprec", cfg.Username)
	assert.Equal(t, "siprec", cfg.Schema)
	assert.Equal(t, "prefer", cfg.SSLMode)
	assert.Equal(t, "read-write", cfg.TargetSessionAttrs)
	assert.Equal(t, 10*time.Second, cfg.QueryTimeout)
	assert.True(t, cfg.AutoMigrate)
	assert.True(t, cfg.StoreRawMetadata)
	assert.Equal(t, 1000, cfg.WriteQueueSize)
	assert.Equal(t, 4, cfg.WriteWorkers)
	assert.NotEmpty(t, cfg.NodeID)
	assert.Equal(t, "siprec@"+cfg.NodeID, cfg.ApplicationName)
}

func TestLoadConfigFromEnv(t *testing.T) {
	clearDBEnv(t)
	t.Setenv("DB_HOST", "db1.example.com, db2.example.com")
	t.Setenv("DB_PORT", "6432")
	t.Setenv("DB_SCHEMA", "recorder_a")
	t.Setenv("DB_SSL_MODE", "verify-full")
	t.Setenv("DB_NODE_ID", "rec-01")
	t.Setenv("DB_AUTO_MIGRATE", "false")
	t.Setenv("DB_QUERY_TIMEOUT", "3s")

	cfg, err := LoadConfig()
	require.NoError(t, err)
	assert.Equal(t, "recorder_a", cfg.Schema)
	assert.Equal(t, "rec-01", cfg.NodeID)
	assert.Equal(t, "siprec@rec-01", cfg.ApplicationName)
	assert.False(t, cfg.AutoMigrate)
	assert.Equal(t, 3*time.Second, cfg.QueryTimeout)

	pc, err := pgx.ParseConfig(cfg.connString())
	require.NoError(t, err)
	assert.Equal(t, "db1.example.com", pc.Host)
	assert.EqualValues(t, 6432, pc.Port)
	require.Len(t, pc.Fallbacks, 1)
	assert.Equal(t, "db2.example.com", pc.Fallbacks[0].Host)
	assert.EqualValues(t, 6432, pc.Fallbacks[0].Port)
}

func TestLoadConfigRejectsInvalidValues(t *testing.T) {
	clearDBEnv(t)
	t.Setenv("DB_WRITE_QUEUE_SIZE", "lots")
	t.Setenv("DB_QUERY_TIMEOUT", "10")
	t.Setenv("DB_AUTO_MIGRATE", "maybe")

	_, err := LoadConfig()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "DB_WRITE_QUEUE_SIZE")
	assert.Contains(t, err.Error(), "DB_QUERY_TIMEOUT")
	assert.Contains(t, err.Error(), "DB_AUTO_MIGRATE")
}

func TestLoadConfigPasswordFile(t *testing.T) {
	clearDBEnv(t)
	path := filepath.Join(t.TempDir(), "pw")
	require.NoError(t, os.WriteFile(path, []byte("s3cr:et@/x\n"), 0o600))
	t.Setenv("DB_PASSWORD_FILE", path)

	cfg, err := LoadConfig()
	require.NoError(t, err)
	assert.Equal(t, "s3cr:et@/x", cfg.Password)

	t.Setenv("DB_PASSWORD", "also-set")
	_, err = LoadConfig()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "only one of DB_PASSWORD and DB_PASSWORD_FILE")
}

func validConfig() Config {
	return Config{
		Host: "localhost", Port: "5432", Database: "siprec", Username: "siprec",
		Schema: "siprec", SSLMode: "disable", TargetSessionAttrs: "any",
		ConnectTimeout: 5 * time.Second, QueryTimeout: 5 * time.Second,
		MaxOpenConns: 10, MaxIdleConns: 2, ConnMaxLifetime: time.Minute, ConnMaxIdleTime: time.Minute,
		WriteQueueSize: 10, WriteWorkers: 2,
	}
}

func TestValidate(t *testing.T) {
	require.NoError(t, validConfig().Validate())

	cases := map[string]func(*Config){
		"public schema":          func(c *Config) { c.Schema = "public" },
		"pg_ schema":             func(c *Config) { c.Schema = "pg_siprec" },
		"uppercase schema":       func(c *Config) { c.Schema = "Siprec" },
		"injection in schema":    func(c *Config) { c.Schema = "siprec; DROP TABLE x" },
		"bad ssl mode":           func(c *Config) { c.SSLMode = "true" },
		"cert without key":       func(c *Config) { c.SSLCert = "/c.pem" },
		"port count mismatch":    func(c *Config) { c.Host = "a,b,c"; c.Port = "1,2" },
		"bad port":               func(c *Config) { c.Port = "70000" },
		"idle above open":        func(c *Config) { c.MaxIdleConns = 20 },
		"workers above pool":     func(c *Config) { c.WriteWorkers = 11 },
		"zero queue":             func(c *Config) { c.WriteQueueSize = 0 },
		"sub-second connect":     func(c *Config) { c.ConnectTimeout = 100 * time.Millisecond },
		"bad target_session_att": func(c *Config) { c.TargetSessionAttrs = "writable" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			c := validConfig()
			mutate(&c)
			assert.Error(t, c.Validate())
		})
	}
}

func TestConnStringEscapesSecrets(t *testing.T) {
	for _, pw := range []string{`p@ss/w:rd`, `it's`, `back\slash`, `sp ace=x`, `'`, `\'`} {
		t.Run(pw, func(t *testing.T) {
			c := validConfig()
			c.Password = pw
			c.Username = "user name"
			c.ApplicationName = "siprec@node 1"
			pc, err := pgx.ParseConfig(c.connString())
			require.NoError(t, err)
			assert.Equal(t, pw, pc.Password)
			assert.Equal(t, "user name", pc.User)
			assert.Equal(t, "siprec@node 1", pc.RuntimeParams["application_name"])
		})
	}
}

func TestParseKeepsPasswordVerbatim(t *testing.T) {
	for _, pw := range []string{`p@ss/w:rd`, `it's`, `back\slash`, `sp ace=x`, `probe-prefix' probe-suffix`} {
		c := validConfig()
		c.Password = pw
		pc, err := c.parse()
		require.NoError(t, err)
		assert.Equal(t, pw, pc.Password)
	}
}

func TestOpenErrorsDoNotLeakThePassword(t *testing.T) {
	c := validConfig()
	c.Password = `probe-prefix' probe-suffix`
	c.SSLMode = "verify-full"
	c.SSLRootCert = filepath.Join(t.TempDir(), "missing-ca.pem")

	_, err := Open(context.Background(), c, logrus.New())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing-ca.pem", "the error still explains the problem")
	assert.NotContains(t, err.Error(), "probe-prefix")
	assert.NotContains(t, err.Error(), "probe-suffix")
	assert.NotContains(t, err.Error(), "password")
}

func TestLogFieldsOmitSecrets(t *testing.T) {
	c := validConfig()
	c.Password = "hunter2"
	for _, v := range c.LogFields() {
		assert.NotContains(t, fmt.Sprint(v), "hunter2")
	}
}

func TestLoadMigrations(t *testing.T) {
	fsys := fstest.MapFS{
		"m/0002_second.sql": {Data: []byte("SELECT 2")},
		"m/0001_first.sql":  {Data: []byte("SELECT 1")},
	}
	migs, err := loadMigrations(fsys, "m")
	require.NoError(t, err)
	require.Len(t, migs, 2)
	assert.Equal(t, 1, migs[0].version)
	assert.Equal(t, "first", migs[0].name)
	assert.Equal(t, 2, migs[1].version)

	_, err = loadMigrations(fstest.MapFS{"m/0001_a.sql": {}, "m/0003_c.sql": {}}, "m")
	assert.ErrorContains(t, err, "contiguous")

	_, err = loadMigrations(fstest.MapFS{"m/1_a.sql": {}}, "m")
	assert.ErrorContains(t, err, "unexpected file")
}

func TestBuiltinMigrations(t *testing.T) {
	migs, err := builtinMigrations()
	require.NoError(t, err)
	require.NotEmpty(t, migs)
	assert.Equal(t, len(migs), LatestSchemaVersion())

	// Check statements only, not comments.
	var stmts []string
	for _, m := range migs {
		for _, line := range strings.Split(m.sql, "\n") {
			if !strings.HasPrefix(strings.TrimSpace(line), "--") {
				stmts = append(stmts, line)
			}
		}
	}
	init := strings.Join(stmts, "\n")
	// Objects must be unqualified so they land in DB_SCHEMA, and the
	// migration must not touch shared objects of the database.
	for _, forbidden := range []string{"public.", "CREATE EXTENSION", "CREATE SCHEMA", "search_path", "users", "api_keys"} {
		assert.NotContains(t, init, forbidden)
	}
}

func TestVendorMetadataRoundTrip(t *testing.T) {
	s := func(v string) *string { return &v }
	c := &CDR{
		CallerID:             s("sip:alice@example.com"),
		UCID:                 s("ucid-1"),
		GenesysInteractionID: s("gen-1"),
		AvayaVDN:             s("4000"),
		MSCorrelationID:      s(""),
	}
	vm := c.vendorMetadata()
	assert.Equal(t, map[string]string{"genesys_interaction_id": "gen-1", "avaya_vdn": "4000"}, vm,
		"column-backed fields and empty values stay out of vendor_metadata")

	var back CDR
	back.setVendorMetadata(map[string]string{"genesys_interaction_id": "gen-1", "avaya_vdn": "4000", "unknown_key": "x"})
	require.NotNil(t, back.GenesysInteractionID)
	assert.Equal(t, "gen-1", *back.GenesysInteractionID)
	require.NotNil(t, back.AvayaVDN)
	assert.Equal(t, "4000", *back.AvayaVDN)
	assert.Nil(t, back.UCID)
}

func TestVendorFieldsExcludeColumns(t *testing.T) {
	fields := cdrVendorFields()
	for col := range cdrColumnFields {
		assert.NotContains(t, fields, col)
	}
	assert.Contains(t, fields, "nice_interaction_id")
	assert.Contains(t, fields, "freeswitch_uuid")
}

func TestIsTransient(t *testing.T) {
	assert.False(t, IsTransient(nil))
	assert.True(t, IsTransient(io.ErrUnexpectedEOF), "network errors are transient")
	assert.True(t, IsTransient(fmt.Errorf("dial: %w", errors.New("connection refused"))))
	assert.True(t, IsTransient(&pgconn.PgError{Code: "57P01"}), "admin shutdown")
	assert.True(t, IsTransient(&pgconn.PgError{Code: "57014"}), "statement timeout")
	assert.True(t, IsTransient(&pgconn.PgError{Code: "40001"}), "serialization failure")
	assert.True(t, IsTransient(&pgconn.PgError{Code: "08006"}), "connection failure")
	assert.True(t, IsTransient(&pgconn.PgError{Code: "53300"}), "too many connections")
	assert.False(t, IsTransient(&pgconn.PgError{Code: "23503"}), "foreign key violation")
	assert.False(t, IsTransient(&pgconn.PgError{Code: "23514"}), "check violation")
	assert.False(t, IsTransient(&pgconn.PgError{Code: "42P01"}), "undefined table")
	assert.False(t, IsTransient(fmt.Errorf("wrapped: %w", &pgconn.PgError{Code: "22001"})))
}

func TestBuildSessionWhere(t *testing.T) {
	where, args := buildSessionWhere(SessionFilters{})
	assert.Empty(t, where)
	assert.Empty(t, args)

	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	where, args = buildSessionWhere(SessionFilters{NodeID: "n1", Status: "completed", StartTime: start, MinDuration: 5})
	assert.Equal(t, " WHERE node_id = $1 AND status = $2 AND start_time >= $3 AND duration >= $4", where)
	assert.Equal(t, []any{"n1", "completed", start, int64(5)}, args)
	assert.False(t, strings.Contains(where, "?"))
}
