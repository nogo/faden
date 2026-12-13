// Package sqlite stores faden sessions in a host's SQLite database. Use Open
// with the host's driver and WithTx to submit alongside the host's own writes.
package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"regexp"
	"sync"
	"time"

	"github.com/nogo/faden"
	"github.com/nogo/faden/internal/join"
)

// Store implements faden.Store without owning the database or transaction.
// The host configures SQLite's durability settings. Several processes on one
// machine may share the database file in WAL mode, each with its own Store;
// the host sets a busy timeout. A database on a network share is unsupported.
// Each session has one owning Store, see Claim.
type Store struct {
	db     *sql.DB
	tx     *sql.Tx
	prefix string
	mu     *sync.Mutex // serializes writes through this store and its transaction bindings
	claims *claims     // shared with the transaction bindings
}

var identifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Open creates missing tables in db. An empty prefix selects faden_. Prefixes
// must contain only ASCII letters, digits and underscores, starting with a
// letter or underscore. Open neither installs a driver nor closes db.
func Open(db *sql.DB, prefix string) (*Store, error) {
	if db == nil {
		return nil, errors.New("sqlite: open: database is required")
	}
	if prefix == "" {
		prefix = "faden_"
	}
	if !identifier.MatchString(prefix) {
		return nil, fmt.Errorf("sqlite: open: invalid table prefix %q", prefix)
	}
	c, err := newClaims()
	if err != nil {
		return nil, fmt.Errorf("sqlite: open: %w", err)
	}
	s := &Store{db: db, prefix: prefix, mu: &sync.Mutex{}, claims: c}
	err = s.writeTx(context.Background(), false, func(s *Store) error {
		for _, schema := range []string{
			`sessions (id TEXT PRIMARY KEY, data BLOB NOT NULL)`,
			`turns (request_id TEXT PRIMARY KEY, created TEXT NOT NULL, status TEXT NOT NULL, data BLOB NOT NULL)`,
			`events (session TEXT NOT NULL, seq INTEGER NOT NULL, data BLOB NOT NULL, PRIMARY KEY (session, seq))`,
			`claims (session TEXT PRIMARY KEY, owner TEXT NOT NULL, token INTEGER NOT NULL, expires INTEGER NOT NULL)`,
		} {
			if _, err := s.tx.ExecContext(context.Background(), `CREATE TABLE IF NOT EXISTS `+s.prefix+schema); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("sqlite: open: %w", err)
	}
	return s, nil
}

// WithTx returns a store whose operations use tx, which must belong to the
// database passed to Open. The host owns tx and must commit before starting a
// runner on the unbound store. Writes are durable only after that commit.
func (s *Store) WithTx(tx *sql.Tx) *Store {
	return &Store{db: s.db, tx: tx, prefix: s.prefix, mu: s.mu, claims: s.claims}
}

// Close stops renewing and releases this store's claims. It leaves the host's
// database and transaction open; closing a WithTx binding does nothing.
func (s *Store) Close() error {
	if s.tx != nil {
		return nil
	}
	s.claims.mu.Lock()
	s.claims.closed = true
	stop, done := s.claims.stop, s.claims.done
	held := make([]string, 0, len(s.claims.held))
	for session := range s.claims.held {
		held = append(held, session)
	}
	s.claims.mu.Unlock()
	if stop != nil {
		select {
		case <-stop:
		default:
			close(stop)
		}
		<-done
	}
	var errs []error
	for _, session := range held {
		errs = append(errs, s.Release(context.Background(), session))
	}
	return errors.Join(errs...)
}

func (s *Store) write(ctx context.Context, fn func(*Store) error) error {
	return s.writeTx(ctx, true, fn)
}

// writeTx runs fn in a transaction. lock takes the write lock first; Open
// passes false because the table it would touch may not exist yet.
func (s *Store) writeTx(ctx context.Context, lock bool, fn func(*Store) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tx != nil {
		return fn(s)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Take the write lock now. A deferred transaction that reads first and
	// writes later fails with SQLITE_BUSY at the upgrade when another process
	// wrote in between, whatever the busy timeout.
	if lock {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+s.prefix+`claims WHERE 0`); err != nil {
			return err
		}
	}
	if err := fn(s.WithTx(tx)); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) row(ctx context.Context, query string, args ...any) *sql.Row {
	if s.tx != nil {
		return s.tx.QueryRowContext(ctx, query, args...)
	}
	return s.db.QueryRowContext(ctx, query, args...)
}

func (s *Store) rows(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if s.tx != nil {
		return s.tx.QueryContext(ctx, query, args...)
	}
	return s.db.QueryContext(ctx, query, args...)
}

func decode(row *sql.Row, out any) error {
	var data []byte
	if err := row.Scan(&data); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return faden.ErrNotFound
		}
		return err
	}
	return json.Unmarshal(data, out)
}

