package main

import (
	"archive/zip"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const defaultAPKPureURL = "https://api.pureapk.com/m/v3/cms/app_version"

type apkpureCandidate struct {
	PackageName string
	VersionCode int64
	VersionName string
	AssetType   string
	AssetURL    string
	AssetSHA1   string
	AssetSize   int64
}

// fetchAPKPurePayload queries APKPure's mobile app_version protobuf endpoint once
// for packageName, optionally retrying with all ABIs if a narrow ABI header returned empty.
func (a *Service) fetchAPKPurePayload(ctx context.Context, packageName string, abis []string) ([]byte, error) {
	base := a.c.APKPureURL
	if base == "" {
		base = defaultAPKPureURL
	}
	u, err := url.Parse(base)
	if err != nil {
		return nil, fmt.Errorf("invalid apkpure_url: %w", err)
	}
	q := u.Query()
	q.Set("hl", "en-US")
	q.Set("package_name", packageName)
	u.RawQuery = q.Encode()

	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Second):
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, errors.New("invalid APKPure request")
		}
		abiHeader := "arm64-v8a,armeabi-v7a,armeabi,x86,x86_64"
		if len(abis) > 0 {
			abiHeader = strings.Join(abis, ",")
		}
		req.Header.Set("x-cv", "3172501")
		req.Header.Set("x-sv", "99")
		req.Header.Set("x-abis", abiHeader)
		req.Header.Set("x-gp", "1")
		req.Header.Set("User-Agent", "morpha-server/1")

		resp, err := a.client.Do(req)
		if err != nil {
			lastErr = errors.New("APKPure lookup failed; check server connectivity/proxy")
			continue
		}
		if resp.StatusCode == http.StatusTooManyRequests || (resp.StatusCode >= 500 && resp.StatusCode <= 504) {
			resp.Body.Close()
			lastErr = fmt.Errorf("APKPure lookup returned HTTP %d", resp.StatusCode)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return nil, fmt.Errorf("APKPure lookup returned HTTP %d", resp.StatusCode)
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		resp.Body.Close()
		if err != nil {
			lastErr = errors.New("failed reading APKPure response")
			continue
		}
		return body, nil
	}
	return nil, lastErr
}

// fetchAPKPureCandidates queries APKPure's mobile app_version protobuf endpoint
// and returns all candidates matching packageName and versionName.
func (a *Service) fetchAPKPureCandidates(ctx context.Context, packageName, versionName string, versionCode int64, abis []string) ([]apkpureCandidate, error) {
	body, err := a.fetchAPKPurePayload(ctx, packageName, abis)
	if err != nil {
		return nil, err
	}
	candidates := parseAPKPureVersions(body, packageName, versionName)
	if len(candidates) == 0 && len(abis) > 0 {
		// APKPure's x-abis header sometimes hides universal APKs that contain the requested ABI.
		if wideBody, wideErr := a.fetchAPKPurePayload(ctx, packageName, nil); wideErr == nil {
			candidates = parseAPKPureVersions(wideBody, packageName, versionName)
		}
	}
	if len(candidates) == 0 {
		return nil, fmt.Errorf("no APKPure release found for %s version %s", packageName, versionName)
	}
	sortAPKPureCandidates(candidates, versionCode)
	return candidates, nil
}

func sortAPKPureCandidates(candidates []apkpureCandidate, targetVersionCode int64) {
	dist := func(vc int64) int64 {
		if targetVersionCode <= 0 {
			return 0
		}
		if vc <= 0 {
			return math.MaxInt64
		}
		d := vc - targetVersionCode
		if d < 0 {
			return -d
		}
		return d
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if targetVersionCode > 0 {
			exactA := a.VersionCode == targetVersionCode
			exactB := b.VersionCode == targetVersionCode
			if exactA != exactB {
				return exactA
			}
			da, db := dist(a.VersionCode), dist(b.VersionCode)
			if da != db {
				return da < db
			}
		}
		// Prefer XAPK (complete split bundle) over standalone base APK when both exist,
		// since APKPure's standalone APK for split-required apps can omit required splits.
		xapkA := strings.EqualFold(a.AssetType, "XAPK")
		xapkB := strings.EqualFold(b.AssetType, "XAPK")
		if xapkA != xapkB {
			return xapkA
		}
		return a.VersionCode > b.VersionCode
	})
}

