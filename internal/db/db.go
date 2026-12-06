package db

import (
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/pressly/goose/v3"
	_ "modernc.org/sqlite"

	"github.com/TheOutdoorProgrammer/crate/internal/migrations"
)

// maxOpenConns for file-backed databases. WAL mode lets readers run
// concurrently with the single writer, so page loads no longer queue behind
// downloader progress writes. busy_timeout makes concurrent writers wait for
// the lock instead of failing, and _txlock=immediate takes the write lock at
// BEGIN so explicit transactions can't deadlock on lock upgrade.
const maxOpenConns = 4

func isMemory(path string) bool {
	return path == ":memory:" || strings.Contains(path, "mode=memory")
}

func Open(path string) (*sql.DB, error) {
	dsn := path + "?_pragma=journal_mode(wal)&_pragma=foreign_keys(on)&_pragma=busy_timeout(10000)&_pragma=synchronous(normal)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}

	// Each connection to ":memory:" is a separate database, so in-memory
	// (test) databases must stay on a single connection.
	if isMemory(path) {
		db.SetMaxOpenConns(1)
	} else {
		db.SetMaxOpenConns(maxOpenConns)
		db.SetMaxIdleConns(maxOpenConns)
	}

	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}

	if !isMemory(path) {
		if err := backupBeforeMigrations(db, path); err != nil {
			db.Close()
			return nil, fmt.Errorf("pre-migration backup: %w", err)
		}
	}

	if err := runMigrations(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("run migrations: %w", err)
	}

	slog.Info("database ready", "path", path)
	return db, nil
}

func setupGoose() {
	goose.SetBaseFS(migrations.FS)
	goose.SetDialect("sqlite3")
	goose.SetLogger(goose.NopLogger())
}

func runMigrations(db *sql.DB) error {
	setupGoose()
	return goose.Up(db, ".")
}

// backupBeforeMigrations snapshots an existing database (VACUUM INTO, a
// consistent online copy) when there are pending migrations, so an upgrade can
// always be rolled back by restoring the copy. Fresh databases (no goose
// version table yet) are not backed up.
func backupBeforeMigrations(db *sql.DB, path string) error {
	setupGoose()

	var hasVersionTable int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='goose_db_version'`).Scan(&hasVersionTable); err != nil {
		return err
	}
	if hasVersionTable == 0 {
		return nil
	}

	current, err := goose.GetDBVersion(db)
	if err != nil {
		return err
	}
	all, err := goose.CollectMigrations(".", 0, goose.MaxVersion)
	if err != nil {
		return err
	}
	last, err := all.Last()
	if err != nil {
		return nil // no migrations embedded
	}
	if last.Version <= current {
		return nil
	}

	dest := fmt.Sprintf("%s.bak-v%d-%s", path, current, time.Now().UTC().Format("20060102-150405"))
	if _, err := db.Exec(`VACUUM INTO ?`, dest); err != nil {
		return err
	}
	slog.Info("database backed up before migration", "from_version", current, "to_version", last.Version, "backup", dest)
	return nil
}