func (s *Store) put(ctx context.Context, query string, value any, args ...any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = s.tx.ExecContext(ctx, query, append(args, data)...)
	return err
}

// SubmitTurn implements faden.Store.
func (s *Store) SubmitTurn(ctx context.Context, t faden.Turn) (faden.Turn, error) {
	var out faden.Turn
	err := s.write(ctx, func(s *Store) error {
		known, err := s.Turn(ctx, t.RequestID)
		if err == nil {
			out = known
			return nil
		}
		if !errors.Is(err, faden.ErrNotFound) {
			return err
		}
		if t.RequestID == "" || t.Session == "" {
			return errors.New("request id and session are required")
		}
		t.Progress = faden.Progress{Status: faden.Pending}
		t.Created = time.Now().UTC()
		// Encode the turn before creating the session, including for host transactions.
		data, err := json.Marshal(t)
		if err != nil {
			return err
		}
		sess := faden.Session{ID: t.Session, Created: t.Created}
		if err := s.put(ctx, `INSERT INTO `+s.prefix+`sessions (id,data) VALUES (?,?) ON CONFLICT(id) DO NOTHING`, sess, sess.ID); err != nil {
			return err
		}
		err = s.insertTurn(ctx, t, data)
		out = t
		return err
	})
	if err != nil {
		return faden.Turn{}, fmt.Errorf("sqlite: submit %s: %w", t.RequestID, err)
	}
	return out, nil
}

func (s *Store) insertTurn(ctx context.Context, t faden.Turn, data []byte) error {
	_, err := s.tx.ExecContext(ctx, `INSERT INTO `+s.prefix+`turns (request_id,created,status,data) VALUES (?,?,?,?)`, t.RequestID, t.Created.Format("2006-01-02T15:04:05.000000000Z"), t.Status, data)
	return err
}

// Turn implements faden.Store.
func (s *Store) Turn(ctx context.Context, id string) (faden.Turn, error) {
	var t faden.Turn
	if err := decode(s.row(ctx, `SELECT data FROM `+s.prefix+`turns WHERE request_id=?`, id), &t); err != nil {
		return t, fmt.Errorf("sqlite: turn %s: %w", id, err)
	}
	return t, nil
}

// SaveTurn implements faden.Store.
func (s *Store) SaveTurn(ctx context.Context, t faden.Turn) error {
	err := s.write(ctx, func(s *Store) error {
		known, err := s.Turn(ctx, t.RequestID)
		if err != nil {
			return err
		}
		known.Progress = t.Progress
		if err := s.fence(ctx, known.Session); err != nil {
			return err
		}
		return s.put(ctx, `UPDATE `+s.prefix+`turns SET status=?2,data=?3 WHERE request_id=?1`, known, t.RequestID, t.Status)
	})
	if err != nil {
		return fmt.Errorf("sqlite: save turn %s: %w", t.RequestID, err)
	}
	return nil
}

// Session implements faden.Store.
func (s *Store) Session(ctx context.Context, id string) (faden.Session, error) {
	var sess faden.Session
	if err := decode(s.row(ctx, `SELECT data FROM `+s.prefix+`sessions WHERE id=?`, id), &sess); err != nil {
		return sess, fmt.Errorf("sqlite: session %s: %w", id, err)
	}
	return sess, nil
}

