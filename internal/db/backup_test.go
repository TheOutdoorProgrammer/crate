package db

import (
	"path/filepath"
	"testing"
)

func TestBackupBeforeMigrations(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "crate.db")

	database, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	// Fresh, fully-migrated DB: no pending migrations, no backup.
	if err := backupBeforeMigrations(database, path); err != nil {
		t.Fatal(err)
	}
	if m, _ := filepath.Glob(path + ".bak-*"); len(m) != 0 {
		t.Fatalf("unexpected backup for up-to-date db: %v", m)
	}

	// Simulate an older install by forgetting the newest migration.
	if _, err := database.Exec(`DELETE FROM goose_db_version WHERE id = (SELECT MAX(id) FROM goose_db_version)`); err != nil {
		t.Fatal(err)
	}
	if err := backupBeforeMigrations(database, path); err != nil {
		t.Fatal(err)
	}
	m, _ := filepath.Glob(path + ".bak-*")
	if len(m) != 1 {
		t.Fatalf("expected exactly one backup, got %v", m)
	}
}
