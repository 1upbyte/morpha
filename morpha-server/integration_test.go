//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Run inside test/Dockerfile with the documented NSjail container settings.
// Only this test supplies a synthetic resolver/dialer; production always
// resolves public destinations and has no private-download bypass setting.
func TestRealSandboxPipeline(t *testing.T) {
	for _, storeType := range []string{"PKCS12", "BKS", "PKCS12-negative-serial"} {
		t.Run(storeType, func(t *testing.T) {
			c := defaults()
			c.DataDir = t.TempDir()
			c.Keystore = "/secrets/signing.p12"
			c.KeystoreType = storeType
			if storeType == "BKS" {
				c.Keystore = "/secrets/signing.bks"
			}
			if storeType == "PKCS12-negative-serial" {
				c.Keystore = "/secrets/signing-negative.p12"
				c.KeystoreType = "PKCS12"
			}
			c.KeystorePassword = "fixture-password"
			c.KeyPassword = "fixture-password"
			c.BuildCPUs = 1
			c.BuildTimeoutSecs = 120
			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
			defer cancel()
			e, err := newJavaEngine(ctx, c)
			if err != nil {
				t.Fatal(err)
			}
			badKey := c
			badKey.KeyPassword = "incorrect-password"
			if _, err = newJavaEngine(ctx, badKey); err == nil {
				t.Fatal("incorrect private-key password accepted")
			}
			s, err := openStore(c.DataDir)
			if err != nil {
				t.Fatal(err)
			}
			defer s.db.Close()
			if err = s.addToken("first", testSecret); err != nil {
				t.Fatal(err)
			}
			if err = s.addToken("second", otherSecret); err != nil {
				t.Fatal(err)
			}
			inputs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/app.apk":
					http.ServeFile(w, r, "/fixtures/fixture.apk")
				case "/patches.mpp":
					http.ServeFile(w, r, "/fixtures/fixture.mpp")
				default:
					http.NotFound(w, r)
				}
			}))
			defer inputs.Close()
			client, err := newDownloadClient("")
			if err != nil {
				t.Fatal(err)
			}
			transport := client.Transport.(*publicTransport)
			transport.lookup = func(context.Context, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("1.1.1.1")}, nil
			}
			transport.dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, inputs.Listener.Addr().String())
			}
			a, err := newService(c, s, e, client)
			if err != nil {
				t.Fatal(err)
			}
			if err = e.check(ctx); err != nil {
				t.Fatal(err)
			}
			if err = a.startup(); err != nil {
				t.Fatal(err)
			}
			workers := a.run(ctx)
			defer func() { cancel(); workers.Wait() }()
			apkDigest, _, err := fileDigest("/fixtures/fixture.apk")
			if err != nil {
				t.Fatal(err)
			}
			bundleDigest, _, err := fileDigest("/fixtures/fixture.mpp")
			if err != nil {
				t.Fatal(err)
			}
			label, _ := json.Marshal("quoted \"text\" \\ path\nnext")
			request := BuildRequest{PackageName: "com.example.fixture", Version: "1.0", APK: Input{URL: "https://fixture.example/app.apk", SHA256: apkDigest}, Bundles: []Bundle{{Source: "fixture", Version: "1", Input: Input{URL: "https://fixture.example/patches.mpp", SHA256: bundleDigest}, Patches: []Patch{{Name: "Fixture patch", Options: map[string]json.RawMessage{"enabled": json.RawMessage(`true`), "label": label}}}}}}
			// Fixture server is plain HTTP. Production HTTPS verification is tested
			// separately; use HTTP here so the fake dialer needs no trusted test CA.
			request.APK.URL = "http://fixture.example/app.apk"
			request.Bundles[0].URL = "http://fixture.example/patches.mpp"
			data, _ := json.Marshal(request)
			response := call(a.handler(), "POST", "/v1/builds", testSecret, data)
			if response.Code != 202 {
				t.Fatal(response.Body.String())
			}
			var submitted struct {
				Job Job `json:"job"`
			}
			if err = json.Unmarshal(response.Body.Bytes(), &submitted); err != nil {
				t.Fatal(err)
			}
			var job Job
			for ctx.Err() == nil {
				job, err = s.get(ctx, submitted.Job.ID)
				if err != nil {
					t.Fatal(err)
				}
				if job.Status == "succeeded" || job.Status == "failed" {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			if job.Status != "succeeded" {
				log, _ := os.ReadFile(filepath.Join(c.DataDir, "jobs", job.ID, "build.log"))
				t.Fatalf("real build: %s %s\n%s", job.Status, job.Error, log)
			}
			log, _ := os.ReadFile(filepath.Join(c.DataDir, "jobs", job.ID, "build.log"))
			if !strings.Contains(string(log), "fixture isolation checks passed") {
				t.Fatal("fixture patch did not run")
			}
			var result BuildResult
			if err = json.Unmarshal(job.Result, &result); err != nil {
				t.Fatal(err)
			}
			if len(result.AppliedPatches) != 1 || result.AppliedPatches[0] != "Fixture patch" || result.SigningCertificateSHA256 != e.cert {
				t.Fatalf("incorrect report: %+v", result)
			}
			download := call(a.handler(), "GET", "/v1/builds/"+job.ID+"/apk", otherSecret, nil)
			if download.Code != 200 || int64(download.Body.Len()) != result.Size || hashBytes(download.Body.Bytes()) != result.SHA256 {
				t.Fatal("authenticated APK delivery did not match the signed build")
			}
			// apksigner Sign() verifies the APK. Also verify its embedded certificate
			// matches the configured one instead of trusting the server's metadata.
			var verify strings.Builder
			if err = runProcess(ctx, c.Java, []string{"-cp", c.SignerClasspath, "com.android.apksigner.ApkSignerTool", "verify", "--print-certs", filepath.Join(c.DataDir, "jobs", job.ID, "result.apk")}, minimalEnv(), &verify); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(strings.ToLower(verify.String()), e.cert) {
				t.Fatalf("wrong signing identity: %s", verify.String())
			}
			again := call(a.handler(), "POST", "/v1/builds", otherSecret, data)
			if again.Code != 200 {
				t.Fatal("completed real build was not reused")
			}
			noAuth := call(a.handler(), "GET", "/v1/builds/"+job.ID+"/apk", "", nil)
			if noAuth.Code != 401 {
				t.Fatal("APK exposed without token")
			}
			if err = validateReport(request, EngineReport{Success: true, PackageName: request.PackageName, PackageVersion: request.Version}); err == nil {
				t.Fatal("omitted patch was accepted")
			}
			if storeType == "PKCS12" {
				request.Bundles[0].Patches[0].Options["unknown_option"] = json.RawMessage(`true`)
				bad, _ := json.Marshal(request)
				response = call(a.handler(), "POST", "/v1/builds", testSecret, bad)
				if response.Code != 202 {
					t.Fatal(response.Body.String())
				}
				if err = json.Unmarshal(response.Body.Bytes(), &submitted); err != nil {
					t.Fatal(err)
				}
				for ctx.Err() == nil {
					failed, err := s.get(ctx, submitted.Job.ID)
					if err != nil {
						t.Fatal(err)
					}
					if failed.Status == "failed" {
						if !strings.Contains(failed.Error, "unknown option") {
							t.Fatal(failed.Error)
						}
						break
					}
					if failed.Status == "succeeded" {
						t.Fatal("unknown option silently omitted")
					}
					time.Sleep(100 * time.Millisecond)
				}
				if ctx.Err() != nil {
					t.Fatal(ctx.Err())
				}
				if result := call(a.handler(), "GET", "/v1/builds/"+submitted.Job.ID+"/apk", otherSecret, nil); result.Code != 409 {
					t.Fatal("failed build published an APK")
				}
			}
		})
	}
}

