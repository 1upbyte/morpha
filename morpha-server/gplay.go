package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultGPlayURL        = "https://android.clients.google.com"
	defaultGPlayLocale     = "en_US"
	defaultGPlaySDKVersion = 37
	gplayClientSig         = "38918a453d07199354f8b19af05ec6562ced5788"
	gplayVendingVersion    = "84582130"
	gplayVendingVersionStr = "45.8.21-31 [0] [PR] 747433787"
	gplayGSFVersion        = 250932233
	gplayDFETargets        = "CAESN/qigQYC2AMBFfUbyA7SM5Ij/CvfBoIDgxHqGP8R3xzIBvoQtBKFDZ4HAY4FrwSVMasHBO0O2Q8akgYRAQECAQO7AQEpKZ0CnwECAwRrAQYBr9PPAoK7sQMBAQMCBAkIDAgBAwEDBAICBAUZEgMEBAMLAQEBBQEBAcYBARYED+cBfS8CHQEKkAEMMxcBIQoUDwYHIjd3DQ4MFk0JWGYZEREYAQOLAYEBFDMIEYMBAgICAgICOxkCD18LGQKEAcgDBIQBAgGLARkYCy8oBTJlBCUocxQn0QUBDkkGxgNZQq0BZSbeAmIDgAEBOgGtAaMCDAOQAZ4BBIEBKUtQUYYBQscDDxPSARA1oAEHAWmnAsMB2wFyywGLAxol+wImlwOOA80CtwN26A0WjwJVbQEJPAH+BRDeAfkHK/ABASEBCSAaHQemAzkaRiu2Ad8BdXeiAwEBGBUBBN4LEIABK4gB2AFLfwECAdoENq0CkQGMBsIBiQEtiwGgA1zyAUQ4uwS8AwhsvgPyAcEDF27vApsBHaICGhl3GSKxAR8MC6cBAgItmQYG9QIeywLvAeYBDArLAh8HASI4ELICDVmVBgsY/gHWARtcAsMBpALiAdsBA7QBpAJmIArpByn0AyAKBwHTARIHAX8D+AMBcRIBBbEDmwUBMacCHAciNp0BAQF0OgQLJDuSAh54kwFSP0eeAQQ4M5EBQgMEmwFXywFo0gFyWwMcapQBBugBPUW2AVgBKmy3AR6PAbMBGQxrUJECvQR+8gFoWDsYgQNwRSczBRXQAgtRswEW0ALMAREYAUEBIG6yATYCRE8OxgER8gMBvQEDRkwLc8MBTwHZAUOnAXiiBakDIbYBNNcCIUmuArIBSakBrgFHKs0EgwV/G3AD0wE6LgECtQJ4xQFwFbUCjQPkBS6vAQqEAUZF3QIM9wEhCoYCQhXsBCyZArQDugIziALWAdIBlQHwBdUErQE6qQaSA4EEIvYBHir9AQVLmgMCApsCKAwHuwgrENsBAjNYswEVmgIt7QJnN4wDEnta+wGfAcUBxgEtEFXQAQWdAUAeBcwBAQM7rAEJATJ0LENrdh73A6UBhAE+qwEeASxLZUMhDREuH0CGARbd7K0GlQo"
	gplayDFEPhenotype      = "H4sIAAAAAAAAAB3OO3KjMAAA0KRNuWXukBkBQkAJ2MhgAZb5u2GCwQZbCH_EJ77QHmgvtDtbv-Z9_H63zXXU0NVPB1odlyGy7751Q3CitlPDvFd8lxhz3tpNmz7P92CFw73zdHU2Ie0Ad2kmR8lxhiErTFLt3RPGfJQHSDy7Clw10bg8kqf2owLokN4SecJTLoSwBnzQSd652_MOf2d1vKBNVedzg4ciPoLz2mQ8efGAgYeLou-l-PXn_7Sna1MfhHuySxt-4esulEDp8Sbq54CPPKjpANW-lkU2IZ0F92LBI-ukCKSptqeq1eXU96LD9nZfhKHdtjSWwJqUm_2r6pMHOxk01saVanmNopjX3YxQafC4iC6T55aRbC8nTI98AF_kItIQAJb5EQxnKTO7TZDWnr01HVPxelb9A2OWX6poidMWl16K54kcu_jhXw-JSBQkVcD_fPsLSZu6joIBAAA"
)

type gplaySessionState struct {
	gsfID             uint64
	checkinToken      string
	deviceConfigToken string
	authToken         string
	dfeCookie         string
	expiresAt         time.Time
}

type gplaySession struct {
	mu    sync.Mutex
	byABI map[string]*gplaySessionState
}

func gplayABIKey(abis []string) string {
	if len(abis) == 0 {
		return "default"
	}
	return strings.Join(abis, ",")
}

func (g *gplaySession) stateLocked(abis []string) *gplaySessionState {
	if g.byABI == nil {
		g.byABI = map[string]*gplaySessionState{}
	}
	key := gplayABIKey(abis)
	st, ok := g.byABI[key]
	if !ok {
		st = &gplaySessionState{}
		g.byABI[key] = st
	}
	return st
}

type gplayAppDetails struct {
	PackageName   string
	VersionCode   int64
	VersionString string
}

type gplayCookie struct {
	Name  string
	Value string
}

type gplaySplit struct {
	Name        string
	DownloadURL string
	SHA1        string
	SHA256      string
}

type gplayDeliveryData struct {
	DownloadURL string
	SHA1        string
	SHA256      string
	Cookies     []gplayCookie
	Splits      []gplaySplit
}

func (c Config) gplayEnabled() bool {
	return strings.TrimSpace(c.GPlayAuthToken) != "" ||
		(strings.TrimSpace(c.GPlayEmail) != "" && strings.TrimSpace(c.GPlayAASToken) != "")
}

func (a *Service) gplayBaseURL() string {
	if strings.TrimSpace(a.c.GPlayURL) != "" {
		return strings.TrimRight(strings.TrimSpace(a.c.GPlayURL), "/")
	}
	return defaultGPlayURL
}

func (a *Service) gplayLocale() string {
	if strings.TrimSpace(a.c.GPlayLocale) != "" {
		return strings.TrimSpace(a.c.GPlayLocale)
	}
	return defaultGPlayLocale
}

