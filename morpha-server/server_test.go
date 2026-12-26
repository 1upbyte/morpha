package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testSecret = "test-secret-abcdefghijklmnopqrstuvwxyz-0123456789"
const otherSecret = "other-secret-abcdefghijklmnopqrstuvwxyz-0123456789"

func testStore(t *testing.T) *Store {
	t.Helper()
	s, err := openStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.db.Close() })
	return s
}
func requestFixture() BuildRequest {
	return BuildRequest{PackageName: "com.example.app", Version: "1.0", APK: Input{URL: "https://example.org/input.apk"}, Bundles: []Bundle{{Source: "example/patches", Version: "1.0", Input: Input{URL: "https://example.org/patches.mpp"}, Patches: []Patch{{Name: "Test patch", Options: map[string]json.RawMessage{"enabled": json.RawMessage(`true`)}}}}}}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func fakeClient(counter *atomic.Int32) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if counter != nil {
			counter.Add(1)
		}
		body := "fixture " + r.URL.Path
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
}

type fakeEngine struct {
	active, max, calls atomic.Int32
	gate               <-chan struct{}
	fail               bool
	inputCert          string
	inputCertErr       error
}

func (e *fakeEngine) Identity() string    { return "fixture-engine" }
func (e *fakeEngine) Certificate() string { return strings.Repeat("a", 64) }
func (e *fakeEngine) VerifyInputAPK(context.Context, string) ([]string, error) {
	if e.inputCert == "" {
		return nil, e.inputCertErr
	}
	return []string{e.inputCert}, e.inputCertErr
}
func (e *fakeEngine) Patch(ctx context.Context, work string, r BuildRequest, log io.Writer) (EngineReport, error) {
	n := e.active.Add(1)
	defer e.active.Add(-1)
	e.calls.Add(1)
	for {
		old := e.max.Load()
		if n <= old || e.max.CompareAndSwap(old, n) {
			break
		}
	}
	if e.gate != nil {
		select {
		case <-e.gate:
		case <-ctx.Done():
			return EngineReport{}, ctx.Err()
		}
	}
	if e.fail {
		return EngineReport{}, errors.New("fixture patch failure")
	}
	applied := []string{}
	for _, b := range r.Bundles {
		for _, p := range b.Patches {
			applied = append(applied, p.Name)
		}
	}
	fmt.Fprintln(log, "fixture patch completed")
	err := os.WriteFile(filepath.Join(work, "unsigned.apk"), []byte("unsigned fixture APK"), 0600)
	return EngineReport{Success: true, PackageName: r.PackageName, PackageVersion: r.Version, AppliedPatches: applied}, err
}
func (e *fakeEngine) Sign(ctx context.Context, input, output string, log io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return copyRegular(input, output)
}

func testService(t *testing.T, e Engine) (*Service, *Store) {
	t.Helper()
	s := testStore(t)
	c := defaults()
	c.DataDir = s.dir
	c.CleanupIntervalSec = 3600
	c.BuildTimeoutSecs = 5
	if err := s.addToken("phone", testSecret); err != nil {
		t.Fatal(err)
	}
	a, err := newService(c, s, e, fakeClient(nil))
	if err != nil {
		t.Fatal(err)
	}
	return a, s
}
func call(h http.Handler, method, path, secret string, body []byte) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, bytes.NewReader(body))
	if secret != "" {
		r.Header.Set("Authorization", "Bearer "+secret)
	}
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}
func waitJob(t *testing.T, s *Store, id, status string) Job {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		j, err := s.get(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if j.Status == status {
			return j
		}
		if j.Status == "failed" {
			t.Fatalf("build failed: %s", j.Error)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("job %s did not reach %s", id, status)
	return Job{}
}

func TestConfigEnvironmentAndValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"data_dir":"./local","max_parallel_builds":3,"tokens":{"phone":"`+testSecret+`"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MORPHA_MAX_PARALLEL_BUILDS", "4")
	t.Setenv("MORPHA_PROXY_URL", "http://proxy.example:3128")
	c, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.MaxParallelBuilds != 4 || c.ProxyURL != "http://proxy.example:3128" || c.Tokens["phone"] != testSecret || !filepath.IsAbs(c.DataDir) {
		t.Fatal("configuration precedence failed")
	}
	t.Setenv("MORPHA_TOKENS", `{"second":"`+otherSecret+`"}`)
	c, err = loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Tokens) != 1 || c.Tokens["second"] != otherSecret {
		t.Fatal("environment tokens must replace the map")
	}
	t.Setenv("MORPHA_BUILD_CPUS", "0")
	if _, err = loadConfig(path); err == nil {
		t.Fatal("invalid resource limit accepted")
	}
}

func TestTokenOverrideRemovalAndRevocation(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	if err := s.addToken("phone", testSecret); err != nil {
		t.Fatal(err)
	}
	if err := s.syncTokens(map[string]string{"phone": otherSecret}); err != nil {
		t.Fatal(err)
	}
	if s.authorized(ctx, testSecret) || !s.authorized(ctx, otherSecret) {
		t.Fatal("configuration did not replace imperative token")
	}
	if err := s.addToken("phone", testSecret); err == nil {
		t.Fatal("CLI replaced configured token")
	}
	if err := s.syncTokens(nil); err != nil {
		t.Fatal(err)
	}
	if s.authorized(ctx, testSecret) || s.authorized(ctx, otherSecret) {
		t.Fatal("removed config resurrected old token")
	}
	if err := s.addToken("phone", testSecret); err != nil {
		t.Fatal(err)
	}
	if err := s.revokeToken("phone"); err != nil {
		t.Fatal(err)
	}
	if s.authorized(ctx, testSecret) {
		t.Fatal("revoked token accepted")
	}
	var stored string
	if err := s.addToken("another", otherSecret); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT hash FROM tokens WHERE name='another'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored == otherSecret || len(stored) != 64 {
		t.Fatal("plaintext token stored")
	}
	if err := s.syncTokens(map[string]string{"a": testSecret, "b": testSecret}); err == nil {
		t.Fatal("duplicate secrets accepted")
	}
	if !s.authorized(ctx, otherSecret) {
		t.Fatal("failed reconciliation was not transactional")
	}
}

func TestAllEndpointsRequireToken(t *testing.T) {
	a, _ := testService(t, &fakeEngine{})
	h := a.handler()
	for _, path := range []string{"/", "/healthz", "/v1/builds", "/v1/builds/" + randomID(), "/v1/builds/" + randomID() + "/apk", "/v1/builds/" + randomID() + "/logs", "/data/morpha.db", "/unknown"} {
		for _, method := range []string{"GET", "POST", "HEAD", "OPTIONS"} {
			w := call(h, method, path, "", nil)
			if w.Code != 401 {
				t.Fatalf("%s %s leaked without auth: %d", method, path, w.Code)
			}
		}
	}
	if w := call(h, "GET", "/healthz", testSecret, nil); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if w := call(h, "GET", "/healthz", otherSecret, nil); w.Code != 401 {
		t.Fatal("wrong token accepted")
	}
}

func TestConcurrentDedupAndIndependentSelections(t *testing.T) {
	s := testStore(t)
	r := requestFixture()
	if err := r.normalize(); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var created atomic.Int32
	ids := make(chan string, 40)
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			j, reused, err := s.submit(context.Background(), r, "engine-a")
			if err != nil {
				t.Error(err)
				return
			}
			if !reused {
				created.Add(1)
			}
			ids <- j.ID
		}()
	}
	wg.Wait()
	close(ids)
	if created.Load() != 1 {
		t.Fatalf("created %d copies", created.Load())
	}
	id := ""
	for got := range ids {
		if id != "" && id != got {
			t.Fatal("dedup IDs differ")
		}
		id = got
	}
	original, _ := json.Marshal(r)
	family := r.family()
	after, _ := json.Marshal(r)
	if !bytes.Equal(original, after) {
		t.Fatal("computing history mutated the request")
	}
	next := requestFixture()
	next.Version = "2.0"
	next.Bundles[0].Version = "2.0"
	if next.family() != family {
		t.Fatal("new versions split configuration history")
	}
	next.Bundles[0].Patches[0].Options["enabled"] = json.RawMessage(`false`)
	if next.family() == family {
		t.Fatal("different options mixed histories")
	}
	j, reused, err := s.submit(context.Background(), next, "engine-a")
	if err != nil || reused || j.ID == id {
		t.Fatalf("different selections reused: %v", err)
	}
	if _, reused, err = s.submit(context.Background(), r, "engine-b"); err != nil || reused {
		t.Fatal("new engine incorrectly reused old build")
	}
}

