package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sirupsen/logrus"
)

//go:embed migrations/*.sql
var embeddedMigrations embed.FS

// migrationTimeout bounds a whole migration run, including waiting for
// another node that holds the migration lock.
const migrationTimeout = 5 * time.Minute

// migrationCleanupTimeout bounds each cleanup statement after a migration
// run. Those run with statement_timeout disabled and outside the migration
// context, so a server that stopped replying would otherwise hang startup.
const migrationCleanupTimeout = 5 * time.Second

type migration struct {
	version int
	name    string
	sql     string
}

var migrationFilePattern = regexp.MustCompile(`^(\d{4})_([a-z0-9_]+)\.sql$`)

// loadMigrations reads NNNN_name.sql files, sorted by version. Versions must
// start at 1 and have no gaps.
func loadMigrations(fsys fs.FS, dir string) ([]migration, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, fmt.Errorf("read migrations: %w", err)
	}
	var out []migration
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		m := migrationFilePattern.FindStringSubmatch(e.Name())
		if m == nil {
			return nil, fmt.Errorf("unexpected file %q in migrations (want NNNN_name.sql)", e.Name())
		}
		version, _ := strconv.Atoi(m[1])
		body, err := fs.ReadFile(fsys, path.Join(dir, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("read migration %s: %w", e.Name(), err)
		}
		out = append(out, migration{version: version, name: m[2], sql: string(body)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].version < out[j].version })
	for i, m := range out {
		if m.version != i+1 {
			return nil, fmt.Errorf("migration versions must be contiguous from 1; found %04d at position %d", m.version, i+1)
		}
	}
	return out, nil
}

func builtinMigrations() ([]migration, error) {
	return loadMigrations(embeddedMigrations, "migrations")
}

// LatestSchemaVersion returns the newest migration version built into the binary.
func LatestSchemaVersion() int {
	migs, err := builtinMigrations()
	if err != nil || len(migs) == 0 {
		return 0
	}
	return migs[len(migs)-1].version
}

// Migrate creates siprec's schema if needed and applies pending migrations.
// Each migration runs in its own transaction together with its
// schema_migrations row, so a failed migration leaves no trace. A
// session-level advisory lock serialises concurrent nodes.
func (d *DB) Migrate(ctx context.Context) error {
	migs, err := builtinMigrations()
	if err != nil {
		return err
	}
	return d.migrate(ctx, migs)
}

