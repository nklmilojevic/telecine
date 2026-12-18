package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/nklmilojevic/telecine/internal/sqliteuri"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
	_ "modernc.org/sqlite"
)

// PragmaState captures effective SQLite pragmas verified on a connection.
type PragmaState struct {
	JournalMode string
	BusyTimeout int
	ForeignKeys int
	Synchronous int
	QueryOnly   int
}

// Store owns dedicated SQLite writer and concurrent read-only pools.
type Store struct {
	writer *sql.DB
	reader *sql.DB
	readQ  *sqlc.Queries
	writeQ *sqlc.Queries
	path   string

	beforeCommit func()
}

// Open opens the SQLite database at dbPath, configures WAL and required pragmas on the writer pool,
// runs embedded migrations idempotently, and opens a concurrent ?mode=ro reader pool.
func Open(ctx context.Context, dbPath string) (*Store, error) {
	if strings.TrimSpace(dbPath) == "" {
		return nil, errors.New("database path must not be empty")
	}
	if dbPath == ":memory:" || strings.HasPrefix(dbPath, "file::memory:") {
		return nil, errors.New("file-backed SQLite path is required for WAL and read-only reader pool")
	}

	absPath, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, fmt.Errorf("resolve db path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(absPath), 0o750); err != nil {
		return nil, fmt.Errorf("create db parent dir: %w", err)
	}

	writerDSN := buildSQLiteDSN(absPath, false)
	writer, err := sql.Open("sqlite", writerDSN)
	if err != nil {
		return nil, fmt.Errorf("open sqlite writer: %w", err)
	}
	writer.SetMaxOpenConns(1)
	writer.SetMaxIdleConns(1)

	if err := writer.PingContext(ctx); err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("ping sqlite writer: %w", err)
	}
	if err := Migrate(ctx, writer); err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("migrate sqlite: %w", err)
	}

	readerDSN := buildSQLiteDSN(absPath, true)
	reader, err := sql.Open("sqlite", readerDSN)
	if err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("open sqlite reader: %w", err)
	}
	readerConns := max(4, runtime.NumCPU())
	reader.SetMaxOpenConns(readerConns)
	reader.SetMaxIdleConns(readerConns)

	if err := reader.PingContext(ctx); err != nil {
		_ = reader.Close()
		_ = writer.Close()
		return nil, fmt.Errorf("ping sqlite reader: %w", err)
	}

	s := &Store{
		writer: writer,
		reader: reader,
		readQ:  sqlc.New(reader),
		writeQ: sqlc.New(writer),
		path:   absPath,
	}

	if err := s.verifyPools(ctx); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

// Close closes both the reader and writer pools.
func (s *Store) Close() error {
	var errs []error
	if s.reader != nil {
		if err := s.reader.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close reader pool: %w", err))
		}
	}
	if s.writer != nil {
		if err := s.writer.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close writer pool: %w", err))
		}
	}
	return errors.Join(errs...)
}

// Path returns the resolved SQLite database file path.
func (s *Store) Path() string {
	return s.path
}

// ReadQueries returns sqlc queries bound to the concurrent read-only pool.
func (s *Store) ReadQueries() *sqlc.Queries {
	return s.readQ
}

// WriteQueries returns sqlc queries bound to the serialized writer pool.
func (s *Store) WriteQueries() *sqlc.Queries {
	return s.writeQ
}

// WriterDB returns the underlying writer *sql.DB for advanced migrations or pragma inspection.
func (s *Store) WriterDB() *sql.DB {
	return s.writer
}

// ReaderDB returns the underlying read-only *sql.DB for pragma inspection.
func (s *Store) ReaderDB() *sql.DB {
	return s.reader
}

// SetCommitHook installs fn to run before every WithTx and WithDurableTx commit.
// Only the crash harness sets it, to stop the process at a commit boundary.
// It must be set before the store is shared with other goroutines.
func (s *Store) SetCommitHook(fn func()) {
	s.beforeCommit = fn
}

// WithTx executes fn inside a serialized write transaction and commits if fn returns nil.
func (s *Store) WithTx(ctx context.Context, fn func(q *sqlc.Queries) error) error {
	return withWriteTx(ctx, s.writer.BeginTx, s.beforeCommit, fn)
}

