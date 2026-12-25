package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

type cacheLock struct {
	mu   sync.Mutex
	refs int
}
type Service struct {
	c          Config
	s          *Store
	engine     Engine
	client     *http.Client
	files      sync.RWMutex
	cacheMu    sync.Mutex
	cacheLocks map[string]*cacheLock
	gplay      gplaySession
	wake       chan struct{}
}

func newService(c Config, s *Store, e Engine, client *http.Client) (*Service, error) {
	for _, p := range []string{"jobs", "cache", "work", "tmp"} {
		if err := os.MkdirAll(filepath.Join(c.DataDir, p), 0700); err != nil {
			return nil, err
		}
	}
	return &Service{c: c, s: s, engine: e, client: client, cacheLocks: map[string]*cacheLock{}, wake: make(chan struct{}, 1)}, nil
}

func (a *Service) lockCache(key string) func() {
	a.cacheMu.Lock()
	l := a.cacheLocks[key]
	if l == nil {
		l = &cacheLock{}
		a.cacheLocks[key] = l
	}
	l.refs++
	a.cacheMu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		a.cacheMu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(a.cacheLocks, key)
		}
		a.cacheMu.Unlock()
	}
}

func (a *Service) cached(ctx context.Context, in Input, family, version string) (string, string, error) {
	key := hashJSON(struct {
		Input           Input
		Family, Version string
	}{in, family, version})
	unlock := a.lockCache(key)
	defer unlock()
	path := filepath.Join(a.c.DataDir, "cache", key)
	var digest string
	err := a.s.db.QueryRowContext(ctx, `SELECT digest FROM cache WHERE key=?`, key).Scan(&digest)
	if err == nil {
		actual, _, readErr := fileDigest(path)
		if readErr == nil && actual == digest {
			_, err = a.s.db.ExecContext(ctx, `UPDATE cache SET last_used_at=? WHERE key=?`, time.Now().Unix(), key)
			return path, digest, err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return "", "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, in.URL, nil)
	if err != nil {
		return "", "", errors.New("invalid download request")
	}
	req.Header.Set("User-Agent", "morpha-server/1")
	resp, err := a.client.Do(req)
	if err != nil {
		return "", "", errors.New("input download failed (destination must resolve to public addresses; check connectivity/proxy)")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("input download returned HTTP %d", resp.StatusCode)
	}
	f, err := os.CreateTemp(filepath.Join(a.c.DataDir, "tmp"), "download-")
	if err != nil {
		return "", "", err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), resp.Body)
	if err != nil {
		return "", "", errors.New("input download interrupted or storage exhausted")
	}
	if n == 0 {
		return "", "", errors.New("downloaded input is empty")
	}
	digest = hex.EncodeToString(h.Sum(nil))
	if in.SHA256 != "" && digest != in.SHA256 {
		return "", "", errors.New("downloaded input SHA-256 does not match the request")
	}
	if err = f.Sync(); err != nil {
		return "", "", err
	}
	if err = f.Close(); err != nil {
		return "", "", err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return "", "", err
	}
	now := time.Now().Unix()
	_, err = a.s.db.ExecContext(ctx, `INSERT INTO cache(key,family,version,digest,created_at,last_used_at) VALUES(?,?,?,?,?,?) ON CONFLICT(key) DO UPDATE SET digest=excluded.digest,last_used_at=excluded.last_used_at`, key, family, version, digest, time.Now().UnixNano(), now)
	if err != nil {
		os.Remove(path)
		return "", "", err
	}
	return path, digest, nil
}

func (a *Service) evictCached(in Input, family, version string) {
	key := hashJSON(struct {
		Input           Input
		Family, Version string
	}{in, family, version})
	unlock := a.lockCache(key)
	defer unlock()
	_ = os.Remove(filepath.Join(a.c.DataDir, "cache", key))
	_, _ = a.s.db.Exec(`DELETE FROM cache WHERE key=?`, key)
}

func (a *Service) startup() error {
	// The process lock is held before removing only our abandoned scratch files.
	for _, name := range []string{"work", "tmp"} {
		dir := filepath.Join(a.c.DataDir, name)
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err = os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
				return err
			}
		}
	}
	if err := a.s.recover(); err != nil {
		return err
	}
	// A crash can occur between filesystem publication and the database commit.
	entries, err := os.ReadDir(filepath.Join(a.c.DataDir, "jobs"))
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !idRE.MatchString(entry.Name()) {
			continue
		}
		j, err := a.s.get(context.Background(), entry.Name())
		if errors.Is(err, sql.ErrNoRows) {
			if err = os.RemoveAll(filepath.Join(a.c.DataDir, "jobs", entry.Name())); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		// Clean up any leftover intermediate signing files from an interrupted run.
		for _, tempName := range []string{"unsigned.apk", "signed.tmp.apk"} {
			if err = os.Remove(filepath.Join(a.c.DataDir, "jobs", j.ID, tempName)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		if j.Status == "succeeded" {
			f, err := regularFile(filepath.Join(a.c.DataDir, "jobs", j.ID, "result.apk"))
			if err == nil {
				f.Close()
			} else {
				if err = a.s.finish(j.ID, "expired", "stored APK is missing", nil); err != nil {
					return err
				}
				_ = os.RemoveAll(filepath.Join(a.c.DataDir, "jobs", j.ID))
			}
		} else {
			if err = os.Remove(filepath.Join(a.c.DataDir, "jobs", j.ID, "result.apk")); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	// Also cover a whole missing job directory, not only missing files within
	// directories that were present in the filesystem scan above.
	rows, err := a.s.db.Query(`SELECT id FROM jobs WHERE status='succeeded'`)
	if err != nil {
		return err
	}
	var successful []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		successful = append(successful, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, id := range successful {
		f, readErr := regularFile(filepath.Join(a.c.DataDir, "jobs", id, "result.apk"))
		if readErr == nil {
			f.Close()
			continue
		}
		if err = a.s.finish(id, "expired", "stored APK is missing", nil); err != nil {
			return err
		}
		_ = os.RemoveAll(filepath.Join(a.c.DataDir, "jobs", id))
	}
	entries, err = os.ReadDir(filepath.Join(a.c.DataDir, "cache"))
	if err != nil {
		return err
	}
	for _, entry := range entries {
		var count int
		if err = a.s.db.QueryRow(`SELECT count(*) FROM cache WHERE key=?`, entry.Name()).Scan(&count); err != nil {
			return err
		}
		if count == 0 {
			if err = os.Remove(filepath.Join(a.c.DataDir, "cache", entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

func (a *Service) run(ctx context.Context) *sync.WaitGroup {
	wg := &sync.WaitGroup{}
	for i := 0; i < a.c.MaxParallelBuilds; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			timer := time.NewTicker(time.Second)
			defer timer.Stop()
			for {
				if ctx.Err() != nil {
					return
				}
				j, err := a.s.claim(ctx)
				if err == nil {
					a.build(ctx, j)
					continue
				}
				if !errors.Is(err, sql.ErrNoRows) && ctx.Err() == nil {
					slog.Error("claim build", "error", err)
				}
				select {
				case <-ctx.Done():
					return
				case <-a.wake:
				case <-timer.C:
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(time.Duration(a.c.CleanupIntervalSec) * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := a.cleanup(time.Now()); err != nil {
					slog.Error("retention cleanup", "error", err)
				}
			}
		}
	}()
	return wg
}

func (a *Service) build(ctx context.Context, j Job) {
	a.files.RLock()
	defer a.files.RUnlock()
	work := filepath.Join(a.c.DataDir, "work", j.ID)
	jobDir := filepath.Join(a.c.DataDir, "jobs", j.ID)
	var result *BuildResult
	err := func() error {
		if err := os.MkdirAll(work, 0700); err != nil {
			return err
		}
		defer os.RemoveAll(work)
		if err := os.MkdirAll(jobDir, 0700); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Join(work, "tmp"), 0700); err != nil {
			return err
		}
		logFile, err := os.OpenFile(filepath.Join(jobDir, "build.log"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		defer logFile.Close()
		log := newCappedLog(logFile, a.c.MaxLogBytes)
		defer func() {
			log.Flush()
			_ = logFile.Sync()
		}()
		fmt.Fprintf(log, "Build %s, attempt %d\n", j.ID, j.Attempts)
		// Bound downloads + cert verification so a stalled upstream CDN cannot permanently leak a worker slot.
		dlTimeout := time.Duration(a.c.BuildTimeoutSecs) * time.Second
		if dlTimeout < 10*time.Minute {
			dlTimeout = 10 * time.Minute
		}
		dlCtx, stopDL := context.WithTimeout(ctx, dlTimeout)
		defer stopDL()
		if err = a.s.stage(j.ID, "downloading_apk"); err != nil {
			return err
		}
		path, digest, resolvedVersion, err := a.resolveAndCacheAPK(dlCtx, j.Request, log)
		if err != nil {
			fmt.Fprintf(log, "\nBuild failed: %v\n", err)
			_ = logFile.Sync()
			return err
		}
		effectiveReq := j.Request
		effectiveReq.Version = resolvedVersion
		if resolvedVersion != j.Request.Version {
			effectiveReq.VersionCode = 0
		}
		inputName := "input.apk"
		if isSplitAPKArchive(path) {
			inputName = "input.xapk"
		}
		if err = copyRegular(path, filepath.Join(work, inputName)); err != nil {
			fmt.Fprintf(log, "\nBuild failed: %v\n", err)
			_ = logFile.Sync()
			return err
		}
		inputs := []InputRecord{{Source: j.Request.PackageName, Version: resolvedVersion, SHA256: digest}}
		if err = a.s.stage(j.ID, "downloading_patches"); err != nil {
			return err
		}
		for i, b := range j.Request.Bundles {
			path, digest, err = a.cached(dlCtx, b.Input, "patches:"+b.Source, b.Version)
			if err != nil {
				fmt.Fprintf(log, "\nBuild failed: %v\n", err)
				_ = logFile.Sync()
				return err
			}
			if err = copyRegular(path, filepath.Join(work, "bundle-"+strconv.Itoa(i)+".mpp")); err != nil {
				fmt.Fprintf(log, "\nBuild failed: %v\n", err)
				_ = logFile.Sync()
				return err
			}
			inputs = append(inputs, InputRecord{Source: b.Source, Version: b.Version, SHA256: digest})
		}
		stopDL()
		buildCtx, cancel := context.WithTimeout(ctx, time.Duration(a.c.BuildTimeoutSecs)*time.Second)
		defer cancel()
		if err = a.s.stage(j.ID, "patching"); err != nil {
			return err
		}
		report, err := a.engine.Patch(buildCtx, work, effectiveReq, log)
		if err != nil {
			if errors.Is(buildCtx.Err(), context.DeadlineExceeded) {
				return errors.New("build exceeded its configured execution time")
			}
			return err
		}
		if err = validateReport(effectiveReq, report); err != nil {
			return err
		}
		// Copy after the worker exits, rejecting links and device files. The signer
		// operates on this private copy, outside the worker's writable mount.
		unsigned := filepath.Join(jobDir, "unsigned.apk")
		os.Remove(unsigned)
		if err = copyRegular(filepath.Join(work, "unsigned.apk"), unsigned); err != nil {
			return err
		}
		defer os.Remove(unsigned)
		if err = a.s.stage(j.ID, "signing"); err != nil {
			return err
		}
		signed := filepath.Join(jobDir, "signed.tmp.apk")
		os.Remove(signed)
		defer os.Remove(signed)
		if err = a.engine.Sign(buildCtx, unsigned, signed, log); err != nil {
			if errors.Is(buildCtx.Err(), context.DeadlineExceeded) {
				return errors.New("build exceeded its configured execution time")
			}
			return err
		}
		digest, size, err := fileDigest(signed)
		if err != nil {
			return err
		}
		if size == 0 {
			return errors.New("signer produced an empty APK")
		}
		file, err := regularFile(signed)
		if err != nil {
			return err
		}
		err = file.Sync()
		file.Close()
		if err != nil {
			return err
		}
		resultPath := filepath.Join(jobDir, "result.apk")
		if err = os.Rename(signed, resultPath); err != nil {
			return err
		}
		directory, err := os.Open(jobDir)
		if err != nil {
			return err
		}
		err = directory.Sync()
		directory.Close()
		if err != nil {
			return err
		}
		outputPackageName := report.PackageName
		if manifestPkg, pkgErr := readAPKPackageName(resultPath); pkgErr == nil && manifestPkg != "" {
			outputPackageName = manifestPkg
		}
		result = &BuildResult{PackageName: outputPackageName, Version: report.PackageVersion, SHA256: digest, Size: size, SigningCertificateSHA256: a.engine.Certificate(), Engine: a.engine.Identity(), AppliedPatches: sortedApplied(report), Inputs: inputs}
		return nil
	}()
	if ctx.Err() != nil {
		return
	} // interrupted work is recovered on the next startup
	status, message := "succeeded", ""
	if err != nil {
		status = "failed"
		message = err.Error()
		slog.Warn("build failed", "id", j.ID, "error", err)
	}
	if err = a.s.finish(j.ID, status, message, result); err != nil {
		slog.Error("persist build result", "id", j.ID, "error", err)
	}
}

func (a *Service) cleanup(now time.Time) error {
	// Never put new submissions/transfers behind an unbounded existing
	// download. Retry this sweep on the next tick if files are in use.
	if !a.files.TryLock() {
		return nil
	}
	defer a.files.Unlock()
	cutoff := now.Add(-time.Duration(a.c.ExpiryDays) * 24 * time.Hour).Unix()
	ids, err := a.s.expiredJobs(a.c.KeepVersions, cutoff)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err = a.s.db.Exec(`UPDATE jobs SET status='expired',stage='expired',updated_at=? WHERE id=?`, now.Unix(), id); err != nil {
			return err
		}
		if err = os.RemoveAll(filepath.Join(a.c.DataDir, "jobs", id)); err != nil {
			return err
		}
	}
	keys, err := a.s.expiredCache(a.c.KeepVersions, cutoff)
	if err != nil {
		return err
	}
	for _, key := range keys {
		if err = os.Remove(filepath.Join(a.c.DataDir, "cache", key)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if _, err = a.s.db.Exec(`DELETE FROM cache WHERE key=?`, key); err != nil {
			return err
		}
	}
	// Keep expired status available for another retention window, then prune its
	// metadata too. Inputs and logs never depend on a phone staying connected.
	_, err = a.s.db.Exec(`DELETE FROM jobs WHERE status='expired' AND updated_at<?`, cutoff)
	return err
}
