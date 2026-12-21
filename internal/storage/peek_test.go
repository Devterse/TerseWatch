package storage

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func TestPeekSchemaMissingFileIsNotCreated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "tw.db")
	st, err := PeekSchema(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Exists || st.Current != 0 || st.Latest < 4 || !st.NeedsMigration() {
		t.Fatalf("status = %+v", st)
	}
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatalf("peek created the data dir: %v", err)
	}
}

func TestPeekSchemaCurrentAndOld(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "tw.db")
	s, err := Open(ctx, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := PeekSchema(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Exists || st.Current != st.Latest || st.NeedsMigration() {
		t.Fatalf("fresh db status = %+v", st)
	}

	// Pretend the db predates the last migrations: peek must report it and
	// must not migrate.
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version > 2`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	for range 2 {
		st, err = PeekSchema(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		if st.Current != 2 || !st.NeedsMigration() {
			t.Fatalf("old db status = %+v, want current 2 and a pending migration", st)
		}
	}
}

func TestPeekSchemaForeignFile(t *testing.T) {
	dir := t.TempDir()
	if _, err := PeekSchema(context.Background(), dir); err == nil {
		t.Fatal("directory accepted as database")
	}
	junk := filepath.Join(dir, "junk.db")
	if err := os.WriteFile(junk, []byte("not a database, just text that is long enough to be read"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := PeekSchema(context.Background(), junk); err == nil {
		t.Fatal("non-sqlite file accepted")
	}
}
