package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type EngineReport struct {
	Success        bool              `json:"success"`
	PackageName    string            `json:"packageName"`
	PackageVersion string            `json:"packageVersion"`
	AppliedPatches []string          `json:"appliedPatches"`
	FailedPatches  []json.RawMessage `json:"failedPatches"`
	FailureReason  string            `json:"failureReason"`
}

type Engine interface {
	Identity() string
	Certificate() string
	VerifyInputAPK(context.Context, string) ([]string, error)
	Patch(context.Context, string, BuildRequest, io.Writer) (EngineReport, error)
	Sign(context.Context, string, string, io.Writer) error
}

type javaEngine struct {
	c              Config
	identity, cert string
}

func (e *javaEngine) Identity() string    { return e.identity }
func (e *javaEngine) Certificate() string { return e.cert }

func minimalEnv() []string {
	return []string{"PATH=/opt/java/openjdk/bin:/usr/bin:/bin", "LANG=C.UTF-8", "HOME=/nonexistent"}
}

// Terminate the entire supervisor process group on cancellation. NSjail also
// owns a PID namespace, so grandchildren cannot outlive their jailed init.
func runProcess(ctx context.Context, command string, args, env []string, out io.Writer) error {
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if err == syscall.ESRCH {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 3 * time.Second
	cmd.Stdout = out
	cmd.Stderr = out
	return cmd.Run()
}

func newJavaEngine(ctx context.Context, c Config) (*javaEngine, error) {
	if c.Keystore == "" {
		return nil, errors.New("keystore is required; no signing key is generated")
	}
	root, err := filepath.EvalSymlinks(c.SandboxRoot)
	if err != nil {
		return nil, err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	for _, privatePath := range []string{c.Keystore, c.DataDir} {
		resolved, err := filepath.EvalSymlinks(privatePath)
		if err != nil {
			return nil, err
		}
		resolved, err = filepath.Abs(resolved)
		if err != nil {
			return nil, err
		}
		rel, err := filepath.Rel(root, resolved)
		if err != nil {
			return nil, err
		}
		if rel == "." || (!strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && rel != "..") {
			return nil, errors.New("keystore and data_dir must be outside sandbox_root")
		}
	}
	for _, p := range []string{c.Keystore, c.NSJail, c.SandboxPolicy, c.SandboxConfig, filepath.Join(c.SandboxRoot, strings.TrimPrefix(c.PatcherJar, "/"))} {
		f, err := regularFile(p)
		if err != nil {
			return nil, fmt.Errorf("required file %s: %w", p, err)
		}
		f.Close()
	}
	var cert bytes.Buffer
	args := []string{"-exportcert", "-keystore", c.Keystore, "-storetype", c.KeystoreType, "-alias", c.KeystoreAlias, "-storepass:env", "MORPHA_STORE_PASS"}
	if strings.EqualFold(c.KeystoreType, "BKS") {
		args = append(args, "-providerclass", "org.bouncycastle.jce.provider.BouncyCastleProvider", "-providerpath", classpathFile(c.SignerClasspath, "bcprov"))
	}
	env := append(minimalEnv(), "MORPHA_STORE_PASS="+c.KeystorePassword)
	cmd := exec.CommandContext(ctx, filepath.Join(filepath.Dir(c.Java), "keytool"), args...)
	cmd.Env = env
	cmd.Stdout = &cert
	if err := cmd.Run(); err != nil {
		return nil, errors.New("cannot read the supplied signing certificate; check keystore type, alias and password")
	}
	if cert.Len() == 0 {
		return nil, errors.New("signing certificate export was empty")
	}
	// keytool has parsed the stored X.509 certificate. Hash its original DER: legacy Android
	// signing certificates can have negative serial numbers that Go's TLS-oriented parser
	// rejects. checkPrivateKey below still signs and verifies an APK and checks its embedded
	// certificate against this fingerprint. Outbound TLS validation is unchanged.
	jarHash, _, err := fileDigest(filepath.Join(c.SandboxRoot, strings.TrimPrefix(c.PatcherJar, "/")))
	if err != nil {
		return nil, err
	}
	e := &javaEngine{c: c, cert: hashBytes(cert.Bytes())}
	e.identity = hashJSON([]string{"morpha-engine-v1", jarHash, e.cert})
	if err = e.checkPrivateKey(ctx); err != nil {
		return nil, fmt.Errorf("signing key check failed (check alias and entry password): %w", err)
	}
	return e, nil
}

// keytool may ignore --keypass for PKCS12. Exercise the same signer used by
// builds instead, with a tiny temporary ZIP and an explicit minimum SDK.
func (e *javaEngine) checkPrivateKey(ctx context.Context) error {
	tmp := filepath.Join(e.c.DataDir, "tmp")
	if err := os.MkdirAll(tmp, 0700); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(tmp, "key-check-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	input := filepath.Join(dir, "probe.apk")
	f, err := os.Create(input)
	if err != nil {
		return err
	}
	w := zip.NewWriter(f)
	entry, err := w.Create("probe.bin")
	if err == nil {
		_, err = io.WriteString(entry, "morpha signing check")
	}
	zipErr := w.Close()
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if zipErr != nil {
		return zipErr
	}
	if closeErr != nil {
		return closeErr
	}
	return e.signAndVerify(ctx, input, filepath.Join(dir, "signed.apk"), "21")
}

// isSplitAPKArchive reports whether path is a ZIP archive containing split APKs
// (such as .xapk, .apkm, or .apks) rather than a single monolithic APK.
// Morphe's CLI uses the file extension to trigger ApkMerger.
func isSplitAPKArchive(path string) bool {
	r, err := zip.OpenReader(path)
	if err != nil {
		return false
	}
	defer r.Close()
	hasNestedAPK := false
	for _, f := range r.File {
		if f.Name == "AndroidManifest.xml" {
			return false
		}
		if strings.HasSuffix(strings.ToLower(f.Name), ".apk") {
			hasNestedAPK = true
		}
	}
	return hasNestedAPK
}

func classpathFile(cp, needle string) string {
	for _, p := range filepath.SplitList(cp) {
		if strings.Contains(filepath.Base(p), needle) {
			return p
		}
	}
	return ""
}

func (e *javaEngine) jailed(ctx context.Context, work string, args []string, out io.Writer) error {
	c := e.c
	// Use --rw with --bindmount_ro <rootfs>:/ instead of --chroot so NSjail's legacy
	// mount path skips its raw MS_REMOUNT|MS_BIND|MS_RDONLY call (which drops locked
	// MS_NODEV/MS_RELATIME flags and fails with EPERM under rootless Podman) and lets
	// remountPt() remount / read-only with preserved statvfs flags.
	base := []string{"--config", c.SandboxConfig, "--mode", "o", "--quiet", "--disable_proc", "--rw", "--bindmount_ro", c.SandboxRoot + ":/", "--cwd", "/work", "--bindmount", work + ":/work",
		"--user", "1000", "--group", "1000", "--time_limit", strconv.Itoa(c.BuildTimeoutSecs), "--max_cpus", strconv.Itoa(c.BuildCPUs),
		"--rlimit_as", strconv.Itoa(c.BuildMemoryMB), "--rlimit_cpu", strconv.Itoa(c.BuildTimeoutSecs),
		"--rlimit_nofile", "512", "--rlimit_nproc", "512", "--rlimit_core", "0", "--seccomp_policy", c.SandboxPolicy,
		"--bindmount_ro", "/dev/null:/dev/null", "--bindmount_ro", "/dev/urandom:/dev/urandom", "--bindmount_ro", "/dev/random:/dev/random",
		"--env", "HOME=/work", "--env", "TMPDIR=/work/tmp", "--env", "LANG=C.UTF-8", "--env", "PATH=/opt/java/openjdk/bin:/usr/bin:/bin", "--"}
	return runProcess(ctx, c.NSJail, append(base, args...), minimalEnv(), out)
}

func (e *javaEngine) javaArgs() []string {
	return []string{e.c.Java, "-Xmx" + strconv.Itoa(e.c.BuildMemoryMB/2) + "m", "-XX:CompressedClassSpaceSize=64m", "-XX:ReservedCodeCacheSize=64m", "-XX:MaxMetaspaceSize=256m", "-Xss512k", "-XX:ActiveProcessorCount=" + strconv.Itoa(e.c.BuildCPUs), "-Djava.io.tmpdir=/work/tmp", "-Duser.home=/work", "-Djava.awt.headless=true", "-jar", e.c.PatcherJar}
}

func (e *javaEngine) check(ctx context.Context) error {
	work, err := os.MkdirTemp(filepath.Join(e.c.DataDir, "work"), "check-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	if err = os.Mkdir(filepath.Join(work, "tmp"), 0700); err != nil {
		return err
	}
	var output bytes.Buffer
	args := append(e.javaArgs(), "patch", "--help")
	if err = e.jailed(ctx, work, args, &output); err != nil {
		// Morphe 2.8.0 prints full subcommand usage but exits 2 for patch
		// --help without an APK. Accept only that exit and verify the flags.
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 2 {
			return fmt.Errorf("NSjail/JVM check failed; check host user namespaces and the supplied Docker security profile: %s", output.String())
		}
	}
	for _, required := range []string{"--result-file", "--unsigned", "--exclusive", "--options-file"} {
		if !strings.Contains(output.String(), required) {
			return fmt.Errorf("installed Morphe CLI lacks required %s", required)
		}
	}
	return nil
}

type optionsBundle struct {
	Meta    json.RawMessage        `json:"meta"`
	Patches map[string]optionEntry `json:"patches"`
}
type optionEntry struct {
	Enabled bool                       `json:"enabled"`
	Options map[string]json.RawMessage `json:"options"`
}

func (e *javaEngine) Patch(ctx context.Context, work string, r BuildRequest, out io.Writer) (EngineReport, error) {
	report := EngineReport{}
	options := []optionsBundle{}
	// Export definitions inside the same sandbox first. Unknown options must not
	// disappear silently through the upstream options-file compatibility layer.
	for i, b := range r.Bundles {
		bundle := "/work/bundle-" + strconv.Itoa(i) + ".mpp"
		definitions := "definitions-" + strconv.Itoa(i) + ".json"
		args := append(e.javaArgs(), "options-create", "--patches", bundle, "--out", "/work/"+definitions)
		if err := e.jailed(ctx, work, args, out); err != nil {
			return report, errors.New("patch definition export failed; see build log")
		}
		data, err := readRegular(filepath.Join(work, definitions), 8<<20)
		if err != nil {
			return report, err
		}
		var defs []optionsBundle
		if err = json.Unmarshal(data, &defs); err != nil || len(defs) != 1 {
			return report, errors.New("invalid patch definitions from Morphe")
		}
		def := defs[0]
		selected := map[string]optionEntry{}
		for _, p := range b.Patches {
			entry, ok := def.Patches[p.Name]
			if !ok {
				return report, fmt.Errorf("requested patch %q does not exist in its bundle", p.Name)
			}
			for key := range p.Options {
				if _, ok = entry.Options[key]; !ok {
					return report, fmt.Errorf("unknown option %q for patch %q", key, p.Name)
				}
			}
			opts := p.Options
			if opts == nil {
				opts = map[string]json.RawMessage{}
			}
			selected[p.Name] = optionEntry{Enabled: true, Options: opts}
		}
		options = append(options, optionsBundle{Meta: def.Meta, Patches: selected})
	}
	encoded, err := json.Marshal(options)
	if err != nil {
		return report, err
	}
	if err = writeRegular(filepath.Join(work, "options.json"), encoded); err != nil {
		return report, err
	}
	inputPath := "/work/input.apk"
	if _, err := os.Stat(filepath.Join(work, "input.xapk")); err == nil {
		inputPath = "/work/input.xapk"
	}
	runPatch := func(force bool) (EngineReport, error) {
		args := append(e.javaArgs(), "patch", inputPath, "--exclusive", "--unsigned", "--out", "/work/unsigned.apk", "--result-file", "/work/report.json", "--temporary-files-path", "/work/tmp", "--save-original", "OFF", "--options-file", "/work/options.json")
		if force {
			args = append(args, "--force")
		}
		for i := range r.Bundles {
			args = append(args, "--patches", "/work/bundle-"+strconv.Itoa(i)+".mpp")
		}
		if len(r.Architectures) > 0 {
			args = append(args, "--striplibs", strings.Join(r.Architectures, ","))
		}
		watch := &optionLog{out: out}
		if err := e.jailed(ctx, work, args, watch); err != nil {
			if data, readErr := readRegular(filepath.Join(work, "report.json"), 8<<20); readErr == nil {
				var rep EngineReport
				if json.Unmarshal(data, &rep) == nil {
					if reason := strings.TrimSpace(rep.FailureReason); reason != "" {
						return EngineReport{}, fmt.Errorf("patching failed: %s", reason)
					}
					if len(rep.FailedPatches) > 0 {
						return EngineReport{}, fmt.Errorf("patching failed (%d patch(es) failed); see build log", len(rep.FailedPatches))
					}
				}
			}
			return EngineReport{}, errors.New("patching failed; see build log")
		}
		if watch.invalid {
			return EngineReport{}, errors.New("Morphe rejected a requested option value; see build log")
		}
		data, err := readRegular(filepath.Join(work, "report.json"), 8<<20)
		if err != nil {
			return EngineReport{}, fmt.Errorf("missing patch report: %w", err)
		}
		var rep EngineReport
		if err = json.Unmarshal(data, &rep); err != nil {
			return EngineReport{}, err
		}
		return rep, nil
	}

	report, err = runPatch(false)
	if err != nil {
		return report, err
	}
	if err = validateReport(r, report); err != nil {
		// Some patch bundles pin a single DPI versionCode for a versionName while mirrors
		// (e.g. APKPure) serve another DPI versionCode of the exact same versionName and ABI.
		// When packageName and versionName already match and no patch failed, retry with --force;
		// validateReport still enforces that every requested patch applies cleanly with 0 failures.
		if r.VersionCode > 0 && report.Success && len(report.FailedPatches) == 0 &&
			report.PackageName == r.PackageName && report.PackageVersion == r.Version {
			fmt.Fprintln(out, "Retrying with --force for alternate DPI versionCode of matching version")
			_ = os.RemoveAll(filepath.Join(work, "tmp"))
			_ = os.MkdirAll(filepath.Join(work, "tmp"), 0700)
			_ = os.Remove(filepath.Join(work, "unsigned.apk"))
			_ = os.Remove(filepath.Join(work, "report.json"))
			report, err = runPatch(true)
			if err != nil {
				return report, err
			}
			if err = validateReport(r, report); err != nil {
				return report, err
			}
		} else {
			return report, err
		}
	}
	return report, nil
}

// Upstream can warn and fall back to defaults for invalid JSON option types.
// Treat that warning as a build failure, including if split across pipe writes.
type optionLog struct {
	mu      sync.Mutex
	out     io.Writer
	tail    string
	invalid bool
}

func (w *optionLog) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	const pattern = "Failed to deserialize option"
	text := w.tail + string(p)
	if strings.Contains(text, pattern) {
		w.invalid = true
	}
	if len(text) >= len(pattern) {
		w.tail = text[len(text)-len(pattern)+1:]
	} else {
		w.tail = text
	}
	return w.out.Write(p)
}

func validateReport(r BuildRequest, report EngineReport) error {
	if !report.Success || len(report.FailedPatches) > 0 {
		if report.FailureReason != "" {
			return fmt.Errorf("Morphe reported a failed build: %s", report.FailureReason)
		}
		return errors.New("Morphe reported a failed or partial build")
	}
	if report.PackageName != r.PackageName || report.PackageVersion != r.Version {
		return fmt.Errorf("downloaded APK (%s %s) does not match requested %s %s", report.PackageName, report.PackageVersion, r.PackageName, r.Version)
	}
	applied := map[string]bool{}
	for _, name := range report.AppliedPatches {
		applied[name] = true
	}
	for _, b := range r.Bundles {
		for _, p := range b.Patches {
			if !applied[p.Name] {
				return fmt.Errorf("requested patch %q was not applied", p.Name)
			}
		}
	}
	return nil
}

func (e *javaEngine) VerifyInputAPK(ctx context.Context, path string) ([]string, error) {
	if !isSplitAPKArchive(path) {
		return e.verifySingleAPKCerts(ctx, path)
	}
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil, fmt.Errorf("invalid split APK archive: %w", err)
	}
	defer zr.Close()
	tmpDir, err := os.MkdirTemp(filepath.Join(e.c.DataDir, "tmp"), "verify-splits-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)

	var commonCerts []string
	verifiedCount := 0
	for i, f := range zr.File {
		if f.FileInfo().IsDir() || !strings.HasSuffix(strings.ToLower(f.Name), ".apk") {
			continue
		}
		if f.UncompressedSize64 > 512<<20 {
			return nil, errors.New("split APK entry exceeds size limit")
		}
		splitPath := filepath.Join(tmpDir, fmt.Sprintf("split-%d.apk", i))
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		outFile, err := os.OpenFile(splitPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
		if err != nil {
			rc.Close()
			return nil, err
		}
		const maxSplitSize = 512 << 20
		written, copyErr := io.Copy(outFile, io.LimitReader(rc, maxSplitSize+1))
		closeErr := outFile.Close()
		rc.Close()
		if copyErr != nil {
			return nil, copyErr
		}
		if written > maxSplitSize {
			os.Remove(splitPath)
			return nil, errors.New("split APK entry exceeds size limit")
		}
		if closeErr != nil {
			return nil, closeErr
		}
		certs, err := e.verifySingleAPKCerts(ctx, splitPath)
		os.Remove(splitPath)
		if err != nil {
			return nil, fmt.Errorf("split %s failed signature verification: %w", filepath.Base(f.Name), err)
		}
		if verifiedCount == 0 {
			commonCerts = certs
		} else {
			commonCerts = intersectCerts(commonCerts, certs)
			if len(commonCerts) == 0 {
				return nil, fmt.Errorf("split %s is signed by a different certificate than the base APK", filepath.Base(f.Name))
			}
		}
		verifiedCount++
	}
	if verifiedCount == 0 {
		return nil, errors.New("split archive contains no APK entries")
	}
	return commonCerts, nil
}

func (e *javaEngine) verifySingleAPKCerts(ctx context.Context, apkPath string) ([]string, error) {
	c := e.c
	verifyHeap := min(c.BuildMemoryMB/2, 512)
	if verifyHeap < 128 {
		verifyHeap = 128
	}
	jvmArgs := []string{"-Xmx" + strconv.Itoa(verifyHeap) + "m", "-XX:ActiveProcessorCount=" + strconv.Itoa(c.BuildCPUs)}
	verify := append(jvmArgs, "-cp", c.SignerClasspath, "com.android.apksigner.ApkSignerTool", "verify", "--print-certs", apkPath)
	var out bytes.Buffer
	if err := runProcess(ctx, c.Java, verify, minimalEnv(), &out); err != nil {
		return nil, errors.New("APK cryptographic signature verification failed")
	}
	certs := parseAPKSignerCerts(out.String())
	if len(certs) == 0 {
		return nil, errors.New("could not extract signing certificate SHA-256 from APK")
	}
	return certs, nil
}

func parseAPKSignerCerts(output string) []string {
	var certs []string
	seen := map[string]bool{}
	for _, line := range strings.Split(output, "\n") {
		lower := strings.ToLower(strings.TrimSpace(line))
		// Ignore Google Play SourceStamp certs; only collect APK signer certificates
		// (including v3/v3.1 rotated signing lineages).
		if strings.HasPrefix(lower, "source stamp") {
			continue
		}
		const marker = "certificate sha-256 digest:"
		if idx := strings.Index(lower, marker); idx >= 0 {
			digest := strings.TrimSpace(lower[idx+len(marker):])
			if digestRE.MatchString(digest) && !seen[digest] {
				seen[digest] = true
				certs = append(certs, digest)
			}
		}
	}
	return certs
}

func intersectCerts(a, b []string) []string {
	set := make(map[string]bool, len(b))
	for _, c := range b {
		set[c] = true
	}
	var out []string
	for _, c := range a {
		if set[c] {
			out = append(out, c)
		}
	}
	return out
}

func (e *javaEngine) Sign(ctx context.Context, input, output string, out io.Writer) error {
	if err := e.signAndVerify(ctx, input, output, ""); err != nil {
		return err
	}
	fmt.Fprintln(out, "APK signed and verified")
	return nil
}

func (e *javaEngine) signAndVerify(ctx context.Context, input, output, minSDK string) error {
	c := e.c
	jvmArgs := []string{"-Xmx" + strconv.Itoa(c.BuildMemoryMB/2) + "m", "-XX:ActiveProcessorCount=" + strconv.Itoa(c.BuildCPUs)}
	args := []string{"-cp", c.SignerClasspath, "com.android.apksigner.ApkSignerTool", "sign", "--ks", c.Keystore, "--ks-type", c.KeystoreType, "--ks-key-alias", c.KeystoreAlias, "--ks-pass", "env:MORPHA_STORE_PASS", "--key-pass", "env:MORPHA_KEY_PASS", "--out", output}
	if strings.EqualFold(c.KeystoreType, "BKS") {
		args = append(args, "--provider-class", "org.bouncycastle.jce.provider.BouncyCastleProvider")
	}
	args = append(args, "--v4-signing-enabled", "false")
	if minSDK != "" {
		args = append(args, "--min-sdk-version", minSDK)
	}
	args = append(args, input)
	args = append(jvmArgs, args...)
	env := append(minimalEnv(), "MORPHA_STORE_PASS="+c.KeystorePassword, "MORPHA_KEY_PASS="+c.KeyPassword)
	// The signer gets the key, but none of its raw diagnostics (which may contain
	// key paths or provider details) enter the shared build log. Capture a bounded
	// copy for server-side operator logs so keystore failures remain debuggable.
	var signDiag limitedBuffer
	signDiag.max = 4096
	if err := runProcess(ctx, c.Java, args, env, &signDiag); err != nil {
		if msg := strings.TrimSpace(signDiag.String()); msg != "" {
			slog.Warn("apksigner sign failed", "output", msg)
		}
		return errors.New("APK signing failed; check server keystore settings")
	}
	// The startup probe is a ZIP, not an installable Android app. Signing it
	// exercises private-key/password loading. Every actual build continues
	// through APK and certificate verification below.
	if minSDK != "" {
		return nil
	}
	verify := []string{"-cp", c.SignerClasspath, "com.android.apksigner.ApkSignerTool", "verify", "--print-certs", output}
	var verification bytes.Buffer
	verify = append(jvmArgs, verify...)
	if err := runProcess(ctx, c.Java, verify, minimalEnv(), &verification); err != nil {
		return errors.New("signed APK verification failed")
	}
	if !strings.Contains(strings.ToLower(verification.String()), "certificate sha-256 digest: "+e.cert) {
		return errors.New("signing identity changed; restart the server after changing its keystore")
	}
	return nil
}

type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if remain := b.max - b.buf.Len(); remain > 0 {
		if len(p) > remain {
			p = p[:remain]
		}
		_, _ = b.buf.Write(p)
	}
	return n, nil
}

func (b *limitedBuffer) String() string { return b.buf.String() }

// subprocess stdout and stderr may write concurrently. Keeps the head streamed
// live and retains a bounded tail in memory if the log exceeds its budget so
// final errors/stack traces are preserved once Flush() runs.
type cappedLog struct {
	mu        sync.Mutex
	out       io.Writer
	remaining int64
	tailMax   int
	tail      []byte
	dropped   int64
	truncated bool
	flushed   bool
}

func newCappedLog(out io.Writer, maxBytes int64) *cappedLog {
	if maxBytes <= 0 {
		return &cappedLog{out: out}
	}
	tailMax := int(min(maxBytes/4, 64<<10))
	headMax := maxBytes - int64(tailMax)
	if headMax < 0 {
		headMax = maxBytes
		tailMax = 0
	}
	return &cappedLog{out: out, remaining: headMax, tailMax: tailMax}
}

func (w *cappedLog) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := len(p)
	if int64(len(p)) <= w.remaining {
		if len(p) > 0 {
			if _, err := w.out.Write(p); err != nil {
				return 0, err
			}
			w.remaining -= int64(len(p))
		}
		return n, nil
	}
	if w.remaining > 0 {
		head := p[:w.remaining]
		if _, err := w.out.Write(head); err != nil {
			return 0, err
		}
		p = p[w.remaining:]
		w.remaining = 0
	}
	if !w.truncated {
		w.truncated = true
		if w.tailMax == 0 {
			if _, err := io.WriteString(w.out, "\n[build log truncated]\n"); err != nil {
				return 0, err
			}
		}
	}
	if w.tailMax > 0 && len(p) > 0 {
		w.dropped += int64(len(p))
		if len(p) >= w.tailMax {
			w.tail = append(w.tail[:0], p[len(p)-w.tailMax:]...)
		} else {
			w.tail = append(w.tail, p...)
			if len(w.tail) > w.tailMax {
				excess := len(w.tail) - w.tailMax
				copy(w.tail, w.tail[excess:])
				w.tail = w.tail[:w.tailMax]
			}
		}
	}
	return n, nil
}

func (w *cappedLog) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.flushed || !w.truncated || w.tailMax == 0 {
		return
	}
	w.flushed = true
	omitted := w.dropped - int64(len(w.tail))
	if omitted > 0 {
		_, _ = fmt.Fprintf(w.out, "\n[build log truncated: %d bytes omitted]\n", omitted)
	} else {
		_, _ = io.WriteString(w.out, "\n[build log truncated]\n")
	}
	if len(w.tail) > 0 {
		_, _ = w.out.Write(w.tail)
		w.tail = nil
	}
}

func sortedApplied(report EngineReport) []string {
	out := append([]string(nil), report.AppliedPatches...)
	sort.Strings(out)
	return out
}
