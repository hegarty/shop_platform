package db

import (
	"context"
	"fmt"
	"net"
	"sync"
	"testing"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"github.com/jackc/pgx/v5/pgxpool"
)

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := uint32(l.Addr().(*net.TCPAddr).Port)
	_ = l.Close()
	pg := embeddedpostgres.NewDatabase(embeddedpostgres.DefaultConfig().Version(embeddedpostgres.V16).Port(port).
		RuntimePath(t.TempDir()).DataPath(t.TempDir()).Logger(nil))
	if err := pg.Start(); err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	t.Cleanup(func() { _ = pg.Stop() })
	pool, err := pgxpool.New(context.Background(), fmt.Sprintf("postgres://postgres:postgres@127.0.0.1:%d/postgres?sslmode=disable&pool_max_conns=20", port))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func service(table string) []Migration {
	return []Migration{
		{Version: 1, Name: "create", Up: "CREATE TABLE " + table + "_things (id INT)", Down: "DROP TABLE " + table + "_things"},
		{Version: 2, Name: "add", Up: "ALTER TABLE " + table + "_things ADD COLUMN v TEXT", Down: "ALTER TABLE " + table + "_things DROP COLUMN v"},
	}
}

func count(t *testing.T, pool *pgxpool.Pool, q string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), q).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

// TestMigrateTable_ServicesSharingADatabaseKeepSeparateRecords: two
// services whose migrations both start at 0001 each get every migration
// applied when they record in their own tables (with one shared table the
// second would skip 0001-0002); rollback touches only its own table.
func TestMigrateTable_ServicesSharingADatabaseKeepSeparateRecords(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if err := MigrateTable(ctx, pool, service("ingestor"), "shop_ingestor_schema_migrations"); err != nil {
		t.Fatal(err)
	}
	if err := MigrateTable(ctx, pool, service("analytics"), "shop_analytics_schema_migrations"); err != nil {
		t.Fatal(err)
	}
	for _, tbl := range []string{"ingestor_things", "analytics_things"} {
		if n := count(t, pool, `SELECT count(*) FROM information_schema.columns WHERE table_name='`+tbl+`' AND column_name='v'`); n != 1 {
			t.Errorf("%s not fully migrated", tbl)
		}
	}
	if n := count(t, pool, `SELECT count(*) FROM information_schema.tables WHERE table_name='schema_migrations'`); n != 0 {
		t.Errorf("the default table was created")
	}
	if err := RollbackTable(ctx, pool, service("analytics"), 1, "shop_analytics_schema_migrations"); err != nil {
		t.Fatal(err)
	}
	if count(t, pool, `SELECT count(*) FROM shop_analytics_schema_migrations`) != 1 || count(t, pool, `SELECT count(*) FROM shop_ingestor_schema_migrations`) != 2 {
		t.Errorf("rollback touched the other service's records")
	}

	// The default-table functions behave as before.
	if err := Migrate(ctx, pool, service("legacy")); err != nil {
		t.Fatal(err)
	}
	if count(t, pool, `SELECT count(*) FROM schema_migrations`) != 2 {
		t.Errorf("Migrate did not record in schema_migrations")
	}
	if err := Rollback(ctx, pool, service("legacy"), 2); err != nil {
		t.Fatal(err)
	}
	if count(t, pool, `SELECT count(*) FROM schema_migrations`) != 0 {
		t.Errorf("Rollback did not unrecord")
	}
}

// TestMigrateTable_ConcurrentCallersApplyOnce: replicas migrating at the
// same time are serialized; every migration is applied exactly once.
func TestMigrateTable_ConcurrentCallersApplyOnce(t *testing.T) {
	pool := testPool(t)
	ms := []Migration{{Version: 1, Name: "create", Up: "CREATE TABLE once (id INT)", Down: "DROP TABLE once"},
		{Version: 2, Name: "seed", Up: "INSERT INTO once VALUES (1)", Down: "DELETE FROM once"}}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- MigrateTable(context.Background(), pool, ms, "svc_schema_migrations")
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("concurrent migrate: %v", err)
		}
	}
	if n := count(t, pool, `SELECT count(*) FROM once`); n != 1 {
		t.Errorf("seed applied %d times", n)
	}
}

// TestMigrateTable_RejectsUnsafeTableNames: the name is validated before
// any database access, so no pool is needed.
func TestMigrateTable_RejectsUnsafeTableNames(t *testing.T) {
	var pool *pgxpool.Pool
	for _, name := range []string{"", "Schema", "a;drop table x", "public.x", "x-y"} {
		if err := MigrateTable(context.Background(), pool, nil, name); err == nil {
			t.Errorf("%q accepted", name)
		}
	}
}
