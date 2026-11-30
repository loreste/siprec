package database

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/sirupsen/logrus"
)

// minServerVersion is PostgreSQL 13, the first release with a built-in
// gen_random_uuid() (no pgcrypto extension, hence no superuser needed).
const minServerVersion = 130000

// DB is a PostgreSQL connection pool scoped to siprec's schema.
type DB struct {
	db     *sql.DB
	config Config
	logger *logrus.Logger
}

// Open connects to PostgreSQL, checks the server version and returns the pool.
// Every connection uses search_path = <schema>, so queries never resolve to
// tables of other applications sharing the database.
func Open(ctx context.Context, config Config, logger *logrus.Logger) (*DB, error) {
	if err := config.Validate(); err != nil {
		return nil, fmt.Errorf("invalid database configuration: %w", err)
	}

	connConfig, err := pgx.ParseConfig(config.connString())
	if err != nil {
		return nil, fmt.Errorf("invalid database connection settings: %w", err)
	}
	if connConfig.RuntimeParams == nil {
		connConfig.RuntimeParams = map[string]string{}
	}
	// Schema names are validated against [a-z_][a-z0-9_]*, so no quoting is needed.
	connConfig.RuntimeParams["search_path"] = config.Schema
	connConfig.RuntimeParams["statement_timeout"] = strconv.FormatInt(config.QueryTimeout.Milliseconds(), 10)
	connConfig.RuntimeParams["timezone"] = "UTC"

	sqlDB := stdlib.OpenDB(*connConfig)
	sqlDB.SetMaxOpenConns(config.MaxOpenConns)
	sqlDB.SetMaxIdleConns(config.MaxIdleConns)
	sqlDB.SetConnMaxLifetime(config.ConnMaxLifetime)
	sqlDB.SetConnMaxIdleTime(config.ConnMaxIdleTime)

	d := &DB{db: sqlDB, config: config, logger: logger}

	pingCtx, cancel := context.WithTimeout(ctx, config.ConnectTimeout+config.QueryTimeout)
	defer cancel()

	var versionNum string
	if err := sqlDB.QueryRowContext(pingCtx, "SHOW server_version_num").Scan(&versionNum); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("failed to connect to PostgreSQL at %s:%s: %w", config.Host, config.Port, err)
	}
	if v, err := strconv.Atoi(versionNum); err != nil || v < minServerVersion {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("PostgreSQL server_version_num %s is not supported; siprec needs PostgreSQL 13 or later", versionNum)
	}

	logger.WithFields(logrus.Fields(config.LogFields())).WithField("server_version_num", versionNum).
		Info("Connected to PostgreSQL")
	return d, nil
}

// SQL returns the underlying pool.
func (d *DB) SQL() *sql.DB { return d.db }

// Config returns the configuration the pool was opened with.
func (d *DB) Config() Config { return d.config }

// Close closes the pool.
func (d *DB) Close() error {
	if d == nil || d.db == nil {
		return nil
	}
	return d.db.Close()
}

// Health pings the database. It satisfies http.HealthChecker.
func (d *DB) Health() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := d.db.PingContext(ctx); err != nil {
		return fmt.Errorf("database health check failed: %w", err)
	}
	return nil
}

// queryContext returns a context bounded by the configured query timeout.
func (d *DB) queryContext() (context.Context, context.CancelFunc) {
	// #nosec G118 -- repository read methods have no caller context; the timeout bounds them.
	return context.WithTimeout(context.Background(), d.config.QueryTimeout)
}

// InitializeDatabase loads the DB_* configuration, connects, and applies or
// verifies migrations depending on DB_AUTO_MIGRATE. Any failure is returned,
// so the caller can refuse to start (fail fast).
func InitializeDatabase(ctx context.Context, logger *logrus.Logger) (*DB, *Repository, error) {
	config, err := LoadConfig()
	if err != nil {
		return nil, nil, fmt.Errorf("invalid database configuration: %w", err)
	}

	db, err := Open(ctx, config, logger)
	if err != nil {
		return nil, nil, err
	}

	if config.AutoMigrate {
		err = db.Migrate(ctx)
	} else {
		err = db.CheckSchemaVersion(ctx)
	}
	if err != nil {
		_ = db.Close()
		return nil, nil, err
	}

	return db, NewRepository(db, logger), nil
}
