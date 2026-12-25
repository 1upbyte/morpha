package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
)

// Config is deliberately flat: every JSON key has a MORPHA_UPPERCASE_KEY override.
type Config struct {
	Listen             string              `json:"listen"`
	DataDir            string              `json:"data_dir"`
	ProxyURL           string              `json:"proxy_url"`
	APKPureURL         string              `json:"apkpure_url"`
	GPlayURL           string              `json:"gplay_url"`
	GPlayEmail         string              `json:"gplay_email"`
	GPlayAASToken      string              `json:"gplay_aas_token"`
	GPlayAuthToken     string              `json:"gplay_auth_token"`
	GPlayLocale        string              `json:"gplay_locale"`
	GPlaySDKVersion    int                 `json:"gplay_sdk_version"`
	TrustedSignatures  map[string][]string `json:"trusted_signatures"`
	MaxParallelBuilds  int                 `json:"max_parallel_builds"`
	BuildMemoryMB      int               `json:"build_memory_mb"`
	BuildCPUs          int               `json:"build_cpus"`
	BuildTimeoutSecs   int               `json:"build_timeout_seconds"`
	KeepVersions       int               `json:"keep_versions"`
	ExpiryDays         int               `json:"expiry_days"`
	CleanupIntervalSec int               `json:"cleanup_interval_seconds"`
	MaxLogBytes        int64             `json:"max_log_bytes"`
	Tokens             map[string]string `json:"tokens"`
	NSJail             string            `json:"nsjail"`
	SandboxRoot        string            `json:"sandbox_root"`
	SandboxPolicy      string            `json:"sandbox_policy"`
	SandboxConfig      string            `json:"sandbox_config"`
	Java               string            `json:"java"`
	PatcherJar         string            `json:"patcher_jar"`
	SignerClasspath    string            `json:"signer_classpath"`
	Keystore           string            `json:"keystore"`
	KeystoreType       string            `json:"keystore_type"`
	KeystoreAlias      string            `json:"keystore_alias"`
	KeystorePassword   string            `json:"keystore_password"`
	KeyPassword        string            `json:"key_password"`
}

func defaults() Config {
	return Config{
		Listen: ":8080", DataDir: "/data", APKPureURL: defaultAPKPureURL,
		GPlayURL: defaultGPlayURL, GPlayLocale: defaultGPlayLocale, GPlaySDKVersion: defaultGPlaySDKVersion,
		MaxParallelBuilds: 2,
		BuildMemoryMB: 4096, BuildCPUs: 2, BuildTimeoutSecs: 1800,
		KeepVersions: 2, ExpiryDays: 30, CleanupIntervalSec: 3600, MaxLogBytes: 2 << 20,
		Tokens: map[string]string{}, NSJail: "/usr/local/bin/nsjail",
		SandboxRoot: "/opt/morpha/rootfs", SandboxPolicy: "/opt/morpha/worker.policy",
		SandboxConfig: "/opt/morpha/worker.cfg",
		Java:          "/opt/java/openjdk/bin/java", PatcherJar: "/opt/morpha/patcher.jar",
		SignerClasspath: "/opt/morpha/apksigner.jar:/opt/morpha/bcprov.jar",
		KeystoreType:    "PKCS12", KeystoreAlias: "Morphe",
	}
}

func decodeStrict(r io.Reader, dst any) error {
	d := json.NewDecoder(r)
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil {
		return err
	}
	if err := d.Decode(new(any)); !errors.Is(err, io.EOF) {
		return errors.New("expected one JSON value")
	}
	return nil
}

func loadConfig(path string) (Config, error) {
	c := defaults()
	if path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return c, err
		}
		if err = decodeStrict(bytes.NewReader(b), &c); err != nil {
			return c, fmt.Errorf("config: %w", err)
		}
	}
	v, t := reflect.ValueOf(&c).Elem(), reflect.TypeOf(c)
	for i := 0; i < v.NumField(); i++ {
		name := "MORPHA_" + strings.ToUpper(t.Field(i).Tag.Get("json"))
		if value, ok := os.LookupEnv(name); ok {
			if v.Field(i).Kind() == reflect.String {
				v.Field(i).SetString(value)
				continue
			}
			if v.Field(i).Kind() == reflect.Map {
				v.Field(i).SetZero()
			}
			if err := json.Unmarshal([]byte(value), v.Field(i).Addr().Interface()); err != nil {
				return c, fmt.Errorf("invalid %s", name)
			}
		}
	}
	if c.MaxParallelBuilds < 1 || c.BuildMemoryMB < 256 || c.BuildCPUs < 1 || c.BuildTimeoutSecs < 1 ||
		c.KeepVersions < 1 || c.ExpiryDays < 1 || c.CleanupIntervalSec < 1 || c.MaxLogBytes < 1024 {
		return c, errors.New("limits and retention must be positive (memory >= 256 MiB, logs >= 1024 bytes)")
	}
	if c.BuildTimeoutSecs > 31536000 || c.ExpiryDays > 36500 || c.CleanupIntervalSec > 31536000 || c.MaxParallelBuilds > 1024 {
		return c, errors.New("configured limits exceed supported duration/capacity ranges")
	}
	if c.Listen == "" || c.DataDir == "" {
		return c, errors.New("listen and data_dir are required")
	}
	var err error
	c.DataDir, err = filepath.Abs(c.DataDir)
	if err != nil {
		return c, err
	}
	for name, secret := range c.Tokens {
		if !validName.MatchString(name) || !validSecret(secret) {
			return c, errors.New("token names must be 1-64 simple characters and secrets at least 32 characters without whitespace")
		}
	}
	for pkg, sigs := range c.TrustedSignatures {
		if !packageRE.MatchString(pkg) || len(sigs) == 0 {
			return c, errors.New("trusted_signatures keys must be valid package names with at least one SHA-256 digest")
		}
		for _, sig := range sigs {
			if !digestRE.MatchString(sig) {
				return c, errors.New("trusted_signatures values must be 64 hexadecimal SHA-256 digests")
			}
		}
	}
	return c, nil
}

var validName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

func validSecret(s string) bool {
	return len(s) >= 32 && len(s) <= 512 && !strings.ContainsAny(s, " \t\r\n")
}