func (a *Service) gplaySDKVersion() int {
	if a.c.GPlaySDKVersion > 0 {
		return a.c.GPlaySDKVersion
	}
	return defaultGPlaySDKVersion
}

// exchangeGPlayOAuthToken converts a one-time Google EmbeddedSetup oauth_token
// ("oauth2_4/...") into a reusable AAS token ("aas_et/...").
func exchangeGPlayOAuthToken(ctx context.Context, client *http.Client, baseURL, email, oauthToken string, sdkVersion int) (string, error) {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = defaultGPlayURL
	}
	baseURL = strings.TrimRight(baseURL, "/")
	if sdkVersion <= 0 {
		sdkVersion = defaultGPlaySDKVersion
	}
	var aidBytes [8]byte
	if _, err := rand.Read(aidBytes[:]); err != nil {
		return "", err
	}
	androidID := hex.EncodeToString(aidBytes[:])
	form := url.Values{
		"accountType":                 {"HOSTED_OR_GOOGLE"},
		"Email":                       {strings.TrimSpace(email)},
		"Token":                       {strings.TrimSpace(oauthToken)},
		"ACCESS_TOKEN":                {"1"},
		"add_account":                 {"1"},
		"has_permission":              {"1"},
		"app":                         {"com.google.android.gms"},
		"callerPkg":                   {"com.google.android.gms"},
		"callerSig":                   {gplayClientSig},
		"client_sig":                  {gplayClientSig},
		"androidId":                   {androidID},
		"device_country":              {"us"},
		"operatorCountry":             {"us"},
		"droidguard_results":          {"dummy123"},
		"get_accountid":               {"1"},
		"google_play_services_version": {strconv.Itoa(gplayGSFVersion)},
		"lang":                        {"en"},
		"sdk_version":                 {strconv.Itoa(sdkVersion)},
		"service":                     {"ac2dm"},
		"source":                      {"android"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/auth", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("app", "com.google.android.gms")
	req.Header.Set("User-Agent", "GoogleAuth/1.4")
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("Google Play auth request failed: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	kv := parseGPlayFormReply(string(body))
	if tok := strings.TrimSpace(kv["token"]); tok != "" {
		return tok, nil
	}
	if errMsg := kv["error"]; errMsg != "" {
		return "", fmt.Errorf("Google Play OAuth exchange rejected: %s", errMsg)
	}
	return "", fmt.Errorf("Google Play OAuth exchange failed (HTTP %d)", resp.StatusCode)
}

func (a *Service) fetchFromGooglePlay(ctx context.Context, r BuildRequest, expectedSigs []string, log io.Writer) (string, string, []string, error) {
	if !a.c.gplayEnabled() {
		return "", "", nil, errors.New("Google Play not configured")
	}
	if err := a.ensureGPlaySession(ctx, r.Architectures, false); err != nil {
		return "", "", nil, err
	}

	details, detErr := a.gplayDetails(ctx, r.PackageName, r.Architectures)
	if detErr != nil && errors.Is(detErr, errGPlayUnauthorized) {
		if err := a.ensureGPlaySession(ctx, r.Architectures, true); err != nil {
			return "", "", nil, err
		}
		details, detErr = a.gplayDetails(ctx, r.PackageName, r.Architectures)
	}

	var targetVC int64
	if detErr == nil && details.VersionCode > 0 && details.VersionString == r.Version {
		targetVC = details.VersionCode
	} else if r.VersionCode > 0 {
		targetVC = r.VersionCode
	} else if detErr != nil {
		return "", "", nil, detErr
	} else {
		return "", "", nil, fmt.Errorf("Google Play currently serves %s (wanted %s)", details.VersionString, r.Version)
	}

	fmt.Fprintf(log, "Trying Google Play for %s %s (versionCode=%d)...\n", r.PackageName, r.Version, targetVC)
	delivery, err := a.gplayPurchaseAndDeliver(ctx, r.PackageName, targetVC, r.Architectures)
	if err != nil && errors.Is(err, errGPlayUnauthorized) {
		if authErr := a.ensureGPlaySession(ctx, r.Architectures, true); authErr != nil {
			return "", "", nil, authErr
		}
		delivery, err = a.gplayPurchaseAndDeliver(ctx, r.PackageName, targetVC, r.Architectures)
	}
	if err != nil {
		return "", "", nil, err
	}
	if delivery.DownloadURL == "" {
		return "", "", nil, errors.New("Google Play returned no APK download URL")
	}

	tmpPath, sha256Hex, err := a.downloadGPlayArchive(ctx, r.PackageName, delivery, r.APK.SHA256)
	if err != nil {
		return "", "", nil, err
	}

	foundABIs, abiErr := archiveABIs(tmpPath, filepath.Join(a.c.DataDir, "tmp"))
	if abiErr != nil {
		os.Remove(tmpPath)
		return "", "", nil, fmt.Errorf("invalid APK archive from Google Play: %w", abiErr)
	}
	if !archiveMatchesABIs(foundABIs, r.Architectures) {
		os.Remove(tmpPath)
		return "", "", nil, fmt.Errorf("Google Play release ABI mismatch (wanted %v, found %v)", r.Architectures, abiKeys(foundABIs))
	}

	certs, sigErr := a.verifyTrustedInputAPK(ctx, r.PackageName, tmpPath, expectedSigs, log)
	if sigErr != nil {
		os.Remove(tmpPath)
		return "", "", nil, sigErr
	}
	fmt.Fprintf(log, "Fetched %s %s from Google Play (versionCode=%d, splits=%d, sha256=%s)\n",
		r.PackageName, r.Version, targetVC, len(delivery.Splits), sha256Hex)
	return tmpPath, sha256Hex, certs, nil
}

var errGPlayUnauthorized = errors.New("google play unauthorized")

func (a *Service) ensureGPlaySession(ctx context.Context, abis []string, forceRefresh bool) error {
	a.gplay.mu.Lock()
	defer a.gplay.mu.Unlock()
	st := a.gplay.stateLocked(abis)
	if !forceRefresh && st.authToken != "" && st.gsfID != 0 && time.Now().Before(st.expiresAt) {
		return nil
	}
	// Reset expiry and device-bound tokens before refreshing so a partial failure
	// can never leave a half-refreshed session marked valid for subsequent requests.
	st.expiresAt = time.Time{}
	if forceRefresh {
		st.deviceConfigToken = ""
		st.dfeCookie = ""
	}
	sdk := a.gplaySDKVersion()
	locale := a.gplayLocale()
	deviceCfg := encodeGPlayDeviceConfig(abis, locale)

	// Step 1: Checkin to obtain GSF Android ID and checkin consistency token.
	if st.gsfID == 0 || forceRefresh {
		gsfID, checkinTok, err := a.gplayCheckin(ctx, deviceCfg, sdk, locale)
		if err != nil {
			return err
		}
		st.gsfID = gsfID
		st.checkinToken = checkinTok
		st.deviceConfigToken = ""
		st.dfeCookie = ""
	}

	// Step 2: Obtain auth token (either direct config token or AAS -> Auth exchange).
	if direct := strings.TrimSpace(a.c.GPlayAuthToken); direct != "" {
		st.authToken = direct
	} else {
		authTok, err := a.gplayRequestAuthToken(ctx, st.gsfID, sdk)
		if err != nil {
			return err
		}
		st.authToken = authTok
	}

	// Step 3: Upload device configuration (best-effort if server returns a token).
	if devTok, err := a.gplayUploadDeviceConfig(ctx, st, deviceCfg, abis); err == nil && devTok != "" {
		st.deviceConfigToken = devTok
	}

	// Step 4: Fetch TOC / DFE cookie (auto-accept ToS if required).
	if err := a.gplayTOC(ctx, st, abis); err != nil {
		return err
	}

	st.expiresAt = time.Now().Add(45 * time.Minute)
	return nil
}

func (a *Service) gplayHeadersLocked(st *gplaySessionState, abis []string) http.Header {
	sdk := a.gplaySDKVersion()
	locale := a.gplayLocale()
	platforms := "arm64-v8a;armeabi-v7a;armeabi"
	if len(abis) > 0 {
		platforms = strings.Join(abis, ";")
	}
	release := strconv.Itoa(sdk - 20)
	if sdk < 30 {
		release = "14"
	}
	ua := fmt.Sprintf("Android-Finsky/%s (api=3,versionCode=%s,sdk=%d,device=tegu,hardware=tegu,product=tegu,platformVersionRelease=%s,model=Pixel%%209a,buildId=BD4A.250405.003,isWideScreen=0,supportedAbis=%s)",
		url.QueryEscape(gplayVendingVersionStr), gplayVendingVersion, sdk, release, platforms)
	h := http.Header{}
	if st.authToken != "" {
		h.Set("Authorization", "Bearer "+st.authToken)
	}
	h.Set("User-Agent", ua)
	if st.gsfID != 0 {
		h.Set("X-DFE-Device-Id", strconv.FormatUint(st.gsfID, 16))
	}
	h.Set("Accept-Language", strings.ReplaceAll(locale, "_", "-"))
	h.Set("X-DFE-Encoded-Targets", gplayDFETargets)
	h.Set("X-DFE-Phenotype", gplayDFEPhenotype)
	h.Set("X-DFE-Client-Id", "am-android-google")
	h.Set("X-DFE-Network-Type", "4")
	h.Set("X-DFE-Content-Filters", "")
	h.Set("X-Limit-Ad-Tracking-Enabled", "false")
	h.Set("X-Ad-Id", "")
	h.Set("X-DFE-UserLanguages", locale)
	h.Set("X-DFE-Request-Params", "timeoutMs=4000")
	h.Set("X-DFE-MCCMCN", "310260")
	if st.checkinToken != "" {
		h.Set("X-DFE-Device-Checkin-Consistency-Token", st.checkinToken)
	}
	if st.deviceConfigToken != "" {
		h.Set("X-DFE-Device-Config-Token", st.deviceConfigToken)
	}
	if st.dfeCookie != "" {
		h.Set("X-DFE-Cookie", st.dfeCookie)
	}
	return h
}

func (a *Service) gplayCheckin(ctx context.Context, deviceCfg []byte, sdk int, locale string) (uint64, string, error) {
	payload := encodeGPlayCheckinRequest(deviceCfg, sdk, locale)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.gplayBaseURL()+"/checkin", bytes.NewReader(payload))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("app", "com.google.android.gms")
	req.Header.Set("User-Agent", "GoogleAuth/1.4 (tegu BD4A.250405.003)")
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, "", errors.New("Google Play checkin failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, "", fmt.Errorf("Google Play checkin returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return 0, "", err
	}
	gsfID, consistencyToken := decodeGPlayCheckinResponse(body)
	if gsfID == 0 {
		return 0, "", errors.New("Google Play checkin returned no androidId")
	}
	return gsfID, consistencyToken, nil
}

func (a *Service) gplayRequestAuthToken(ctx context.Context, gsfID uint64, sdk int) (string, error) {
	form := url.Values{
		"Email":                       {strings.TrimSpace(a.c.GPlayEmail)},
		"Token":                       {strings.TrimSpace(a.c.GPlayAASToken)},
		"androidId":                   {strconv.FormatUint(gsfID, 16)},
		"app":                         {"com.android.vending"},
		"callerPkg":                   {"com.google.android.gms"},
		"callerSig":                   {gplayClientSig},
		"check_email":                 {"1"},
		"client_sig":                  {gplayClientSig},
		"device_country":              {"us"},
		"google_play_services_version": {strconv.Itoa(gplayGSFVersion)},
		"lang":                        {"en"},
		"oauth2_foreground":           {"1"},
		"sdk_version":                 {strconv.Itoa(sdk)},
		"service":                     {"oauth2:https://www.googleapis.com/auth/googleplay"},
		"system_partition":            {"1"},
		"token_request_options":       {"CAA4AVAB"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.gplayBaseURL()+"/auth", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("app", "com.google.android.gms")
	req.Header.Set("device", strconv.FormatUint(gsfID, 16))
	req.Header.Set("User-Agent", "GoogleAuth/1.4 (tegu BD4A.250405.003)")
	resp, err := a.client.Do(req)
	if err != nil {
		return "", errors.New("Google Play auth token request failed")
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	kv := parseGPlayFormReply(string(body))
	if auth := strings.TrimSpace(kv["auth"]); auth != "" {
		return auth, nil
	}
	if errMsg := kv["error"]; errMsg != "" {
		return "", fmt.Errorf("Google Play auth failed: %s", errMsg)
	}
	return "", fmt.Errorf("Google Play auth returned HTTP %d without auth token", resp.StatusCode)
}

func (a *Service) gplayUploadDeviceConfig(ctx context.Context, st *gplaySessionState, deviceCfg []byte, abis []string) (string, error) {
	var body []byte
	body = appendProtoBytes(body, 1, deviceCfg)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.gplayBaseURL()+"/fdfe/uploadDeviceConfig", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header = a.gplayHeadersLocked(st, abis)
	req.Header.Set("Content-Type", "application/x-protobuf")
	resp, err := a.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("uploadDeviceConfig HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return "", err
	}
	var token string
	walkProtoBytes(data, 1, func(payload []byte) {
		walkProtoBytes(payload, 28, func(u []byte) {
			walkProtoBytes(u, 1, func(v []byte) { token = string(v) })
		})
	})
	return token, nil
}

func (a *Service) gplayTOC(ctx context.Context, st *gplaySessionState, abis []string) error {
	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.gplayBaseURL()+"/fdfe/toc", nil)
		if err != nil {
			return err
		}
		req.Header = a.gplayHeadersLocked(st, abis)
		resp, err := a.client.Do(req)
		if err != nil {
			return errors.New("Google Play toc request failed")
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		if readErr != nil {
			return readErr
		}
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return errGPlayUnauthorized
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("Google Play toc returned HTTP %d", resp.StatusCode)
		}
		var cookie, tosToken string
		walkProtoBytes(data, 1, func(payload []byte) {
			walkProtoBytes(payload, 6, func(toc []byte) {
				walkProtoBytes(toc, 7, func(v []byte) { tosToken = string(v) })
				walkProtoBytes(toc, 22, func(v []byte) { cookie = string(v) })
			})
		})
		if cookie != "" {
			st.dfeCookie = cookie
		}
		if tosToken != "" && attempt == 0 {
			form := url.Values{"tost": {tosToken}, "toscme": {"false"}}
			acceptReq, err := http.NewRequestWithContext(ctx, http.MethodPost, a.gplayBaseURL()+"/fdfe/acceptTos", strings.NewReader(form.Encode()))
			if err != nil {
				return err
			}
			acceptReq.Header = a.gplayHeadersLocked(st, abis)
			acceptReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			acceptResp, err := a.client.Do(acceptReq)
			if err != nil {
				return err
			}
			acceptResp.Body.Close()
			continue
		}
		return nil
	}
	return nil
}

func (a *Service) gplaySnapshotHeaders(abis []string) http.Header {
	a.gplay.mu.Lock()
	defer a.gplay.mu.Unlock()
	return a.gplayHeadersLocked(a.gplay.stateLocked(abis), abis)
}

func (a *Service) gplayDetails(ctx context.Context, pkg string, abis []string) (gplayAppDetails, error) {
	u := a.gplayBaseURL() + "/fdfe/details?doc=" + url.QueryEscape(pkg)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return gplayAppDetails{}, err
	}
	req.Header = a.gplaySnapshotHeaders(abis)
	resp, err := a.client.Do(req)
	if err != nil {
		return gplayAppDetails{}, errors.New("Google Play details request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return gplayAppDetails{}, errGPlayUnauthorized
	}
	if resp.StatusCode != http.StatusOK {
		return gplayAppDetails{}, fmt.Errorf("Google Play details returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return gplayAppDetails{}, err
	}
	return decodeGPlayDetails(body), nil
}

func (a *Service) gplayPurchaseAndDeliver(ctx context.Context, pkg string, vc int64, abis []string) (gplayDeliveryData, error) {
	q := url.Values{
		"ot":  {"1"},
		"doc": {pkg},
		"vc":  {strconv.FormatInt(vc, 10)},
	}
	purchaseReq, err := http.NewRequestWithContext(ctx, http.MethodPost, a.gplayBaseURL()+"/fdfe/purchase?"+q.Encode(), http.NoBody)
	if err != nil {
		return gplayDeliveryData{}, err
	}
	purchaseReq.Header = a.gplaySnapshotHeaders(abis)
	purchaseResp, err := a.client.Do(purchaseReq)
	if err != nil {
		return gplayDeliveryData{}, errors.New("Google Play purchase request failed")
	}
	purchaseBody, readErr := io.ReadAll(io.LimitReader(purchaseResp.Body, 4<<20))
	purchaseResp.Body.Close()
	if readErr != nil {
		return gplayDeliveryData{}, readErr
	}
	if purchaseResp.StatusCode == http.StatusUnauthorized || purchaseResp.StatusCode == http.StatusForbidden {
		return gplayDeliveryData{}, errGPlayUnauthorized
	}
	if purchaseResp.StatusCode != http.StatusOK {
		return gplayDeliveryData{}, fmt.Errorf("Google Play purchase returned HTTP %d", purchaseResp.StatusCode)
	}
	var deliveryToken string
	walkProtoBytes(purchaseBody, 1, func(payload []byte) {
		walkProtoBytes(payload, 4, func(buy []byte) {
			walkProtoBytes(buy, 55, func(v []byte) { deliveryToken = string(v) })
		})
	})
	if deliveryToken == "" {
		return gplayDeliveryData{}, errors.New("Google Play purchase returned no delivery token (app may be paid or unavailable for this account/device)")
	}

	q.Set("dtok", deliveryToken)
	delivReq, err := http.NewRequestWithContext(ctx, http.MethodGet, a.gplayBaseURL()+"/fdfe/delivery?"+q.Encode(), nil)
	if err != nil {
		return gplayDeliveryData{}, err
	}
	delivReq.Header = a.gplaySnapshotHeaders(abis)
	delivResp, err := a.client.Do(delivReq)
	if err != nil {
		return gplayDeliveryData{}, errors.New("Google Play delivery request failed")
	}
	defer delivResp.Body.Close()
	if delivResp.StatusCode == http.StatusUnauthorized || delivResp.StatusCode == http.StatusForbidden {
		return gplayDeliveryData{}, errGPlayUnauthorized
	}
	if delivResp.StatusCode != http.StatusOK {
		return gplayDeliveryData{}, fmt.Errorf("Google Play delivery returned HTTP %d", delivResp.StatusCode)
	}
	delivBody, err := io.ReadAll(io.LimitReader(delivResp.Body, 4<<20))
	if err != nil {
		return gplayDeliveryData{}, err
	}
	return decodeGPlayDelivery(delivBody), nil
}

func (a *Service) downloadGPlayArchive(ctx context.Context, pkg string, data gplayDeliveryData, wantSHA256 string) (string, string, error) {
	if _, err := publicURL(data.DownloadURL); err != nil {
		return "", "", errors.New("Google Play returned non-public download URL")
	}
	for _, sp := range data.Splits {
		if sp.DownloadURL != "" {
			if _, err := publicURL(sp.DownloadURL); err != nil {
				return "", "", errors.New("Google Play returned non-public split download URL")
			}
		}
	}

	if len(data.Splits) == 0 {
		return a.downloadGPlaySingleFile(ctx, data.DownloadURL, data.Cookies, data.SHA256, data.SHA1, wantSHA256)
	}

	stageDir, err := os.MkdirTemp(filepath.Join(a.c.DataDir, "tmp"), "gplay-splits-")
	if err != nil {
		return "", "", err
	}
	defer os.RemoveAll(stageDir)

	type part struct {
		name string
		path string
	}
	var parts []part

	basePath, _, err := a.downloadGPlaySingleFile(ctx, data.DownloadURL, data.Cookies, data.SHA256, data.SHA1, "")
	if err != nil {
		return "", "", err
	}
	defer os.Remove(basePath)
	parts = append(parts, part{name: pkg + ".apk", path: basePath})

	for i, sp := range data.Splits {
		if sp.DownloadURL == "" {
			continue
		}
		spPath, _, err := a.downloadGPlaySingleFile(ctx, sp.DownloadURL, data.Cookies, sp.SHA256, sp.SHA1, "")
		if err != nil {
			for _, p := range parts[1:] {
				os.Remove(p.path)
			}
			return "", "", fmt.Errorf("split %s download failed: %w", sp.Name, err)
		}
		name := filepath.Base(strings.TrimSpace(sp.Name))
		if name == "" || name == "." || name == "/" {
			name = fmt.Sprintf("split-%d", i)
		}
		if !strings.HasSuffix(strings.ToLower(name), ".apk") {
			name += ".apk"
		}
		parts = append(parts, part{name: name, path: spPath})
	}
	defer func() {
		for _, p := range parts[1:] {
			os.Remove(p.path)
		}
	}()

	// Bundle base + splits into an uncompressed (.xapk) ZIP archive so Morphe CLI merges them.
	outFile, err := os.CreateTemp(filepath.Join(a.c.DataDir, "tmp"), "gplay-bundle-")
	if err != nil {
		return "", "", err
	}
	outPath := outFile.Name()
	cleanup := true
	defer func() {
		outFile.Close()
		if cleanup {
			os.Remove(outPath)
		}
	}()
	h256 := sha256.New()
	zw := zip.NewWriter(io.MultiWriter(outFile, h256))
	for _, p := range parts {
		src, err := os.Open(p.path)
		if err != nil {
			zw.Close()
			return "", "", err
		}
		w, err := zw.CreateHeader(&zip.FileHeader{Name: p.name, Method: zip.Store})
		if err != nil {
			src.Close()
			zw.Close()
			return "", "", err
		}
		_, copyErr := io.Copy(w, src)
		src.Close()
		if copyErr != nil {
			zw.Close()
			return "", "", copyErr
		}
	}
	if err = zw.Close(); err != nil {
		return "", "", err
	}
	if err = outFile.Sync(); err != nil {
		return "", "", err
	}
	if err = outFile.Close(); err != nil {
		return "", "", err
	}
	gotSHA256 := hex.EncodeToString(h256.Sum(nil))
	if wantSHA256 != "" && gotSHA256 != wantSHA256 {
		return "", "", errors.New("downloaded APK SHA-256 does not match the request")
	}
	cleanup = false
	return outPath, gotSHA256, nil
}

func (a *Service) downloadGPlaySingleFile(ctx context.Context, rawURL string, cookies []gplayCookie, wantGPlaySHA256, wantGPlaySHA1, wantReqSHA256 string) (string, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", "", errors.New("invalid Google Play download URL")
	}
	req.Header.Set("User-Agent", "AndroidDownloadManager/15 (Linux; U; Android 15; Pixel 9a)")
	if len(cookies) > 0 {
		pairs := make([]string, 0, len(cookies))
		for _, ck := range cookies {
			if ck.Name != "" {
				pairs = append(pairs, ck.Name+"="+ck.Value)
			}
		}
		if len(pairs) > 0 {
			req.Header.Set("Cookie", strings.Join(pairs, "; "))
		}
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return "", "", errors.New("Google Play APK download failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("Google Play APK download returned HTTP %d", resp.StatusCode)
	}
	f, err := os.CreateTemp(filepath.Join(a.c.DataDir, "tmp"), "gplay-")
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
		return "", "", errors.New("Google Play download interrupted or storage exhausted")
	}
	if n == 0 {
		return "", "", errors.New("downloaded Google Play APK is empty")
	}
	sum256 := h256.Sum(nil)
	sum1 := h1.Sum(nil)
	if exp := decodeGPlayDigest(wantGPlaySHA256, sha256.Size); len(exp) == sha256.Size && !bytes.Equal(sum256, exp) {
		return "", "", errors.New("downloaded Google Play APK SHA-256 mismatch")
	}
	if exp := decodeGPlayDigest(wantGPlaySHA1, sha1.Size); len(exp) == sha1.Size && !bytes.Equal(sum1, exp) {
		return "", "", errors.New("downloaded Google Play APK SHA-1 mismatch")
	}
	gotSHA256 := hex.EncodeToString(sum256)
	if wantReqSHA256 != "" && gotSHA256 != wantReqSHA256 {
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

func decodeGPlayDigest(raw string, wantLen int) []byte {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if len(raw) == wantLen*2 {
		if b, err := hex.DecodeString(raw); err == nil && len(b) == wantLen {
			return b
		}
	}
	for _, enc := range []*base64.Encoding{base64.RawURLEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.StdEncoding} {
		if b, err := enc.DecodeString(raw); err == nil && len(b) == wantLen {
			return b
		}
	}
	return nil
}

func parseGPlayFormReply(body string) map[string]string {
	out := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(body))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if k, v, ok := strings.Cut(line, "="); ok {
			out[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
	}
	return out
}

// --- Pure Go protobuf encoding/decoding for Google Play FDFE ---

func appendProtoVarint(buf []byte, field uint64, v uint64) []byte {
	buf = binary.AppendUvarint(buf, (field<<3)|0)
	return binary.AppendUvarint(buf, v)
}

func appendProtoString(buf []byte, field uint64, s string) []byte {
	return appendProtoBytes(buf, field, []byte(s))
}

func appendProtoBytes(buf []byte, field uint64, b []byte) []byte {
	buf = binary.AppendUvarint(buf, (field<<3)|2)
	buf = binary.AppendUvarint(buf, uint64(len(b)))
	return append(buf, b...)
}

func encodeGPlayDeviceConfig(abis []string, locale string) []byte {
	if len(abis) == 0 {
		abis = []string{"arm64-v8a", "armeabi-v7a", "armeabi"}
	}
	var b []byte
	b = appendProtoVarint(b, 1, 3)      // touchScreen (FINGER)
	b = appendProtoVarint(b, 2, 1)      // keyboard (NOKEYS)
	b = appendProtoVarint(b, 3, 1)      // navigation (NONAV)
	b = appendProtoVarint(b, 4, 2)      // screenLayout (NORMAL)
	b = appendProtoVarint(b, 5, 0)      // hasHardKeyboard
	b = appendProtoVarint(b, 6, 0)      // hasFiveWayNavigation
	b = appendProtoVarint(b, 7, 420)    // screenDensity
	b = appendProtoVarint(b, 8, 196610) // glEsVersion 3.2
	for _, lib := range []string{
		"android.ext.adservices", "android.ext.shared",
		"android.hidl.base-V1.0-java", "android.hidl.manager-V1.0-java",
		"android.net.ipsec.ike", "android.telephony.satellite",
		"android.test.base", "android.test.mock", "android.test.runner",
		"androidx.window.extensions", "androidx.window.sidecar",
		"com.android.future.usb.accessory", "com.android.location.provider",
		"com.android.media.remotedisplay", "com.android.mediadrm.signer",
		"com.android.nfc_extras", "com.google.android.gms",
		"com.google.android.camera.experimental2023",
		"com.google.android.camera.experimental2024",
		"com.google.android.camera.extensions",
		"com.google.pixel.camera.connectivity",
		"com.google.pixel.camera.connectivity.impl",
		"com.google.pixel.camera.services.cameraidremapper",
		"com.google.pixel.camera.services.cameraidremapper.impl",
		"com.google.pixel.camera.services.lyricconfigprovider",
		"com.google.pixel.camera.services.lyricconfigprovider.impl",
		"google-ril", "javax.obex", "org.apache.http.legacy",
	} {
		b = appendProtoString(b, 9, lib)
	}
	for _, feat := range []string{
		"android.hardware.audio.low_latency", "android.hardware.audio.output", "android.hardware.audio.pro",
		"android.hardware.bluetooth", "android.hardware.bluetooth_le",
		"android.hardware.camera", "android.hardware.camera.any", "android.hardware.camera.autofocus",
		"android.hardware.camera.capability.manual_post_processing", "android.hardware.camera.capability.manual_sensor",
		"android.hardware.camera.capability.raw", "android.hardware.camera.concurrent",
		"android.hardware.camera.flash", "android.hardware.camera.front", "android.hardware.camera.level.full",
		"android.hardware.context_hub", "android.hardware.faketouch", "android.hardware.fingerprint",
		"android.hardware.hardware_keystore", "android.hardware.keystore.app_attest_key",
		"android.hardware.location", "android.hardware.location.gps", "android.hardware.location.network",
		"android.hardware.microphone",
		"android.hardware.nfc", "android.hardware.nfc.any", "android.hardware.nfc.ese",
		"android.hardware.nfc.hce", "android.hardware.nfc.hcef",
		"android.hardware.opengles.aep", "android.hardware.ram.normal",
		"android.hardware.screen.landscape", "android.hardware.screen.portrait",
		"android.hardware.security.model.compatible",
		"android.hardware.sensor.accelerometer", "android.hardware.sensor.barometer",
		"android.hardware.sensor.compass", "android.hardware.sensor.gyroscope",
		"android.hardware.sensor.hifi_sensors", "android.hardware.sensor.light",
		"android.hardware.sensor.proximity", "android.hardware.sensor.stepcounter",
		"android.hardware.sensor.stepdetector", "android.hardware.strongbox_keystore",
		"android.hardware.telephony", "android.hardware.telephony.calling",
		"android.hardware.telephony.data", "android.hardware.telephony.euicc",
		"android.hardware.telephony.gsm", "android.hardware.telephony.ims",
		"android.hardware.telephony.messaging", "android.hardware.telephony.radio.access",
		"android.hardware.telephony.subscription",
		"android.hardware.touchscreen", "android.hardware.touchscreen.multitouch",
		"android.hardware.touchscreen.multitouch.distinct", "android.hardware.touchscreen.multitouch.jazzhand",
		"android.hardware.usb.accessory", "android.hardware.usb.host",
		"android.hardware.vulkan.compute", "android.hardware.vulkan.level", "android.hardware.vulkan.version",
		"android.hardware.wifi", "android.hardware.wifi.aware", "android.hardware.wifi.direct",
		"android.hardware.wifi.passpoint", "android.hardware.wifi.rtt",
		"android.software.activities_on_secondary_displays", "android.software.app_enumeration",
		"android.software.app_widgets", "android.software.autofill", "android.software.backup",
		"android.software.cant_save_state", "android.software.companion_device_setup",
		"android.software.controls", "android.software.credentials", "android.software.cts",
		"android.software.device_admin", "android.software.device_id_attestation",
		"android.software.erofs", "android.software.file_based_encryption",
		"android.software.freeform_window_management", "android.software.home_screen",
		"android.software.incremental_delivery", "android.software.input_methods",
		"android.software.ipsec_tunnels", "android.software.live_wallpaper",
		"android.software.managed_users", "android.software.midi",
		"android.software.opengles.deqp.level", "android.software.picture_in_picture",
		"android.software.print", "android.software.secure_lock_screen",
		"android.software.securely_removes_users", "android.software.telecom",
		"android.software.verified_boot", "android.software.virtualization_framework",
		"android.software.voice_recognizers", "android.software.vulkan.deqp.level",
		"android.software.webview", "android.software.window_magnification",
		"com.google.android.feature.AER_OPTIMIZED",
		"com.google.android.feature.GOOGLE_BUILD", "com.google.android.feature.GOOGLE_EXPERIENCE",
		"com.google.android.feature.PIXEL_EXPERIENCE",
		"com.google.android.feature.PIXEL_2017_EXPERIENCE", "com.google.android.feature.PIXEL_2018_EXPERIENCE",
		"com.google.android.feature.PIXEL_2019_EXPERIENCE", "com.google.android.feature.PIXEL_2019_MIDYEAR_EXPERIENCE",
		"com.google.android.feature.PIXEL_2020_EXPERIENCE", "com.google.android.feature.PIXEL_2020_MIDYEAR_EXPERIENCE",
		"com.google.android.feature.PIXEL_2021_EXPERIENCE", "com.google.android.feature.PIXEL_2021_MIDYEAR_EXPERIENCE",
		"com.google.android.feature.PIXEL_2022_EXPERIENCE", "com.google.android.feature.PIXEL_2022_MIDYEAR_EXPERIENCE",
		"com.google.android.feature.PIXEL_2023_EXPERIENCE", "com.google.android.feature.PIXEL_2023_MIDYEAR_EXPERIENCE",
		"com.google.android.feature.PIXEL_2024_EXPERIENCE", "com.google.android.feature.PIXEL_2024_MIDYEAR_EXPERIENCE",
		"com.google.android.feature.PIXEL_2025_EXPERIENCE",
	} {
		b = appendProtoString(b, 10, feat)
	}
	for _, abi := range abis {
		b = appendProtoString(b, 11, abi)
	}
	b = appendProtoVarint(b, 12, 1080) // screenWidth
	b = appendProtoVarint(b, 13, 2424) // screenHeight
	b = appendProtoString(b, 14, locale)
	b = appendProtoString(b, 14, "en")
	b = appendProtoString(b, 14, "en_US")
	for _, ext := range []string{
		"GL_ANDROID_extension_pack_es31a",
		"GL_ARM_mali_program_binary",
		"GL_ARM_mali_shader_binary",
		"GL_ARM_rgba8",
		"GL_ARM_shader_framebuffer_fetch",
		"GL_ARM_shader_framebuffer_fetch_depth_stencil",
		"GL_EXT_EGL_image_array",
		"GL_EXT_EGL_image_external_wrap_modes",
		"GL_EXT_YUV_target",
		"GL_EXT_blend_minmax",
		"GL_EXT_buffer_storage",
		"GL_EXT_clip_control",
		"GL_EXT_color_buffer_float",
		"GL_EXT_color_buffer_half_float",
		"GL_EXT_copy_image",
		"GL_EXT_debug_marker",
		"GL_EXT_discard_framebuffer",
		"GL_EXT_disjoint_timer_query",
		"GL_EXT_draw_buffers_indexed",
		"GL_EXT_draw_elements_base_vertex",
		"GL_EXT_float_blend",
		"GL_EXT_geometry_shader",
		"GL_EXT_gpu_shader5",
		"GL_EXT_multisampled_render_to_texture",
		"GL_EXT_multisampled_render_to_texture2",
		"GL_EXT_primitive_bounding_box",
		"GL_EXT_protected_textures",
		"GL_EXT_read_format_bgra",
		"GL_EXT_robustness",
		"GL_EXT_sRGB",
		"GL_EXT_sRGB_write_control",
		"GL_EXT_shader_io_blocks",
		"GL_EXT_shader_non_constant_global_initializers",
		"GL_EXT_shader_pixel_local_storage",
		"GL_EXT_shadow_samplers",
		"GL_EXT_tessellation_shader",
		"GL_EXT_texture_border_clamp",
		"GL_EXT_texture_buffer",
		"GL_EXT_texture_compression_astc_decode_mode",
		"GL_EXT_texture_compression_bptc",
		"GL_EXT_texture_compression_rgtc",
		"GL_EXT_texture_compression_s3tc",
		"GL_EXT_texture_compression_s3tc_srgb",
		"GL_EXT_texture_cube_map_array",
		"GL_EXT_texture_filter_anisotropic",
		"GL_EXT_texture_format_BGRA8888",
		"GL_EXT_texture_rg",
		"GL_EXT_texture_sRGB_R8",
		"GL_EXT_texture_sRGB_RG8",
		"GL_EXT_texture_sRGB_decode",
		"GL_EXT_texture_storage",
		"GL_EXT_texture_type_2_10_10_10_REV",
		"GL_KHR_blend_equation_advanced",
		"GL_KHR_blend_equation_advanced_coherent",
		"GL_KHR_debug",
		"GL_KHR_robust_buffer_access_behavior",
		"GL_KHR_robustness",
		"GL_KHR_texture_compression_astc_hdr",
		"GL_KHR_texture_compression_astc_ldr",
		"GL_KHR_texture_compression_astc_sliced_3d",
		"GL_OES_EGL_image",
		"GL_OES_EGL_image_external",
		"GL_OES_EGL_image_external_essl3",
		"GL_OES_EGL_sync",
		"GL_OES_compressed_ETC1_RGB8_texture",
		"GL_OES_compressed_paletted_texture",
		"GL_OES_copy_image",
		"GL_OES_depth24",
		"GL_OES_depth_texture",
		"GL_OES_depth_texture_cube_map",
		"GL_OES_draw_buffers_indexed",
		"GL_OES_draw_elements_base_vertex",
		"GL_OES_element_index_uint",
		"GL_OES_fbo_render_mipmap",
		"GL_OES_geometry_shader",
		"GL_OES_get_program_binary",
		"GL_OES_gpu_shader5",
		"GL_OES_mapbuffer",
		"GL_OES_packed_depth_stencil",
		"GL_OES_primitive_bounding_box",
		"GL_OES_required_internalformat",
		"GL_OES_rgb8_rgba8",
		"GL_OES_sample_shading",
		"GL_OES_sample_variables",
		"GL_OES_shader_image_atomic",
		"GL_OES_shader_io_blocks",
		"GL_OES_shader_multisample_interpolation",
		"GL_OES_standard_derivatives",
		"GL_OES_surfaceless_context",
		"GL_OES_tessellation_shader",
		"GL_OES_texture_3D",
		"GL_OES_texture_border_clamp",
		"GL_OES_texture_buffer",
		"GL_OES_texture_compression_astc",
		"GL_OES_texture_cube_map_array",
		"GL_OES_texture_float",
		"GL_OES_texture_float_linear",
		"GL_OES_texture_half_float",
		"GL_OES_texture_half_float_linear",
		"GL_OES_texture_npot",
		"GL_OES_texture_stencil8",
		"GL_OES_texture_storage_multisample_2d_array",
		"GL_OES_vertex_array_object",
		"GL_OES_vertex_half_float",
	} {
		b = appendProtoString(b, 15, ext)
	}
	b = appendProtoVarint(b, 16, 0)   // deviceClass
	b = appendProtoVarint(b, 17, 100) // maxApkDownloadSizeMb
	b = appendProtoVarint(b, 18, 411) // smallestScreenWidthDp
	b = appendProtoVarint(b, 19, 0)   // lowRamDevice
	b = appendProtoVarint(b, 20, 8354971648)
	b = appendProtoVarint(b, 21, 8)
	return b
}

func encodeGPlayCheckinRequest(deviceCfg []byte, sdk int, locale string) []byte {
	var build []byte
	build = appendProtoString(build, 1, fmt.Sprintf("google/tegu/tegu:%d/BD4A.250405.003/13238919:user/release-keys", sdk-20))
	build = appendProtoString(build, 2, "tegu")
	build = appendProtoString(build, 3, "Google")
	build = appendProtoString(build, 4, "g5400c-241205-250127-B-12971716")
	build = appendProtoString(build, 5, "tegu-15.0-13238919")
	build = appendProtoString(build, 6, "android-google")
	build = appendProtoVarint(build, 7, uint64(time.Now().Unix()))
	build = appendProtoVarint(build, 8, gplayGSFVersion)
	build = appendProtoString(build, 9, "tegu")
	build = appendProtoVarint(build, 10, uint64(sdk))
	build = appendProtoString(build, 11, "Pixel 9a")
	build = appendProtoString(build, 12, "Google")
	build = appendProtoString(build, 13, "tegu")

	var checkin []byte
	checkin = appendProtoBytes(checkin, 1, build)
	checkin = appendProtoVarint(checkin, 2, 0)
	checkin = appendProtoString(checkin, 6, "310260")
	checkin = appendProtoString(checkin, 7, "310260")
	checkin = appendProtoString(checkin, 8, "mobile-notroaming")
	checkin = appendProtoVarint(checkin, 9, 0)

	var req []byte
	req = appendProtoVarint(req, 2, 0)
	req = appendProtoBytes(req, 4, checkin)
	req = appendProtoString(req, 6, locale)
	req = appendProtoString(req, 12, "UTC")
	req = appendProtoVarint(req, 14, 3)
	req = appendProtoBytes(req, 18, deviceCfg)
	req = appendProtoVarint(req, 20, 0)
	return req
}

func decodeGPlayCheckinResponse(buf []byte) (uint64, string) {
	var androidID uint64
	var token string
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
				return androidID, token
			}
			i += vn
		case 1:
			if i+8 > len(buf) {
				return androidID, token
			}
			if fn == 7 {
				androidID = binary.LittleEndian.Uint64(buf[i : i+8])
			}
			i += 8
		case 5:
			if i+4 > len(buf) {
				return androidID, token
			}
			i += 4
		case 2:
			ln, lnN := binary.Uvarint(buf[i:])
			if lnN <= 0 || ln > uint64(len(buf)-i-lnN) {
				return androidID, token
			}
			i += lnN
			val := buf[i : i+int(ln)]
			i += int(ln)
			if fn == 12 {
				token = string(val)
			}
		default:
			return androidID, token
		}
	}
	return androidID, token
}

func decodeGPlayDetails(buf []byte) gplayAppDetails {
	var out gplayAppDetails
	walkProtoBytes(buf, 1, func(payload []byte) {
		walkProtoBytes(payload, 2, func(detResp []byte) {
			walkProtoBytes(detResp, 4, func(item []byte) {
				walkProtoBytes(item, 13, func(docDet []byte) {
					walkProtoBytes(docDet, 1, func(appDet []byte) {
						for i := 0; i < len(appDet); {
							tag, n := binary.Uvarint(appDet[i:])
							if n <= 0 {
								return
							}
							i += n
							fn, wt := tag>>3, tag&7
							switch wt {
							case 0:
								v, vn := binary.Uvarint(appDet[i:])
								if vn <= 0 {
									return
								}
								i += vn
								if fn == 3 {
									out.VersionCode = int64(v)
								}
							case 1:
								if i+8 > len(appDet) {
									return
								}
								i += 8
							case 5:
								if i+4 > len(appDet) {
									return
								}
								i += 4
							case 2:
								ln, lnN := binary.Uvarint(appDet[i:])
								if lnN <= 0 || ln > uint64(len(appDet)-i-lnN) {
									return
								}
								i += lnN
								val := appDet[i : i+int(ln)]
								i += int(ln)
								switch fn {
								case 4:
									out.VersionString = string(val)
								case 14:
									out.PackageName = string(val)
								}
							default:
								return
							}
						}
					})
				})
			})
		})
	})
	return out
}

func decodeGPlayDelivery(buf []byte) gplayDeliveryData {
	var out gplayDeliveryData
	walkProtoBytes(buf, 1, func(payload []byte) {
		walkProtoBytes(payload, 21, func(delivResp []byte) {
			walkProtoBytes(delivResp, 2, func(data []byte) {
				walkProtoBytes(data, 2, func(v []byte) { out.SHA1 = string(v) })
				walkProtoBytes(data, 3, func(v []byte) { out.DownloadURL = string(v) })
				walkProtoBytes(data, 19, func(v []byte) { out.SHA256 = string(v) })
				walkProtoBytes(data, 5, func(ck []byte) {
					var c gplayCookie
					walkProtoBytes(ck, 1, func(v []byte) { c.Name = string(v) })
					walkProtoBytes(ck, 2, func(v []byte) { c.Value = string(v) })
					if c.Name != "" {
						out.Cookies = append(out.Cookies, c)
					}
				})
				walkProtoBytes(data, 15, func(sp []byte) {
					var s gplaySplit
					walkProtoBytes(sp, 1, func(v []byte) { s.Name = string(v) })
					walkProtoBytes(sp, 4, func(v []byte) { s.SHA1 = string(v) })
					walkProtoBytes(sp, 5, func(v []byte) { s.DownloadURL = string(v) })
					walkProtoBytes(sp, 9, func(v []byte) { s.SHA256 = string(v) })
					if s.DownloadURL != "" {
						out.Splits = append(out.Splits, s)
					}
				})
			})
		})
	})
	return out
}
