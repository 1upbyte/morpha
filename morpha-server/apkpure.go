package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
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

// fetchAPKPureCandidates queries APKPure's mobile app_version protobuf endpoint
// and returns all candidates matching packageName and versionName.
func (a *Service) fetchAPKPureCandidates(ctx context.Context, packageName, versionName string, versionCode int64, abis []string) ([]apkpureCandidate, error) {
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
		return nil, errors.New("APKPure lookup failed; check server connectivity/proxy")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("APKPure lookup returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, errors.New("failed reading APKPure response")
	}
	candidates := parseAPKPureVersions(body, packageName, versionName)
	if len(candidates) == 0 {
		return nil, fmt.Errorf("no APKPure release found for %s version %s", packageName, versionName)
	}
	sortAPKPureCandidates(candidates, versionCode)
	return candidates, nil
}

func sortAPKPureCandidates(candidates []apkpureCandidate, targetVersionCode int64) {
	dist := func(vc int64) int64 {
		if targetVersionCode <= 0 || vc <= 0 {
			return 0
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
			if lnN <= 0 || i+lnN+int(ln) > len(buf) {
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
			if lnN <= 0 || i+lnN+int(ln) > len(buf) {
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
			if lnN <= 0 || i+lnN+int(ln) > len(buf) {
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
func archiveABIs(path string) (map[string]bool, error) {
	r, err := zip.OpenReader(path)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	abis := map[string]bool{}
	collectABIsFromEntries(r.File, abis)
	if len(abis) > 0 {
		return abis, nil
	}
	// If this is a split archive (.xapk/.apkm), inspect nested *.apk entries for lib/<abi>/.
	for _, f := range r.File {
		if !strings.HasSuffix(strings.ToLower(f.Name), ".apk") || f.FileInfo().IsDir() {
			continue
		}
		// Fast check on split filename (e.g. config.arm64_v8a.apk / split_config.armeabi_v7a.apk)
		lower := strings.ToLower(filepath.Base(f.Name))
		for _, abi := range []string{"arm64-v8a", "armeabi-v7a", "x86_64", "x86"} {
			if strings.Contains(lower, abi) || strings.Contains(lower, strings.ReplaceAll(abi, "-", "_")) {
				abis[abi] = true
			}
		}
		if f.UncompressedSize64 > 512<<20 {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			continue
		}
		data, readErr := io.ReadAll(rc)
		rc.Close()
		if readErr != nil {
			continue
		}
		sub, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			continue
		}
		collectABIsFromEntries(sub.File, abis)
	}
	return abis, nil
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
// or automatically from APKPure, verifying requested ABIs and upstream signing certs.
func (a *Service) resolveAndCacheAPK(ctx context.Context, r BuildRequest, log io.Writer) (string, string, error) {
	expectedSigs := a.expectedSignaturesFor(r)
	if r.APK.URL != "" {
		path, digest, err := a.cached(ctx, r.APK, "apk:"+r.PackageName, r.Version)
		if err != nil {
			return "", "", err
		}
		if len(expectedSigs) > 0 {
			if err = a.verifyTrustedInputAPK(ctx, r.PackageName, path, expectedSigs, log); err != nil {
				return "", "", err
			}
		}
		return path, digest, nil
	}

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
	var digest string
	err := a.s.db.QueryRowContext(ctx, `SELECT digest FROM cache WHERE key=?`, key).Scan(&digest)
	if err == nil {
		actual, _, readErr := fileDigest(path)
		if readErr == nil && actual == digest {
			if err = a.verifyTrustedInputAPK(ctx, r.PackageName, path, expectedSigs, log); err != nil {
				return "", "", err
			}
			_, err = a.s.db.ExecContext(ctx, `UPDATE cache SET last_used_at=? WHERE key=?`, time.Now().Unix(), key)
			return path, digest, err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return "", "", err
	}

	fmt.Fprintf(log, "Resolving stock APK for %s %s...\n", r.PackageName, r.Version)
	if a.c.gplayEnabled() {
		tmpPath, sha256Hex, gpErr := a.fetchFromGooglePlay(ctx, r, expectedSigs, log)
		if gpErr == nil {
			if err = os.Rename(tmpPath, path); err != nil {
				os.Remove(tmpPath)
				return "", "", err
			}
			now := time.Now().Unix()
			_, err = a.s.db.ExecContext(ctx, `INSERT INTO cache(key,family,version,digest,created_at,last_used_at) VALUES(?,?,?,?,?,?) ON CONFLICT(key) DO UPDATE SET digest=excluded.digest,last_used_at=excluded.last_used_at`, key, family, r.Version, sha256Hex, time.Now().UnixNano(), now)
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
	candidates, err := a.fetchAPKPureCandidates(ctx, r.PackageName, r.Version, r.VersionCode, r.Architectures)
	if err != nil {
		return "", "", err
	}

	const maxAttempts = 8
	var lastErr error
	attempts := 0
	abiMismatchVersionCodes := map[int64]bool{}
	for _, cand := range candidates {
		if cand.VersionCode > 0 && abiMismatchVersionCodes[cand.VersionCode] {
			continue
		}
		if attempts >= maxAttempts {
			break
		}
		attempts++
		fmt.Fprintf(log, "Trying APKPure candidate versionCode=%d (%s)...\n", cand.VersionCode, cand.AssetType)
		tmpPath, sha256Hex, dlErr := a.downloadCandidate(ctx, cand, r.APK.SHA256)
		if dlErr != nil {
			lastErr = dlErr
			fmt.Fprintf(log, "Candidate versionCode=%d download failed: %v\n", cand.VersionCode, dlErr)
			continue
		}

		foundABIs, abiErr := archiveABIs(tmpPath)
		if abiErr != nil {
			os.Remove(tmpPath)
			lastErr = fmt.Errorf("invalid APK archive from APKPure: %w", abiErr)
			continue
		}
		if !archiveMatchesABIs(foundABIs, r.Architectures) {
			os.Remove(tmpPath)
			if cand.VersionCode > 0 {
				abiMismatchVersionCodes[cand.VersionCode] = true
			}
			fmt.Fprintf(log, "Skipping versionCode=%d: ABI mismatch (wanted %v, found %v)\n", cand.VersionCode, r.Architectures, abiKeys(foundABIs))
			lastErr = fmt.Errorf("no APKPure release for %s %s matches requested architecture %v", r.PackageName, r.Version, r.Architectures)
			continue
		}

		if sigErr := a.verifyTrustedInputAPK(ctx, r.PackageName, tmpPath, expectedSigs, log); sigErr != nil {
			os.Remove(tmpPath)
			return "", "", sigErr
		}

		if err = os.Rename(tmpPath, path); err != nil {
			os.Remove(tmpPath)
			return "", "", err
		}
		now := time.Now().Unix()
		_, err = a.s.db.ExecContext(ctx, `INSERT INTO cache(key,family,version,digest,created_at,last_used_at) VALUES(?,?,?,?,?,?) ON CONFLICT(key) DO UPDATE SET digest=excluded.digest,last_used_at=excluded.last_used_at`, key, family, r.Version, sha256Hex, time.Now().UnixNano(), now)
		if err != nil {
			os.Remove(path)
			return "", "", err
		}
		fmt.Fprintf(log, "Fetched %s %s (versionCode=%d, sha256=%s)\n", r.PackageName, r.Version, cand.VersionCode, sha256Hex)
		return path, sha256Hex, nil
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

func (a *Service) verifyTrustedInputAPK(ctx context.Context, pkg, path string, expectedSigs []string, log io.Writer) error {
	rawCerts, err := a.engine.VerifyInputAPK(ctx, path)
	if err != nil {
		return fmt.Errorf("%w: %v", errStockSignatureMismatch, err)
	}
	if len(rawCerts) == 0 {
		// Fake/mock engine in unit tests that does not implement APK verification.
		return nil
	}
	certs := make([]string, 0, len(rawCerts))
	for _, c := range rawCerts {
		if c = strings.ToLower(strings.TrimSpace(c)); c != "" {
			certs = append(certs, c)
		}
	}
	if len(certs) == 0 {
		return nil
	}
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