// HoldWrites runs fn while holding the store's write lock, writing
// nothing: no write commits until fn returns, so what fn reads stays the
// store's state for as long as it acts on it. The hold outlives ctx's
// cancellation once fn has started, as fn may act on the disk without
// stopping for it. fn must not write through the store.
func (s *Store) HoldWrites(ctx context.Context, fn func() error) error {
	conn, err := s.writer.Conn(ctx)
	if err != nil {
		return fmt.Errorf("hold writes: %w", err)
	}
	defer func() { _ = conn.Close() }()
	tx, err := conn.BeginTx(context.WithoutCancel(ctx), nil)
	if err != nil {
		return fmt.Errorf("hold writes: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := ctx.Err(); err != nil {
		return err
	}
	return fn()
}

// WithDurableTx uses synchronous=FULL so SQLite syncs the WAL on commit.
func (s *Store) WithDurableTx(ctx context.Context, fn func(q *sqlc.Queries) error) error {
	conn, err := s.writer.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire durable write connection: %w", err)
	}
	defer func() { _ = conn.Close() }()
	defer func() {
		if _, err := conn.ExecContext(context.WithoutCancel(ctx), `PRAGMA synchronous = NORMAL`); err != nil {
			// Discard the connection without reporting a successful commit as failed.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	if _, err := conn.ExecContext(ctx, `PRAGMA synchronous = FULL`); err != nil {
		return fmt.Errorf("enable durable writes: %w", err)
	}
	return withWriteTx(ctx, conn.BeginTx, s.beforeCommit, fn)
}

func withWriteTx(ctx context.Context, beginTx func(context.Context, *sql.TxOptions) (*sql.Tx, error), beforeCommit func(), fn func(q *sqlc.Queries) error) error {
	tx, err := beginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin write tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	if err := fn(sqlc.New(tx)); err != nil {
		return err
	}
	if beforeCommit != nil {
		beforeCommit()
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit write tx: %w", err)
	}
	return nil
}

// InspectPragmas reads the active pragmas on a connection from the specified pool.
func InspectPragmas(ctx context.Context, db *sql.DB) (PragmaState, error) {
	var state PragmaState
	if err := db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&state.JournalMode); err != nil {
		return PragmaState{}, fmt.Errorf("read journal_mode: %w", err)
	}
	if err := db.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&state.BusyTimeout); err != nil {
		return PragmaState{}, fmt.Errorf("read busy_timeout: %w", err)
	}
	if err := db.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&state.ForeignKeys); err != nil {
		return PragmaState{}, fmt.Errorf("read foreign_keys: %w", err)
	}
	if err := db.QueryRowContext(ctx, `PRAGMA synchronous`).Scan(&state.Synchronous); err != nil {
		return PragmaState{}, fmt.Errorf("read synchronous: %w", err)
	}
	if err := db.QueryRowContext(ctx, `PRAGMA query_only`).Scan(&state.QueryOnly); err != nil {
		return PragmaState{}, fmt.Errorf("read query_only: %w", err)
	}
	return state, nil
}

func (s *Store) verifyPools(ctx context.Context) error {
	wState, err := InspectPragmas(ctx, s.writer)
	if err != nil {
		return fmt.Errorf("verify writer pragmas: %w", err)
	}
	if !strings.EqualFold(wState.JournalMode, "wal") || wState.BusyTimeout != 5000 || wState.ForeignKeys != 1 || wState.Synchronous != 1 {
		return fmt.Errorf("unexpected writer pragmas: %+v", wState)
	}

	rState, err := InspectPragmas(ctx, s.reader)
	if err != nil {
		return fmt.Errorf("verify reader pragmas: %w", err)
	}
	if !strings.EqualFold(rState.JournalMode, "wal") || rState.BusyTimeout != 5000 || rState.ForeignKeys != 1 || rState.Synchronous != 1 || rState.QueryOnly != 1 {
		return fmt.Errorf("unexpected reader pragmas: %+v", rState)
	}
	return nil
}

func buildSQLiteDSN(absPath string, readOnly bool) string {
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "foreign_keys(ON)")
	q.Add("_pragma", "synchronous(NORMAL)")
	if readOnly {
		q.Set("mode", "ro")
		q.Add("_pragma", "query_only(ON)")
	} else {
		q.Add("_pragma", "journal_mode(WAL)")
		q.Set("_txlock", "immediate")
	}

	return sqliteuri.File(absPath, q)
}
