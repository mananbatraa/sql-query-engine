// Package sqedriver is a database/sql driver for the engine. Importing it registers
// the driver under the name "sqe":
//
//	db, err := sql.Open("sqe", "app.db")
//
// The data source name is a file path, or ":memory:" (or "") for a private
// in-memory database shared by the connections of one *sql.DB. Options follow
// a question mark:
//
//	app.db?pool_pages=4096&lock_timeout=5s
//
// pool_pages is the buffer pool size in 4 KiB pages and lock_timeout bounds how
// long a statement waits for a table lock.
//
// Statements take ? or $1, $2, ... parameters. Every connection keeps recently
// used statements prepared, so db.Query with parameters skips parsing and
// planning after the first call even without an explicit Prepare.
//
// Transactions are serializable. One that is chosen as a deadlock victim
// returns an error matching ErrDeadlock and is already rolled back: roll back
// the *sql.Tx and run the transaction again.
package sqedriver

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mananbatraa/sql-query-engine/internal/engine"
	"github.com/mananbatraa/sql-query-engine/internal/lock"
	"github.com/mananbatraa/sql-query-engine/internal/storage"
	"github.com/mananbatraa/sql-query-engine/internal/types"
)

func init() { sql.Register("sqe", Driver{}) }

// Errors to test for with errors.Is.
var (
	// ErrDeadlock means the transaction was rolled back to break a deadlock
	// and can be retried.
	ErrDeadlock = lock.ErrDeadlock
	// ErrReadOnly means a read-only transaction tried to write.
	ErrReadOnly = engine.ErrReadOnly
	// ErrDatabaseOpen means the file is in use, by this or another process.
	ErrDatabaseOpen = storage.ErrLocked
	// ErrTxAborted is returned by statements in a transaction that has
	// already ended, for example after ErrDeadlock.
	ErrTxAborted = errors.New("sqe: the transaction has already ended; roll it back")
)

// ConstraintError reports a NOT NULL, UNIQUE or PRIMARY KEY violation; find it
// with errors.As.
type ConstraintError = engine.ConstraintError

// Driver implements driver.Driver and driver.DriverContext.
type Driver struct{}

// Open opens a database with a single connection. database/sql uses
// OpenConnector instead.
func (d Driver) Open(dsn string) (driver.Conn, error) {
	c, err := d.OpenConnector(dsn)
	if err != nil {
		return nil, err
	}
	cn, err := c.Connect(context.Background())
	if err != nil {
		return nil, err
	}
	cn.(*conn).owned = c.(io.Closer)
	return cn, nil
}

// OpenConnector parses a data source name. The database itself is opened by
// the first connection.
func (d Driver) OpenConnector(dsn string) (driver.Connector, error) {
	path, opts, err := parseDSN(dsn)
	if err != nil {
		return nil, err
	}
	return &connector{path: path, opts: opts}, nil
}

func parseDSN(dsn string) (string, engine.Options, error) {
	var opts engine.Options
	path, query, _ := strings.Cut(dsn, "?")
	params, err := url.ParseQuery(query)
	if err != nil {
		return "", opts, fmt.Errorf("sqe: bad options in data source name: %w", err)
	}
	for name, values := range params {
		v := values[len(values)-1]
		switch name {
		case "pool_pages":
			opts.PoolPages, err = strconv.Atoi(v)
			if err != nil || opts.PoolPages < 1 {
				return "", opts, fmt.Errorf("sqe: pool_pages must be a positive integer, not %q", v)
			}
		case "lock_timeout":
			opts.LockTimeout, err = time.ParseDuration(v)
			if err != nil || opts.LockTimeout <= 0 {
				return "", opts, fmt.Errorf("sqe: lock_timeout must be a positive duration such as 5s, not %q", v)
			}
		default:
			return "", opts, fmt.Errorf("sqe: unknown option %q in data source name", name)
		}
	}
	return path, opts, nil
}

// connector owns the engine that the connections of one *sql.DB share.
type connector struct {
	path string
	opts engine.Options

	mu     sync.Mutex
	db     *engine.DB
	closed bool
}

func (c *connector) Driver() driver.Driver { return Driver{} }

func (c *connector) Connect(context.Context) (driver.Conn, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, errors.New("sqe: database is closed")
	}
	if c.db == nil {
		db, err := engine.Open(c.path, c.opts)
		if err != nil {
			return nil, err
		}
		c.db = db
	}
	return &conn{sess: c.db.NewSession()}, nil
}

// Close checkpoints and closes the database. sql.DB.Close calls it after
// closing the connections.
func (c *connector) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	if c.db == nil {
		return nil
	}
	db := c.db
	c.db = nil
	return db.Close()
}

// conn is one engine session.
type conn struct {
	sess *engine.Session
	// inTx is set between BeginTx and the end of the driver.Tx, even if the
	// engine has ended the transaction by itself.
	inTx  bool
	owned io.Closer // set by Driver.Open: closed with the connection
}

var (
	_ driver.QueryerContext     = (*conn)(nil)
	_ driver.ExecerContext      = (*conn)(nil)
	_ driver.ConnPrepareContext = (*conn)(nil)
	_ driver.ConnBeginTx        = (*conn)(nil)
	_ driver.NamedValueChecker  = (*conn)(nil)
	_ driver.Validator          = (*conn)(nil)
	_ driver.StmtQueryContext   = (*stmt)(nil)
	_ driver.StmtExecContext    = (*stmt)(nil)
)

func (c *conn) Close() error {
	c.sess.Close()
	if c.owned != nil {
		return c.owned.Close()
	}
	return nil
}

// IsValid keeps a connection out of the pool if a transaction opened with a
// plain BEGIN statement was left on it: its locks would block everyone else.
// Closing the connection rolls it back.
func (c *conn) IsValid() bool { return !c.sess.InTransaction() }