func (d *DB) migrate(ctx context.Context, migs []migration) (err error) {
	ctx, cancel := context.WithTimeout(ctx, migrationTimeout)
	defer cancel()

	schema := d.config.Schema
	schemaIdent := pgx.Identifier{schema}.Sanitize()
	log := d.logger.WithField("db_schema", schema)

	// The advisory lock is session-scoped, so everything runs on one connection.
	conn, err := d.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("migrate: acquire connection: %w", err)
	}
	defer conn.Close()

	// Waiting for the lock or building an index may exceed the per-query
	// statement_timeout; ctx bounds this session instead. RESET restores the
	// connection's startup value before it goes back to the pool.
	if _, err := conn.ExecContext(ctx, "SET statement_timeout TO 0"); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	cleanup := func(query string, args ...any) error {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), migrationCleanupTimeout)
		defer cancel()
		_, err := conn.ExecContext(cleanupCtx, query, args...)
		return err
	}
	defer func() {
		if resetErr := cleanup("RESET statement_timeout"); resetErr != nil {
			// Don't return a connection with no timeout to the pool.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()

	lockKey := "siprec.schema_migrations." + schema
	if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_lock(hashtext($1))", lockKey); err != nil {
		return fmt.Errorf("migrate: acquire migration lock: %w", err)
	}
	defer func() {
		if unlockErr := cleanup("SELECT pg_advisory_unlock(hashtext($1))", lockKey); unlockErr != nil {
			log.WithError(unlockErr).Warn("Failed to release migration lock; it is released when the connection closes")
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()

	var schemaExists bool
	if err := conn.QueryRowContext(ctx,
		"SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname = $1)", schema).Scan(&schemaExists); err != nil {
		return fmt.Errorf("migrate: check schema: %w", err)
	}
	if !schemaExists {
		// #nosec G202 -- schemaIdent is a validated and sanitized identifier.
		if _, err := conn.ExecContext(ctx, "CREATE SCHEMA "+schemaIdent); err != nil {
			return fmt.Errorf("migrate: create schema %s: %w (if the database user may not create schemas, have a DBA run: CREATE SCHEMA %s AUTHORIZATION %s)",
				schema, err, schemaIdent, pgx.Identifier{d.config.Username}.Sanitize())
		}
		log.Info("Created database schema")
	}

	// #nosec G202 -- schemaIdent is a validated and sanitized identifier.
	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS `+schemaIdent+`.schema_migrations (
		version    INTEGER PRIMARY KEY,
		name       TEXT NOT NULL,
		applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
	)`); err != nil {
		return fmt.Errorf("migrate: create schema_migrations: %w", err)
	}

	applied, err := appliedVersions(ctx, conn, schemaIdent)
	if err != nil {
		return err
	}

	latestKnown := 0
	pending := 0
	for _, m := range migs {
		latestKnown = m.version
		if applied[m.version] {
			continue
		}
		pending++
		start := time.Now()
		if err := applyMigration(ctx, conn, schemaIdent, m); err != nil {
			return fmt.Errorf("migration %04d_%s failed and was rolled back: %w", m.version, m.name, err)
		}
		log.WithFields(logrus.Fields{
			"version":  m.version,
			"name":     m.name,
			"duration": time.Since(start).String(),
		}).Info("Applied database migration")
	}

	for v := range applied {
		if v > latestKnown {
			log.WithFields(logrus.Fields{"db_version": v, "binary_version": latestKnown}).
				Warn("Database schema is newer than this binary; continuing, but this binary may be out of date")
			break
		}
	}

	if pending == 0 {
		log.WithField("version", latestKnown).Info("Database schema is up to date")
	}
	return nil
}

func applyMigration(ctx context.Context, conn *sql.Conn, schemaIdent string, m migration) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// #nosec G202 -- schemaIdent is a validated and sanitized identifier.
	if _, err := tx.ExecContext(ctx, "SET LOCAL search_path TO "+schemaIdent); err != nil {
		return err
	}
	// No arguments: pgx uses the simple protocol, so a file may hold several statements.
	if _, err := tx.ExecContext(ctx, m.sql); err != nil {
		return describePgError(err)
	}
	// #nosec G202 -- schemaIdent is a validated and sanitized identifier.
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO "+schemaIdent+".schema_migrations (version, name) VALUES ($1, $2)", m.version, m.name); err != nil {
		return err
	}
	return tx.Commit()
}

type queryRower interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func appliedVersions(ctx context.Context, q queryRower, schemaIdent string) (map[int]bool, error) {
	// #nosec G202 -- schemaIdent is a validated and sanitized identifier.
	rows, err := q.QueryContext(ctx, "SELECT version FROM "+schemaIdent+".schema_migrations")
	if err != nil {
		return nil, fmt.Errorf("read schema_migrations: %w", err)
	}
	defer rows.Close()
	applied := map[int]bool{}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		applied[v] = true
	}
	return applied, rows.Err()
}

// CheckSchemaVersion verifies, without changing anything, that every
// migration built into the binary has been applied. It is used when
// DB_AUTO_MIGRATE=false, e.g. when siprec runs with a role that may only
// read and write rows while migrations are applied by a schema owner.
func (d *DB) CheckSchemaVersion(ctx context.Context) error {
	migs, err := builtinMigrations()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, d.config.QueryTimeout)
	defer cancel()

	schemaIdent := pgx.Identifier{d.config.Schema}.Sanitize()
	var exists bool
	if err := d.db.QueryRowContext(ctx,
		"SELECT to_regclass($1) IS NOT NULL", d.config.Schema+".schema_migrations").Scan(&exists); err != nil {
		return fmt.Errorf("check schema version: %w", err)
	}
	if !exists {
		return fmt.Errorf("schema %q has no schema_migrations table; run siprec once with DB_AUTO_MIGRATE=true as the schema owner", d.config.Schema)
	}
	applied, err := appliedVersions(ctx, d.db, schemaIdent)
	if err != nil {
		return err
	}
	for _, m := range migs {
		if !applied[m.version] {
			return fmt.Errorf("database schema %q is missing migration %04d_%s; run siprec once with DB_AUTO_MIGRATE=true as the schema owner",
				d.config.Schema, m.version, m.name)
		}
	}
	d.logger.WithField("version", migs[len(migs)-1].version).Info("Database schema version verified")
	return nil
}

// describePgError adds the position and detail PostgreSQL reports, which the
// plain error string omits.
func describePgError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		msg := fmt.Sprintf("%s (SQLSTATE %s)", pgErr.Message, pgErr.Code)
		if pgErr.Detail != "" {
			msg += ": " + pgErr.Detail
		}
		if pgErr.Position > 0 {
			msg += fmt.Sprintf(" at character %d", pgErr.Position)
		}
		return fmt.Errorf("%s: %w", msg, err)
	}
	return err
}
