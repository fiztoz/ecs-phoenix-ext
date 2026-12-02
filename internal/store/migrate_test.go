package store

import (
	"context"
	"database/sql"
	"io/fs"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	ecsphoenixext "github.com/fiztoz/ecs-phoenix-ext"
)

// v4Migrations are the migration files that existed before derived activity
// landed. A deployed database is at this version, so 005 has to upgrade it in
// place rather than assume a fresh schema.
var v4Migrations = []struct {
	version int
	file    string
}{
	{1, "migrations/001_init.up.sql"},
	{2, "migrations/002_drop_sample_time.up.sql"},
	{3, "migrations/003_namespace_quota.up.sql"},
	{4, "migrations/004_observation_state.up.sql"},
}

// migrateEngine opens a CLEAN, unmigrated schema so each test can stage an
// exact pre-upgrade (or interrupted) state before calling Migrate.
type migrateEngine struct {
	name   string
	engine string
	open   func(t *testing.T) (Store, *sql.DB)
}

func migrateEngines(t *testing.T) []migrateEngine {
	t.Helper()
	out := []migrateEngine{{name: "sqlite", engine: EngineSQLite, open: func(t *testing.T) (Store, *sql.DB) {
		s := openTestSQLite(t)
		return s, s.db
	}}}
	if dsn := os.Getenv("TEST_MARIADB_DSN"); dsn != "" {
		out = append(out, migrateEngine{name: "mariadb", engine: EngineMariaDB, open: func(t *testing.T) (Store, *sql.DB) {
			return openCleanMaria(t, dsn)
		}})
	} else {
		t.Log("TEST_MARIADB_DSN unset; MariaDB migration legs skipped")
	}
	return out
}

// openCleanMaria gives each test its own database so staged schemas never
// collide with the shared schema other store tests use. The database is
// dropped on cleanup.
func openCleanMaria(t *testing.T, dsn string) (Store, *sql.DB) {
	t.Helper()
	ctx := context.Background()
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	boot, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	dbName := "ecs_mig_" + strconv.FormatInt(time.Now().UTC().UnixNano(), 36)
	if _, err := boot.ExecContext(ctx, "CREATE DATABASE `"+dbName+"`"); err != nil {
		_ = boot.Close()
		t.Fatal(err)
	}
	cfg.DBName = dbName
	s, err := OpenMariaDB(cfg.FormatDSN(), ecsphoenixext.Migrations)
	if err != nil {
		_, _ = boot.ExecContext(ctx, "DROP DATABASE `"+dbName+"`")
		_ = boot.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = s.Close()
		if _, err := boot.ExecContext(ctx, "DROP DATABASE `"+dbName+"`"); err != nil {
			t.Errorf("drop test database %s: %v", dbName, err)
		}
		_ = boot.Close()
	})
	return s, s.db
}

func execMigrationFile(t *testing.T, db *sql.DB, file string) {
	t.Helper()
	body, err := fs.ReadFile(ecsphoenixext.Migrations, file)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(context.Background(), string(body)); err != nil {
		t.Fatalf("stage %s: %v", file, err)
	}
}