// check rejects statements after the engine ended the transaction behind the
// back of database/sql. They would otherwise run, and commit, on their own.
func (c *conn) check() error {
	if c.inTx && !c.sess.InTransaction() {
		return ErrTxAborted
	}
	return nil
}

func (c *conn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *conn) PrepareContext(_ context.Context, query string) (driver.Stmt, error) {
	st, err := c.sess.Prepare(query)
	if err != nil {
		return nil, err
	}
	return &stmt{c: c, st: st}, nil
}

func (c *conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	res, err := c.run(ctx, query, args)
	if err != nil {
		return nil, err
	}
	return &rows{res: res}, nil
}

// ExecContext runs a statement or, if there are no parameters, a script of
// several statements separated by semicolons. A script is not atomic: outside
// a transaction each statement commits by itself.
func (c *conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if len(args) > 0 {
		res, err := c.run(ctx, query, args)
		if err != nil {
			return nil, err
		}
		return result{res}, nil
	}
	if err := c.check(); err != nil {
		return nil, err
	}
	all, err := c.sess.Exec(ctx, query)
	if err != nil {
		return nil, err
	}
	if len(all) == 0 {
		return driver.ResultNoRows, nil
	}
	return result{all[len(all)-1]}, nil
}

func (c *conn) run(ctx context.Context, query string, args []driver.NamedValue) (*engine.Result, error) {
	if err := c.check(); err != nil {
		return nil, err
	}
	return c.sess.QueryArgs(ctx, query, values(args)...)
}

func (c *conn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

// BeginTx starts a transaction. Transactions are always serializable, which
// satisfies every weaker level.
func (c *conn) BeginTx(_ context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if l := sql.IsolationLevel(opts.Isolation); l > sql.LevelSerializable {
		return nil, fmt.Errorf("sqe: isolation level %s is not supported", l)
	}
	if err := c.sess.Begin(opts.ReadOnly); err != nil {
		return nil, err
	}
	c.inTx = true
	return tx{c}, nil
}

type tx struct{ c *conn }

func (t tx) Commit() error {
	err := t.c.check()
	t.c.inTx = false
	if err != nil {
		return err
	}
	_, err = t.c.sess.Exec(context.Background(), "COMMIT")
	return err
}

func (t tx) Rollback() error {
	t.c.inTx = false
	t.c.sess.Close() // rolls back, if the engine has not already
	return nil
}

// CheckNamedValue maps Go values to SQL ones: integers, floats, strings,
// []byte (stored as TEXT), bools, nil, and whatever a driver.Valuer returns.
func (c *conn) CheckNamedValue(nv *driver.NamedValue) error {
	if nv.Name != "" {
		return errors.New("sqe: named parameters are not supported; use ? or $1")
	}
	v, err := driver.DefaultParameterConverter.ConvertValue(nv.Value)
	if err != nil {
		return err
	}
	switch v := v.(type) {
	case nil:
		nv.Value = types.Null
	case int64:
		nv.Value = types.Int(v)
	case float64:
		nv.Value = types.Float(v)
	case bool:
		nv.Value = types.Bool(v)
	case string:
		nv.Value = types.Text(v)
	case []byte:
		if v == nil {
			nv.Value = types.Null
		} else {
			nv.Value = types.Text(string(v))
		}
	default:
		return fmt.Errorf("sqe: %T has no SQL type here; format it as a string or number", v)
	}
	return nil
}

// values unwraps arguments converted by CheckNamedValue.
func values(args []driver.NamedValue) []types.Value {
	out := make([]types.Value, len(args))
	for i, a := range args {
		out[i] = a.Value.(types.Value)
	}
	return out
}

type stmt struct {
	c  *conn
	st *engine.Stmt
}

func (s *stmt) Close() error  { return nil }
func (s *stmt) NumInput() int { return s.st.NumParams() }

func (s *stmt) run(ctx context.Context, args []driver.NamedValue) (*engine.Result, error) {
	if err := s.c.check(); err != nil {
		return nil, err
	}
	return s.st.Exec(ctx, values(args)...)
}

func (s *stmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	res, err := s.run(ctx, args)
	if err != nil {
		return nil, err
	}
	return &rows{res: res}, nil
}

func (s *stmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	res, err := s.run(ctx, args)
	if err != nil {
		return nil, err
	}
	return result{res}, nil
}

// errLegacy answers the methods driver.Stmt requires but database/sql never
// calls when the context versions exist.
var errLegacy = errors.New("sqe: use the context methods")

func (s *stmt) Exec([]driver.Value) (driver.Result, error) { return nil, errLegacy }
func (s *stmt) Query([]driver.Value) (driver.Rows, error)  { return nil, errLegacy }

type result struct{ res *engine.Result }

func (r result) LastInsertId() (int64, error) { return r.res.LastInsertID, nil }
func (r result) RowsAffected() (int64, error) { return r.res.RowsAffected, nil }

// rows walks a materialized result. The engine finishes a query before
// returning it, so open Rows never hold locks outside a transaction.
type rows struct {
	res *engine.Result
	i   int
}

func (r *rows) Columns() []string { return r.res.Columns }
func (r *rows) Close() error      { r.i = len(r.res.Rows); return nil }

func (r *rows) Next(dest []driver.Value) error {
	if r.i >= len(r.res.Rows) {
		return io.EOF
	}
	for i, v := range r.res.Rows[r.i] {
		switch v.K {
		case types.KindNull:
			dest[i] = nil
		case types.KindBool:
			dest[i] = v.I != 0
		case types.KindInt:
			dest[i] = v.I
		case types.KindFloat:
			dest[i] = v.F
		default:
			dest[i] = v.S
		}
	}
	r.i++
	return nil
}
