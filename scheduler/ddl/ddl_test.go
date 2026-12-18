package ddl_test

import (
	"os"
	"testing"

	"github.com/ygpkg/yg-go/scheduler/ddl"
)

// TestPostgresEmbedMatchesFile 钉住 //go:embed 与 postgres.sql 同源、逐字一致。
func TestPostgresEmbedMatchesFile(t *testing.T) {
	file, err := os.ReadFile("postgres.sql")
	if err != nil {
		t.Fatalf("read postgres.sql: %v", err)
	}
	if len(file) == 0 {
		t.Fatal("postgres.sql is empty")
	}
	if got := ddl.Postgres(); got != string(file) {
		t.Errorf("ddl.Postgres() differs from postgres.sql (embedded length %d, file length %d)", len(got), len(file))
	}
}
