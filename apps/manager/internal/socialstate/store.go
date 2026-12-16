// Package socialstate owns the disposable, encrypted grant ledger shared by
// public replicas. Never restore this ledger from a control-plane snapshot.
package socialstate

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/url"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
	"supabase-manager/apps/manager/internal/secrets"
)

type Store struct {
	db     *sql.DB
	cipher *secrets.Cipher
	now    func() time.Time
}

func Open(path string, cipher *secrets.Cipher) (*Store, error) {
	if !filepath.IsAbs(path) || cipher == nil {
		return nil, errors.New("invalid grant store settings")
	}
	uri := url.URL{Scheme: "file", Path: path}
	db, err := sql.Open("sqlite", uri.String()+"?_pragma=busy_timeout(1500)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS grants (
 digest TEXT PRIMARY KEY, scope TEXT NOT NULL, expires INTEGER NOT NULL,
 nonce BLOB NOT NULL,ciphertext BLOB NOT NULL
 ) STRICT;
 CREATE INDEX IF NOT EXISTS grant_expiry ON grants(expires);
 CREATE INDEX IF NOT EXISTS grant_scope ON grants(scope);`)
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db, cipher, time.Now}, nil
}

func (s *Store) Close() error                   { return s.db.Close() }
func (s *Store) Ready(ctx context.Context) bool { return s.db.PingContext(ctx) == nil }
func digest(key string) string {
	hash := sha256.Sum256([]byte(key))
	return hex.EncodeToString(hash[:])
}
func (s *Store) Sweep(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM grants WHERE expires<=?", s.now().UnixMilli())
	return err
}
func (s *Store) Issue(ctx context.Context, scope, value string, ttl time.Duration) (string, error) {
	key := rand.Text()
	hash := digest(key)
	e, err := s.cipher.Encrypt(scope, "grant:"+hash, []byte(value))
	if err != nil {
		return "", err
	}
	if err = s.Sweep(ctx); err != nil {
		return "", err
	}
	result, err := s.db.ExecContext(ctx, `INSERT INTO grants(digest,scope,expires,nonce,ciphertext)
 SELECT ?,?,?,?,? WHERE (SELECT count(*) FROM grants)<10000 AND (SELECT count(*) FROM grants WHERE scope=?)<2500`,
		hash, scope, s.now().Add(ttl).UnixMilli(), e.Nonce, e.Ciphertext, scope)
	if err != nil {
		return "", err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		return "", err
	}
	return key, nil
}

func (s *Store) Take(ctx context.Context, scope, key string) (string, error) {
	hash := digest(key)
	e := secrets.Envelope{Version: 1}
	// Check expiry and consume in a single write. Release plaintext only after
	// the transaction commits, even if a second connection races this request.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	err = tx.QueryRowContext(ctx, `DELETE FROM grants WHERE digest=? AND scope=? AND expires>? RETURNING nonce,ciphertext`, hash, scope, s.now().UnixMilli()).Scan(&e.Nonce, &e.Ciphertext)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if err = tx.Commit(); err != nil {
		return "", err
	}
	value, err := s.cipher.Decrypt(scope, "grant:"+hash, e)
	return string(value), err
}
