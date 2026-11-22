package store

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"strings"
	"time"
)

const schemaTable = "ext_ecs_usage_schema_migrations"

// Engine identifiers for Migrate. The engines need different recovery
// strategies: SQLite can wrap a migration in a transaction, while MariaDB
// auto-commits DDL and must rely on per-statement idempotency guards.
const (
	EngineSQLite  = "sqlite"
	EngineMariaDB = "mariadb"
)

// execQuerier is the subset of *sql.DB and *sql.Tx the migrator needs, so
// the same guarded apply path runs inside or outside a transaction.
type execQuerier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Migrate applies the embedded migrations up to the latest version. The
// plugin owns its schema; Phoenix migrations never grow these tables.
//
// A crash between a migration's DDL and its version row must not brick the
// next startup: each statement is guarded so re-application skips ALTERs
// that already landed, and on SQLite the statements plus the version row
// commit atomically in one transaction.
func Migrate(ctx context.Context, db *sql.DB, migrations fs.FS, engine string) error {
	if engine != EngineSQLite && engine != EngineMariaDB {
		return fmt.Errorf("store: unknown migration engine %q", engine)
	}
	boot := `CREATE TABLE IF NOT EXISTS ` + schemaTable + ` (
	  version INT NOT NULL PRIMARY KEY,
	  applied_at TIMESTAMP NOT NULL
	)`
	if _, err := db.ExecContext(ctx, boot); err != nil {
		return fmt.Errorf("store: create migrations table: %w", err)
	}

	var current int
	row := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM `+schemaTable)
	if err := row.Scan(&current); err != nil {
		return fmt.Errorf("store: read schema version: %w", err)
	}

	// migrations are sequential: 001_init.up.sql, 002_*.up.sql, ...
	type migration struct {
		version int
		file    string
	}
	all := []migration{
		{1, "migrations/001_init.up.sql"},
		{2, "migrations/002_drop_sample_time.up.sql"},
		{3, "migrations/003_namespace_quota.up.sql"},
		{4, "migrations/004_observation_state.up.sql"},
		{5, "migrations/005_activity.up.sql"},
		{6, "migrations/006_baseline_at.up.sql"},
	}
	for _, m := range all {
		if current >= m.version {
			continue
		}
		sqlBytes, err := fs.ReadFile(migrations, m.file)
		if err != nil {
			return fmt.Errorf("store: read %s: %w", m.file, err)
		}
		stmts, err := splitStatements(string(sqlBytes))
		if err != nil {
			return fmt.Errorf("store: parse %s: %w", m.file, err)
		}
		if engine == EngineSQLite {
			// SQLite DDL is transactional: statements + version row commit
			// together, so a crash can never leave half a migration.
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				return fmt.Errorf("store: begin %s: %w", m.file, err)
			}
			if err := applyMigration(ctx, tx, engine, m.version, m.file, stmts); err != nil {
				_ = tx.Rollback()
				return err
			}
			if err := tx.Commit(); err != nil {
				return fmt.Errorf("store: commit %s: %w", m.file, err)
			}
			continue
		}
		// MariaDB auto-commits DDL; the per-statement guards make a retry
		// after partial application skip what already landed and finish.
		if err := applyMigration(ctx, db, engine, m.version, m.file, stmts); err != nil {
			return err
		}
	}
	return nil
}

// applyMigration runs one migration's statements with idempotency guards,
// then records its version. On SQLite ex is a transaction; on MariaDB it is
// the pool (DDL auto-commits, so the version row is written last).
func applyMigration(ctx context.Context, ex execQuerier, engine string, version int, file string, stmts []string) error {
	for _, stmt := range stmts {
		skip, err := skipApplied(ctx, ex, engine, stmt)
		if err != nil {
			return fmt.Errorf("store: guard %s: %w", file, err)
		}
		if skip {
			continue
		}
		if _, err := ex.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("store: apply %s: %w", file, err)
		}
	}
	if _, err := ex.ExecContext(ctx,
		`INSERT INTO `+schemaTable+` (version, applied_at) VALUES (?, ?)`,
		version, time.Now().UTC(),
	); err != nil {
		return fmt.Errorf("store: record schema version %d: %w", version, err)
	}
	return nil
}

// skipApplied reports whether a DDL statement already took effect, so an
// interrupted migration can resume. Only the statement shapes the shared
// migration files use are understood; anything else fails closed rather
// than risk a non-idempotent re-run. The shared files must stay plain SQL
// accepted by both engines (no IF [NOT] EXISTS on ALTER — SQLite rejects it).
func skipApplied(ctx context.Context, q execQuerier, engine, stmt string) (bool, error) {
	f := strings.Fields(stmt)
	if len(f) == 0 {
		return false, nil
	}
	if strings.EqualFold(f[0], "ALTER") {
		if len(f) < 6 || !strings.EqualFold(f[1], "TABLE") || !strings.EqualFold(f[4], "COLUMN") {
			return false, fmt.Errorf("unsupported ALTER shape: %q", stmt)
		}
		exists, err := columnExists(ctx, q, engine, f[2], f[5])
		if err != nil {
			return false, err
		}
		switch {
		case strings.EqualFold(f[3], "ADD"):
			return exists, nil
		case strings.EqualFold(f[3], "DROP"):
			return !exists, nil
		default:
			return false, fmt.Errorf("unsupported ALTER action %q: %q", f[3], stmt)
		}
	}
	if strings.EqualFold(f[0], "CREATE") &&
		!strings.Contains(strings.ToUpper(strings.Join(f, " ")), "IF NOT EXISTS") {
		return false, fmt.Errorf("CREATE without IF NOT EXISTS is not re-runnable: %q", stmt)
	}
	return false, nil
}

// columnExists probes the live schema with the engine's own catalog.
func columnExists(ctx context.Context, q execQuerier, engine, table, column string) (bool, error) {
	switch engine {
	case EngineSQLite:
		rows, err := q.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
		if err != nil {
			return false, err
		}
		defer rows.Close()
		for rows.Next() {
			var cid, notnull, pk int
			var name, ctype string
			var dflt any
			if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
				return false, err
			}
			if strings.EqualFold(name, column) {
				return true, nil
			}
		}
		return false, rows.Err()
	case EngineMariaDB:
		var one int
		err := q.QueryRowContext(ctx,
			`SELECT 1 FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?`,
			table, column).Scan(&one)
		if err == sql.ErrNoRows {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return true, nil
	default:
		return false, fmt.Errorf("store: unknown migration engine %q", engine)
	}
}

// splitStatements splits a migration file into individual DDL statements.
// The shared files are plain DDL with full-line "--" comments and no
// semicolons inside string literals; anything outside that shape is
// rejected instead of being split blindly.
func splitStatements(body string) ([]string, error) {
	var lines []string
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "--") {
			continue
		}
		lines = append(lines, line)
	}
	var stmts []string
	for _, raw := range strings.Split(strings.Join(lines, "\n"), ";") {
		stmt := strings.TrimSpace(raw)
		if stmt == "" {
			continue
		}
		if strings.Contains(stmt, "--") {
			return nil, fmt.Errorf("inline comments are not supported: %q", stmt)
		}
		if strings.Count(stmt, "'")%2 != 0 {
			return nil, fmt.Errorf("unbalanced quotes after split: %q", stmt)
		}
		stmts = append(stmts, stmt)
	}
	return stmts, nil
}

func bindUTC(t time.Time) time.Time { return t.UTC() }

// bindNullUTC maps the zero time to SQL NULL so ECS's "no timestamp" never
// lands in a TIMESTAMP column (MariaDB zero dates break parseTime=true).
func bindNullUTC(t *time.Time) any {
	if t == nil || t.IsZero() {
		return nil
	}
	return t.UTC()
}

func scanTime(v any) (*time.Time, error) {
	switch x := v.(type) {
	case nil:
		return nil, nil
	case time.Time:
		t := x.UTC()
		return &t, nil
	case []byte:
		return parseScanTime(string(x))
	case string:
		return parseScanTime(x)
	default:
		return nil, fmt.Errorf("store: unexpected time column type %T", v)
	}
}

func parseScanTime(s string) (*time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" || strings.HasPrefix(s, "0000-00-00") {
		return nil, nil // legacy zero-date rows mean "no timestamp"
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999 -0700 MST",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			t = t.UTC()
			return &t, nil
		}
	}
	return nil, fmt.Errorf("store: unparseable time column %q", s)
}