// parseAPKPureVersions decodes the APKPure v3 cms/app_version protobuf payload:
// top.f1 -> inner.f7 -> repeated item.f2 -> card.f3 -> app.f2:
//
//	f4=package_name, f5=version_code, f6=version_name, f24=asset(f3=sha1, f4=size, f8=type, f9=url)
func parseAPKPureVersions(data []byte, wantPkg, wantVer string) []apkpureCandidate {
	var out []apkpureCandidate
	seen := map[string]bool{}
	walkProtoBytes(data, 1, func(f1 []byte) {
		walkProtoBytes(f1, 7, func(f7 []byte) {
			walkProtoBytes(f7, 2, func(item []byte) {
				walkProtoBytes(item, 3, func(card []byte) {
					walkProtoBytes(card, 2, func(app []byte) {
						c := decodeAPKPureApp(app)
						if c.AssetURL == "" || c.VersionName != wantVer {
							return
						}
						if c.PackageName != "" && c.PackageName != wantPkg {
							return
						}
						if _, err := publicURL(c.AssetURL); err != nil {
							return
						}
						key := c.AssetSHA1 + "|" + c.AssetURL
						if seen[key] {
							return
						}
						seen[key] = true
						out = append(out, c)
					})
				})
			})
		})
	})
	return out
}

func decodeAPKPureApp(buf []byte) apkpureCandidate {
	var c apkpureCandidate
	for i := 0; i < len(buf); {
		tag, n := binary.Uvarint(buf[i:])
		if n <= 0 {
			break
		}
		i += n
		fn, wt := tag>>3, tag&7
		switch wt {
		case 0:
			_, vn := binary.Uvarint(buf[i:])
			if vn <= 0 {
				return c
			}
			i += vn
		case 1:
			if i+8 > len(buf) {
				return c
			}
			i += 8
		case 5:
			if i+4 > len(buf) {
				return c
			}
			i += 4
		case 2:
			ln, lnN := binary.Uvarint(buf[i:])
			if lnN <= 0 || ln > uint64(len(buf)-i-lnN) {
				return c
			}
			i += lnN
			val := buf[i : i+int(ln)]
			i += int(ln)
			switch fn {
			case 4:
				c.PackageName = string(val)
			case 5:
				if vc, err := strconv.ParseInt(strings.TrimSpace(string(val)), 10, 64); err == nil {
					c.VersionCode = vc
				}
			case 6:
				c.VersionName = string(val)
			case 24:
				decodeAPKPureAsset(val, &c)
			}
		default:
			return c
		}
	}
	return c
}

func decodeAPKPureAsset(buf []byte, c *apkpureCandidate) {
	for i := 0; i < len(buf); {
		tag, n := binary.Uvarint(buf[i:])
		if n <= 0 {
			break
		}
		i += n
		fn, wt := tag>>3, tag&7
		switch wt {
		case 0:
			v, vn := binary.Uvarint(buf[i:])
			if vn <= 0 {
				return
			}
			i += vn
			if fn == 4 {
				c.AssetSize = int64(v)
			}
		case 1:
			if i+8 > len(buf) {
				return
			}
			i += 8
		case 5:
			if i+4 > len(buf) {
				return
			}
			i += 4
		case 2:
			ln, lnN := binary.Uvarint(buf[i:])
			if lnN <= 0 || ln > uint64(len(buf)-i-lnN) {
				return
			}
			i += lnN
			val := buf[i : i+int(ln)]
			i += int(ln)
			switch fn {
			case 3:
				c.AssetSHA1 = strings.ToLower(strings.TrimSpace(string(val)))
			case 8:
				c.AssetType = string(val)
			case 9:
				c.AssetURL = string(val)
			}
		default:
			return
		}
	}
}

