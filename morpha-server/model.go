package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

type Input struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256,omitempty"`
}
type Patch struct {
	Name    string                     `json:"name"`
	Options map[string]json.RawMessage `json:"options,omitempty"`
}
type Bundle struct {
	Source  string `json:"source"`
	Version string `json:"version"`
	Input
	Patches []Patch `json:"patches"`
}
type BuildRequest struct {
	PackageName        string   `json:"package_name"`
	Version            string   `json:"version"`
	VersionCode        int64    `json:"version_code,omitempty"`
	FallbackVersions   []string `json:"fallback_versions,omitempty"`
	APK                Input    `json:"apk,omitzero"`
	Bundles            []Bundle `json:"patch_bundles"`
	Architectures      []string `json:"architectures,omitempty"`
	ExpectedSignatures []string `json:"expected_signatures,omitempty"`
}

var packageRE = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]*(\.[a-zA-Z][a-zA-Z0-9_]*)+$`)
var digestRE = regexp.MustCompile(`^[a-fA-F0-9]{64}$`)
var idRE = regexp.MustCompile(`^[a-f0-9]{32}$`)

func (r *BuildRequest) normalize() error {
	if !packageRE.MatchString(r.PackageName) || r.Version == "" || len(r.Version) > 128 {
		return errors.New("package_name and version are required")
	}
	if r.VersionCode < 0 {
		return errors.New("version_code must be non-negative")
	}
	if len(r.FallbackVersions) > 16 {
		return errors.New("too many fallback_versions")
	}
	if len(r.FallbackVersions) == 0 {
		r.FallbackVersions = nil
	} else {
		seenVer := map[string]bool{r.Version: true}
		cleanFallbacks := make([]string, 0, len(r.FallbackVersions))
		for _, v := range r.FallbackVersions {
			v = strings.TrimSpace(v)
			if v == "" || len(v) > 128 {
				return errors.New("fallback_versions must contain non-empty version strings")
			}
			if !seenVer[v] {
				seenVer[v] = true
				cleanFallbacks = append(cleanFallbacks, v)
			}
		}
		if len(cleanFallbacks) == 0 {
			r.FallbackVersions = nil
		} else {
			r.FallbackVersions = cleanFallbacks
		}
	}
	if len(r.Bundles) == 0 || len(r.Bundles) > 16 {
		return errors.New("1-16 patch_bundles are required")
	}
	inputs := []*Input{}
	if r.APK.URL != "" {
		inputs = append(inputs, &r.APK)
	} else if r.APK.SHA256 != "" {
		if !digestRE.MatchString(r.APK.SHA256) {
			return errors.New("sha256 must be 64 hexadecimal characters")
		}
		r.APK.SHA256 = strings.ToLower(r.APK.SHA256)
	}
	sources, names := map[string]bool{}, map[string]bool{}
	total := 0
	for i := range r.Bundles {
		b := &r.Bundles[i]
		if b.Source == "" || len(b.Source) > 512 || b.Version == "" || len(b.Version) > 128 || sources[b.Source] {
			return errors.New("each patch bundle needs a unique source and a version")
		}
		sources[b.Source] = true
		inputs = append(inputs, &b.Input)
		if len(b.Patches) == 0 {
			return errors.New("each patch bundle needs explicitly selected patches")
		}
		for j := range b.Patches {
			p := &b.Patches[j]
			if p.Name == "" || strings.TrimSpace(p.Name) != p.Name || len(p.Name) > 256 || names[strings.ToLower(p.Name)] {
				return errors.New("patch names must be nonempty and unique across bundles")
			}
			names[strings.ToLower(p.Name)] = true
			total++
			for key, value := range p.Options {
				if key == "" || len(key) > 256 || !json.Valid(value) {
					return errors.New("invalid patch option")
				}
				var dst any
				decoder := json.NewDecoder(bytes.NewReader(value))
				decoder.UseNumber()
				if err := decoder.Decode(&dst); err != nil {
					return err
				}
				p.Options[key], _ = json.Marshal(dst)
			}
		}
		sort.Slice(b.Patches, func(i, j int) bool { return b.Patches[i].Name < b.Patches[j].Name })
	}
	if total > 1024 {
		return errors.New("too many patches")
	}
	for _, in := range inputs {
		if _, err := publicURL(in.URL); err != nil {
			return err
		}
		if in.SHA256 != "" && !digestRE.MatchString(in.SHA256) {
			return errors.New("sha256 must be 64 hexadecimal characters")
		}
		in.SHA256 = strings.ToLower(in.SHA256)
	}
	sort.Slice(r.Bundles, func(i, j int) bool { return r.Bundles[i].Source < r.Bundles[j].Source })
	if len(r.Architectures) == 0 {
		r.Architectures = nil
	} else {
		seen := map[string]bool{}
		for _, a := range r.Architectures {
			if (a != "arm64-v8a" && a != "armeabi-v7a" && a != "x86" && a != "x86_64") || seen[a] {
				return fmt.Errorf("invalid or duplicate architecture")
			}
			seen[a] = true
		}
		sort.Strings(r.Architectures)
	}
	if len(r.ExpectedSignatures) > 16 {
		return errors.New("too many expected_signatures")
	}
	if len(r.ExpectedSignatures) == 0 {
		r.ExpectedSignatures = nil
	} else {
		seenSig := map[string]bool{}
		cleanSigs := make([]string, 0, len(r.ExpectedSignatures))
		for _, sig := range r.ExpectedSignatures {
			if !digestRE.MatchString(sig) {
				return errors.New("expected_signatures must be 64 hexadecimal SHA-256 digests")
			}
			lower := strings.ToLower(sig)
			if !seenSig[lower] {
				seenSig[lower] = true
				cleanSigs = append(cleanSigs, lower)
			}
		}
		sort.Strings(cleanSigs)
		r.ExpectedSignatures = cleanSigs
	}
	return nil
}

func hashBytes(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
func hashJSON(v any) string     { b, _ := json.Marshal(v); return hashBytes(b) }
func randomID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}

func (r BuildRequest) family() string {
	r.Version, r.VersionCode, r.FallbackVersions, r.APK, r.ExpectedSignatures = "", 0, nil, Input{}, nil
	r.Bundles = append([]Bundle(nil), r.Bundles...)
	for i := range r.Bundles {
		r.Bundles[i].Version = ""
		r.Bundles[i].Input = Input{}
	}
	return hashJSON(r)
}

type Job struct {
	ID          string          `json:"id"`
	Status      string          `json:"status"`
	Stage       string          `json:"stage"`
	Request     BuildRequest    `json:"request"`
	CreatedAt   int64           `json:"created_at"`
	UpdatedAt   int64           `json:"updated_at"`
	LastFetchAt int64           `json:"last_fetch_at"`
	Attempts    int             `json:"attempts"`
	Error       string          `json:"error,omitempty"`
	Result      json.RawMessage `json:"result,omitempty"`
}

type InputRecord struct {
	Source  string `json:"source"`
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
}
type BuildResult struct {
	PackageName              string        `json:"package_name"`
	Version                  string        `json:"version"`
	SHA256                   string        `json:"sha256"`
	Size                     int64         `json:"size"`
	SigningCertificateSHA256 string        `json:"signing_certificate_sha256"`
	Engine                   string        `json:"engine"`
	AppliedPatches           []string      `json:"applied_patches"`
	Inputs                   []InputRecord `json:"inputs"`
}
