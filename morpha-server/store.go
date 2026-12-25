package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type Store struct {
	db  *sql.DB
	dir string
}

func openStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "morpha.db"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	var schemaVersion int
	if err = db.QueryRow(`PRAGMA user_version`).Scan(&schemaVersion); err != nil {
		db.Close()
		return nil, err
	}
	if schemaVersion > 1 {
		db.Close()
		return nil, errors.New("database schema is newer than this server; refusing to downgrade")
	}
	_, err = db.Exec(`PRAGMA journal_mode=WAL; PRAGMA busy_timeout=5000; PRAGMA foreign_keys=ON;
	CREATE TABLE IF NOT EXISTS tokens(name TEXT PRIMARY KEY, hash TEXT NOT NULL UNIQUE, source TEXT NOT NULL);
	CREATE TABLE IF NOT EXISTS jobs(
	 id TEXT PRIMARY KEY, fingerprint TEXT NOT NULL, family TEXT NOT NULL,
	 status TEXT NOT NULL, stage TEXT NOT NULL, request BLOB NOT NULL,
	 created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, last_fetch_at INTEGER NOT NULL,
	 attempts INTEGER NOT NULL DEFAULT 0, error TEXT NOT NULL DEFAULT '', result BLOB, completed_at INTEGER NOT NULL DEFAULT 0);
	CREATE UNIQUE INDEX IF NOT EXISTS reusable_job ON jobs(fingerprint) WHERE status IN ('queued','running','succeeded');
	CREATE INDEX IF NOT EXISTS queue_order ON jobs(status,created_at);
	CREATE INDEX IF NOT EXISTS history ON jobs(family,updated_at);
	CREATE TABLE IF NOT EXISTS cache(
	 key TEXT PRIMARY KEY, family TEXT NOT NULL, version TEXT NOT NULL, digest TEXT NOT NULL,
	 certs TEXT NOT NULL DEFAULT '',
	 created_at INTEGER NOT NULL, last_used_at INTEGER NOT NULL);
	CREATE TABLE IF NOT EXISTS package_signatures(
	 package_name TEXT PRIMARY KEY, cert_sha256 TEXT NOT NULL, first_seen_at INTEGER NOT NULL);
	PRAGMA user_version=1;`)
	if err != nil {
		db.Close()
		return nil, err
	}
	// Seamless upgrade for existing v1 databases created before the cache.certs column existed.
	_, _ = db.Exec(`ALTER TABLE cache ADD COLUMN certs TEXT NOT NULL DEFAULT ''`)
	if err := os.Chmod(filepath.Join(dir, "morpha.db"), 0600); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db, dir}, nil
}

func (s *Store) syncTokens(tokens map[string]string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`DELETE FROM tokens WHERE source='config'`); err != nil {
		return err
	}
	for name, secret := range tokens {
		_, err = tx.Exec(`INSERT INTO tokens(name,hash,source) VALUES(?,?,'config') ON CONFLICT(name) DO UPDATE SET hash=excluded.hash,source='config'`, name, hashBytes([]byte(secret)))
		if err != nil {
			return fmt.Errorf("configured token %q conflicts with another token", name)
		}
	}
	return tx.Commit()
}

func (s *Store) authorized(ctx context.Context, secret string) bool {
	if !validSecret(secret) {
		return false
	}
	var name string
	return s.db.QueryRowContext(ctx, `SELECT name FROM tokens WHERE hash=?`, hashBytes([]byte(secret))).Scan(&name) == nil
}

func (s *Store) addToken(name, secret string) error {
	if !validName.MatchString(name) || !validSecret(secret) {
		return errors.New("invalid token name or secret (minimum 32 characters)")
	}
	result, err := s.db.Exec(`INSERT INTO tokens(name,hash,source) VALUES(?,?,'cli') ON CONFLICT(name) DO UPDATE SET hash=excluded.hash WHERE tokens.source='cli'`, name, hashBytes([]byte(secret)))
	if err != nil {
		return errors.New("token secret is already in use")
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		return errors.New("token is managed in configuration; edit its configuration entry")
	}
	return err
}

func (s *Store) revokeToken(name string) error {
	r, err := s.db.Exec(`DELETE FROM tokens WHERE name=? AND source='cli'`, name)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err == nil && n == 0 {
		return errors.New("token not found or managed in configuration")
	}
	return err
}

const jobCols = `id,status,stage,request,created_at,updated_at,last_fetch_at,attempts,error,result`

