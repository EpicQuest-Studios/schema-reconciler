package sqlite_test

import (
	"context"
	"database/sql"
	"testing"

	sqlite "github.com/EpicQuest-Studios/schema-reconciler/go/sqlite"
	_ "modernc.org/sqlite"
)

func TestMetadataProbe(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	raw, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	meta, err := sqlite.MetadataProbe(context.Background(), sqlite.NewConn(raw))
	if err != nil {
		t.Fatal(err)
	}
	if meta.DatabaseProductName != "SQLite" || meta.DatabaseMajorVersion != 3 {
		t.Fatalf("metadata = %+v", meta)
	}
}

func TestInMemoryReconcile(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Covered exhaustively by TestSQLiteConformance; this smoke test verifies construction.
	if sqlite.New().ID() != "sqlite" {
		t.Fatal("wrong id")
	}
	_ = db
}
