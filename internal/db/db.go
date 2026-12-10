package db

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/soroquest-hq/soroquest-indexer/migrations"
)

// DB wraps a pgx connection pool.
type DB struct {
	pool *pgxpool.Pool
}

// Connect initializes the database connection and runs migrations.
func Connect(ctx context.Context, databaseURL string) (*DB, error) {
	// 1. Connect
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return nil, fmt.Errorf("unable to connect to database: %w", err)
	}

	// 2. Ping to verify connection
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("unable to ping database: %w", err)
	}

	// 3. Run migrations, embedded in the binary.
	if err := runMigrations(ctx, pool); err != nil {
		pool.Close()
		return nil, fmt.Errorf("migrations: %w", err)
	}

	return &DB{pool: pool}, nil
}

func (db *DB) Close() {
	db.pool.Close()
}

func (db *DB) Pool() *pgxpool.Pool {
	return db.pool
}

const createTrackingTableSQL = `
CREATE TABLE IF NOT EXISTS schema_migrations (
	version     TEXT PRIMARY KEY,
	applied_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
`

// migrationLockKey is an arbitrary fixed key for the session-level Postgres
// advisory lock runMigrations holds while it runs. Two processes (or, as in
// this project's own test suite, two packages' test binaries) connecting to
// the same fresh database at once would otherwise race on the same CREATE
// TABLE/INDEX IF NOT EXISTS statements: IF NOT EXISTS does not make
// concurrent DDL on the same catalog object safe in Postgres, and the loser
// fails with a duplicate-key error on a system catalog index rather than
// cleanly no-op'ing.
const migrationLockKey = 894125

// runMigrations applies every embedded *.up.sql migration, in filename
// order, that schema_migrations doesn't already record as applied. It
// holds a Postgres advisory lock for its whole duration, on one connection
// acquired from pool, so concurrent callers against the same database
// serialize instead of racing on the same DDL. Each migration's SQL and
// its tracking row are committed together, so a crash mid-migration cannot
// mark a migration applied without its SQL having run, or vice versa.
// Migration SQL is itself written to be safe to rerun (CREATE
// TABLE/INDEX IF NOT EXISTS, etc.), so this is safe to invoke on every
// startup. It stops and returns an error on the first failure, instead of
// logging and continuing past it.
func runMigrations(ctx context.Context, pool *pgxpool.Pool) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire connection for migrations: %w", err)
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, migrationLockKey); err != nil {
		return fmt.Errorf("acquire migration lock: %w", err)
	}
	defer func() {
		// Best-effort: the connection's session ends (releasing the lock
		// regardless) when conn.Release() returns it to the pool or closes
		// it, so a failure here is not itself a problem.
		if _, err := conn.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, migrationLockKey); err != nil {
			log.Printf("release migration lock: %v", err)
		}
	}()

	if _, err := conn.Exec(ctx, createTrackingTableSQL); err != nil {
		return fmt.Errorf("create schema_migrations table: %w", err)
	}

	entries, err := migrations.FS.ReadDir(".")
	if err != nil {
		return fmt.Errorf("read embedded migrations: %w", err)
	}

	var versions []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".up.sql") {
			continue
		}
		versions = append(versions, strings.TrimSuffix(e.Name(), ".up.sql"))
	}
	sort.Strings(versions)

	for _, version := range versions {
		var alreadyApplied bool
		err := conn.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE version = $1)`, version).Scan(&alreadyApplied)
		if err != nil {
			return fmt.Errorf("check migration %s: %w", version, err)
		}
		if alreadyApplied {
			continue
		}

		sqlBytes, err := migrations.FS.ReadFile(version + ".up.sql")
		if err != nil {
			return fmt.Errorf("read migration %s: %w", version, err)
		}

		tx, err := conn.Begin(ctx)
		if err != nil {
			return fmt.Errorf("begin migration %s: %w", version, err)
		}

		if _, err := tx.Exec(ctx, string(sqlBytes)); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("apply migration %s: %w", version, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version) VALUES ($1)`, version); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("record migration %s: %w", version, err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit migration %s: %w", version, err)
		}

		log.Printf("migration %s applied", version)
	}

	return nil
}