type scanner interface{ Scan(...any) error }

func scanJob(row scanner) (Job, error) {
	var j Job
	var request, result []byte
	err := row.Scan(&j.ID, &j.Status, &j.Stage, &request, &j.CreatedAt, &j.UpdatedAt, &j.LastFetchAt, &j.Attempts, &j.Error, &result)
	if err != nil {
		return j, err
	}
	if err = json.Unmarshal(request, &j.Request); err != nil {
		return j, err
	}
	j.Result = result
	return j, nil
}

func (s *Store) submit(ctx context.Context, r BuildRequest, engine string) (Job, bool, error) {
	now, id := time.Now().Unix(), randomID()
	b, err := json.Marshal(r)
	if err != nil {
		return Job{}, false, err
	}
	fingerprint := hashJSON(struct {
		Request BuildRequest
		Engine  string
	}{r, engine})
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, false, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `INSERT INTO jobs(id,fingerprint,family,status,stage,request,created_at,updated_at,last_fetch_at) VALUES(?,?,?,'queued','queued',?,?,?,?) ON CONFLICT DO NOTHING`, id, fingerprint, r.family(), b, now, now, now)
	if err != nil {
		return Job{}, false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return Job{}, false, err
	}
	j, err := scanJob(tx.QueryRowContext(ctx, `SELECT `+jobCols+` FROM jobs WHERE fingerprint=? AND status IN ('queued','running','succeeded')`, fingerprint))
	if err != nil {
		return Job{}, false, err
	}
	if err = tx.Commit(); err != nil {
		return Job{}, false, err
	}
	return j, n == 0, nil
}

func (s *Store) get(ctx context.Context, id string) (Job, error) {
	return scanJob(s.db.QueryRowContext(ctx, `SELECT `+jobCols+` FROM jobs WHERE id=?`, id))
}
func (s *Store) list(ctx context.Context, before string, limit int) ([]Job, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if before == "" {
		rows, err = s.db.QueryContext(ctx, `SELECT `+jobCols+` FROM jobs ORDER BY created_at DESC,id DESC LIMIT ?`, limit)
	} else {
		var beforeCreated int64
		if err = s.db.QueryRowContext(ctx, `SELECT created_at FROM jobs WHERE id=?`, before).Scan(&beforeCreated); err != nil {
			return nil, err
		}
		rows, err = s.db.QueryContext(ctx, `SELECT `+jobCols+` FROM jobs WHERE (created_at,id)<(?,?) ORDER BY created_at DESC,id DESC LIMIT ?`, beforeCreated, before, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	jobs := []Job{}
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, j)
	}
	return jobs, rows.Err()
}
func (s *Store) recover() error {
	_, err := s.db.Exec(`UPDATE jobs SET status='queued',stage='queued',error='',updated_at=? WHERE status='running'`, time.Now().Unix())
	return err
}
func (s *Store) claim(ctx context.Context) (Job, error) {
	return scanJob(s.db.QueryRowContext(ctx, `UPDATE jobs SET status='running',stage='starting',attempts=attempts+1,updated_at=? WHERE id=(SELECT id FROM jobs WHERE status='queued' ORDER BY created_at,id LIMIT 1) RETURNING `+jobCols, time.Now().Unix()))
}
func (s *Store) stage(id, stage string) error {
	_, err := s.db.Exec(`UPDATE jobs SET stage=?,updated_at=? WHERE id=?`, stage, time.Now().Unix(), id)
	return err
}
func (s *Store) finish(id, status, message string, result any) error {
	var b []byte
	if result != nil {
		var err error
		b, err = json.Marshal(result)
		if err != nil {
			return err
		}
	}
	now := time.Now().Unix()
	_, err := s.db.Exec(`UPDATE jobs SET status=?,stage=?,error=?,result=?,updated_at=?,last_fetch_at=?,completed_at=? WHERE id=?`, status, status, message, b, now, now, time.Now().UnixNano(), id)
	return err
}
func (s *Store) fetched(id string) error {
	_, err := s.db.Exec(`UPDATE jobs SET last_fetch_at=? WHERE id=?`, time.Now().Unix(), id)
	return err
}

