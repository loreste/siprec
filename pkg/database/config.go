package database

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Config holds the PostgreSQL connection and persistence settings.
//
// The database is assumed to be possibly remote and shared with other
// applications: siprec only ever touches its own schema (Schema), identifies
// its connections with ApplicationName, and keeps its connection pool small.
type Config struct {
	// Host is one host name or IP, or a comma-separated list of hosts for
	// multi-host failover (libpq semantics, combined with TargetSessionAttrs).
	Host string
	// Port is a single port, or a comma-separated list matching Host.
	Port     string
	Database string
	Username string
	Password string

	// Schema is the PostgreSQL schema that holds every siprec table,
	// including schema_migrations. siprec never creates objects elsewhere.
	Schema string

	// SSLMode takes libpq values: disable, allow, prefer, require,
	// verify-ca, verify-full. Use verify-full for a remote database.
	SSLMode     string
	SSLRootCert string
	SSLCert     string
	SSLKey      string

	// TargetSessionAttrs takes libpq values (any, read-write, primary, ...).
	// read-write makes multi-host setups pick the writable primary.
	TargetSessionAttrs string
	ApplicationName    string

	ConnectTimeout time.Duration
	// QueryTimeout bounds every query on the client side and is also sent
	// to the server as statement_timeout.
	QueryTimeout time.Duration

	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
	ConnMaxIdleTime time.Duration

	// AutoMigrate applies pending migrations at startup. When false, siprec
	// refuses to start unless the schema is already up to date.
	AutoMigrate bool

	// NodeID identifies this siprec instance in the rows it writes, so that
	// several servers can share one database and recording paths stay
	// attributable to the host that holds the files.
	NodeID string

	// WriteQueueSize is the total capacity of the async write queue.
	WriteQueueSize int
	// WriteWorkers is the number of goroutines draining the queue. Writes
	// for the same call always go to the same worker, preserving order.
	WriteWorkers int
	// StoreRawMetadata stores the rs-metadata XML and the SDP offer on the
	// sessions row.
	StoreRawMetadata bool
}

var schemaNamePattern = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

var validSSLModes = map[string]bool{
	"disable": true, "allow": true, "prefer": true,
	"require": true, "verify-ca": true, "verify-full": true,
}

var validTargetSessionAttrs = map[string]bool{
	"any": true, "read-write": true, "read-only": true,
	"primary": true, "standby": true, "prefer-standby": true,
}

// LoadConfig reads the DB_* environment variables. Invalid values are
// reported as errors instead of silently falling back to defaults.
func LoadConfig() (Config, error) {
	env := envReader{}

	cfg := Config{
		Host:               env.str("DB_HOST", "localhost"),
		Port:               env.str("DB_PORT", "5432"),
		Database:           env.str("DB_NAME", "siprec"),
		Username:           env.str("DB_USERNAME", "siprec"),
		Password:           os.Getenv("DB_PASSWORD"),
		Schema:             env.str("DB_SCHEMA", "siprec"),
		SSLMode:            env.str("DB_SSL_MODE", "prefer"),
		SSLRootCert:        os.Getenv("DB_SSL_ROOT_CERT"),
		SSLCert:            os.Getenv("DB_SSL_CERT"),
		SSLKey:             os.Getenv("DB_SSL_KEY"),
		TargetSessionAttrs: env.str("DB_TARGET_SESSION_ATTRS", "read-write"),
		ConnectTimeout:     env.duration("DB_CONNECT_TIMEOUT", 10*time.Second),
		QueryTimeout:       env.duration("DB_QUERY_TIMEOUT", 10*time.Second),
		MaxOpenConns:       env.integer("DB_MAX_OPEN_CONNS", 10),
		MaxIdleConns:       env.integer("DB_MAX_IDLE_CONNS", 2),
		ConnMaxLifetime:    env.duration("DB_CONN_MAX_LIFETIME", 30*time.Minute),
		ConnMaxIdleTime:    env.duration("DB_CONN_MAX_IDLE_TIME", 5*time.Minute),
		AutoMigrate:        env.boolean("DB_AUTO_MIGRATE", true),
		NodeID:             env.str("DB_NODE_ID", ""),
		WriteQueueSize:     env.integer("DB_WRITE_QUEUE_SIZE", 1000),
		WriteWorkers:       env.integer("DB_WRITE_WORKERS", 4),
		StoreRawMetadata:   env.boolean("DB_STORE_RAW_METADATA", true),
	}

	if path := os.Getenv("DB_PASSWORD_FILE"); path != "" {
		if cfg.Password != "" {
			env.errs = append(env.errs, errors.New("set only one of DB_PASSWORD and DB_PASSWORD_FILE"))
		} else {
			// #nosec G304 G703 -- the path comes from the operator's configuration.
			data, err := os.ReadFile(path)
			if err != nil {
				env.errs = append(env.errs, fmt.Errorf("DB_PASSWORD_FILE: %w", err))
			} else {
				cfg.Password = strings.TrimRight(string(data), "\r\n")
			}
		}
	}

	if cfg.NodeID == "" {
		cfg.NodeID = defaultNodeID()
	}
	cfg.ApplicationName = env.str("DB_APPLICATION_NAME", truncate("siprec@"+cfg.NodeID, 63))

	if err := errors.Join(env.errs...); err != nil {
		return cfg, err
	}
	return cfg, cfg.Validate()
}