// stageVersions applies migrations 1..upTo the way the OLD code did (whole
// file, then a separate version INSERT) and records each version.
func stageVersions(t *testing.T, db *sql.DB, upTo int) {
	t.Helper()
	ctx := context.Background()
	for _, m := range v4Migrations {
		if m.version > upTo {
			break
		}
		execMigrationFile(t, db, m.file)
		if _, err := db.ExecContext(ctx,
			`INSERT INTO ext_ecs_usage_schema_migrations (version, applied_at) VALUES (?, ?)`,
			m.version, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
	}
}

func schemaVersion(t *testing.T, db *sql.DB) int {
	t.Helper()
	var version int
	if err := db.QueryRowContext(context.Background(),
		`SELECT COALESCE(MAX(version), 0) FROM ext_ecs_usage_schema_migrations`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	return version
}

// stageVersion5 builds the pre-006 schema the way the old code did: whole
// files plus separate version INSERTs, through 005.
func stageVersion5(t *testing.T, db *sql.DB) {
	t.Helper()
	stageVersions(t, db, 4)
	execMigrationFile(t, db, "migrations/005_activity.up.sql")
	if _, err := db.ExecContext(context.Background(),
		`INSERT INTO ext_ecs_usage_schema_migrations (version, applied_at) VALUES (?, ?)`,
		5, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
}

func TestMigrateUpgradesVersion4DatabaseInPlace(t *testing.T) {
	for _, eng := range migrateEngines(t) {
		t.Run(eng.name, func(t *testing.T) {
			ctx := context.Background()
			st, db := eng.open(t)

			// Build the pre-activity schema and pretend the pod recorded it.
			stageVersions(t, db, 4)
			// A row written by the old code: no mpu_parts column existed.
			oldPolled := time.Date(2026, 10, 5, 9, 0, 0, 0, time.UTC)
			if _, err := db.ExecContext(ctx, `
INSERT INTO ext_ecs_usage_state
  (namespace, bucket, used_bytes, objects, mpu_bytes, uptodate_till,
   polled_at, over_streak, confirmed_over, block_known, notify_known)
VALUES ('prod-ns', 'legacy-bkt', 2048, 12, 0, ?, ?, 0, 0, 0, 0)`,
				oldPolled, oldPolled); err != nil {
				t.Fatalf("seed legacy row: %v", err)
			}
			if hasColumn(t, db, eng.engine, "ext_ecs_usage_state", "mpu_parts") {
				t.Fatal("setup: the v4 schema must not have mpu_parts yet")
			}

			// The upgrade the real deployment performs on start.
			if err := st.Migrate(ctx); err != nil {
				t.Fatalf("migrate v4 -> latest: %v", err)
			}
			if version := schemaVersion(t, db); version != 6 {
				t.Fatalf("schema version = %d, want 6", version)
			}
			if !hasColumn(t, db, eng.engine, "ext_ecs_usage_state", "mpu_parts") {
				t.Fatal("migration 005 did not add mpu_parts to the existing state table")
			}
			// The pre-existing row survives and defaults to "no parts observed".
			rows, err := st.States(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 || rows[0].Bucket != "legacy-bkt" || rows[0].UsedBytes != 2048 {
				t.Fatalf("legacy row did not survive the upgrade: %+v (err %v)", rows, err)
			}
			if rows[0].MPUParts != 0 {
				t.Fatalf("legacy mpu_parts = %d, want the 0 default", rows[0].MPUParts)
			}

			// New writes carry the column, and the activity table is queryable.
			if err := st.ReplaceObservation(ctx, Observation{
				Namespace: "prod-ns",
				NamespaceState: NamespaceState{
					Namespace: "prod-ns", UsedBytes: 4096, Objects: 20, PolledAt: oldPolled.Add(time.Hour),
				},
				Buckets: []StateRow{{
					Namespace: "prod-ns", Bucket: "legacy-bkt", UsedBytes: 4096, Objects: 20,
					MPUParts: 7, PolledAt: oldPolled.Add(time.Hour),
				}},
			}); err != nil {
				t.Fatal(err)
			}
			rows, err = st.States(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 || rows[0].MPUParts != 7 {
				t.Fatalf("mpu_parts after upgrade = %+v, want 7", rows)
			}
			hours, err := st.ActivityHours(ctx, "prod-ns", time.Time{})
			if err != nil {
				t.Fatalf("activity table not usable after upgrade: %v", err)
			}
			if len(hours) != 0 {
				t.Fatalf("fresh activity table returned rows: %+v", hours)
			}
			// Idempotent: a second start changes nothing.
			if err := st.Migrate(ctx); err != nil {
				t.Fatalf("second migrate: %v", err)
			}
		})
	}
}

// TestMigrateRecoversInterruptedMigration stages the crash window of the old
// code — DDL applied but the version row never recorded — and asserts the
// next startup completes instead of failing on already-applied statements.
func TestMigrateRecoversInterruptedMigration(t *testing.T) {
	for _, eng := range migrateEngines(t) {
		t.Run(eng.name, func(t *testing.T) {
			scenarios := []struct {
				name  string
				stage func(t *testing.T, db *sql.DB)
			}{
				{name: "005-full-ddl", stage: func(t *testing.T, db *sql.DB) {
					stageVersions(t, db, 4)
					// All of 005's DDL landed; the version INSERT never ran.
					execMigrationFile(t, db, "migrations/005_activity.up.sql")
				}},
				{name: "005-partial-ddl", stage: func(t *testing.T, db *sql.DB) {
					stageVersions(t, db, 4)
					// Only 005's first statement (ADD COLUMN mpu_parts) landed
					// before the crash; the tables and index did not.
					body, err := fs.ReadFile(ecsphoenixext.Migrations, "migrations/005_activity.up.sql")
					if err != nil {
						t.Fatal(err)
					}
					stmts, err := splitStatements(string(body))
					if err != nil || len(stmts) == 0 {
						t.Fatalf("split 005: %v (%d statements)", err, len(stmts))
					}
					if _, err := db.ExecContext(context.Background(), stmts[0]); err != nil {
						t.Fatalf("stage partial 005: %v", err)
					}
				}},
				{name: "002-drop-column", stage: func(t *testing.T, db *sql.DB) {
					stageVersions(t, db, 1)
					// The DROP landed but version 2 was never recorded.
					execMigrationFile(t, db, "migrations/002_drop_sample_time.up.sql")
				}},
				{name: "006-ddl-applied", stage: func(t *testing.T, db *sql.DB) {
					stageVersion5(t, db)
					// 006's ADD COLUMN landed; the version INSERT never ran.
					execMigrationFile(t, db, "migrations/006_baseline_at.up.sql")
				}},
			}
			for _, sc := range scenarios {
				t.Run(sc.name, func(t *testing.T) {
					ctx := context.Background()
					st, db := eng.open(t)
					sc.stage(t, db)

					if err := st.Migrate(ctx); err != nil {
						t.Fatalf("recover interrupted migration: %v", err)
					}
					if version := schemaVersion(t, db); version != 6 {
						t.Fatalf("schema version after recovery = %d, want 6", version)
					}
					if !hasColumn(t, db, eng.engine, "ext_ecs_usage_state", "mpu_parts") {
						t.Fatal("recovery did not complete migration 005 (mpu_parts missing)")
					}
					if hasColumn(t, db, eng.engine, "ext_ecs_usage_state", "sample_time") {
						t.Fatal("recovery left sample_time in place (migration 002 not honoured)")
					}
					if _, err := st.ActivityHours(ctx, "recover-ns", time.Time{}); err != nil {
						t.Fatalf("activity table not usable after recovery: %v", err)
					}
					// A further restart is still a no-op.
					if err := st.Migrate(ctx); err != nil {
						t.Fatalf("migrate after recovery: %v", err)
					}
				})
			}
		})
	}
}

func hasColumn(t *testing.T, db *sql.DB, engine, table, column string) bool {
	t.Helper()
	exists, err := columnExists(context.Background(), db, engine, table, column)
	if err != nil {
		t.Fatal(err)
	}
	return exists
}

// TestMigrateUpgradesVersion5DatabaseInPlace proves 006 upgrades a deployed
// v5 database: the legacy row gains a NULL baseline_at (no recorded
// baseline), and new writes round-trip a held baseline instant older than
// PolledAt.
func TestMigrateUpgradesVersion5DatabaseInPlace(t *testing.T) {
	for _, eng := range migrateEngines(t) {
		t.Run(eng.name, func(t *testing.T) {
			ctx := context.Background()
			st, db := eng.open(t)

			stageVersion5(t, db)
			// A row written by the pre-006 code: no baseline_at column existed.
			oldPolled := time.Date(2026, 10, 5, 9, 0, 0, 0, time.UTC)
			if _, err := db.ExecContext(ctx, `
INSERT INTO ext_ecs_usage_state
  (namespace, bucket, used_bytes, objects, mpu_bytes, mpu_parts, uptodate_till,
   polled_at, over_streak, confirmed_over, block_known, notify_known)
VALUES ('prod-ns', 'legacy-bkt', 2048, 12, 0, 0, ?, ?, 0, 0, 0, 0)`,
				oldPolled, oldPolled); err != nil {
				t.Fatalf("seed legacy row: %v", err)
			}
			if hasColumn(t, db, eng.engine, "ext_ecs_usage_state", "baseline_at") {
				t.Fatal("setup: the v5 schema must not have baseline_at yet")
			}

			if err := st.Migrate(ctx); err != nil {
				t.Fatalf("migrate v5 -> latest: %v", err)
			}
			if version := schemaVersion(t, db); version != 6 {
				t.Fatalf("schema version = %d, want 6", version)
			}
			if !hasColumn(t, db, eng.engine, "ext_ecs_usage_state", "baseline_at") {
				t.Fatal("migration 006 did not add baseline_at to the existing state table")
			}
			rows, err := st.States(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 || rows[0].Bucket != "legacy-bkt" {
				t.Fatalf("legacy row did not survive the upgrade: %+v", rows)
			}
			if rows[0].BaselineAt != nil {
				t.Fatalf("legacy baseline_at = %v, want NULL (no recorded baseline)", rows[0].BaselineAt)
			}

			// New writes carry the held baseline instant, older than PolledAt.
			held := oldPolled.Add(-30 * time.Minute)
			if err := st.ReplaceObservation(ctx, Observation{
				Namespace: "prod-ns",
				NamespaceState: NamespaceState{
					Namespace: "prod-ns", UsedBytes: 4096, Objects: 20, PolledAt: oldPolled.Add(time.Hour),
				},
				Buckets: []StateRow{{
					Namespace: "prod-ns", Bucket: "legacy-bkt", UsedBytes: 4096, Objects: 20,
					PolledAt: oldPolled.Add(time.Hour), BaselineAt: &held,
				}},
			}); err != nil {
				t.Fatal(err)
			}
			rows, err = st.States(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 || rows[0].BaselineAt == nil || !rows[0].BaselineAt.Equal(held) {
				t.Fatalf("baseline_at after upgrade = %+v, want %v", rows, held)
			}
			// Idempotent: a second start changes nothing.
			if err := st.Migrate(ctx); err != nil {
				t.Fatalf("second migrate: %v", err)
			}
		})
	}
}