func TestBuildLifecycleSharedDownloadsAndRange(t *testing.T) {
	e := &fakeEngine{}
	a, s := testService(t, e)
	if err := s.addToken("second", otherSecret); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	wg := a.run(ctx)
	defer func() { cancel(); wg.Wait() }()
	body, _ := json.Marshal(requestFixture())
	w := call(a.handler(), "POST", "/v1/builds", testSecret, body)
	if w.Code != 202 {
		t.Fatal(w.Body.String())
	}
	var submitted struct {
		Job    Job  `json:"job"`
		Reused bool `json:"reused"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &submitted); err != nil {
		t.Fatal(err)
	}
	j := waitJob(t, s, submitted.Job.ID, "succeeded")
	if j.Attempts != 1 || len(j.Result) == 0 {
		t.Fatal("result or attempt count missing")
	}
	w = call(a.handler(), "POST", "/v1/builds", otherSecret, body)
	if w.Code != 200 {
		t.Fatal("second phone could not reuse result")
	}
	if e.calls.Load() != 1 {
		t.Fatal("duplicate build executed")
	}
	if _, err := s.db.Exec(`UPDATE jobs SET last_fetch_at=1 WHERE id=?`, j.ID); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/v1/builds/"+j.ID+"/apk", nil)
	r.Header.Set("Authorization", "Bearer "+otherSecret)
	r.Header.Set("Range", "bytes=0-7")
	w = httptest.NewRecorder()
	a.handler().ServeHTTP(w, r)
	if w.Code != 206 || w.Body.String() != "unsigned" || w.Header().Get("ETag") == "" {
		t.Fatalf("resume failed %d %q", w.Code, w.Body.String())
	}
	got, _ := s.get(context.Background(), j.ID)
	if got.LastFetchAt <= 1 {
		t.Fatal("download did not refresh expiry")
	}
	if w = call(a.handler(), "GET", "/v1/builds/"+j.ID+"/logs", otherSecret, nil); w.Code != 200 || !strings.Contains(w.Body.String(), "completed") {
		t.Fatal("shared logs unavailable")
	}
	work, _ := os.ReadDir(filepath.Join(s.dir, "work"))
	tmp, _ := os.ReadDir(filepath.Join(s.dir, "tmp"))
	if len(work) != 0 || len(tmp) != 0 {
		t.Fatal("build left scratch files")
	}
	if _, err := os.Stat(filepath.Join(s.dir, "jobs", j.ID, "unsigned.apk")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unsigned output was retained")
	}
}

func TestParallelCapAndCacheSharing(t *testing.T) {
	gate := make(chan struct{})
	e := &fakeEngine{gate: gate}
	a, s := testService(t, e)
	var fetches atomic.Int32
	a.client = fakeClient(&fetches)
	ctx, cancel := context.WithCancel(context.Background())
	wg := a.run(ctx)
	defer func() { cancel(); wg.Wait() }()
	ids := []string{}
	for i := 0; i < 5; i++ {
		r := requestFixture()
		r.Bundles[0].Patches[0].Options["enabled"] = json.RawMessage(fmt.Sprintf("%d", i))
		j, _, err := s.submit(ctx, r, e.Identity())
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, j.ID)
	}
	deadline := time.Now().Add(5 * time.Second)
	for e.active.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if e.active.Load() != 2 || e.max.Load() != 2 {
		t.Fatalf("parallel cap not reached/enforced: %d", e.max.Load())
	}
	close(gate)
	for _, id := range ids {
		waitJob(t, s, id, "succeeded")
	}
	if e.max.Load() > 2 {
		t.Fatal("too many concurrent workers")
	}
	if fetches.Load() != 2 {
		t.Fatalf("shared inputs downloaded %d times", fetches.Load())
	}
}

func TestRestartRetriesInterruptedBuild(t *testing.T) {
	a, s := testService(t, &fakeEngine{})
	r := requestFixture()
	j, _, err := s.submit(context.Background(), r, a.engine.Identity())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.claim(context.Background()); err != nil {
		t.Fatal(err)
	}
	orphan := filepath.Join(s.dir, "work", j.ID)
	os.MkdirAll(orphan, 0700)
	os.WriteFile(filepath.Join(orphan, "partial"), []byte("partial"), 0600)
	s2, err := openStore(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.db.Close()
	a2, err := newService(a.c, s2, &fakeEngine{}, fakeClient(nil))
	if err != nil {
		t.Fatal(err)
	}
	if err = a2.startup(); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("orphaned workspace retained")
	}
	ctx, cancel := context.WithCancel(context.Background())
	wg := a2.run(ctx)
	defer func() { cancel(); wg.Wait() }()
	recovered := waitJob(t, s2, j.ID, "succeeded")
	if recovered.Attempts != 2 {
		t.Fatalf("attempts = %d", recovered.Attempts)
	}
}

func TestFailedBuildCanBeResubmitted(t *testing.T) {
	e := &fakeEngine{fail: true}
	a, s := testService(t, e)
	j, _, err := s.submit(context.Background(), requestFixture(), e.Identity())
	if err != nil {
		t.Fatal(err)
	}
	j, err = s.claim(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	a.build(context.Background(), j)
	failed, err := s.get(context.Background(), j.ID)
	if err != nil || failed.Status != "failed" || failed.Error == "" {
		t.Fatalf("failure not persisted: %+v %v", failed, err)
	}
	next, reused, err := s.submit(context.Background(), requestFixture(), e.Identity())
	if err != nil || reused || next.ID == j.ID {
		t.Fatal("failed build was reused")
	}
}

func TestRetentionSeparatesConfigurationsAndRefreshesCache(t *testing.T) {
	a, s := testService(t, &fakeEngine{})
	now := time.Now()
	r := requestFixture()
	ids := []string{}
	for i := 0; i < 3; i++ {
		r.Version = fmt.Sprint(i)
		j, _, err := s.submit(context.Background(), r, a.engine.Identity())
		if err != nil {
			t.Fatal(err)
		}
		if err = s.finish(j.ID, "succeeded", "", BuildResult{SHA256: strings.Repeat("a", 64)}); err != nil {
			t.Fatal(err)
		}
		s.db.Exec(`UPDATE jobs SET updated_at=?,completed_at=? WHERE id=?`, now.Add(time.Duration(i-3)*time.Hour).Unix(), now.Add(time.Duration(i-3)*time.Hour).UnixNano(), j.ID)
		dir := filepath.Join(s.dir, "jobs", j.ID)
		os.MkdirAll(dir, 0700)
		os.WriteFile(filepath.Join(dir, "result.apk"), []byte("result"), 0600)
		ids = append(ids, j.ID)
	}
	r.Bundles[0].Patches[0].Options["enabled"] = json.RawMessage(`false`)
	other, _, err := s.submit(context.Background(), r, a.engine.Identity())
	if err != nil {
		t.Fatal(err)
	}
	s.finish(other.ID, "succeeded", "", nil)
	path, _, err := a.cached(context.Background(), r.APK, "apk:example", "1")
	if err != nil {
		t.Fatal(err)
	}
	s.db.Exec(`UPDATE cache SET last_used_at=1`)
	if _, _, err = a.cached(context.Background(), r.APK, "apk:example", "1"); err != nil {
		t.Fatal(err)
	}
	if err = a.cleanup(now); err != nil {
		t.Fatal(err)
	}
	old, _ := s.get(context.Background(), ids[0])
	if old.Status != "expired" {
		t.Fatal("third version retained")
	}
	for _, id := range append(ids[1:], other.ID) {
		got, _ := s.get(context.Background(), id)
		if got.Status != "succeeded" {
			t.Fatal("configuration histories mixed")
		}
	}
	if _, err = os.Stat(path); err != nil {
		t.Fatal("cache reuse did not reset expiry")
	}
	s.db.Exec(`UPDATE jobs SET last_fetch_at=1 WHERE id=?`, ids[2])
	if err = a.cleanup(now); err != nil {
		t.Fatal(err)
	}
	expired, _ := s.get(context.Background(), ids[2])
	if expired.Status != "expired" {
		t.Fatal("idle latest version never expired")
	}
	s.db.Exec(`UPDATE cache SET last_used_at=1`)
	if err = a.cleanup(now); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("idle cache retained")
	}
}

func TestDownloadHashMismatchCleansTemporaryFiles(t *testing.T) {
	a, _ := testService(t, &fakeEngine{})
	in := requestFixture().APK
	in.SHA256 = strings.Repeat("0", 64)
	if _, _, err := a.cached(context.Background(), in, "fixture", "1"); err == nil {
		t.Fatal("mismatched digest accepted")
	}
	for _, dir := range []string{"tmp", "cache"} {
		entries, err := os.ReadDir(filepath.Join(a.c.DataDir, dir))
		if err != nil || len(entries) != 0 {
			t.Fatal("failed download left artifacts")
		}
	}
}

func TestWorkerFilesRejectSymlinksHardlinksAndDevices(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret")
	os.WriteFile(secret, []byte("unchanged"), 0600)
	symlink := filepath.Join(dir, "symlink")
	if err := os.Symlink(secret, symlink); err != nil {
		t.Fatal(err)
	}
	if _, err := regularFile(symlink); err == nil {
		t.Fatal("symlink accepted")
	}
	if err := writeRegular(symlink, []byte("changed")); err == nil {
		t.Fatal("symlink write accepted")
	}
	hardlink := filepath.Join(dir, "hardlink")
	if err := os.Link(secret, hardlink); err != nil {
		t.Fatal(err)
	}
	if err := writeRegular(hardlink, []byte("changed")); err == nil {
		t.Fatal("hardlink write accepted")
	}
	data, _ := os.ReadFile(secret)
	if string(data) != "unchanged" {
		t.Fatal("link rejection occurred after truncation")
	}
	if f, err := regularFile("/dev/null"); err == nil {
		f.Close()
		t.Fatal("device file accepted")
	}
}

func TestPartialAndWrongVersionReportsFail(t *testing.T) {
	r := requestFixture()
	report := EngineReport{Success: true, PackageName: r.PackageName, PackageVersion: r.Version, AppliedPatches: []string{"Test patch", "Dependency"}}
	if err := validateReport(r, report); err != nil {
		t.Fatal(err)
	}
	report.AppliedPatches = nil
	if err := validateReport(r, report); err == nil {
		t.Fatal("omitted patch accepted")
	}
	report.AppliedPatches = []string{"Test patch"}
	report.PackageVersion = "wrong"
	if err := validateReport(r, report); err == nil {
		t.Fatal("wrong APK version accepted")
	}
}

func TestPublicURLAndAddressRules(t *testing.T) {
	for _, raw := range []string{"file:///etc/passwd", "ftp://example.org/a", "http://127.0.0.1/a", "http://[::1]/a", "http://169.254.169.254/latest", "http://localhost/a", "http://foo.local/a", "http://user:pass@example.org/a", "https://example.org/a#fragment", "http://[::ffff:127.0.0.1]/a"} {
		if _, err := publicURL(raw); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	for _, ip := range []string{"10.0.0.1", "100.100.100.200", "192.168.0.1", "198.18.0.1", "::1", "fd00::1", "64:ff9b::a00:1", "2002:7f00:1::", "2001:db8::1"} {
		if publicIP(netip.MustParseAddr(ip)) {
			t.Errorf("accepted %s", ip)
		}
	}
	for _, ip := range []string{"1.1.1.1", "8.8.8.8", "2606:4700:4700::1111"} {
		if !publicIP(netip.MustParseAddr(ip)) {
			t.Errorf("rejected public %s", ip)
		}
	}
}

func TestDownloaderPinsDNSAndRejectsRedirectToPrivate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "http://127.0.0.1/private", 302)
			return
		}
		if r.Host != "public.example" {
			t.Errorf("Host lost: %s", r.Host)
		}
		io.WriteString(w, "fixture")
	}))
	defer srv.Close()
	var dialed string
	tr := &publicTransport{lookup: func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("1.1.1.1")}, nil
	}, dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialed = addr
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}}
	c := &http.Client{Transport: tr}
	resp, err := c.Get("http://public.example/file")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if dialed != "1.1.1.1:80" {
		t.Fatalf("DNS not pinned: %s", dialed)
	}
	if resp, err = c.Get("http://public.example/redirect"); err == nil {
		resp.Body.Close()
		t.Fatal("private redirect followed")
	}
	tr.lookup = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("127.0.0.1")}, nil
	}
	if resp, err = c.Get("http://public.example/file"); err == nil {
		resp.Body.Close()
		t.Fatal("mixed private DNS answer accepted")
	}
}

func TestProxyReceivesPinnedDestination(t *testing.T) {
	var target, host string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target = r.Host
		if r.Method != http.MethodConnect {
			t.Error("expected CONNECT")
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
		rw.Flush()
		inner, err := http.ReadRequest(rw.Reader)
		if err != nil {
			t.Error(err)
			return
		}
		host = inner.Host
		rw.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 7\r\nConnection: close\r\n\r\nproxied")
		rw.Flush()
	}))
	defer proxy.Close()
	client, err := newDownloadClient(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	tr := client.Transport.(*publicTransport)
	tr.lookup = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("1.1.1.1")}, nil
	}
	resp, err := client.Get("http://public.example/file")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if target != "1.1.1.1:80" || host != "public.example" {
		t.Fatalf("proxy DNS pinning failed target=%q host=%q", target, host)
	}
}

func TestMalformedRequestsAndPagination(t *testing.T) {
	a, s := testService(t, &fakeEngine{})
	h := a.handler()
	for _, body := range []string{`{}`, `{"unknown":1}`, `{} {}`, strings.Repeat("x", (1<<20)+1)} {
		if w := call(h, "POST", "/v1/builds", testSecret, []byte(body)); w.Code != 400 {
			t.Fatalf("invalid JSON status %d", w.Code)
		}
	}
	for i := 0; i < 3; i++ {
		r := requestFixture()
		r.Version = fmt.Sprint(i)
		if _, _, err := s.submit(context.Background(), r, a.engine.Identity()); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]bool{}
	cursor := ""
	for i := 0; i < 3; i++ {
		w := call(h, "GET", "/v1/builds?limit=1&before="+cursor, testSecret, nil)
		if w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		var page struct {
			Jobs []Job  `json:"jobs"`
			Next string `json:"next_cursor"`
		}
		json.Unmarshal(w.Body.Bytes(), &page)
		if len(page.Jobs) != 1 || seen[page.Jobs[0].ID] {
			t.Fatal("pagination skipped/repeated build")
		}
		seen[page.Jobs[0].ID] = true
		cursor = page.Next
	}
}

func TestExactOptionNumbersAndRejectedFallbackWarnings(t *testing.T) {
	r := requestFixture()
	r.Bundles[0].Patches[0].Options["number"] = json.RawMessage(`9007199254740993`)
	if err := r.normalize(); err != nil {
		t.Fatal(err)
	}
	if string(r.Bundles[0].Patches[0].Options["number"]) != "9007199254740993" {
		t.Fatal("option integer lost precision")
	}
	var output bytes.Buffer
	watch := &optionLog{out: &output}
	for _, part := range []string{"WARN: Failed to dese", "rialize opt", "ion enabled; using default\n"} {
		if _, err := watch.Write([]byte(part)); err != nil {
			t.Fatal(err)
		}
	}
	if !watch.invalid {
		t.Fatal("split option rejection warning was not caught")
	}
}

func TestLogCapAndActiveFileRetention(t *testing.T) {
	var output bytes.Buffer
	log := &cappedLog{out: &output, remaining: 1024}
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); log.Write(bytes.Repeat([]byte("x"), 512)) }()
	}
	wg.Wait()
	if output.Len() > 1100 || strings.Count(output.String(), "[build log truncated]") != 1 {
		t.Fatal("log was not bounded")
	}
	a, s := testService(t, &fakeEngine{})
	job, _, err := s.submit(context.Background(), requestFixture(), a.engine.Identity())
	if err != nil {
		t.Fatal(err)
	}
	if err = s.finish(job.ID, "succeeded", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`UPDATE jobs SET last_fetch_at=1 WHERE id=?`, job.ID); err != nil {
		t.Fatal(err)
	}
	a.files.RLock()
	done := make(chan error, 1)
	go func() { done <- a.cleanup(time.Now()) }()
	select {
	case err = <-done:
		if err != nil {
			a.files.RUnlock()
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		a.files.RUnlock()
		t.Fatal("retention blocked behind an active transfer")
	}
	active, _ := s.get(context.Background(), job.ID)
	if active.Status != "succeeded" {
		a.files.RUnlock()
		t.Fatal("active files were expired")
	}
	a.files.RUnlock()
	if err = a.cleanup(time.Now()); err != nil {
		t.Fatal(err)
	}
	got, _ := s.get(context.Background(), job.ID)
	if got.Status != "expired" {
		t.Fatal("eligible file was not expired after the transfer")
	}
}

func TestMissingOutputDirectoryIsExpiredOnRestart(t *testing.T) {
	a, s := testService(t, &fakeEngine{})
	request := requestFixture()
	job, _, err := s.submit(context.Background(), request, a.engine.Identity())
	if err != nil {
		t.Fatal(err)
	}
	if err = s.finish(job.ID, "succeeded", "", nil); err != nil {
		t.Fatal(err)
	}
	if err = a.startup(); err != nil {
		t.Fatal(err)
	}
	got, _ := s.get(context.Background(), job.ID)
	if got.Status != "expired" {
		t.Fatal("missing result was advertised as usable")
	}
	next, reused, err := s.submit(context.Background(), request, a.engine.Identity())
	if err != nil || reused || next.ID == job.ID {
		t.Fatal("expired result was reused")
	}
}

func TestHTTPSCertificateValidationAndProxyPrivateRejection(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "must not be accepted") }))
	defer server.Close()
	transport := &publicTransport{lookup: func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("1.1.1.1")}, nil
	}, dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}}
	client := &http.Client{Transport: transport}
	if response, err := client.Get("https://public.example/file"); err == nil {
		response.Body.Close()
		t.Fatal("untrusted/wrong-host TLS certificate accepted")
	}
	var contacted atomic.Bool
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { contacted.Store(true); http.Error(w, "unexpected", 500) }))
	defer proxy.Close()
	client, err := newDownloadClient(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	client.Transport.(*publicTransport).lookup = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
	}
	if response, err := client.Get("https://metadata.example/file"); err == nil {
		response.Body.Close()
		t.Fatal("private destination accepted through proxy")
	}
	if contacted.Load() {
		t.Fatal("proxy was contacted before rejecting private destination")
	}
}

func TestIsSplitAPKArchive(t *testing.T) {
	dir := t.TempDir()
	makeZip := func(name string, entries ...string) string {
		p := filepath.Join(dir, name)
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		w := zip.NewWriter(f)
		for _, e := range entries {
			if _, err := w.Create(e); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if isSplitAPKArchive(makeZip("single.apk", "AndroidManifest.xml", "classes.dex")) {
		t.Fatal("monolithic APK misclassified as split archive")
	}
	if !isSplitAPKArchive(makeZip("bundle.bin", "manifest.json", "base.apk", "config.arm64_v8a.apk")) {
		t.Fatal("split XAPK not detected")
	}
	if isSplitAPKArchive(makeZip("other.zip", "readme.txt")) {
		t.Fatal("non-APK ZIP misclassified as split archive")
	}
}

func encodeProtoBytes(field uint64, val []byte) []byte {
	var b bytes.Buffer
	b.Write(appendVarint((field << 3) | 2))
	b.Write(appendVarint(uint64(len(val))))
	b.Write(val)
	return b.Bytes()
}

func appendVarint(v uint64) []byte {
	var out [10]byte
	n := 0
	for v >= 0x80 {
		out[n] = byte(v) | 0x80
		v >>= 7
		n++
	}
	out[n] = byte(v)
	return out[:n+1]
}

func makeAPKPureResponse(items []apkpureCandidate) []byte {
	var f7 bytes.Buffer
	for _, it := range items {
		var asset bytes.Buffer
		if it.AssetSHA1 != "" {
			asset.Write(encodeProtoBytes(3, []byte(it.AssetSHA1)))
		}
		if it.AssetType != "" {
			asset.Write(encodeProtoBytes(8, []byte(it.AssetType)))
		}
		asset.Write(encodeProtoBytes(9, []byte(it.AssetURL)))

		var app bytes.Buffer
		app.Write(encodeProtoBytes(4, []byte(it.PackageName)))
		app.Write(encodeProtoBytes(5, []byte(fmt.Sprintf("%d", it.VersionCode))))
		app.Write(encodeProtoBytes(6, []byte(it.VersionName)))
		app.Write(encodeProtoBytes(24, asset.Bytes()))

		card := encodeProtoBytes(2, app.Bytes())
		item := encodeProtoBytes(3, card)
		f7.Write(encodeProtoBytes(2, item))
	}
	f1 := encodeProtoBytes(7, f7.Bytes())
	return encodeProtoBytes(1, f1)
}

func makeZipBytes(t *testing.T, entries map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for name, content := range entries {
		f, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestAPKPureFetchABISelectionAndSignatureVerification(t *testing.T) {
	arm32 := makeZipBytes(t, map[string][]byte{
		"AndroidManifest.xml":         []byte("m"),
		"lib/armeabi-v7a/libnative.so": []byte("so32"),
	})
	arm64 := makeZipBytes(t, map[string][]byte{
		"AndroidManifest.xml":       []byte("m"),
		"lib/arm64-v8a/libnative.so": []byte("so64"),
	})
	protoResp := makeAPKPureResponse([]apkpureCandidate{
		{PackageName: "com.example.app", VersionCode: 1001, VersionName: "2.0", AssetType: "APK", AssetURL: "https://cdn.example/arm32.apk"},
		{PackageName: "com.example.app", VersionCode: 1002, VersionName: "2.0", AssetType: "APK", AssetURL: "https://cdn.example/arm64.apk"},
	})
	var hits atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		hits.Add(1)
		switch r.URL.Path {
		case "/m/v3/cms/app_version":
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(protoResp)), Request: r}, nil
		case "/arm32.apk":
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(arm32)), Request: r}, nil
		case "/arm64.apk":
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(arm64)), Request: r}, nil
		case "/patches.mpp":
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("mpp")), Request: r}, nil
		default:
			return &http.Response{StatusCode: 404, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("not found")), Request: r}, nil
		}
	})}

	goodCert := strings.Repeat("b", 64)
	badCert := strings.Repeat("c", 64)
	c := defaults()
	c.DataDir = t.TempDir()
	c.APKPureURL = "https://api.example/m/v3/cms/app_version"
	s := testStore(t)
	e := &fakeEngine{inputCert: goodCert}
	svc, err := newService(c, s, e, client)
	if err != nil {
		t.Fatal(err)
	}
	req := BuildRequest{
		PackageName:        "com.example.app",
		Version:            "2.0",
		VersionCode:        1000,
		Architectures:      []string{"arm64-v8a"},
		ExpectedSignatures: []string{goodCert},
		Bundles:            []Bundle{{Source: "s", Version: "1", Input: Input{URL: "https://cdn.example/patches.mpp"}, Patches: []Patch{{Name: "P"}}}},
	}
	if err := req.normalize(); err != nil {
		t.Fatal(err)
	}
	var logBuf bytes.Buffer
	path, digest, _, err := svc.resolveAndCacheAPK(context.Background(), req, &logBuf)
	if err != nil {
		t.Fatalf("expected arm64 fetch to succeed: %v\nlog:\n%s", err, logBuf.String())
	}
	if digest != hashBytes(arm64) {
		t.Fatalf("got wrong APK digest %s, wanted arm64 %s", digest, hashBytes(arm64))
	}
	if !strings.Contains(logBuf.String(), "ABI mismatch") {
		t.Fatalf("expected arm32 candidate to be skipped for ABI mismatch, log:\n%s", logBuf.String())
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}

	// Wrong expected signature must be rejected.
	reqBadSig := req
	reqBadSig.ExpectedSignatures = []string{badCert}
	if _, _, _, err := svc.resolveAndCacheAPK(context.Background(), reqBadSig, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "does not match expected upstream signature") {
		t.Fatalf("expected signature mismatch rejection, got: %v", err)
	}

	// TOFU pinning when ExpectedSignatures is empty: first fetch pins goodCert, later uncached fetch with different cert fails.
	reqTofu := req
	reqTofu.ExpectedSignatures = nil
	if _, _, _, err := svc.resolveAndCacheAPK(context.Background(), reqTofu, &bytes.Buffer{}); err != nil {
		t.Fatalf("TOFU first pin failed: %v", err)
	}
	e.inputCert = badCert
	reqTofuNew := reqTofu
	reqTofuNew.VersionCode = 101 // distinct cache key simulates a newly fetched release
	if _, _, _, err := svc.resolveAndCacheAPK(context.Background(), reqTofuNew, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "previously pinned certificate") {
		t.Fatalf("expected TOFU mismatch rejection, got: %v", err)
	}
}

func TestParseAPKSignerCertsRotationAndSourceStamp(t *testing.T) {
	sample := `
V3.1 Signer: (minSdkVersion=33, maxSdkVersion=2147483647) certificate DN: CN=Meta Platforms Inc.
V3.1 Signer: (minSdkVersion=33, maxSdkVersion=2147483647) certificate SHA-256 digest: 3a10c50c18ba937506c2875e9047be74f8fd8b86fae2ff9feaa50a81fcb4c014
V3.0 Signer: (minSdkVersion=24, maxSdkVersion=32) certificate DN: CN=Kevin Systrom
V3.0 Signer: (minSdkVersion=24, maxSdkVersion=32) certificate SHA-256 digest: 5f3e50f435583c9ae626302a71f7340044087a7e2c60adacfc254205a993e305
Source Stamp Signer: certificate DN: CN=Android
Source Stamp Signer: certificate SHA-256 digest: 3257d599a49d2c961a471ca9843f59d341a405884583fc087df4237b733bbd6d
`
	certs := parseAPKSignerCerts(sample)
	if len(certs) != 2 {
		t.Fatalf("expected 2 signer certs (excluding Source Stamp), got %v", certs)
	}
	if certs[0] != "3a10c50c18ba937506c2875e9047be74f8fd8b86fae2ff9feaa50a81fcb4c014" ||
		certs[1] != "5f3e50f435583c9ae626302a71f7340044087a7e2c60adacfc254205a993e305" {
		t.Fatalf("unexpected certs: %v", certs)
	}
	common := intersectCerts(certs, []string{certs[1]})
	if len(common) != 1 || common[0] != certs[1] {
		t.Fatalf("expected rotated base + legacy split intersection to keep legacy cert, got %v", common)
	}
}

func makeGPlayCheckinResp(androidID uint64, consistency string) []byte {
	var b []byte
	b = binary.AppendUvarint(b, (7<<3)|1)
	b = binary.LittleEndian.AppendUint64(b, androidID)
	b = appendProtoString(b, 12, consistency)
	return b
}

func makeGPlayDetailsResp(pkg, version string, vc int64) []byte {
	var appDet []byte
	appDet = appendProtoVarint(appDet, 3, uint64(vc))
	appDet = appendProtoString(appDet, 4, version)
	appDet = appendProtoString(appDet, 14, pkg)
	docDet := appendProtoBytes(nil, 1, appDet)
	item := appendProtoBytes(nil, 13, docDet)
	detResp := appendProtoBytes(nil, 4, item)
	payload := appendProtoBytes(nil, 2, detResp)
	return appendProtoBytes(nil, 1, payload)
}

func makeGPlayBuyResp(dtok string) []byte {
	buy := appendProtoString(nil, 55, dtok)
	payload := appendProtoBytes(nil, 4, buy)
	return appendProtoBytes(nil, 1, payload)
}

func makeGPlayDeliveryResp(baseURL string, baseBytes []byte, splitName, splitURL string, splitBytes []byte) []byte {
	baseSum := sha256.Sum256(baseBytes)
	var data []byte
	data = appendProtoString(data, 3, baseURL)
	data = appendProtoString(data, 19, base64.RawURLEncoding.EncodeToString(baseSum[:]))
	var ck []byte
	ck = appendProtoString(ck, 1, "MarketDA")
	ck = appendProtoString(ck, 2, "cookie-val")
	data = appendProtoBytes(data, 5, ck)
	if splitURL != "" {
		spSum := sha256.Sum256(splitBytes)
		var sp []byte
		sp = appendProtoString(sp, 1, splitName)
		sp = appendProtoString(sp, 5, splitURL)
		sp = appendProtoString(sp, 9, base64.RawURLEncoding.EncodeToString(spSum[:]))
		data = appendProtoBytes(data, 15, sp)
	}
	deliv := appendProtoBytes(nil, 2, data)
	payload := appendProtoBytes(nil, 21, deliv)
	return appendProtoBytes(nil, 1, payload)
}

func TestHybridGPlayPrimaryAndAPKPureFallback(t *testing.T) {
	baseAPK := makeZipBytes(t, map[string][]byte{"AndroidManifest.xml": []byte("base")})
	arm64Split := makeZipBytes(t, map[string][]byte{"lib/arm64-v8a/libapp.so": []byte("64")})
	apkpureFallbackAPK := makeZipBytes(t, map[string][]byte{"lib/arm64-v8a/libfallback.so": []byte("64")})
	goodCert := strings.Repeat("b", 64)
	badCert := strings.Repeat("c", 64)

	var gotCookie atomic.Bool
	var acceptedTos atomic.Bool
	var gplayVersion atomic.Value
	gplayVersion.Store("11.3.0")

	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		respBytes := func(code int, body []byte) *http.Response {
			return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body)), Request: r}
		}
		switch r.URL.Host {
		case "gplay.example":
			switch r.URL.Path {
			case "/checkin":
				return respBytes(200, makeGPlayCheckinResp(0x123456789abcdef0, "checkin-tok")), nil
			case "/auth":
				b, _ := io.ReadAll(r.Body)
				form, _ := url.ParseQuery(string(b))
				if strings.HasPrefix(form.Get("Token"), "oauth2_4") {
					if form.Get("ACCESS_TOKEN") != "1" || form.Get("add_account") != "1" || form.Get("has_permission") != "1" || form.Get("accountType") != "HOSTED_OR_GOOGLE" || len(form.Get("androidId")) != 16 {
						return respBytes(403, []byte("Error=BadAuthentication\n")), nil
					}
					return respBytes(200, []byte("Token=aas_et/reusable-token\n")), nil
				}
				return respBytes(200, []byte("Auth=ya29.session-token\n")), nil
			case "/fdfe/uploadDeviceConfig":
				u := appendProtoString(nil, 1, "dev-cfg-tok")
				return respBytes(200, appendProtoBytes(nil, 1, appendProtoBytes(nil, 28, u))), nil
			case "/fdfe/toc":
				var toc []byte
				if !acceptedTos.Load() {
					toc = appendProtoString(toc, 7, "tos-tok")
				} else {
					toc = appendProtoString(toc, 22, "dfe-cookie-1")
				}
				return respBytes(200, appendProtoBytes(nil, 1, appendProtoBytes(nil, 6, toc))), nil
			case "/fdfe/acceptTos":
				acceptedTos.Store(true)
				return respBytes(200, appendProtoBytes(nil, 1, nil)), nil
			case "/fdfe/details":
				ver := gplayVersion.Load().(string)
				return respBytes(200, makeGPlayDetailsResp("com.google.android.GoogleCamera", ver, 9001)), nil
			case "/fdfe/purchase":
				if r.Header.Get("Authorization") != "Bearer ya29.session-token" {
					return respBytes(401, nil), nil
				}
				return respBytes(200, makeGPlayBuyResp("dtok-xyz")), nil
			case "/fdfe/delivery":
				if r.URL.Query().Get("dtok") != "dtok-xyz" {
					return respBytes(400, nil), nil
				}
				return respBytes(200, makeGPlayDeliveryResp(
					"https://cdn.gplay.example/base.apk", baseAPK,
					"config.arm64_v8a", "https://cdn.gplay.example/split-arm64.apk", arm64Split,
				)), nil
			}
		case "cdn.gplay.example":
			if r.Header.Get("Cookie") == "MarketDA=cookie-val" {
				gotCookie.Store(true)
			}
			if r.URL.Path == "/base.apk" {
				return respBytes(200, baseAPK), nil
			}
			if r.URL.Path == "/split-arm64.apk" {
				return respBytes(200, arm64Split), nil
			}
		case "apkpure.example":
			switch r.URL.Path {
			case "/versions":
				pb := makeAPKPureResponse([]apkpureCandidate{{
					PackageName: "com.google.android.GoogleCamera",
					VersionCode: 8500,
					VersionName: "11.0.0",
					AssetType:   "APK",
					AssetURL:    "https://apkpure.example/fallback.apk",
				}})
				return respBytes(200, pb), nil
			case "/fallback.apk":
				return respBytes(200, apkpureFallbackAPK), nil
			}
		}
		return respBytes(404, nil), nil
	})}

	// 1. OAuth -> AAS exchange helper works.
	aas, err := exchangeGPlayOAuthToken(context.Background(), client, "https://gplay.example", "burner@example.com", "oauth2_4/once", 37)
	if err != nil || aas != "aas_et/reusable-token" {
		t.Fatalf("unexpected OAuth exchange result: aas=%q err=%v", aas, err)
	}

	c := defaults()
	c.DataDir = t.TempDir()
	c.APKPureURL = "https://apkpure.example/versions"
	c.GPlayURL = "https://gplay.example"
	c.GPlayEmail = "burner@example.com"
	c.GPlayAASToken = aas
	s := testStore(t)
	e := &fakeEngine{inputCert: goodCert}
	svc, err := newService(c, s, e, client)
	if err != nil {
		t.Fatal(err)
	}

	// 2. Primary Google Play fetch with splits succeeds, passes Cookie, bundles into XAPK, and verifies cert.
	var logBuf bytes.Buffer
	req := BuildRequest{
		PackageName:        "com.google.android.GoogleCamera",
		Version:            "11.3.0",
		Architectures:      []string{"arm64-v8a"},
		ExpectedSignatures: []string{goodCert},
	}
	path, _, _, err := svc.resolveAndCacheAPK(context.Background(), req, &logBuf)
	if err != nil {
		t.Fatalf("expected GPlay primary fetch to succeed: %v\nlog:\n%s", err, logBuf.String())
	}
	if !gotCookie.Load() {
		t.Fatalf("expected Google Play downloadAuthCookie to be sent on CDN download")
	}
	if !isSplitAPKArchive(path) {
		t.Fatalf("expected GPlay base+split download to be bundled as split archive (.xapk)")
	}
	if !strings.Contains(logBuf.String(), "Fetched com.google.android.GoogleCamera 11.3.0 from Google Play") {
		t.Fatalf("expected GPlay log line, got:\n%s", logBuf.String())
	}

	// 3. When Google Play serves a newer version than requested (11.3.0 != 11.0.0), automatically falls back to APKPure.
	logBuf.Reset()
	reqOlder := BuildRequest{
		PackageName:        "com.google.android.GoogleCamera",
		Version:            "11.0.0",
		Architectures:      []string{"arm64-v8a"},
		ExpectedSignatures: []string{goodCert},
	}
	fallbackPath, fallbackDigest, _, err := svc.resolveAndCacheAPK(context.Background(), reqOlder, &logBuf)
	if err != nil {
		t.Fatalf("expected APKPure fallback to succeed: %v\nlog:\n%s", err, logBuf.String())
	}
	if fallbackDigest != hashBytes(apkpureFallbackAPK) {
		t.Fatalf("expected APKPure fallback APK digest, got %s", fallbackDigest)
	}
	if !strings.Contains(logBuf.String(), "falling back to APKPure") {
		t.Fatalf("expected fallback log message, got:\n%s", logBuf.String())
	}
	if _, err := os.Stat(fallbackPath); err != nil {
		t.Fatal(err)
	}

	// 4. Hard failure on signature mismatch from Google Play (must NOT fall back to APKPure).
	reqBadSig := BuildRequest{
		PackageName:        "com.google.android.GoogleCamera",
		Version:            "11.3.0",
		VersionCode:        9001,
		Architectures:      []string{"arm64-v8a"},
		ExpectedSignatures: []string{badCert},
	}
	logBuf.Reset()
	if _, _, _, err := svc.resolveAndCacheAPK(context.Background(), reqBadSig, &logBuf); err == nil || !errors.Is(err, errStockSignatureMismatch) {
		t.Fatalf("expected hard signature mismatch error without fallback, got: %v\nlog:\n%s", err, logBuf.String())
	}
	if strings.Contains(logBuf.String(), "falling back to APKPure") {
		t.Fatalf("signature mismatch must never silently fall back to APKPure; log:\n%s", logBuf.String())
	}
}

func TestAPKPureSameVersionCodeABIsAndCacheCertReuseAndOmitEmptyAPK(t *testing.T) {
	// 1. splitFilenameABI must not confuse x86_64 with x86.
	if got := splitFilenameABI("config.x86_64.apk"); got != "x86_64" {
		t.Fatalf("expected x86_64, got %q", got)
	}
	if got := splitFilenameABI("config.x86.apk"); got != "x86" {
		t.Fatalf("expected x86, got %q", got)
	}
	if got := splitFilenameABI("split_config.arm64_v8a.apk"); got != "arm64-v8a" {
		t.Fatalf("expected arm64-v8a, got %q", got)
	}

	// 2. Omitted APK must serialize without `"apk"` field.
	reqJSON, err := json.Marshal(BuildRequest{PackageName: "com.example.app", Version: "1.0"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(reqJSON), `"apk"`) {
		t.Fatalf("expected omitted APK to be excluded from JSON, got: %s", reqJSON)
	}

	// 3. Same versionCode sharing armeabi-v7a and arm64-v8a XAPKs must NOT skip the arm64-v8a variant.
	arm32 := makeZipBytes(t, map[string][]byte{"lib/armeabi-v7a/liba.so": []byte("32")})
	arm64 := makeZipBytes(t, map[string][]byte{"lib/arm64-v8a/liba.so": []byte("64")})
	arm32SHA1 := fmt.Sprintf("%x", func() [20]byte { var a [20]byte; copy(a[:], "11111111111111111111"); return a }())
	_ = arm32SHA1
	goodCert := strings.Repeat("d", 64)

	pb := makeAPKPureResponse([]apkpureCandidate{
		{PackageName: "com.google.android.youtube", VersionCode: 1561325216, VersionName: "21.51.370", AssetType: "XAPK", AssetURL: "https://apkpure.example/yt-arm32.xapk"},
		{PackageName: "com.google.android.youtube", VersionCode: 1561325216, VersionName: "21.51.370", AssetType: "XAPK", AssetURL: "https://apkpure.example/yt-arm64.xapk"},
	})
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		resp := func(b []byte) *http.Response {
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(b)), Request: r}
		}
		switch r.URL.Path {
		case "/versions":
			return resp(pb), nil
		case "/yt-arm32.xapk":
			return resp(arm32), nil
		case "/yt-arm64.xapk":
			return resp(arm64), nil
		}
		return &http.Response{StatusCode: 404, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	})}

	var verifyCalls atomic.Int32
	c := defaults()
	c.DataDir = t.TempDir()
	c.APKPureURL = "https://apkpure.example/versions"
	s := testStore(t)
	e := &countingVerifyEngine{fakeEngine: fakeEngine{inputCert: goodCert}, verifyCalls: &verifyCalls}
	svc, err := newService(c, s, e, client)
	if err != nil {
		t.Fatal(err)
	}

	req := BuildRequest{
		PackageName:        "com.google.android.youtube",
		Version:            "21.51.370",
		VersionCode:        1561325216,
		Architectures:      []string{"arm64-v8a"},
		ExpectedSignatures: []string{goodCert},
	}
	var logBuf bytes.Buffer
	_, digest, resolvedVer, err := svc.resolveAndCacheAPK(context.Background(), req, &logBuf)
	if err != nil {
		t.Fatalf("expected same-versionCode arm64 fallback to succeed: %v\nlog:\n%s", err, logBuf.String())
	}
	if resolvedVer != "21.51.370" {
		t.Fatalf("expected resolvedVer=21.51.370, got %q", resolvedVer)
	}
	if digest != hashBytes(arm64) {
		t.Fatalf("expected arm64 digest, got %s", digest)
	}
	if verifyCalls.Load() != 1 {
		t.Fatalf("expected 1 VerifyInputAPK call on initial fetch, got %d", verifyCalls.Load())
	}

	// Second call hits cache and must reuse cached certs without invoking apksigner again.
	if _, _, _, err := svc.resolveAndCacheAPK(context.Background(), req, &bytes.Buffer{}); err != nil {
		t.Fatalf("cached fetch failed: %v", err)
	}
	if verifyCalls.Load() != 1 {
		t.Fatalf("expected cache hit to reuse cached cert list without calling VerifyInputAPK again, got %d calls", verifyCalls.Load())
	}

	// 4. FallbackVersions: when primary version is missing from APKPure, automatically resolves next compatible version.
	reqFallback := BuildRequest{
		PackageName:        "com.google.android.youtube",
		Version:            "21.99.999",
		FallbackVersions:   []string{"21.51.370"},
		Architectures:      []string{"arm64-v8a"},
		ExpectedSignatures: []string{goodCert},
	}
	logBuf.Reset()
	_, fbDigest, fbVer, err := svc.resolveAndCacheAPK(context.Background(), reqFallback, &logBuf)
	if err != nil || fbVer != "21.51.370" || fbDigest != hashBytes(arm64) {
		t.Fatalf("expected fallback_versions to resolve 21.51.370, got ver=%q digest=%s err=%v\nlog:\n%s", fbVer, fbDigest, err, logBuf.String())
	}
	if !strings.Contains(logBuf.String(), "trying compatible fallback version 21.51.370") {
		t.Fatalf("expected fallback log entry, got:\n%s", logBuf.String())
	}
}

type countingVerifyEngine struct {
	fakeEngine
	verifyCalls *atomic.Int32
}

func (e *countingVerifyEngine) VerifyInputAPK(ctx context.Context, path string) ([]string, error) {
	e.verifyCalls.Add(1)
	return e.fakeEngine.VerifyInputAPK(ctx, path)
}

func TestDownloadTransportPrefersIPv4AndFallsBackAcrossPublicIPs(t *testing.T) {
	var tried []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	}))
	defer server.Close()
	_, port, _ := net.SplitHostPort(server.Listener.Addr().String())
	tr := &publicTransport{
		lookup: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{
				netip.MustParseAddr("2606:4700::1"), // IPv6 first in DNS
				netip.MustParseAddr("93.184.216.34"),
			}, nil
		},
		dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			tried = append(tried, addr)
			if strings.HasPrefix(addr, "93.184.216.34:") {
				return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
			}
			return nil, errors.New("network unreachable")
		},
	}
	req, _ := http.NewRequest(http.MethodGet, "http://example.org:"+port+"/file", nil)
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("expected IPv4-first connect to succeed: %v (tried=%v)", err, tried)
	}
	resp.Body.Close()
	if len(tried) != 1 || !strings.HasPrefix(tried[0], "93.184.216.34:") {
		t.Fatalf("expected IPv4 to be tried first, got tried=%v", tried)
	}
}

func makeTestAXML(t *testing.T, pkg string, utf8 bool) []byte {
	t.Helper()
	strs := []string{"manifest", "package", pkg}
	var poolData bytes.Buffer
	offsets := make([]uint32, len(strs))
	for i, s := range strs {
		offsets[i] = uint32(poolData.Len())
		if utf8 {
			poolData.WriteByte(byte(len(s)))
			poolData.WriteByte(byte(len(s)))
			poolData.WriteString(s)
			poolData.WriteByte(0)
		} else {
			binary.Write(&poolData, binary.LittleEndian, uint16(len(s)))
			for _, r := range s {
				binary.Write(&poolData, binary.LittleEndian, uint16(r))
			}
			binary.Write(&poolData, binary.LittleEndian, uint16(0))
		}
	}
	for poolData.Len()%4 != 0 {
		poolData.WriteByte(0)
	}
	poolHeaderSize := 28
	stringsStart := poolHeaderSize + len(strs)*4
	poolChunkSize := stringsStart + poolData.Len()
	var poolChunk bytes.Buffer
	binary.Write(&poolChunk, binary.LittleEndian, uint16(resStringPoolType))
	binary.Write(&poolChunk, binary.LittleEndian, uint16(poolHeaderSize))
	binary.Write(&poolChunk, binary.LittleEndian, uint32(poolChunkSize))
	binary.Write(&poolChunk, binary.LittleEndian, uint32(len(strs)))
	binary.Write(&poolChunk, binary.LittleEndian, uint32(0)) // styleCount
	var flags uint32
	if utf8 {
		flags = resStringPoolUTF8Flag
	}
	binary.Write(&poolChunk, binary.LittleEndian, flags)
	binary.Write(&poolChunk, binary.LittleEndian, uint32(stringsStart))
	binary.Write(&poolChunk, binary.LittleEndian, uint32(0)) // stylesStart
	for _, off := range offsets {
		binary.Write(&poolChunk, binary.LittleEndian, off)
	}
	poolChunk.Write(poolData.Bytes())

	// Start element chunk: header(16) + attrExt(20) + 1 attr(20) = 56 bytes.
	var elemChunk bytes.Buffer
	binary.Write(&elemChunk, binary.LittleEndian, uint16(resXMLStartElementType))
	binary.Write(&elemChunk, binary.LittleEndian, uint16(16))
	binary.Write(&elemChunk, binary.LittleEndian, uint32(56))
	binary.Write(&elemChunk, binary.LittleEndian, uint32(1))          // lineNumber
	binary.Write(&elemChunk, binary.LittleEndian, int32(-1))          // comment
	binary.Write(&elemChunk, binary.LittleEndian, int32(-1))          // ns
	binary.Write(&elemChunk, binary.LittleEndian, int32(0))           // name="manifest"
	binary.Write(&elemChunk, binary.LittleEndian, uint16(20))         // attrStart
	binary.Write(&elemChunk, binary.LittleEndian, uint16(20))         // attrSize
	binary.Write(&elemChunk, binary.LittleEndian, uint16(1))          // attrCount
	binary.Write(&elemChunk, binary.LittleEndian, uint16(0))          // idIndex
	binary.Write(&elemChunk, binary.LittleEndian, uint16(0))          // classIndex
	binary.Write(&elemChunk, binary.LittleEndian, uint16(0))          // styleIndex
	binary.Write(&elemChunk, binary.LittleEndian, int32(-1))          // attrNS
	binary.Write(&elemChunk, binary.LittleEndian, int32(1))           // attrName="package"
	binary.Write(&elemChunk, binary.LittleEndian, int32(2))           // rawValue=pkg
	binary.Write(&elemChunk, binary.LittleEndian, uint16(8))          // typedValue.size
	elemChunk.WriteByte(0)                                            // res0
	elemChunk.WriteByte(resTypedValueTypeString)                      // dataType
	binary.Write(&elemChunk, binary.LittleEndian, int32(2))           // data=pkg

	total := 8 + poolChunk.Len() + elemChunk.Len()
	var doc bytes.Buffer
	binary.Write(&doc, binary.LittleEndian, uint16(resXMLType))
	binary.Write(&doc, binary.LittleEndian, uint16(8))
	binary.Write(&doc, binary.LittleEndian, uint32(total))
	doc.Write(poolChunk.Bytes())
	doc.Write(elemChunk.Bytes())
	return doc.Bytes()
}

func TestReadAPKPackageNameAndCappedLogTailAndAPKPureWideRetry(t *testing.T) {
	// 1. Binary AndroidManifest.xml package name extraction (UTF-8 and UTF-16LE).
	for _, utf8 := range []bool{true, false} {
		apkBytes := makeZipBytes(t, map[string][]byte{
			"AndroidManifest.xml": makeTestAXML(t, "app.morphe.android.youtube", utf8),
		})
		apkPath := filepath.Join(t.TempDir(), fmt.Sprintf("yt-%v.apk", utf8))
		if err := os.WriteFile(apkPath, apkBytes, 0600); err != nil {
			t.Fatal(err)
		}
		got, err := readAPKPackageName(apkPath)
		if err != nil || got != "app.morphe.android.youtube" {
			t.Fatalf("utf8=%v: expected app.morphe.android.youtube, got %q (err=%v)", utf8, got, err)
		}
	}

	// 2. cappedLog preserves both head and tail error after Flush().
	var buf bytes.Buffer
	cl := newCappedLog(&buf, 200)
	cl.Write([]byte("HEAD-START\n"))
	cl.Write([]byte(strings.Repeat("x", 1000)))
	cl.Write([]byte("\nFINAL-ERROR-TAIL\n"))
	cl.Flush()
	out := buf.String()
	if !strings.Contains(out, "HEAD-START") || !strings.Contains(out, "FINAL-ERROR-TAIL") || !strings.Contains(out, "bytes omitted") {
		t.Fatalf("expected head, omission marker, and tail in cappedLog output; got:\n%s", out)
	}

	// 3. APKPure retries 503 once and retries wide x-abis when narrow candidates all fail ABI matching.
	arm32 := makeZipBytes(t, map[string][]byte{"lib/armeabi-v7a/liba.so": []byte("32")})
	arm64 := makeZipBytes(t, map[string][]byte{"lib/arm64-v8a/liba.so": []byte("64")})
	pbNarrow := makeAPKPureResponse([]apkpureCandidate{
		{PackageName: "com.reddit.frontpage", VersionCode: 2640090, VersionName: "2026.40.0", AssetType: "XAPK", AssetURL: "https://apkpure.example/r32.xapk", AssetSHA1: fmt.Sprintf("%x", sha1.Sum(arm32))},
	})
	pbWide := makeAPKPureResponse([]apkpureCandidate{
		{PackageName: "com.reddit.frontpage", VersionCode: 2640090, VersionName: "2026.40.0", AssetType: "XAPK", AssetURL: "https://apkpure.example/r32.xapk", AssetSHA1: fmt.Sprintf("%x", sha1.Sum(arm32))},
		{PackageName: "com.reddit.frontpage", VersionCode: 2640091, VersionName: "2026.40.0", AssetType: "XAPK", AssetURL: "https://apkpure.example/r64.xapk", AssetSHA1: fmt.Sprintf("%x", sha1.Sum(arm64))},
	})
	var versionCalls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		resp := func(code int, b []byte) *http.Response {
			return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(b)), Request: r}
		}
		switch r.URL.Path {
		case "/versions":
			n := versionCalls.Add(1)
			if n == 1 {
				return resp(503, []byte("busy")), nil
			}
			if r.Header.Get("x-abis") == "arm64-v8a,x86_64" {
				return resp(200, pbNarrow), nil
			}
			return resp(200, pbWide), nil
		case "/r32.xapk":
			return resp(200, arm32), nil
		case "/r64.xapk":
			return resp(200, arm64), nil
		}
		return resp(404, nil), nil
	})}
	goodCert := strings.Repeat("e", 64)
	c := defaults()
	c.DataDir = t.TempDir()
	c.APKPureURL = "https://apkpure.example/versions"
	s := testStore(t)
	svc, err := newService(c, s, &fakeEngine{inputCert: goodCert}, client)
	if err != nil {
		t.Fatal(err)
	}
	req := BuildRequest{
		PackageName:        "com.reddit.frontpage",
		Version:            "2026.40.0",
		Architectures:      []string{"arm64-v8a", "x86_64"},
		ExpectedSignatures: []string{goodCert},
	}
	var logBuf bytes.Buffer
	_, digest, ver, err := svc.resolveAndCacheAPK(context.Background(), req, &logBuf)
	if err != nil || ver != "2026.40.0" || digest != hashBytes(arm64) {
		t.Fatalf("expected 503 retry + wide ABI fallback to resolve arm64 2026.40.0; got ver=%q err=%v\nlog:\n%s", ver, err, logBuf.String())
	}

	// 4. signatureCommand lists and revokes TOFU-pinned upstream certificates cleanly.
	if _, err := s.db.Exec(`INSERT INTO package_signatures(package_name,cert_sha256,first_seen_at) VALUES(?,?,?)`, "tv.twitch.android.app", goodCert, 1700000000); err != nil {
		t.Fatal(err)
	}
	if err := signatureCommand(s, []string{"list"}); err != nil {
		t.Fatalf("signature list failed: %v", err)
	}
	if err := signatureCommand(s, []string{"revoke", "tv.twitch.android.app"}); err != nil {
		t.Fatalf("signature revoke failed: %v", err)
	}
	if err := signatureCommand(s, []string{"revoke", "tv.twitch.android.app"}); err == nil {
		t.Fatalf("expected second revoke of already-removed package to return error")
	}
}

func TestArchiveABIsMonolithicCompanionAndDeflatedSplit(t *testing.T) {
	// Monolithic pure-DEX APK containing an embedded companion .apk in assets/ must not be treated as a split archive.
	monoPath := filepath.Join(t.TempDir(), "mono.apk")
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("AndroidManifest.xml")
	w.Write([]byte("manifest"))
	w, _ = zw.Create("assets/wear_arm64_v8a.apk")
	w.Write([]byte("not-even-a-zip"))
	zw.Close()
	if err := os.WriteFile(monoPath, buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	abis, err := archiveABIs(monoPath, t.TempDir())
	if err != nil {
		t.Fatalf("monolithic APK with companion asset failed: %v", err)
	}
	if len(abis) != 0 {
		t.Fatalf("expected empty ABIs for pure-DEX monolithic APK, got %v", abis)
	}

	// Deflated nested APK inside an XAPK unpacks under tmpDir and extracts native ABI cleanly.
	var inner bytes.Buffer
	izw := zip.NewWriter(&inner)
	iw, _ := izw.Create("lib/arm64-v8a/libfoo.so")
	iw.Write([]byte("elf"))
	izw.Close()

	xapkPath := filepath.Join(t.TempDir(), "split.xapk")
	var outer bytes.Buffer
	ozw := zip.NewWriter(&outer)
	fh := &zip.FileHeader{Name: "base.apk", Method: zip.Deflate}
	ow, _ := ozw.CreateHeader(fh)
	ow.Write(inner.Bytes())
	ozw.Close()
	if err := os.WriteFile(xapkPath, outer.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	tmpDir := t.TempDir()
	abis, err = archiveABIs(xapkPath, tmpDir)
	if err != nil {
		t.Fatalf("deflated split archiveABIs failed: %v", err)
	}
	if !abis["arm64-v8a"] {
		t.Fatalf("expected arm64-v8a from deflated nested APK, got %v", abis)
	}
	entries, _ := os.ReadDir(tmpDir)
	if len(entries) != 0 {
		t.Fatalf("expected tmpDir to be clean after archiveABIs, found %d files", len(entries))
	}
}

func TestTOFUSignatureRotationSupport(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	v30 := strings.Repeat("a", 64)
	v31 := strings.Repeat("b", 64)
	evil := strings.Repeat("c", 64)

	// Case 1: Pin dual-signed [v31, v30], then verify legacy split signed only with [v30].
	pinned, _, err := s.checkOrPinSignature(ctx, "com.example.rot1", []string{v31, v30})
	if err != nil || !pinned {
		t.Fatalf("initial dual pin failed: pinned=%v err=%v", pinned, err)
	}
	if _, _, err := s.checkOrPinSignature(ctx, "com.example.rot1", []string{v30}); err != nil {
		t.Fatalf("expected legacy v30 cert from rotated chain to pass: %v", err)
	}
	if _, _, err := s.checkOrPinSignature(ctx, "com.example.rot1", []string{evil}); err == nil {
		t.Fatalf("expected unrelated cert to fail")
	}

	// Case 2: Pin legacy [v30], upgrade through dual-signed [v31, v30], then accept v31-only release.
	if _, _, err := s.checkOrPinSignature(ctx, "com.example.rot2", []string{v30}); err != nil {
		t.Fatalf("legacy pin failed: %v", err)
	}
	if _, _, err := s.checkOrPinSignature(ctx, "com.example.rot2", []string{v31, v30}); err != nil {
		t.Fatalf("dual-signed upgrade failed: %v", err)
	}
	if _, _, err := s.checkOrPinSignature(ctx, "com.example.rot2", []string{v31}); err != nil {
		t.Fatalf("expected v31-only release after dual-signed upgrade to pass: %v", err)
	}
}

func TestGPlaySessionIsolatedPerABIAndClearsOnRefreshFailure(t *testing.T) {
	var checkinCount int
	var failTOC bool
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/checkin":
			checkinCount++
			var body []byte
			body = append(body, (7<<3)|1)
			body = binary.LittleEndian.AppendUint64(body, uint64(0x1000+checkinCount))
			body = appendProtoBytes(body, 12, []byte(fmt.Sprintf("tok-%d", checkinCount)))
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body)), Header: http.Header{}}, nil
		case "/fdfe/uploadDeviceConfig":
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(nil)), Header: http.Header{}}, nil
		case "/fdfe/toc":
			if failTOC {
				return &http.Response{StatusCode: 500, Body: io.NopCloser(bytes.NewReader(nil)), Header: http.Header{}}, nil
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(nil)), Header: http.Header{}}, nil
		}
		return &http.Response{StatusCode: 404, Body: io.NopCloser(bytes.NewReader(nil)), Header: http.Header{}}, nil
	})}
	c := defaults()
	c.DataDir = t.TempDir()
	c.GPlayURL = "https://gplay.example"
	c.GPlayAuthToken = "direct-token"
	s := testStore(t)
	svc, err := newService(c, s, &fakeEngine{}, client)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.ensureGPlaySession(context.Background(), []string{"arm64-v8a"}, false); err != nil {
		t.Fatalf("arm64 session failed: %v", err)
	}
	if err := svc.ensureGPlaySession(context.Background(), []string{"armeabi-v7a"}, false); err != nil {
		t.Fatalf("arm32 session failed: %v", err)
	}
	if checkinCount != 2 {
		t.Fatalf("expected distinct checkins per ABI, got %d", checkinCount)
	}
	h64 := svc.gplaySnapshotHeaders([]string{"arm64-v8a"}).Get("X-DFE-Device-Id")
	h32 := svc.gplaySnapshotHeaders([]string{"armeabi-v7a"}).Get("X-DFE-Device-Id")
	if h64 == h32 || h64 == "" || h32 == "" {
		t.Fatalf("expected isolated device IDs per ABI, got arm64=%q arm32=%q", h64, h32)
	}

	// Partial forceRefresh failure must invalidate expiresAt so subsequent calls re-attempt refresh.
	failTOC = true
	if err := svc.ensureGPlaySession(context.Background(), []string{"arm64-v8a"}, true); err == nil {
		t.Fatalf("expected forceRefresh to fail when TOC returns 500")
	}
	failTOC = false
	if err := svc.ensureGPlaySession(context.Background(), []string{"arm64-v8a"}, false); err != nil {
		t.Fatalf("expected subsequent ensureGPlaySession to recover after failed forceRefresh: %v", err)
	}

	// Unknown/pruned pagination cursor must return 400 rather than a silent empty page.
	if _, err := s.list(context.Background(), strings.Repeat("9", 32), 10); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected sql.ErrNoRows for unknown before cursor, got %v", err)
	}
}