// Validate checks the configuration for values PostgreSQL or siprec would reject.
func (c Config) Validate() error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	hosts := splitList(c.Host)
	if len(hosts) == 0 {
		add("DB_HOST is required")
	}
	ports := splitList(c.Port)
	if len(ports) == 0 {
		add("DB_PORT is required")
	}
	if len(ports) > 1 && len(ports) != len(hosts) {
		add("DB_PORT lists %d ports for %d hosts; give one port, or one per host", len(ports), len(hosts))
	}
	for _, p := range ports {
		if n, err := strconv.Atoi(p); err != nil || n <= 0 || n > 65535 {
			add("invalid DB_PORT value %q", p)
		}
	}
	if c.Database == "" {
		add("DB_NAME is required")
	}
	if c.Username == "" {
		add("DB_USERNAME is required")
	}
	if !schemaNamePattern.MatchString(c.Schema) {
		add("invalid DB_SCHEMA %q: use lowercase letters, digits and underscores, starting with a letter or underscore", c.Schema)
	}
	if strings.HasPrefix(c.Schema, "pg_") || c.Schema == "public" || c.Schema == "information_schema" {
		add("DB_SCHEMA %q is reserved or shared; siprec needs a schema of its own", c.Schema)
	}
	if !validSSLModes[c.SSLMode] {
		add("invalid DB_SSL_MODE %q (want disable, allow, prefer, require, verify-ca or verify-full)", c.SSLMode)
	}
	if (c.SSLCert == "") != (c.SSLKey == "") {
		add("DB_SSL_CERT and DB_SSL_KEY must be set together")
	}
	if !validTargetSessionAttrs[c.TargetSessionAttrs] {
		add("invalid DB_TARGET_SESSION_ATTRS %q", c.TargetSessionAttrs)
	}
	if c.ConnectTimeout < time.Second {
		add("DB_CONNECT_TIMEOUT must be at least 1s, got %v", c.ConnectTimeout)
	}
	if c.QueryTimeout <= 0 {
		add("DB_QUERY_TIMEOUT must be positive, got %v", c.QueryTimeout)
	}
	if c.MaxOpenConns <= 0 {
		add("DB_MAX_OPEN_CONNS must be positive, got %d", c.MaxOpenConns)
	}
	if c.MaxIdleConns < 0 || c.MaxIdleConns > c.MaxOpenConns {
		add("DB_MAX_IDLE_CONNS must be between 0 and DB_MAX_OPEN_CONNS (%d), got %d", c.MaxOpenConns, c.MaxIdleConns)
	}
	if c.ConnMaxLifetime <= 0 {
		add("DB_CONN_MAX_LIFETIME must be positive, got %v", c.ConnMaxLifetime)
	}
	if c.ConnMaxIdleTime <= 0 {
		add("DB_CONN_MAX_IDLE_TIME must be positive, got %v", c.ConnMaxIdleTime)
	}
	if c.WriteQueueSize <= 0 {
		add("DB_WRITE_QUEUE_SIZE must be positive, got %d", c.WriteQueueSize)
	}
	if c.WriteWorkers <= 0 || c.WriteWorkers > c.MaxOpenConns {
		add("DB_WRITE_WORKERS must be between 1 and DB_MAX_OPEN_CONNS (%d), got %d", c.MaxOpenConns, c.WriteWorkers)
	}
	return errors.Join(errs...)
}