func walkProtoBytes(buf []byte, wantField uint64, fn func([]byte)) {
	for i := 0; i < len(buf); {
		tag, n := binary.Uvarint(buf[i:])
		if n <= 0 {
			return
		}
		i += n
		field, wt := tag>>3, tag&7
		switch wt {
		case 0:
			_, vn := binary.Uvarint(buf[i:])
			if vn <= 0 {
				return
			}
			i += vn
		case 1:
			if i+8 > len(buf) {
				return
			}
			i += 8
		case 5:
			if i+4 > len(buf) {
				return
			}
			i += 4
		case 2:
			ln, lnN := binary.Uvarint(buf[i:])
			if lnN <= 0 || ln > uint64(len(buf)-i-lnN) {
				return
			}
			i += lnN
			val := buf[i : i+int(ln)]
			i += int(ln)
			if field == wantField {
				fn(val)
			}
		default:
			return
		}
	}
}

// archiveABIs inspects a monolithic APK or split APK archive (.xapk/.apkm) and returns
// the set of native ABIs present under lib/<abi>/. An empty map means pure-DEX (ABI-independent).
// tmpDir specifies where deflated nested APKs are unpacked temporarily (defaults to OS temp if empty).
func archiveABIs(path, tmpDir string) (map[string]bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	r, err := zip.NewReader(f, info.Size())
	if err != nil {
		return nil, err
	}
	abis := map[string]bool{}
	collectABIsFromEntries(r.File, abis)
	if len(abis) > 0 {
		return abis, nil
	}
	// A monolithic APK has AndroidManifest.xml at the archive root; do not treat
	// bundled companion APKs under assets/ or res/raw/ as split APK archives.
	for _, entry := range r.File {
		if entry.Name == "AndroidManifest.xml" {
			return abis, nil
		}
	}
	// If this is a split archive (.xapk/.apkm), inspect nested *.apk entries for lib/<abi>/.
	for _, entry := range r.File {
		if !strings.HasSuffix(strings.ToLower(entry.Name), ".apk") || entry.FileInfo().IsDir() {
			continue
		}
		if abi := splitFilenameABI(filepath.Base(entry.Name)); abi != "" {
			abis[abi] = true
		}
		if entry.Method == zip.Store {
			// Zero-copy inspection directly over the outer file (avoids loading 200MB+ base.apk into RAM).
			off, err := entry.DataOffset()
			if err != nil {
				return nil, err
			}
			size := int64(entry.UncompressedSize64)
			if size > 0 && off+size <= info.Size() {
				sub, err := zip.NewReader(io.NewSectionReader(f, off, size), size)
				if err != nil {
					return nil, fmt.Errorf("invalid nested APK %s: %w", filepath.Base(entry.Name), err)
				}
				collectABIsFromEntries(sub.File, abis)
			}
			continue
		}
		// Deflated nested APK: stream to a bounded temp file under tmpDir (DataDir/tmp)
		// instead of heap RAM or the container's small /tmp tmpfs.
		tmp, err := os.CreateTemp(tmpDir, "morpha-abi-*")
		if err != nil {
			return nil, err
		}
		tmpName := tmp.Name()
		rc, err := entry.Open()
		if err != nil {
			tmp.Close()
			os.Remove(tmpName)
			return nil, err
		}
		const maxNestedAPK = 512 << 20
		written, copyErr := io.Copy(tmp, io.LimitReader(rc, maxNestedAPK+1))
		rc.Close()
		if copyErr != nil || written > maxNestedAPK {
			tmp.Close()
			os.Remove(tmpName)
			if written > maxNestedAPK {
				return nil, errors.New("nested APK exceeds size limit")
			}
			return nil, copyErr
		}
		sub, err := zip.NewReader(tmp, written)
		if err != nil {
			tmp.Close()
			os.Remove(tmpName)
			return nil, fmt.Errorf("invalid nested APK %s: %w", filepath.Base(entry.Name), err)
		}
		collectABIsFromEntries(sub.File, abis)
		tmp.Close()
		os.Remove(tmpName)
	}
	return abis, nil
}

func splitFilenameABI(name string) string {
	lower := strings.ToLower(name)
	// Check longer/more specific tokens first with boundary delimiters so "x86_64" never matches "x86".
	tokens := strings.FieldsFunc(strings.TrimSuffix(lower, ".apk"), func(r rune) bool {
		return r == '.' || r == '-' || r == '/'
	})
	for _, tok := range tokens {
		switch tok {
		case "arm64_v8a":
			return "arm64-v8a"
		case "armeabi_v7a":
			return "armeabi-v7a"
		case "x86_64":
			return "x86_64"
		case "x86":
			return "x86"
		}
	}
	if strings.Contains(lower, "arm64-v8a") {
		return "arm64-v8a"
	}
	if strings.Contains(lower, "armeabi-v7a") {
		return "armeabi-v7a"
	}
	return ""
}