// checkOrPinSignature enforces TOFU for a package's upstream signing certificate(s).
// Multiple verified certificates from a V3.1-rotated signing chain are stored comma-separated
// so both legacy splits/fallback versions and future rotated releases remain trusted.
// Returns (true, pinnedCert, nil) if newly pinned, (false, matchedCert, nil) if matched existing pin, or an error on mismatch.
func (s *Store) checkOrPinSignature(ctx context.Context, pkg string, certs []string) (bool, string, error) {
	normalized := make([]string, 0, len(certs))
	seen := make(map[string]bool, len(certs))
	for _, c := range certs {
		c = strings.TrimSpace(strings.ToLower(c))
		if c != "" && !seen[c] {
			seen[c] = true
			normalized = append(normalized, c)
		}
	}
	if len(normalized) == 0 {
		return false, "", errors.New("no signing certificates provided")
	}
	matchAndUnion := func(existing string) (matched string, updated string, ok bool) {
		existingList := make([]string, 0, 2)
		existingSet := make(map[string]bool, 2)
		for _, part := range strings.Split(existing, ",") {
			part = strings.TrimSpace(strings.ToLower(part))
			if part != "" && !existingSet[part] {
				existingSet[part] = true
				existingList = append(existingList, part)
			}
		}
		for _, c := range normalized {
			if existingSet[c] {
				matched = c
				break
			}
		}
		if matched == "" {
			return "", "", false
		}
		added := false
		for _, c := range normalized {
			if !existingSet[c] {
				existingSet[c] = true
				existingList = append(existingList, c)
				added = true
			}
		}
		if added {
			updated = strings.Join(existingList, ",")
		}
		return matched, updated, true
	}
	var existing string
	err := s.db.QueryRowContext(ctx, `SELECT cert_sha256 FROM package_signatures WHERE package_name=?`, pkg).Scan(&existing)
	if err == nil {
		matched, updated, ok := matchAndUnion(existing)
		if !ok {
			return false, "", fmt.Errorf("stock APK signing certificate %s does not match previously pinned certificate %s for %s", normalized[0], existing, pkg)
		}
		if updated != "" {
			_, _ = s.db.ExecContext(ctx, `UPDATE package_signatures SET cert_sha256=? WHERE package_name=?`, updated, pkg)
		}
		return false, matched, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, "", err
	}
	pinValue := strings.Join(normalized, ",")
	res, err := s.db.ExecContext(ctx, `INSERT INTO package_signatures(package_name,cert_sha256,first_seen_at) VALUES(?,?,?) ON CONFLICT(package_name) DO NOTHING`, pkg, pinValue, time.Now().Unix())
	if err != nil {
		return false, "", err
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		return true, normalized[0], nil
	}
	// Concurrent writer pinned it first; verify against what they pinned.
	if err = s.db.QueryRowContext(ctx, `SELECT cert_sha256 FROM package_signatures WHERE package_name=?`, pkg).Scan(&existing); err != nil {
		return false, "", err
	}
	matched, updated, ok := matchAndUnion(existing)
	if !ok {
		return false, "", fmt.Errorf("stock APK signing certificate %s does not match previously pinned certificate %s for %s", normalized[0], existing, pkg)
	}
	if updated != "" {
		_, _ = s.db.ExecContext(ctx, `UPDATE package_signatures SET cert_sha256=? WHERE package_name=?`, updated, pkg)
	}
	return false, matched, nil
}

// File deletion is coordinated by Service.files, never by SQLite alone.
func (s *Store) expiredJobs(keep int, cutoff int64) ([]string, error) {
	rows, err := s.db.Query(`SELECT id FROM (
	 SELECT id,status,last_fetch_at,updated_at,
	 ROW_NUMBER() OVER(PARTITION BY family,status ORDER BY completed_at DESC,id DESC) AS rank FROM jobs
	) WHERE (status='succeeded' AND (rank>? OR last_fetch_at<?)) OR (status='failed' AND last_fetch_at<?)`, keep, cutoff, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Store) expiredCache(keep int, cutoff int64) ([]string, error) {
	rows, err := s.db.Query(`WITH versions AS (
	 SELECT family,version,MAX(created_at) AS newest FROM cache GROUP BY family,version
	), ranked AS (
	 SELECT family,version,ROW_NUMBER() OVER(PARTITION BY family ORDER BY newest DESC,version DESC) AS rank FROM versions
	) SELECT c.key FROM cache c JOIN ranked r ON c.family=r.family AND c.version=r.version WHERE r.rank>? OR c.last_used_at<?`, keep, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := []string{}
	for rows.Next() {
		var key string
		if err = rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}
