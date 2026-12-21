package storage

import (
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"gorm.io/gorm"
	_ "modernc.org/sqlite" // SQLite driver
)

// DBPath extracts the database file path from a gorm.DB using PRAGMA database_list.
func DBPath(db *gorm.DB) string {
	if db == nil {
		return ""
	}
	var file string
	row := db.Raw("PRAGMA database_list").Row()
	var seq int
	var name string
	if err := row.Scan(&seq, &name, &file); err != nil {
		slog.Warn("failed to get database path", "error", err)
		return ""
	}
	return file
}

// DB wraps the database connection with additional functionality
type DB struct {
	conn *sql.DB
	path string
}

// dbCandidates returns the ordered list of database file paths to try when
// initializing storage: the caller-supplied (resolved) path first, then the
// ASIMI_HOME location, then a temp-dir fallback. The latter two are only used
// when the requested path (or its directory) is unwritable — e.g. under
// Harbor's --isolated-host container where $HOME is a read-only mount.
func dbCandidates(primary string) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	add(primary)
	if home := os.Getenv("ASIMI_HOME"); home != "" {
		add(filepath.Join(home, "asimi.sqlite"))
	}
	add(filepath.Join(os.TempDir(), "asimi", "asimi.sqlite"))
	return out
}

// InitDB initializes the SQLite database and creates tables if needed.
// It tries the requested path first and falls back to ${ASIMI_HOME}/asimi.sqlite
// then os.TempDir()/asimi/asimi.sqlite when a path is unwritable, only erroring
// if every candidate fails. This keeps startup alive in read-only $HOME
// environments (e.g. Harbor --isolated-host containers).
func InitDB(dbPath string) (*DB, error) {
	candidates := dbCandidates(dbPath)
	var lastErr error
	for i, cand := range candidates {
		db, err := initDBAt(cand)
		if err == nil {
			if i > 0 {
				slog.Warn("database path unwritable, using fallback path",
					"resolved_path", dbPath, "using", cand)
			}
			return db, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no database path candidates")
	}
	return nil, fmt.Errorf("failed to initialize database at any candidate: %w", lastErr)
}

// initDBAt opens (creating if needed) the SQLite database at the given path
// and applies schema/migrations.
func initDBAt(dbPath string) (*DB, error) {
	// Ensure parent directory exists
	dir := filepath.Dir(dbPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create database directory: %w", err)
	}

	// Open database connection
	conn, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	// Configure connection pool
	conn.SetMaxOpenConns(1) // SQLite works best with single connection
	conn.SetMaxIdleConns(1)

	// Enable foreign keys (SQLite requires this per connection)
	if _, err := conn.Exec("PRAGMA foreign_keys = ON"); err != nil {
		conn.Close()
		return nil, fmt.Errorf("failed to enable foreign keys: %w", err)
	}

	// Enable WAL mode for better concurrency
	if _, err := conn.Exec("PRAGMA journal_mode = WAL"); err != nil {
		conn.Close()
		return nil, fmt.Errorf("failed to enable WAL mode: %w", err)
	}

	// Set busy_timeout so SQLite waits for locks instead of failing instantly
	if _, err := conn.Exec("PRAGMA busy_timeout = 5000"); err != nil {
		conn.Close()
		return nil, fmt.Errorf("failed to set busy_timeout: %w", err)
	}

	db := &DB{
		conn: conn,
		path: dbPath,
	}

	// Check current schema version and migrate if needed
	currentVersion, err := db.getSchemaVersion()
	if err != nil {
		// Schema version table doesn't exist, create fresh schema
		if _, err := conn.Exec(Schema); err != nil {
			conn.Close()
			return nil, fmt.Errorf("failed to create schema: %w", err)
		}
		// Mark all migrations as applied — the fresh Schema SQL already
		// creates tables with all current columns.
		for v := 2; v <= SchemaVersion; v++ {
			if _, err := conn.Exec(
				"INSERT OR IGNORE INTO schema_version (version, applied_at) VALUES (?, unixepoch())",
				v,
			); err != nil {
				conn.Close()
				return nil, fmt.Errorf("failed to record schema version %d: %w", v, err)
			}
		}
		slog.Debug("SQLite database initialized with fresh schema", "path", dbPath, "version", SchemaVersion)
	} else if currentVersion < SchemaVersion {
		// Run migrations
		if err := db.runMigrations(currentVersion); err != nil {
			conn.Close()
			return nil, fmt.Errorf("failed to run migrations: %w", err)
		}
		slog.Debug("SQLite database migrated", "path", dbPath, "from_version", currentVersion, "to_version", SchemaVersion)
	} else {
		slog.Debug("SQLite database initialized", "path", dbPath, "version", currentVersion)
	}

	// Register custom REGEXP function
	if err := db.registerRegexpFunction(); err != nil {
		conn.Close()
		return nil, fmt.Errorf("failed to register regexp function: %w", err)
	}

	return db, nil
}

// getSchemaVersion returns the current schema version from the database
func (db *DB) getSchemaVersion() (int, error) {
	var version int
	err := db.conn.QueryRow("SELECT MAX(version) FROM schema_version").Scan(&version)
	if err != nil {
		return 0, err
	}
	return version, nil
}

// runMigrations runs all necessary migrations from currentVersion to SchemaVersion
func (db *DB) runMigrations(currentVersion int) error {
	for v := currentVersion + 1; v <= SchemaVersion; v++ {
		switch v {
		case 2:
			if err := db.migrateV1toV2(); err != nil {
				return fmt.Errorf("migration v1→v2 failed: %w", err)
			}
		case 3:
			if err := db.migrateV2toV3(); err != nil {
				return fmt.Errorf("migration v2→v3 failed: %w", err)
			}
		case 4:
			if err := db.migrateV3toV4(); err != nil {
				return fmt.Errorf("migration v3→v4 failed: %w", err)
			}
		case 5:
			if err := db.migrateV4toV5(); err != nil {
				return fmt.Errorf("migration v4→v5 failed: %w", err)
			}
		case 6:
			if err := db.migrateV5toV6(); err != nil {
				return fmt.Errorf("migration v5→v6 failed: %w", err)
			}
		case 7:
			if err := db.migrateV6toV7(); err != nil {
				return fmt.Errorf("migration v6→v7 failed: %w", err)
			}
		case 8:
			if err := db.migrateV7toV8(); err != nil {
				return fmt.Errorf("migration v7→v8 failed: %w", err)
			}
		case 9:
			if err := db.migrateV8toV9(); err != nil {
				return fmt.Errorf("migration v8→v9 failed: %w", err)
			}
		case 10:
			if err := db.migrateV9toV10(); err != nil {
				return fmt.Errorf("migration v9→v10 failed: %w", err)
			}
		default:
			return fmt.Errorf("unknown migration version: %d", v)
		}
	}
	return nil
}

// migrateV1toV2 adds username and project columns to ritual tables
func (db *DB) migrateV1toV2() error {
	migrations := []string{
		`ALTER TABLE ritual_executions ADD COLUMN username TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE ritual_executions ADD COLUMN project TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE ritual_step_states ADD COLUMN username TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE ritual_step_states ADD COLUMN project TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_ritual_executions_user_project ON ritual_executions(username, project)`,
		`CREATE INDEX IF NOT EXISTS idx_ritual_step_states_user_project ON ritual_step_states(username, project)`,
	}
	for _, m := range migrations {
		if _, err := db.conn.Exec(m); err != nil {
			return fmt.Errorf("exec %q: %w", m, err)
		}
	}
	if _, err := db.conn.Exec(
		"INSERT INTO schema_version (version, applied_at) VALUES (?, unixepoch())",
		2,
	); err != nil {
		return fmt.Errorf("record version 2: %w", err)
	}
	slog.Debug("migrated schema v1→v2: added username/project to ritual tables")
	return nil
}

// migrateV2toV3 adds username and project columns to censor_precedents
func (db *DB) migrateV2toV3() error {
	// censor_precedents is a GORM-managed table; it may not exist
	// in databases that don't use GORM (e.g., the local SQLite store)
	var tableExists bool
	err := db.conn.QueryRow(
		"SELECT COUNT(*) > 0 FROM sqlite_master WHERE type='table' AND name='censor_precedents'",
	).Scan(&tableExists)
	if err != nil {
		return fmt.Errorf("check censor_precedents existence: %w", err)
	}

	if tableExists {
		migrations := []string{
			`ALTER TABLE censor_precedents ADD COLUMN username TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE censor_precedents ADD COLUMN project TEXT NOT NULL DEFAULT ''`,
			`CREATE INDEX IF NOT EXISTS idx_censor_precedents_user_project ON censor_precedents(username, project)`,
		}
		for _, m := range migrations {
			if _, err := db.conn.Exec(m); err != nil {
				return fmt.Errorf("exec %q: %w", m, err)
			}
		}
	}
	if _, err := db.conn.Exec(
		"INSERT INTO schema_version (version, applied_at) VALUES (?, unixepoch())",
		3,
	); err != nil {
		return fmt.Errorf("record version 3: %w", err)
	}
	slog.Debug("migrated schema v2→v3: added username/project to censor_precedents")
	return nil
}

// migrateV3toV4 adds a unique index on messages(session_id, sequence) so
// that INSERT OR IGNORE works correctly for incremental upsert saves.
// Also drops the redundant non-unique index on the same columns.
func (db *DB) migrateV3toV4() error {
	migrations := []string{
		`DROP INDEX IF EXISTS idx_messages_session`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_messages_session_seq ON messages(session_id, sequence)`,
	}
	for _, m := range migrations {
		if _, err := db.conn.Exec(m); err != nil {
			return fmt.Errorf("exec %q: %w", m, err)
		}
	}
	if _, err := db.conn.Exec(
		"INSERT INTO schema_version (version, applied_at) VALUES (?, unixepoch())",
		4,
	); err != nil {
		return fmt.Errorf("record version 4: %w", err)
	}
	slog.Debug("migrated schema v3→v4: unique index on messages(session_id, sequence)")
	return nil
}

// migrateV4toV5 renames stored event string values from the old
// "shogunate_started"/"shogunate_ready" to "court_started"/"court_ready"
// in both tian_events and tian_event_dlq tables. These tables are created
// by GORM AutoMigrate, not by the raw Schema SQL, so they may not exist
// when the migration runs on a DB that hasn't been opened by the app yet.
func (db *DB) migrateV4toV5() error {
	migrations := []string{
		`UPDATE tian_events SET event_type = 'court_started' WHERE event_type = 'shogunate_started'`,
		`UPDATE tian_events SET event_type = 'court_ready' WHERE event_type = 'shogunate_ready'`,
		`UPDATE tian_event_dlq SET event_type = 'court_started' WHERE event_type = 'shogunate_started'`,
		`UPDATE tian_event_dlq SET event_type = 'court_ready' WHERE event_type = 'shogunate_ready'`,
	}
	for _, m := range migrations {
		if _, err := db.conn.Exec(m); err != nil {
			// Tables may not exist yet (created by GORM AutoMigrate).
			// Skip gracefully — the rename will apply on the next app
			// startup if old values are present.
			continue
		}
	}
	if _, err := db.conn.Exec(
		"INSERT INTO schema_version (version, applied_at) VALUES (?, unixepoch())",
		5,
	); err != nil {
		return fmt.Errorf("record version 5: %w", err)
	}
	slog.Debug("migrated schema v4→v5: renamed shogunate_* event values to court_*")
	return nil
}

// migrateV5toV6 renames stale minister_id values in the seals table.
// The 三省 alignment (edict 629) renamed minister roles:
//   - "sage" → "chancellor" (the second seal in the chain)
//
// Existing databases still have seals with minister_id='sage' from before
// the rename. This migration updates them so the seal chain code (which now
// checks for 'chancellor') recognizes old seals.
func (db *DB) migrateV5toV6() error {
	// The seals table is created by GORM AutoMigrate, so it may not exist
	// when the migration runs on a DB that hasn't been opened by the app yet.
	var tableExists bool
	err := db.conn.QueryRow(
		"SELECT COUNT(*) > 0 FROM sqlite_master WHERE type='table' AND name='seals'",
	).Scan(&tableExists)
	if err != nil {
		return fmt.Errorf("check seals table existence: %w", err)
	}

	if tableExists {
		_, err := db.conn.Exec(
			`UPDATE seals SET minister_id = 'chancellor' WHERE minister_id = 'sage'`,
		)
		if err != nil {
			return fmt.Errorf("rename sage seals to chancellor: %w", err)
		}
	}

	if _, err := db.conn.Exec(
		"INSERT INTO schema_version (version, applied_at) VALUES (?, unixepoch())",
		6,
	); err != nil {
		return fmt.Errorf("record version 6: %w", err)
	}
	slog.Debug("migrated schema v5→v6: renamed sage seals to chancellor")
	return nil
}

// migrateV6toV7 adds the stale_at column to the seals table.
// This column tracks seal invalidation when an edict's intent changes.
func (db *DB) migrateV6toV7() error {
	var tableExists bool
	err := db.conn.QueryRow(
		"SELECT COUNT(*) > 0 FROM sqlite_master WHERE type='table' AND name='seals'",
	).Scan(&tableExists)
	if err != nil {
		return fmt.Errorf("check seals table existence: %w", err)
	}

	if tableExists {
		// Check if the column already exists (idempotent)
		var colExists bool
		err := db.conn.QueryRow(
			"SELECT COUNT(*) > 0 FROM pragma_table_info('seals') WHERE name = 'stale_at'",
		).Scan(&colExists)
		if err != nil {
			return fmt.Errorf("check stale_at column existence: %w", err)
		}
		if !colExists {
			_, err := db.conn.Exec(`ALTER TABLE seals ADD COLUMN stale_at DATETIME DEFAULT NULL`)
			if err != nil {
				return fmt.Errorf("add stale_at column: %w", err)
			}
		}
	}

	if _, err := db.conn.Exec(
		"INSERT INTO schema_version (version, applied_at) VALUES (?, unixepoch())",
		7,
	); err != nil {
		return fmt.Errorf("record version 7: %w", err)
	}
	slog.Debug("migrated schema v6→v7: added stale_at column to seals")
	return nil
}

// migrateV7toV8 adds the owner_pid column to ritual_executions. The column
// stamps the process that owns a running execution so a startup reconciler can
// tell an orphan (owner gone) from work that another live process still owns.
// It is a schema migration in the raw-Schema sense: ritual_executions is also
// GORM-managed, so both paths add the column idempotently.
func (db *DB) migrateV7toV8() error {
	var tableExists bool
	err := db.conn.QueryRow(
		"SELECT COUNT(*) > 0 FROM sqlite_master WHERE type='table' AND name='ritual_executions'",
	).Scan(&tableExists)
	if err != nil {
		return fmt.Errorf("check ritual_executions existence: %w", err)
	}

	if tableExists {
		// Check if the column already exists (idempotent)
		var colExists bool
		err := db.conn.QueryRow(
			"SELECT COUNT(*) > 0 FROM pragma_table_info('ritual_executions') WHERE name = 'owner_pid'",
		).Scan(&colExists)
		if err != nil {
			return fmt.Errorf("check owner_pid column existence: %w", err)
		}
		if !colExists {
			_, err := db.conn.Exec(`ALTER TABLE ritual_executions ADD COLUMN owner_pid INTEGER NOT NULL DEFAULT 0`)
			if err != nil {
				return fmt.Errorf("add owner_pid column: %w", err)
			}
		}
	}

	if _, err := db.conn.Exec(
		"INSERT INTO schema_version (version, applied_at) VALUES (?, unixepoch())",
		8,
	); err != nil {
		return fmt.Errorf("record version 8: %w", err)
	}
	slog.Debug("migrated schema v7→v8: added owner_pid column to ritual_executions")
	return nil
}

// migrateV8toV9 adds the realm column to seals, backfills pre-existing seals
// to 'earth', and grants legacy (ruler, intent) seals to pre-existing
// uncancelled edicts so they do not regress to draft on upgrade.
func (db *DB) migrateV8toV9() error {
	var sealsTable, edictsTable bool
	if err := db.conn.QueryRow(
		"SELECT COUNT(*) > 0 FROM sqlite_master WHERE type='table' AND name='seals'",
	).Scan(&sealsTable); err != nil {
		return fmt.Errorf("check seals table existence: %w", err)
	}
	if err := db.conn.QueryRow(
		"SELECT COUNT(*) > 0 FROM sqlite_master WHERE type='table' AND name='edicts'",
	).Scan(&edictsTable); err != nil {
		return fmt.Errorf("check edicts table existence: %w", err)
	}

	if sealsTable {
		var colExists bool
		if err := db.conn.QueryRow(
			"SELECT COUNT(*) > 0 FROM pragma_table_info('seals') WHERE name = 'realm'",
		).Scan(&colExists); err != nil {
			return fmt.Errorf("check seals.realm column existence: %w", err)
		}
		if !colExists {
			if _, err := db.conn.Exec(`ALTER TABLE seals ADD COLUMN realm TEXT NOT NULL DEFAULT ''`); err != nil {
				return fmt.Errorf("add seals.realm column: %w", err)
			}
		}

		if _, err := db.conn.Exec(`UPDATE seals SET realm = 'earth' WHERE COALESCE(realm, '') = ''`); err != nil {
			return fmt.Errorf("backfill seals.realm: %w", err)
		}
	}

	if sealsTable && edictsTable {
		type legacyEdict struct {
			id        uint
			username  string
			project   string
			createdAt any
		}
		rows, err := db.conn.Query(`
			SELECT e.id, e.username, e.project, e.created_at
			FROM edicts e
			WHERE e.cancelled_at IS NULL
			AND NOT EXISTS (
				SELECT 1 FROM seals s
				WHERE s.edict_id = e.id AND s.username = e.username AND s.project = e.project
				AND s.minister_id = 'ruler' AND s.realm = 'intent' AND s.stale_at IS NULL
			)
		`)
		if err != nil {
			return fmt.Errorf("query legacy edicts for intent seal backfill: %w", err)
		}
		var legacy []legacyEdict
		for rows.Next() {
			var e legacyEdict
			if err := rows.Scan(&e.id, &e.username, &e.project, &e.createdAt); err != nil {
				rows.Close()
				return fmt.Errorf("scan legacy edict: %w", err)
			}
			legacy = append(legacy, e)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate legacy edicts: %w", err)
		}

		for _, e := range legacy {
			sealID := DeterministicSealID(e.id, e.username, e.project, "ruler", "intent")
			if _, err := db.conn.Exec(
				`INSERT OR IGNORE INTO seals (seal_id, edict_id, username, project, minister_id, realm, sealed_at)
				 VALUES (?, ?, ?, ?, 'ruler', 'intent', COALESCE(?, CURRENT_TIMESTAMP))`,
				sealID, e.id, e.username, e.project, e.createdAt,
			); err != nil {
				return fmt.Errorf("backfill intent seal for edict %d: %w", e.id, err)
			}
		}
	}

	if _, err := db.conn.Exec(
		"INSERT OR IGNORE INTO schema_version (version, applied_at) VALUES (?, unixepoch())",
		9,
	); err != nil {
		return fmt.Errorf("record version 9: %w", err)
	}
	slog.Debug("migrated schema v8→v9: added realm column to seals and backfilled intent/earth realms")
	return nil
}

// migrateV9toV10 adds the ruler_wait column to ritual_executions. The column
// persists the accumulator of time an execution spent paused in a Ruler wait
// (zhengming), so the total survives a process restart and can be folded into
// the recovering execution after an abort-recovery prompt.
func (db *DB) migrateV9toV10() error {
	var tableExists bool
	err := db.conn.QueryRow(
		"SELECT COUNT(*) > 0 FROM sqlite_master WHERE type='table' AND name='ritual_executions'",
	).Scan(&tableExists)
	if err != nil {
		return fmt.Errorf("check ritual_executions existence: %w", err)
	}

	if tableExists {
		var colExists bool
		err := db.conn.QueryRow(
			"SELECT COUNT(*) > 0 FROM pragma_table_info('ritual_executions') WHERE name = 'ruler_wait'",
		).Scan(&colExists)
		if err != nil {
			return fmt.Errorf("check ruler_wait column existence: %w", err)
		}
		if !colExists {
			if _, err := db.conn.Exec(`ALTER TABLE ritual_executions ADD COLUMN ruler_wait INTEGER NOT NULL DEFAULT 0`); err != nil {
				return fmt.Errorf("add ruler_wait column: %w", err)
			}
		}
	}

	if _, err := db.conn.Exec(
		"INSERT OR IGNORE INTO schema_version (version, applied_at) VALUES (?, unixepoch())",
		10,
	); err != nil {
		return fmt.Errorf("record version 10: %w", err)
	}
	slog.Debug("migrated schema v9→v10: added ruler_wait column to ritual_executions")
	return nil
}

// registerRegexpFunction adds REGEXP support to SQLite
func (db *DB) registerRegexpFunction() error {
	// Note: The sqlite driver from modernc.org/sqlite doesn't support
	// sql.Conn.Raw() for custom functions. We'll implement REGEXP
	// filtering in Go code after querying instead.
	// This is a placeholder - we'll handle regex in application layer.

	return nil
}

// MigrateProjectSlugs rewrites every Court `project` value to the
// "<user>/<origin repo basename>" shape introduced by edict 1005.
//
// The old value was "<remote owner>/<repo>" (e968) or a bare repo name on
// gitless ground, so the new value reuses the old second segment as the
// basename and prefixes it with the row's username. `user` is the verified,
// already-sanitized local username (the caller owns slug sanitization, so the
// result matches what the resolver writes). Rows whose `username` is the
// non-verified role 'forge' or is NULL/empty are corrected to `user` in the
// same pass — the Ruler ruled those rogue rows are migrated in place, not
// quarantined — so no row keeps a non-verified identity or the old
// owner-shaped slug. Rows under some other distinct username are left alone:
// they belong to another user's ledger, and merging them would be data loss,
// not migration.
//
// The rewrite is idempotent: a value already in "<user>/<basename>" keeps its
// basename, so re-running produces the same result. Rows with an EMPTY project
// are untouched (explicit Chancellor waiver: nothing to migrate, tracked in
// ling 1c5f3b2dd8d8bace).
func MigrateProjectSlugs(db *gorm.DB, user string) error {
	if db == nil {
		return fmt.Errorf("cannot migrate project slugs: nil database")
	}
	if user == "" {
		return fmt.Errorf("cannot migrate project slugs: verified user is empty")
	}
	tables := []string{
		"edicts",
		"seals",
		"zhengming_requests",
		"tian_events",
		"tian_event_dlq",
		"lings",
		"forge_manifests",
		"judge_verdicts",
		"censor_precedents",
		"incidents",
		"ruler_councils",
		"mcp_tool_classifications",
	}
	for _, table := range tables {
		// Older databases (or partial test schemas) may lack a table; skipping
		// keeps the migration idempotent and non-fatal on such ground.
		if !db.Migrator().HasTable(table) {
			continue
		}
		// Correct the rogue identities first (forge / NULL / empty) so the slug
		// prefix below resolves to a real person.
		if err := db.Exec(
			fmt.Sprintf(`UPDATE %s SET username = ? WHERE username IS NULL OR username = '' OR username = 'forge'`, table),
			user,
		).Error; err != nil {
			return fmt.Errorf("correct %s.username: %w", table, err)
		}
		// Rewrite the slug only where it is not already in the new shape.
		if err := db.Exec(
			fmt.Sprintf(`UPDATE %s
				SET project = username || '/' ||
					CASE WHEN instr(project, '/') > 0
						THEN substr(project, instr(project, '/') + 1)
						ELSE project
					END
				WHERE project IS NOT NULL AND project != ''
				  AND project != username || '/' ||
					CASE WHEN instr(project, '/') > 0
						THEN substr(project, instr(project, '/') + 1)
						ELSE project
					END`, table),
		).Error; err != nil {
			return fmt.Errorf("rewrite %s.project: %w", table, err)
		}
	}
	return nil
}

// PostGormMigrate runs data migrations that depend on GORM-managed tables
// existing. It must be called after db.AutoMigrate has run so that tables
// like `seals` are guaranteed to exist. This is idempotent and safe to run
// on every startup. slugUser is the verified, sanitized local username used to
// prefix migrated project slugs (edict 1005).
func PostGormMigrate(db *gorm.DB, slugUser string) error {
	result := db.Exec(`UPDATE seals SET minister_id = 'chancellor' WHERE minister_id = 'sage'`)
	if result.Error != nil {
		return fmt.Errorf("rename sage seals to chancellor: %w", result.Error)
	}
	slog.Debug("post-GORM migration: renamed sage seals to chancellor",
		"rows_affected", result.RowsAffected)

	// Backfill censor_precedents.edict_id for per-manifest precedents from the
	// owning forge_manifests row. Edict-level rows (manifest_id = '') are left
	// at 0 (unknown owner). Idempotent: it only fills rows that are still
	// unattributed (edict_id = 0 OR NULL — the NULL arm matters because
	// `NULL = 0` is NULL in three-valued logic, so a bare `= 0` predicate would
	// skip every legacy NULL row and let the normalization below collapse
	// resolvable ownership to the sentinel).
	backfill := db.Exec(`
		UPDATE censor_precedents SET edict_id = (
			SELECT fm.edict_id FROM forge_manifests fm
			WHERE fm.manifest_id = censor_precedents.manifest_id
		)
		WHERE (censor_precedents.edict_id = 0 OR censor_precedents.edict_id IS NULL)
		  AND censor_precedents.manifest_id != ''
		  AND EXISTS (
		    SELECT 1 FROM forge_manifests fm
		    WHERE fm.manifest_id = censor_precedents.manifest_id
		  )`)
	if backfill.Error != nil {
		return fmt.Errorf("backfill censor_precedents.edict_id: %w", backfill.Error)
	}
	slog.Debug("post-GORM migration: backfilled censor_precedents.edict_id",
		"rows_affected", backfill.RowsAffected)

	// Normalize NULL edict_id to the single sentinel 0, per the documented
	// contract (0 = unknown/legacy or deliberately edict-level). Runs after the
	// backfill above so real owners are resolved first; legacy rows that cannot
	// be attributed collapse to 0 rather than lingering as NULL. Idempotent and
	// scoped to edict_id only — username/project are never touched.
	normalize := db.Exec(`UPDATE censor_precedents SET edict_id = 0 WHERE edict_id IS NULL`)
	if normalize.Error != nil {
		return fmt.Errorf("normalize censor_precedents.edict_id NULL to 0: %w", normalize.Error)
	}
	slog.Debug("post-GORM migration: normalized NULL censor_precedents.edict_id to 0",
		"rows_affected", normalize.RowsAffected)

	// Rewrite Court project values to the "<verified user>/<repo basename>"
	// shape (edict 1005). Safe to run on every startup: it is idempotent and
	// only touches rows outside the new shape. The caller supplies the
	// sanitized prefix so slug sanitization has exactly one implementation.
	if err := MigrateProjectSlugs(db, slugUser); err != nil {
		return err
	}
	slog.Debug("post-GORM migration: rewrote Court project slugs to the verified-user shape")

	// Heal legacy non-integer edict_id values (e1153) before any Go-typed read
	// touches them. This half repairs boot today; backfillZhengmingKind's
	// tolerant read repairs the future. Neither substitutes for the other.
	if err := normalizeUnattributableEdictIDs(db); err != nil {
		return err
	}

	// Backfill zhengming_requests.kind for legacy rows (R6, e1138). Kind became
	// the authoritative gate identity in e1138; rows written before it exist
	// with the empty kind. Their options are the only evidence available, so
	// this one-time pass maps the known option[0] values to their kind. It is
	// deliberately conservative: a row that matches nothing stays unspecified
	// and is therefore not auto-answerable.
	if err := backfillZhengmingKind(db); err != nil {
		return err
	}
	return nil
}

// unattributableEdictIDTables are the tables whose `edict_id` follows the
// three-table contract documented at EdictIDUnattributable (0 = Court/system
// key, marker = unattributable legacy row). tian_event_dlq is included for
// class completeness and forward safety: it holds no junk today (only
// MoveToDLQ copies an already-hydrated event.EdictID), but its column is the
// same declared INTEGER and a future writer must not reintroduce the defect.
var unattributableEdictIDTables = []string{
	"zhengming_requests",
	"tian_events",
	"tian_event_dlq",
}

// normalizeUnattributableEdictIDs rewrites every legacy non-integer `edict_id`
// to EdictIDUnattributable, in flat SQL, with no Go-typed scan of the junk.
//
// Two halves, both load-bearing:
//   - an audit read that cannot itself abort boot, logged at WARN before the
//     rewrite: destroying provenance must never be silent;
//   - a single UPDATE scoped to `typeof(edict_id) <> 'integer'`. Under integer
//     affinity the stored value is an integer, so no new text is created.
//
// Idempotent: the marker's typeof is 'integer', so a re-run affects 0 rows.
// Scoped to edict_id only — username/project are never touched.
func normalizeUnattributableEdictIDs(db *gorm.DB) error {
	for _, table := range unattributableEdictIDTables {
		if !db.Migrator().HasTable(table) {
			continue
		}
		var audit []struct {
			Original sql.NullString
			Count    int64
		}
		// CAST keeps the distinct-value report readable for every storage class
		// without letting SQLite hand back a non-string we must type-switch on.
		if err := db.Raw(fmt.Sprintf(
			`SELECT CAST(edict_id AS TEXT) AS original, COUNT(*) AS count
			 FROM %s WHERE typeof(edict_id) <> 'integer' GROUP BY edict_id`, table,
		)).Scan(&audit).Error; err != nil {
			return fmt.Errorf("audit %s.edict_id: %w", table, err)
		}
		if len(audit) == 0 {
			continue
		}
		for _, row := range audit {
			slog.Warn("unattributable legacy edict_id",
				"table", table,
				"original", row.Original.String,
				"count", row.Count)
		}
		res := db.Exec(fmt.Sprintf(
			`UPDATE %s SET edict_id = ? WHERE typeof(edict_id) <> 'integer'`, table,
		), EdictIDUnattributable)
		if res.Error != nil {
			return fmt.Errorf("normalize %s.edict_id: %w", table, res.Error)
		}
		slog.Warn("normalized unattributable legacy edict_id",
			"table", table,
			"rows_affected", res.RowsAffected)
	}
	return nil
}

// backfillZhengmingKind assigns a kind to legacy zhengming rows from their
// stored options. Idempotent: it only touches rows whose kind is still empty.
// New rows are written with a kind by their raiser, so this never reclassifies
// a current gate. The mapping mirrors the pre-e1138 option[0] classification
// exactly, applied once, at rest — never as a runtime predicate.
//
// zhengming_requests is a GORM-managed table, so it may not exist when
// PostGormMigrate runs against a partially-initialised database. Absence is not
// an error: there is nothing to backfill.
func backfillZhengmingKind(db *gorm.DB) error {
	if !db.Migrator().HasTable("zhengming_requests") {
		return nil
	}
	var rows []struct {
		RequestID string
		Question  sql.NullString
		// A tolerant read: any unreadable shape (text, NULL, negative, the
		// marker) must never abort boot the way sql.NullInt64 did (e1153).
		EdictID legacyEdictID
	}
	if err := db.Raw(`SELECT request_id, question, edict_id FROM zhengming_requests WHERE kind IS NULL OR kind = ''`).Scan(&rows).Error; err != nil {
		return fmt.Errorf("backfill zhengming kind: read legacy rows: %w", err)
	}
	updated := 0
	for _, row := range rows {
		if !row.Question.Valid {
			continue // no question: leave unspecified, not auto-answerable
		}
		var qs ZhengmingQuestions
		if err := json.Unmarshal([]byte(row.Question.String), &qs); err != nil || len(qs) == 0 || len(qs[0].Options) == 0 {
			continue // unparseable or optionless: leave unspecified, not auto-answerable
		}
		kind := legacyZhengmingKindFor(qs[0].Options[0], row.EdictID.owner)
		if kind == ZhengmingKindUnspecified {
			continue
		}
		if err := db.Exec(`UPDATE zhengming_requests SET kind = ? WHERE request_id = ? AND (kind IS NULL OR kind = '')`,
			string(kind), row.RequestID).Error; err != nil {
			return fmt.Errorf("backfill zhengming kind for %s: %w", row.RequestID, err)
		}
		updated++
	}
	slog.Debug("post-GORM migration: backfilled zhengming_requests.kind", "rows_affected", updated)
	return nil
}

// legacyEdictID is the tolerant read of a legacy `edict_id`. It exists so one
// unreadable shape can never abort boot the way sql.NullInt64 did (e1153).
//
// Its Scan is deliberately type-driven, not text-parsing: only an INTEGER value
// is accepted as an owner; every other storage class — text, NULL, blob — is
// coerced to 0 ("no owning edict"). Numeric-looking text cannot even rest as
// text under INTEGER affinity (INSERT ('42') stores integer 42), so no
// recoverable owner is lost, and no parser exists to be misused later. That is
// a review rule of this edict: no text value is ever parsed back into an owner.
type legacyEdictID struct {
	owner int64
}

// Scan implements sql.Scanner. Unreadable shapes coerce to 0 rather than error.
func (l *legacyEdictID) Scan(value any) error {
	l.owner = 0
	if n, ok := value.(int64); ok && n > 0 && n != int64(EdictIDUnattributable) {
		l.owner = n
	}
	return nil
}

// Value implements driver.Valuer. GORM requires it alongside Scan to treat the
// field as a scalar, not a relation.
func (l legacyEdictID) Value() (driver.Value, error) { return l.owner, nil }

// legacyZhengmingKindFor maps a legacy row's first option (and its target) onto
// the explicit kind vocabulary. It MUST be no narrower than the fallback it
// replaces: the pre-e1138 classification of an "Approve edict" gate was an
// edict suggestion carrying a target only when EdictID > 0, and that shape was
// a REPLACEMENT. Backfilling such a row as a plain suggestion would shadow the
// runtime fallback in isEdictReplacementRequest and turn a replacement into a
// second created edict (D1, e1138). An unknown first option is left unspecified
// on purpose: it is not auto-answerable.
func legacyZhengmingKindFor(firstOption string, edictID int64) ZhengmingKind {
	k := legacyKindFromQuestions(ZhengmingQuestions{{Options: []string{firstOption}}})
	if k == ZhengmingKindEdictSuggestion && edictID > 0 {
		return ZhengmingKindEdictReplacement
	}
	return k
}

// Close closes the database connection
func (db *DB) Close() error {
	if db.conn != nil {
		return db.conn.Close()
	}
	return nil
}

// Conn returns the underlying database connection
func (db *DB) Conn() *sql.DB {
	return db.conn
}

// Path returns the database file path
func (db *DB) Path() string {
	return db.path
}

// Vacuum optimizes the database file
func (db *DB) Vacuum() error {
	_, err := db.conn.Exec("VACUUM")
	return err
}

// Stats returns database statistics
func (db *DB) Stats() (map[string]int64, error) {
	stats := make(map[string]int64)

	// Count repositories
	var repoCount int64
	if err := db.conn.QueryRow("SELECT COUNT(*) FROM repositories").Scan(&repoCount); err != nil {
		return nil, err
	}
	stats["repositories"] = repoCount

	// Count branches
	var branchCount int64
	if err := db.conn.QueryRow("SELECT COUNT(*) FROM branches").Scan(&branchCount); err != nil {
		return nil, err
	}
	stats["branches"] = branchCount

	// Count sessions
	var sessionCount int64
	if err := db.conn.QueryRow("SELECT COUNT(*) FROM sessions").Scan(&sessionCount); err != nil {
		return nil, err
	}
	stats["sessions"] = sessionCount

	// Count messages
	var messageCount int64
	if err := db.conn.QueryRow("SELECT COUNT(*) FROM messages").Scan(&messageCount); err != nil {
		return nil, err
	}
	stats["messages"] = messageCount

	// Count prompt history
	var promptCount int64
	if err := db.conn.QueryRow("SELECT COUNT(*) FROM prompt_history").Scan(&promptCount); err != nil {
		return nil, err
	}
	stats["prompt_history"] = promptCount

	// Count command history
	var commandCount int64
	if err := db.conn.QueryRow("SELECT COUNT(*) FROM command_history").Scan(&commandCount); err != nil {
		return nil, err
	}
	stats["command_history"] = commandCount

	// Count workflows (if table exists)
	var workflowCount int64
	if err := db.conn.QueryRow("SELECT COUNT(*) FROM workflows").Scan(&workflowCount); err == nil {
		stats["workflows"] = workflowCount
	}

	// Count workflow steps (if table exists)
	var stepCount int64
	if err := db.conn.QueryRow("SELECT COUNT(*) FROM workflow_steps").Scan(&stepCount); err == nil {
		stats["workflow_steps"] = stepCount
	}

	return stats, nil
}