// connString renders the libpq keyword/value connection string. Every value
// is quoted, so passwords may contain any character.
func (c Config) connString() string {
	pairs := [][2]string{
		{"host", strings.Join(splitList(c.Host), ",")},
		{"port", strings.Join(splitList(c.Port), ",")},
		{"dbname", c.Database},
		{"user", c.Username},
		{"password", c.Password},
		{"sslmode", c.SSLMode},
		{"sslrootcert", c.SSLRootCert},
		{"sslcert", c.SSLCert},
		{"sslkey", c.SSLKey},
		{"target_session_attrs", c.TargetSessionAttrs},
		{"application_name", c.ApplicationName},
		{"connect_timeout", strconv.Itoa(int(c.ConnectTimeout.Round(time.Second) / time.Second))},
	}
	var b strings.Builder
	for _, kv := range pairs {
		if kv[1] == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(kv[0])
		b.WriteByte('=')
		b.WriteString(quoteConnValue(kv[1]))
	}
	return b.String()
}

// parse builds the pgx configuration. pgx quotes the connection string in its
// parse errors and masks passwords only on a best-effort basis, so the
// password is left out of the string and set afterwards. Without DB_PASSWORD,
// pgx's own lookup (PGPASSWORD, passfile) still applies.
func (c Config) parse() (*pgx.ConnConfig, error) {
	password := c.Password
	c.Password = ""
	connConfig, err := pgx.ParseConfig(c.connString())
	if err != nil {
		return nil, err
	}
	if password != "" {
		connConfig.Password = password
	}
	return connConfig, nil
}

// LogFields returns the non-secret settings for structured logging.
func (c Config) LogFields() map[string]any {
	return map[string]any{
		"db_host":              c.Host,
		"db_port":              c.Port,
		"db_name":              c.Database,
		"db_user":              c.Username,
		"db_schema":            c.Schema,
		"db_ssl_mode":          c.SSLMode,
		"db_target_session":    c.TargetSessionAttrs,
		"db_application_name":  c.ApplicationName,
		"db_max_open_conns":    c.MaxOpenConns,
		"db_auto_migrate":      c.AutoMigrate,
		"db_node_id":           c.NodeID,
		"db_write_queue_size":  c.WriteQueueSize,
		"db_write_workers":     c.WriteWorkers,
		"db_store_raw_payload": c.StoreRawMetadata,
	}
}

func quoteConnValue(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, `'`, `\'`)
	return "'" + v + "'"
}

func splitList(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func defaultNodeID() string {
	if id := os.Getenv("NODE_ID"); id != "" {
		return id
	}
	if host, err := os.Hostname(); err == nil && host != "" {
		return host
	}
	return "siprec"
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// envReader reads typed environment variables and collects parse errors.
type envReader struct {
	errs []error
}

func (e *envReader) str(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func (e *envReader) integer(key string, def int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		e.errs = append(e.errs, fmt.Errorf("invalid %s %q: not an integer", key, v))
		return def
	}
	return n
}

func (e *envReader) boolean(key string, def bool) bool {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		e.errs = append(e.errs, fmt.Errorf("invalid %s %q: not a boolean", key, v))
		return def
	}
	return b
}

func (e *envReader) duration(key string, def time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		e.errs = append(e.errs, fmt.Errorf("invalid %s %q: want a Go duration such as 10s or 5m", key, v))
		return def
	}
	return d
}
