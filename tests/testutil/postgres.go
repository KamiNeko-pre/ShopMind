// Package testutil contains helpers shared across integration tests. The Postgres helper
// spins up a fresh container per test invocation via testcontainers-go so suites get a
// clean schema with no shared state.
package testutil

import (
	"context"
	"testing"
	"time"

	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"goshop/pkg/dbs"
)

// StartPostgres boots a throwaway Postgres 16 container, waits for it to accept connections,
// and returns a wired dbs.Database. The caller is responsible for cleaning up via t.Cleanup.
func StartPostgres(ctx context.Context, t *testing.T) dbs.Database {
	t.Helper()

	container, err := tcpostgres.Run(ctx,
		"pgvector/pgvector:pg16",
		tcpostgres.WithDatabase("goshop_test"),
		tcpostgres.WithUsername("test"),
		tcpostgres.WithPassword("test"),
		tcpostgres.BasicWaitStrategies(),
		tcpostgres.WithSQLDriver("pgx"),
	)
	if err != nil {
		t.Fatalf("start postgres container: %v", err)
	}

	t.Cleanup(func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = container.Terminate(shutdown)
	})

	dsn, err := container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatalf("postgres dsn: %v", err)
	}

	db, err := connectPostgres(dsn)
	if err != nil {
		t.Fatalf("connect to postgres: %v", err)
	}
	return db
}

// StartPostgresDSN boots a throwaway pgvector/pgvector:pg16 container, ensures the vector
// extension is installed, waits for connections, and returns its DSN plus a cleanup func.
func StartPostgresDSN(ctx context.Context) (string, func(), error) {
	container, err := tcpostgres.Run(ctx,
		"pgvector/pgvector:pg16",
		tcpostgres.WithDatabase("goshop_test"),
		tcpostgres.WithUsername("test"),
		tcpostgres.WithPassword("test"),
		tcpostgres.BasicWaitStrategies(),
		tcpostgres.WithSQLDriver("pgx"),
	)
	if err != nil {
		return "", nil, err
	}
	cleanup := func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = container.Terminate(shutdown)
	}
	dsn, err := container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		cleanup()
		return "", nil, err
	}
	probeDB, err := connectPostgres(dsn)
	if err != nil {
		cleanup()
		return "", nil, err
	}
	sqlDB, err := probeDB.GetDB().DB()
	if err != nil {
		cleanup()
		return "", nil, err
	}
	if _, err := sqlDB.ExecContext(ctx, "CREATE EXTENSION IF NOT EXISTS vector"); err != nil {
		_ = sqlDB.Close()
		cleanup()
		return "", nil, err
	}
	_ = sqlDB.Close()
	return dsn, cleanup, nil
}

// StartPostgresM is the TestMain-friendly variant. The returned cleanup must be invoked
// before os.Exit.
func StartPostgresM(ctx context.Context) (dbs.Database, func(), error) {
	dsn, cleanup, err := StartPostgresDSN(ctx)
	if err != nil {
		return nil, nil, err
	}
	db, err := connectPostgres(dsn)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	return db, cleanup, nil
}

func connectPostgres(dsn string) (dbs.Database, error) {
	deadline := time.Now().Add(15 * time.Second)
	for {
		db, err := dbs.NewDatabase(dsn)
		if err == nil {
			return db, nil
		}
		if time.Now().After(deadline) {
			return nil, err
		}
		time.Sleep(200 * time.Millisecond)
	}
}
