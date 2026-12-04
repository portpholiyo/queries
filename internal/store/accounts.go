package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// ErrEmailTaken means an account already exists for the address.
var ErrEmailTaken = errors.New("account already exists")

// Account is a visitor account as stored.
type Account struct {
	ID           int64
	EmailIndex   []byte
	EmailSealed  []byte
	PasswordHash string
	LockedUntil  time.Time
}

// QuerySummary is one row of an account's query list.
type QuerySummary struct {
	ID        string
	CreatedAt time.Time
	Preview   string
	Replied   bool
}

const maxSessions = 10

const accountColumns = `a.id, a.email_index, a.email_sealed, a.password_hash, a.locked_until`

func scanAccount(row pgx.Row) (*Account, error) {
	var a Account
	err := row.Scan(&a.ID, &a.EmailIndex, &a.EmailSealed, &a.PasswordHash, &a.LockedUntil)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// CreateAccount stores a new account and returns its id.
func (s *Store) CreateAccount(ctx context.Context, emailIndex, emailSealed []byte, passwordHash string) (int64, error) {
	var id int64
	err := s.pool.QueryRow(ctx, `
		INSERT INTO queries.accounts (email_index, email_sealed, password_hash) VALUES ($1,$2,$3)
		ON CONFLICT (email_index) DO NOTHING RETURNING id`, emailIndex, emailSealed, passwordHash).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrEmailTaken
	}
	return id, err
}

// CountAccountsToday returns accounts created since 00:00 UTC.
func (s *Store) CountAccountsToday(ctx context.Context) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `
		SELECT count(*) FROM queries.accounts
		WHERE created_at >= date_trunc('day', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC'`).Scan(&n)
	return n, err
}

// AccountByEmail finds an account by the lookup value of its address.
func (s *Store) AccountByEmail(ctx context.Context, emailIndex []byte) (*Account, error) {
	return scanAccount(s.pool.QueryRow(ctx, `SELECT `+accountColumns+` FROM queries.accounts a WHERE a.email_index = $1`, emailIndex))
}

// LoginFailed counts a wrong password. From the fifth in a row the account is
// locked for 1, 2, 4, 8 and then at most 15 minutes.
func (s *Store) LoginFailed(ctx context.Context, id int64) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE queries.accounts SET failed_logins = failed_logins + 1,
			locked_until = CASE WHEN failed_logins + 1 >= 5
				THEN now() + make_interval(mins => LEAST(15, power(2, LEAST(failed_logins - 4, 4))::int))
				ELSE locked_until END
		WHERE id = $1`, id)
	return err
}

// CreateSession records a sign-in: failures are reset, the account is marked
// used and only its newest sessions are kept.
func (s *Store) CreateSession(ctx context.Context, accountID int64, tokenHash []byte, ttl time.Duration) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, `UPDATE queries.accounts SET failed_logins = 0, locked_until = now(), last_used_at = now() WHERE id = $1`, accountID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO queries.sessions (token_hash, account_id, expires_at)
		VALUES ($1,$2, now() + make_interval(secs => $3))`, tokenHash, accountID, ttl.Seconds()); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM queries.sessions WHERE account_id = $1 AND token_hash NOT IN (
		SELECT token_hash FROM queries.sessions WHERE account_id = $1 ORDER BY created_at DESC LIMIT $2)`, accountID, maxSessions); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// SessionAccount returns the account of an unexpired session.
func (s *Store) SessionAccount(ctx context.Context, tokenHash []byte) (*Account, error) {
	a, err := scanAccount(s.pool.QueryRow(ctx, `
		SELECT `+accountColumns+` FROM queries.sessions s JOIN queries.accounts a ON a.id = s.account_id
		WHERE s.token_hash = $1 AND s.expires_at > now()`, tokenHash))
	if err != nil {
		return nil, err
	}
	_, err = s.pool.Exec(ctx, `UPDATE queries.accounts SET last_used_at = now() WHERE id = $1 AND last_used_at < now() - interval '1 day'`, a.ID)
	return a, err
}

// DeleteSession signs one session out.
func (s *Store) DeleteSession(ctx context.Context, tokenHash []byte) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM queries.sessions WHERE token_hash = $1`, tokenHash)
	return err
}

// SetPassword changes the password and ends every session.
func (s *Store) SetPassword(ctx context.Context, accountID int64, passwordHash string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, `UPDATE queries.accounts SET password_hash = $2 WHERE id = $1`, accountID, passwordHash); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM queries.sessions WHERE account_id = $1`, accountID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// DeleteAccount removes an account and its sessions; its queries are unlinked.
func (s *Store) DeleteAccount(ctx context.Context, accountID int64) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM queries.accounts WHERE id = $1`, accountID)
	return err
}

// ClaimQuery adds a query to an account. It returns ErrNotFound if the query
// does not exist or already belongs to another account.
func (s *Store) ClaimQuery(ctx context.Context, accountID int64, queryID string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE queries.queries SET account_id = $1
		WHERE id = $2 AND (account_id IS NULL OR account_id = $1)`, accountID, queryID)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// AccountQueries lists an account's queries, newest first. before is the id of
// the last query of the previous page, or empty.
func (s *Store) AccountQueries(ctx context.Context, accountID int64, before string, limit int) ([]QuerySummary, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT q.id, q.created_at, left(q.body, 120),
			COALESCE((SELECT r.sender = 'owner' FROM queries.replies r
				WHERE r.query_id = q.id AND NOT r.hidden ORDER BY r.id DESC LIMIT 1), false)
		FROM queries.queries q
		WHERE q.account_id = $1 AND ($2 = '' OR (q.created_at, q.id) <
			(SELECT b.created_at, b.id FROM queries.queries b WHERE b.id = $2 AND b.account_id = $1))
		ORDER BY q.created_at DESC, q.id DESC LIMIT $3`, accountID, before, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QuerySummary
	for rows.Next() {
		var q QuerySummary
		if err := rows.Scan(&q.ID, &q.CreatedAt, &q.Preview, &q.Replied); err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, rows.Err()
}

// PurgeAccounts removes expired sessions and accounts unused for 12 months.
func (s *Store) PurgeAccounts(ctx context.Context) error {
	if _, err := s.pool.Exec(ctx, `DELETE FROM queries.sessions WHERE expires_at <= now()`); err != nil {
		return err
	}
	_, err := s.pool.Exec(ctx, `DELETE FROM queries.accounts WHERE last_used_at < now() - interval '12 months'`)
	return err
}