func TestRealResourceLimitsAndCancellation(t *testing.T) {
	c := defaults()
	c.BuildCPUs = 1
	c.BuildMemoryMB = 2048
	e := &javaEngine{c: c}
	work := t.TempDir()
	var output strings.Builder
	if err := e.jailed(context.Background(), work, []string{"/bin/sh", "-c", "ulimit -v; nproc"}, &output); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(output.String()) != "2097152\n1" {
		t.Fatalf("resource settings not applied: %q", output.String())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := e.jailed(ctx, work, []string{"/bin/sh", "-c", "while :; do echo tick >> /work/heartbeat; sleep 0.05; done"}, io.Discard); err == nil {
		t.Fatal("worker ignored cancellation")
	}
	if time.Since(start) > 4*time.Second {
		t.Fatal("worker did not stop promptly")
	}
	before, err := os.ReadFile(filepath.Join(work, "heartbeat"))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	after, err := os.ReadFile(filepath.Join(work, "heartbeat"))
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("child processes survived cancellation")
	}
}

func TestRealAPKPureFetchAndSignatureVerification(t *testing.T) {
	c := defaults()
	c.DataDir = t.TempDir()
	c.Keystore = "/secrets/signing.p12"
	c.KeystoreType = "PKCS12"
	c.KeystorePassword = "fixture-password"
	c.KeyPassword = "fixture-password"
	c.BuildCPUs = 1
	c.BuildTimeoutSecs = 120
	c.APKPureURL = "http://apkpure.example/m/v3/cms/app_version"
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()
	e, err := newJavaEngine(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	s, err := openStore(c.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	if err = s.addToken("first", testSecret); err != nil {
		t.Fatal(err)
	}
	protoResp := makeAPKPureResponse([]apkpureCandidate{
		{PackageName: "com.example.fixture", VersionCode: 1, VersionName: "1.0", AssetType: "APK", AssetURL: "http://apkpure.example/fixture-signed.apk"},
	})
	inputs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/m/v3/cms/app_version":
			w.Write(protoResp)
		case "/fixture-signed.apk":
			http.ServeFile(w, r, "/fixtures/fixture-signed.apk")
		case "/patches.mpp":
			http.ServeFile(w, r, "/fixtures/fixture.mpp")
		default:
			http.NotFound(w, r)
		}
	}))
	defer inputs.Close()
	client, err := newDownloadClient("")
	if err != nil {
		t.Fatal(err)
	}
	transport := client.Transport.(*publicTransport)
	transport.lookup = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("1.1.1.1")}, nil
	}
	transport.dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, inputs.Listener.Addr().String())
	}
	a, err := newService(c, s, e, client)
	if err != nil {
		t.Fatal(err)
	}
	if err = a.startup(); err != nil {
		t.Fatal(err)
	}
	workers := a.run(ctx)
	defer func() { cancel(); workers.Wait() }()

	bundleDigest, _, err := fileDigest("/fixtures/fixture.mpp")
	if err != nil {
		t.Fatal(err)
	}
	// Request has NO apk.url — server fetches from APKPure and verifies real apksigner cert.
	request := BuildRequest{
		PackageName:        "com.example.fixture",
		Version:            "1.0",
		VersionCode:        1,
		ExpectedSignatures: []string{e.cert},
		Bundles: []Bundle{{
			Source:  "fixture",
			Version: "1",
			Input:   Input{URL: "http://apkpure.example/patches.mpp", SHA256: bundleDigest},
			Patches: []Patch{{Name: "Fixture patch", Options: map[string]json.RawMessage{
				"enabled": json.RawMessage(`true`),
				"label":   json.RawMessage(`"quoted \"text\" \\ path\nnext"`),
			}}},
		}},
	}
	data, _ := json.Marshal(request)
	response := call(a.handler(), "POST", "/v1/builds", testSecret, data)
	if response.Code != 202 {
		t.Fatalf("submit failed: %d %s", response.Code, response.Body.String())
	}
	var submitted struct {
		Job Job `json:"job"`
	}
	if err = json.Unmarshal(response.Body.Bytes(), &submitted); err != nil {
		t.Fatal(err)
	}
	var job Job
	for ctx.Err() == nil {
		job, err = s.get(ctx, submitted.Job.ID)
		if err != nil {
			t.Fatal(err)
		}
		if job.Status == "succeeded" || job.Status == "failed" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if job.Status != "succeeded" {
		log, _ := os.ReadFile(filepath.Join(c.DataDir, "jobs", job.ID, "build.log"))
		t.Fatalf("APKPure build failed: %s %s\n%s", job.Status, job.Error, log)
	}

	// Wrong expected signature must fail during real apksigner verification.
	request.ExpectedSignatures = []string{strings.Repeat("f", 64)}
	badData, _ := json.Marshal(request)
	badResp := call(a.handler(), "POST", "/v1/builds", testSecret, badData)
	if badResp.Code != 202 {
		t.Fatalf("submit bad sig: %d %s", badResp.Code, badResp.Body.String())
	}
	if err = json.Unmarshal(badResp.Body.Bytes(), &submitted); err != nil {
		t.Fatal(err)
	}
	for ctx.Err() == nil {
		job, err = s.get(ctx, submitted.Job.ID)
		if err != nil {
			t.Fatal(err)
		}
		if job.Status == "succeeded" || job.Status == "failed" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if job.Status != "failed" || !strings.Contains(job.Error, "does not match expected upstream signature") {
		t.Fatalf("expected signature mismatch failure, got status=%s err=%q", job.Status, job.Error)
	}
}

func TestRealHybridGPlayAndAPKPureFallback(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	signedAPK, err := os.ReadFile("/fixtures/fixture-signed.apk")
	if err != nil {
		t.Fatal(err)
	}
	bundleBytes, err := os.ReadFile("/fixtures/fixture.mpp")
	if err != nil {
		t.Fatal(err)
	}

	c := defaults()
	c.DataDir = t.TempDir()
	c.Keystore = "/secrets/signing.p12"
	c.KeystorePassword = "fixture-password"
	c.KeyPassword = "fixture-password"
	c.APKPureURL = "http://apkpure.example/versions"
	c.GPlayURL = "http://gplay.example"
	c.GPlayEmail = "burner@example.com"
	c.GPlayAASToken = "aas_et/test-token"
	c.Tokens = map[string]string{"integration": testSecret}
	c.BuildMemoryMB = 2048
	c.BuildCPUs = 1

	s, err := openStore(c.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	if err = s.syncTokens(c.Tokens); err != nil {
		t.Fatal(err)
	}
	e, err := newJavaEngine(ctx, c)
	if err != nil {
		t.Fatal(err)
	}

	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		resp := func(code int, body []byte) *http.Response {
			return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body)), Request: r}
		}
		switch r.URL.Host {
		case "gplay.example":
			switch r.URL.Path {
			case "/checkin":
				return resp(200, makeGPlayCheckinResp(0x1122334455667788, "chk")), nil
			case "/auth":
				return resp(200, []byte("Auth=ya29.integration\n")), nil
			case "/fdfe/uploadDeviceConfig":
				return resp(200, appendProtoBytes(nil, 1, appendProtoBytes(nil, 28, appendProtoString(nil, 1, "devtok")))), nil
			case "/fdfe/toc":
				return resp(200, appendProtoBytes(nil, 1, appendProtoBytes(nil, 6, appendProtoString(nil, 22, "cookie")))), nil
			case "/fdfe/details":
				return resp(200, makeGPlayDetailsResp("com.example.fixture", "1.0", 1)), nil
			case "/fdfe/purchase":
				return resp(200, makeGPlayBuyResp("dtok-1")), nil
			case "/fdfe/delivery":
				return resp(200, makeGPlayDeliveryResp("http://cdn.gplay.example/fixture.apk", signedAPK, "", "", nil)), nil
			}
		case "cdn.gplay.example":
			if r.URL.Path == "/fixture.apk" {
				return resp(200, signedAPK), nil
			}
		case "apkpure.example":
			if r.URL.Path == "/patches.mpp" {
				return resp(200, bundleBytes), nil
			}
		}
		return resp(404, nil), nil
	})}

	a, err := newService(c, s, e, client)
	if err != nil {
		t.Fatal(err)
	}
	if err = a.startup(); err != nil {
		t.Fatal(err)
	}
	workers := a.run(ctx)
	defer func() { cancel(); workers.Wait() }()

	bundleDigest, _, err := fileDigest("/fixtures/fixture.mpp")
	if err != nil {
		t.Fatal(err)
	}
	request := BuildRequest{
		PackageName:        "com.example.fixture",
		Version:            "1.0",
		ExpectedSignatures: []string{e.cert},
		Bundles: []Bundle{{
			Source:  "fixture",
			Version: "1",
			Input:   Input{URL: "http://apkpure.example/patches.mpp", SHA256: bundleDigest},
			Patches: []Patch{{Name: "Fixture patch", Options: map[string]json.RawMessage{
				"enabled": json.RawMessage(`true`),
				"label":   json.RawMessage(`"quoted \"text\" \\ path\nnext"`),
			}}},
		}},
	}
	data, _ := json.Marshal(request)
	response := call(a.handler(), "POST", "/v1/builds", testSecret, data)
	if response.Code != 202 {
		t.Fatalf("submit failed: %d %s", response.Code, response.Body.String())
	}
	var submitted struct {
		Job Job `json:"job"`
	}
	if err = json.Unmarshal(response.Body.Bytes(), &submitted); err != nil {
		t.Fatal(err)
	}
	var job Job
	for ctx.Err() == nil {
		job, err = s.get(ctx, submitted.Job.ID)
		if err != nil {
			t.Fatal(err)
		}
		if job.Status == "succeeded" || job.Status == "failed" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	logBytes, _ := os.ReadFile(filepath.Join(c.DataDir, "jobs", job.ID, "build.log"))
	if job.Status != "succeeded" {
		t.Fatalf("GPlay build failed: %s %s\n%s", job.Status, job.Error, logBytes)
	}
	if !strings.Contains(string(logBytes), "Fetched com.example.fixture 1.0 from Google Play") {
		t.Fatalf("expected Google Play primary fetch in log:\n%s", logBytes)
	}
}