func readRows[T any](rows *sql.Rows) ([]T, error) {
	defer rows.Close()
	var out []T
	for rows.Next() {
		var data sql.RawBytes // the driver's bytes, valid until Next: decoded, never kept
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var item T
		if err := json.Unmarshal(data, &item); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// Unfinished implements faden.Store.
func (s *Store) Unfinished(ctx context.Context) ([]faden.Turn, error) {
	rows, err := s.rows(ctx, `SELECT data FROM `+s.prefix+`turns WHERE status IN (?,?) ORDER BY created,request_id`, faden.Pending, faden.Running)
	if err != nil {
		return nil, fmt.Errorf("sqlite: unfinished: %w", err)
	}
	out, err := readRows[faden.Turn](rows)
	if err != nil {
		return nil, fmt.Errorf("sqlite: unfinished: %w", err)
	}
	return out, nil
}

// LastEventRequestID returns the latest event's request ID, or "" for an empty session.
func (s *Store) LastEventRequestID(ctx context.Context, id string) (string, error) {
	var data []byte
	err := s.row(ctx, `SELECT data FROM `+s.prefix+`events WHERE session=? ORDER BY seq DESC LIMIT 1`, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = s.Session(ctx, id)
		return "", err
	}
	if err != nil {
		return "", fmt.Errorf("sqlite: last event: %w", err)
	}
	var event struct {
		RequestID string `json:"requestId"`
	}
	if err := json.Unmarshal(data, &event); err != nil {
		return "", fmt.Errorf("sqlite: last event: %w", err)
	}
	return event.RequestID, nil
}

// AppendEvent implements faden.Store.
func (s *Store) AppendEvent(ctx context.Context, e faden.Event) (faden.Event, error) {
	err := s.write(ctx, func(s *Store) error {
		if _, err := s.Session(ctx, e.Session); err != nil {
			return err
		}
		if err := s.fence(ctx, e.Session); err != nil {
			return err
		}
		return s.insertEvent(ctx, &e)
	})
	if err != nil {
		return faden.Event{}, fmt.Errorf("sqlite: append event: session %s: %w", e.Session, err)
	}
	return e, nil
}

// eventPage is how many events one query of Events reads. Between pages
// Events holds no connection, so the caller's loop may use the store even
// on a database with one connection.
const eventPage = 64

// Events implements faden.Store.
func (s *Store) Events(ctx context.Context, id string, after int64) iter.Seq2[faden.Event, error] {
	return func(yield func(faden.Event, error) bool) {
		if _, err := s.Session(ctx, id); err != nil {
			yield(faden.Event{}, err)
			return
		}
		after = max(after, 0)
		for {
			rows, err := s.rows(ctx, `SELECT data FROM `+s.prefix+`events WHERE session=? AND seq>? ORDER BY seq LIMIT ?`, id, after, eventPage)
			var page []faden.Event
			if err == nil {
				page, err = readRows[faden.Event](rows)
			}
			if err != nil {
				yield(faden.Event{}, fmt.Errorf("sqlite: events: session %s: %w", id, err))
				return
			}
			for _, e := range page {
				if !yield(e, nil) {
					return
				}
				after = e.Seq
			}
			if len(page) < eventPage {
				return
			}
		}
	}
}

// SetCursor implements faden.Store.
func (s *Store) SetCursor(ctx context.Context, id, backend string, cursor json.RawMessage) error {
	err := s.write(ctx, func(s *Store) error {
		sess, err := s.Session(ctx, id)
		if err != nil {
			return err
		}
		if err := s.fence(ctx, id); err != nil {
			return err
		}
		if sess.Cursors == nil {
			sess.Cursors = map[string]json.RawMessage{}
		}
		sess.Cursors[backend] = cursor
		return s.put(ctx, `UPDATE `+s.prefix+`sessions SET data=?2 WHERE id=?1`, sess, id)
	})
	if err != nil {
		return fmt.Errorf("sqlite: set cursor: session %s: %w", id, err)
	}
	return nil
}

var _ faden.Store = (*Store)(nil)

// NextEvent implements faden.Store.
func (s *Store) NextEvent(ctx context.Context, id string, after int64) (*faden.Event, error) {
	if _, err := s.Session(ctx, id); err != nil {
		return nil, err
	}
	rows, err := s.rows(ctx, `SELECT data FROM `+s.prefix+`events WHERE session=? AND seq>? ORDER BY seq LIMIT 1`, id, max(after, 0))
	if err != nil {
		return nil, fmt.Errorf("sqlite: next event: %w", err)
	}
	events, err := readRows[faden.Event](rows)
	if err != nil {
		return nil, fmt.Errorf("sqlite: next event: %w", err)
	}
	if len(events) == 0 {
		return nil, nil
	}
	return &events[0], nil
}

func (s *Store) insertEvent(ctx context.Context, e *faden.Event) error {
	if err := s.row(ctx, `SELECT COALESCE(MAX(seq),0)+1 FROM `+s.prefix+`events WHERE session=?`, e.Session).Scan(&e.Seq); err != nil {
		return err
	}
	return s.put(ctx, `INSERT INTO `+s.prefix+`events (session,seq,data) VALUES (?,?,?)`, e, e.Session, e.Seq)
}

// JoinTurn implements faden.JoiningStore. Delivery must wait for commit,
// so a runner cannot join through a transaction owned by the host.
func (s *Store) JoinTurn(ctx context.Context, running, requestID, input string) (faden.Turn, bool, error) {
	if s.tx != nil {
		return faden.Turn{}, false, errors.New("sqlite: join requires an unbound store")
	}
	var out faden.Turn
	var created bool
	err := s.write(ctx, func(s *Store) error {
		known, err := s.Turn(ctx, requestID)
		if err == nil {
			out = known
			return nil
		}
		if !errors.Is(err, faden.ErrNotFound) {
			return err
		}
		parent, err := s.Turn(ctx, running)
		if err != nil {
			return err
		}
		if err := s.fence(ctx, parent.Session); err != nil {
			return err
		}
		out, err = join.Turn(parent, requestID, input)
		if err != nil {
			return err
		}
		data, err := json.Marshal(out)
		if err != nil {
			return err
		}
		if err := s.insertTurn(ctx, out, data); err != nil {
			return err
		}
		e := join.Message(out)
		created = true
		return s.insertEvent(ctx, &e)
	})
	if err != nil {
		return faden.Turn{}, false, fmt.Errorf("sqlite: join %s: %w", requestID, err)
	}
	return out, created, nil
}