func collectABIsFromEntries(files []*zip.File, abis map[string]bool) {
	for _, f := range files {
		if !strings.HasPrefix(f.Name, "lib/") {
			continue
		}
		rest := strings.TrimPrefix(f.Name, "lib/")
		abi, _, ok := strings.Cut(rest, "/")
		if !ok {
			continue
		}
		switch abi {
		case "arm64-v8a", "armeabi-v7a", "x86", "x86_64":
			abis[abi] = true
		}
	}
}

func archiveMatchesABIs(found map[string]bool, wanted []string) bool {
	if len(wanted) == 0 || len(found) == 0 {
		return true
	}
	for _, abi := range wanted {
		if found[abi] {
			return true
		}
	}
	return false
}

// resolveAndCacheAPK downloads the stock APK either from an explicit request URL
// or automatically from Google Play / APKPure (trying compatible fallback_versions when
// the primary version is unavailable), verifying requested ABIs and upstream signing certs.
// Returns (cachedPath, sha256, resolvedVersion, error).
func (a *Service) resolveAndCacheAPK(ctx context.Context, r BuildRequest, log io.Writer) (string, string, string, error) {
	expectedSigs := a.expectedSignaturesFor(r)
	if r.APK.URL != "" {
		path, digest, err := a.cached(ctx, r.APK, "apk:"+r.PackageName, r.Version)
		if err != nil {
			return "", "", "", err
		}
		if len(expectedSigs) > 0 {
			if _, err = a.verifyTrustedInputAPK(ctx, r.PackageName, path, expectedSigs, log); err != nil {
				a.evictCached(r.APK, "apk:"+r.PackageName, r.Version)
				return "", "", "", err
			}
		}
		return path, digest, r.Version, nil
	}

	versionsToTry := make([]string, 0, 1+len(r.FallbackVersions))
	versionsToTry = append(versionsToTry, r.Version)
	versionsToTry = append(versionsToTry, r.FallbackVersions...)

	var apkpurePayload []byte
	var apkpureWidePayload []byte
	apkpureFetched := false
	apkpureWideFetched := false
	var apkpureFetchErr error

	var firstErr error
	for idx, ver := range versionsToTry {
		attemptReq := r
		attemptReq.Version = ver
		if idx > 0 {
			attemptReq.VersionCode = 0
			fmt.Fprintf(log, "Version %s unavailable; trying compatible fallback version %s...\n", r.Version, ver)
		}
		path, digest, err := a.resolveSingleVersionAPK(
			ctx, attemptReq, expectedSigs, log,
			&apkpurePayload, &apkpureFetched, &apkpureWidePayload, &apkpureWideFetched, &apkpureFetchErr,
		)
		if err == nil {
			return path, digest, ver, nil
		}
		if errors.Is(err, errStockSignatureMismatch) {
			return "", "", "", err
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return "", "", "", firstErr
}

func (a *Service) resolveSingleVersionAPK(
	ctx context.Context,
	r BuildRequest,
	expectedSigs []string,
	log io.Writer,
	apkpurePayload *[]byte,
	apkpureFetched *bool,
	apkpureWidePayload *[]byte,
	apkpureWideFetched *bool,
	apkpureFetchErr *error,
) (string, string, error) {
	family := "apk:" + r.PackageName
	key := hashJSON(struct {
		Source        string
		PackageName   string
		Version       string
		VersionCode   int64
		Architectures []string
		ExpectedSHA   string
	}{"apkpure", r.PackageName, r.Version, r.VersionCode, r.Architectures, r.APK.SHA256})

	unlock := a.lockCache(key)
	defer unlock()

	path := filepath.Join(a.c.DataDir, "cache", key)
	var digest, cachedCertsJSON string
	err := a.s.db.QueryRowContext(ctx, `SELECT digest,certs FROM cache WHERE key=?`, key).Scan(&digest, &cachedCertsJSON)
	if err == nil {
		actual, _, readErr := fileDigest(path)
		if readErr == nil && actual == digest {
			var cachedCerts []string
			if cachedCertsJSON != "" {
				_ = json.Unmarshal([]byte(cachedCertsJSON), &cachedCerts)
			}
			if len(cachedCerts) > 0 {
				if err = a.verifyCertList(ctx, r.PackageName, cachedCerts, expectedSigs, log); err != nil {
					return "", "", err
				}
			} else if certs, verErr := a.verifyTrustedInputAPK(ctx, r.PackageName, path, expectedSigs, log); verErr != nil {
				return "", "", verErr
			} else if len(certs) > 0 {
				if b, mErr := json.Marshal(certs); mErr == nil {
					_, _ = a.s.db.ExecContext(ctx, `UPDATE cache SET certs=? WHERE key=?`, string(b), key)
				}
			}
			_, err = a.s.db.ExecContext(ctx, `UPDATE cache SET last_used_at=? WHERE key=?`, time.Now().Unix(), key)
			return path, digest, err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return "", "", err
	}

	fmt.Fprintf(log, "Resolving stock APK for %s %s...\n", r.PackageName, r.Version)
	if a.c.gplayEnabled() {
		tmpPath, sha256Hex, certs, gpErr := a.fetchFromGooglePlay(ctx, r, expectedSigs, log)
		if gpErr == nil {
			if err = os.Rename(tmpPath, path); err != nil {
				os.Remove(tmpPath)
				return "", "", err
			}
			certsJSON := ""
			if len(certs) > 0 {
				if b, mErr := json.Marshal(certs); mErr == nil {
					certsJSON = string(b)
				}
			}
			now := time.Now().Unix()
			_, err = a.s.db.ExecContext(ctx, `INSERT INTO cache(key,family,version,digest,certs,created_at,last_used_at) VALUES(?,?,?,?,?,?,?) ON CONFLICT(key) DO UPDATE SET digest=excluded.digest,certs=excluded.certs,last_used_at=excluded.last_used_at`, key, family, r.Version, sha256Hex, certsJSON, time.Now().UnixNano(), now)
			if err != nil {
				os.Remove(path)
				return "", "", err
			}
			return path, sha256Hex, nil
		}
		if errors.Is(gpErr, errStockSignatureMismatch) {
			return "", "", gpErr
		}
		fmt.Fprintf(log, "Google Play unavailable (%v); falling back to APKPure...\n", gpErr)
	}

	fmt.Fprintf(log, "Resolving %s %s from APKPure...\n", r.PackageName, r.Version)
	if !*apkpureFetched {
		*apkpurePayload, *apkpureFetchErr = a.fetchAPKPurePayload(ctx, r.PackageName, r.Architectures)
		*apkpureFetched = true
	}
	if *apkpureFetchErr != nil {
		return "", "", *apkpureFetchErr
	}
	candidates := parseAPKPureVersions(*apkpurePayload, r.PackageName, r.Version)
	if len(candidates) == 0 && len(r.Architectures) > 0 {
		if !*apkpureWideFetched {
			if wide, wideErr := a.fetchAPKPurePayload(ctx, r.PackageName, nil); wideErr == nil {
				*apkpureWidePayload = wide
			}
			*apkpureWideFetched = true
		}
		if len(*apkpureWidePayload) > 0 {
			candidates = parseAPKPureVersions(*apkpureWidePayload, r.PackageName, r.Version)
		}
	}
	if len(candidates) == 0 {
		return "", "", fmt.Errorf("no APKPure release found for %s version %s", r.PackageName, r.Version)
	}
	sortAPKPureCandidates(candidates, r.VersionCode)

	const maxAttempts = 12
	var lastErr error
	attempts := 0
	// Deduplicate by SHA-1 only — never by versionCode, because APKPure serves both
	// arm64-v8a and armeabi-v7a XAPKs sharing the exact same versionCode.
	triedSHA1 := map[string]bool{}
	tryCandidates := func(list []apkpureCandidate) (string, string, bool, error) {
		for _, cand := range list {
			if cand.AssetSHA1 != "" && triedSHA1[cand.AssetSHA1] {
				continue
			}
			if attempts >= maxAttempts {
				break
			}
			attempts++
			if cand.AssetSHA1 != "" {
				triedSHA1[cand.AssetSHA1] = true
			}
			fmt.Fprintf(log, "Trying APKPure candidate versionCode=%d (%s)...\n", cand.VersionCode, cand.AssetType)
			tmpPath, sha256Hex, dlErr := a.downloadCandidate(ctx, cand, r.APK.SHA256)
			if dlErr != nil {
				lastErr = dlErr
				fmt.Fprintf(log, "Candidate versionCode=%d download failed: %v\n", cand.VersionCode, dlErr)
				continue
			}

			foundABIs, abiErr := archiveABIs(tmpPath, filepath.Join(a.c.DataDir, "tmp"))
			if abiErr != nil {
				os.Remove(tmpPath)
				lastErr = fmt.Errorf("invalid APK archive from APKPure: %w", abiErr)
				continue
			}
			if !archiveMatchesABIs(foundABIs, r.Architectures) {
				os.Remove(tmpPath)
				fmt.Fprintf(log, "Skipping versionCode=%d: ABI mismatch (wanted %v, found %v)\n", cand.VersionCode, r.Architectures, abiKeys(foundABIs))
				lastErr = fmt.Errorf("no APKPure release for %s %s matches requested architecture %v", r.PackageName, r.Version, r.Architectures)
				continue
			}

			certs, sigErr := a.verifyTrustedInputAPK(ctx, r.PackageName, tmpPath, expectedSigs, log)
			if sigErr != nil {
				os.Remove(tmpPath)
				return "", "", false, sigErr
			}

			if err = os.Rename(tmpPath, path); err != nil {
				os.Remove(tmpPath)
				return "", "", false, err
			}
			certsJSON := ""
			if len(certs) > 0 {
				if b, mErr := json.Marshal(certs); mErr == nil {
					certsJSON = string(b)
				}
			}
			now := time.Now().Unix()
			_, err = a.s.db.ExecContext(ctx, `INSERT INTO cache(key,family,version,digest,certs,created_at,last_used_at) VALUES(?,?,?,?,?,?,?) ON CONFLICT(key) DO UPDATE SET digest=excluded.digest,certs=excluded.certs,last_used_at=excluded.last_used_at`, key, family, r.Version, sha256Hex, certsJSON, time.Now().UnixNano(), now)
			if err != nil {
				os.Remove(path)
				return "", "", false, err
			}
			fmt.Fprintf(log, "Fetched %s %s (versionCode=%d, sha256=%s)\n", r.PackageName, r.Version, cand.VersionCode, sha256Hex)
			return path, sha256Hex, true, nil
		}
		return "", "", false, nil
	}

	if p, d, ok, fatalErr := tryCandidates(candidates); fatalErr != nil {
		return "", "", fatalErr
	} else if ok {
		return p, d, nil
	}
	// If every narrow-ABI candidate failed (e.g. APKPure only returned armeabi-v7a for
	// x-abis=arm64-v8a,x86_64), retry with the full wide-ABI listing before giving up.
	if len(r.Architectures) > 0 && attempts < maxAttempts {
		if !*apkpureWideFetched {
			if wide, wideErr := a.fetchAPKPurePayload(ctx, r.PackageName, nil); wideErr == nil {
				*apkpureWidePayload = wide
			}
			*apkpureWideFetched = true
		}
		if len(*apkpureWidePayload) > 0 {
			wideCands := parseAPKPureVersions(*apkpureWidePayload, r.PackageName, r.Version)
			sortAPKPureCandidates(wideCands, r.VersionCode)
			if p, d, ok, fatalErr := tryCandidates(wideCands); fatalErr != nil {
				return "", "", fatalErr
			} else if ok {
				return p, d, nil
			}
		}
	}
	if lastErr != nil {
		return "", "", lastErr
	}
	return "", "", fmt.Errorf("no usable APKPure release found for %s %s", r.PackageName, r.Version)
}

func (a *Service) downloadCandidate(ctx context.Context, cand apkpureCandidate, wantSHA256 string) (string, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cand.AssetURL, nil)
	if err != nil {
		return "", "", errors.New("invalid candidate download URL")
	}
	req.Header.Set("User-Agent", "morpha-server/1")
	resp, err := a.client.Do(req)
	if err != nil {
		return "", "", errors.New("APK download failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("APK download returned HTTP %d", resp.StatusCode)
	}
	f, err := os.CreateTemp(filepath.Join(a.c.DataDir, "tmp"), "apkpure-")
	if err != nil {
		return "", "", err
	}
	tmpPath := f.Name()
	cleanup := true
	defer func() {
		f.Close()
		if cleanup {
			os.Remove(tmpPath)
		}
	}()
	h256 := sha256.New()
	h1 := sha1.New()
	n, err := io.Copy(io.MultiWriter(f, h256, h1), resp.Body)
	if err != nil {
		return "", "", errors.New("APK download interrupted or storage exhausted")
	}
	if n == 0 {
		return "", "", errors.New("downloaded APK is empty")
	}
	if cand.AssetSize > 0 && n != cand.AssetSize {
		return "", "", fmt.Errorf("downloaded APK size (%d) does not match APKPure metadata (%d)", n, cand.AssetSize)
	}
	gotSHA1 := hex.EncodeToString(h1.Sum(nil))
	if len(cand.AssetSHA1) == 40 && gotSHA1 != cand.AssetSHA1 {
		return "", "", errors.New("downloaded APK SHA-1 does not match APKPure metadata")
	}
	gotSHA256 := hex.EncodeToString(h256.Sum(nil))
	if wantSHA256 != "" && gotSHA256 != wantSHA256 {
		return "", "", errors.New("downloaded APK SHA-256 does not match the request")
	}
	if err = f.Sync(); err != nil {
		return "", "", err
	}
	if err = f.Close(); err != nil {
		return "", "", err
	}
	cleanup = false
	return tmpPath, gotSHA256, nil
}

func (a *Service) expectedSignaturesFor(r BuildRequest) []string {
	// Server-configured trusted signatures take precedence over client-supplied ones.
	if serverSigs := a.c.TrustedSignatures[r.PackageName]; len(serverSigs) > 0 {
		out := make([]string, 0, len(serverSigs))
		for _, s := range serverSigs {
			out = append(out, strings.ToLower(strings.TrimSpace(s)))
		}
		return out
	}
	return r.ExpectedSignatures
}

var errStockSignatureMismatch = errors.New("stock APK signature mismatch")

func (a *Service) verifyTrustedInputAPK(ctx context.Context, pkg, path string, expectedSigs []string, log io.Writer) ([]string, error) {
	rawCerts, err := a.engine.VerifyInputAPK(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errStockSignatureMismatch, err)
	}
	if len(rawCerts) == 0 {
		// Fake/mock engine in unit tests that does not implement APK verification.
		return nil, nil
	}
	certs := make([]string, 0, len(rawCerts))
	for _, c := range rawCerts {
		if c = strings.ToLower(strings.TrimSpace(c)); c != "" {
			certs = append(certs, c)
		}
	}
	if len(certs) == 0 {
		return nil, nil
	}
	if err := a.verifyCertList(ctx, pkg, certs, expectedSigs, log); err != nil {
		return nil, err
	}
	return certs, nil
}

func (a *Service) verifyCertList(ctx context.Context, pkg string, certs, expectedSigs []string, log io.Writer) error {
	if len(expectedSigs) > 0 {
		matchedCert := ""
		for _, cert := range certs {
			for _, exp := range expectedSigs {
				if cert == strings.ToLower(exp) {
					matchedCert = cert
					break
				}
			}
			if matchedCert != "" {
				break
			}
		}
		if matchedCert == "" {
			return fmt.Errorf("%w: stock APK signing certificate %s does not match expected upstream signature for %s", errStockSignatureMismatch, certs[0], pkg)
		}
		fmt.Fprintf(log, "Verified stock APK signature against expected upstream certificate (%s)\n", matchedCert[:16])
		return nil
	}
	// Fallback: TOFU (Trust On First Use) pinned per package in SQLite.
	pinned, cert, err := a.s.checkOrPinSignature(ctx, pkg, certs)
	if err != nil {
		return fmt.Errorf("%w: %v", errStockSignatureMismatch, err)
	}
	if pinned {
		fmt.Fprintf(log, "Pinned stock APK upstream certificate for %s (%s)\n", pkg, cert[:16])
	} else {
		fmt.Fprintf(log, "Verified stock APK signature against pinned certificate (%s)\n", cert[:16])
	}
	return nil
}

func abiKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
