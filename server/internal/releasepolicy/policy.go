// Package releasepolicy authenticates release metadata independently of its transport.
package releasepolicy

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

type Artifact struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}
type Manifest struct {
	Schema    int        `json:"schemaVersion"`
	Version   string     `json:"version"`
	Sequence  uint64     `json:"sequence"`
	Publisher string     `json:"publisher"`
	Artifacts []Artifact `json:"artifacts"`
}
type Envelope struct {
	Payload   string `json:"payload"`
	Signature string `json:"signature"`
}
type Policy struct {
	PublicKey, Publisher, Current, Floor, Expected, Artifact string
	MinimumSequence                                          uint64
}
type Candidate struct {
	Manifest       Manifest `json:"manifest"`
	Artifact       Artifact `json:"artifact"`
	ManifestSHA256 string   `json:"manifestSHA256"`
}

var versionPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?(?:\+([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?$`)

type version struct {
	numbers    [3]uint64
	prerelease []string
}

func parseVersion(s string) (version, error) {
	var v version
	m := versionPattern.FindStringSubmatch(s)
	if m == nil {
		return v, errors.New("invalid release version")
	}
	for i := 0; i < 3; i++ {
		n, e := strconv.ParseUint(m[i+1], 10, 64)
		if e != nil {
			return v, e
		}
		v.numbers[i] = n
	}
	if m[4] != "" {
		v.prerelease = strings.Split(m[4], ".")
		if len(v.prerelease) == 1 && strings.HasPrefix(m[4], "rc") && numeric(strings.TrimPrefix(m[4], "rc")) {
			v.prerelease = []string{"rc", strings.TrimPrefix(m[4], "rc")}
		}
		for _, p := range v.prerelease {
			if numeric(p) && len(p) > 1 && p[0] == '0' {
				return v, errors.New("noncanonical prerelease number")
			}
		}
	}
	return v, nil
}
func numeric(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}
func Compare(a, b string) (int, error) {
	x, e := parseVersion(a)
	if e != nil {
		return 0, e
	}
	y, e := parseVersion(b)
	if e != nil {
		return 0, e
	}
	for i, n := range x.numbers {
		if n < y.numbers[i] {
			return -1, nil
		}
		if n > y.numbers[i] {
			return 1, nil
		}
	}
	if len(x.prerelease) == 0 && len(y.prerelease) == 0 {
		return 0, nil
	}
	if len(x.prerelease) == 0 {
		return 1, nil
	}
	if len(y.prerelease) == 0 {
		return -1, nil
	}
	for i, p := range x.prerelease {
		if i >= len(y.prerelease) {
			return 1, nil
		}
		q := y.prerelease[i]
		if p == q {
			continue
		}
		pn, qn := numeric(p), numeric(q)
		if pn && qn {
			if len(p) < len(q) {
				return -1, nil
			}
			if len(p) > len(q) {
				return 1, nil
			}
		} else if pn != qn {
			if pn {
				return -1, nil
			}
			return 1, nil
		}
		if p < q {
			return -1, nil
		}
		return 1, nil
	}
	if len(x.prerelease) < len(y.prerelease) {
		return -1, nil
	}
	return 0, nil
}
func decode(data []byte, out any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if e := d.Decode(out); e != nil {
		return e
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		return errors.New("trailing JSON data")
	}
	return nil
}
func Authenticate(data []byte, p Policy) (Candidate, error) {
	var c Candidate
	if len(data) > 1<<20 {
		return c, errors.New("manifest too large")
	}
	key, e := base64.StdEncoding.Strict().DecodeString(p.PublicKey)
	if e != nil || len(key) != ed25519.PublicKeySize || p.Publisher == "" {
		return c, errors.New("trusted release publisher is not configured")
	}
	var env Envelope
	if e = decode(data, &env); e != nil {
		return c, e
	}
	raw, e := base64.StdEncoding.Strict().DecodeString(env.Payload)
	if e != nil {
		return c, e
	}
	sig, e := base64.StdEncoding.Strict().DecodeString(env.Signature)
	if e != nil || !ed25519.Verify(key, raw, sig) {
		return c, errors.New("release manifest signature rejected")
	}
	if e = decode(raw, &c.Manifest); e != nil {
		return c, e
	}
	m := c.Manifest
	if len(m.Artifacts) == 0 || len(m.Artifacts) > 64 || len(m.Version) > 128 || m.Schema != 1 || m.Publisher != p.Publisher || m.Sequence <= p.MinimumSequence || m.Version != p.Expected {
		return c, errors.New("release publisher, sequence or expected version rejected")
	}
	for _, floor := range []string{p.Current, p.Floor} {
		if floor == "" {
			continue
		}
		cmp, e := Compare(m.Version, floor)
		if e != nil || cmp <= 0 {
			return c, errors.New("update is not newer than the installed/accepted version")
		}
	}
	if p.Current == "" {
		return c, errors.New("installed version is required")
	}
	names := map[string]bool{}
	found := false
	for _, a := range m.Artifacts {
		digest, e := hex.DecodeString(a.SHA256)
		if a.Name == "" || len(a.Name) > 255 || filepath.Base(a.Name) != a.Name || strings.ContainsAny(a.Name, `/\:`) || names[a.Name] || a.Size <= 0 || a.Size > 2<<30 || e != nil || len(digest) != sha256.Size || a.SHA256 != strings.ToLower(a.SHA256) {
			return c, errors.New("invalid or duplicate release artifact")
		}
		names[a.Name] = true
		if a.Name == p.Artifact {
			c.Artifact = a
			found = true
		}
	}
	if !found {
		return c, errors.New("exact artifact absent from authenticated manifest")
	}
	sum := sha256.Sum256(data)
	c.ManifestSHA256 = hex.EncodeToString(sum[:])
	return c, nil
}
func VerifyArchive(path string, c Candidate) error {
	f, e := os.Open(path)
	if e != nil {
		return e
	}
	defer f.Close()
	s, e := f.Stat()
	if e != nil {
		return e
	}
	if !s.Mode().IsRegular() || s.Size() != c.Artifact.Size {
		return errors.New("archive size rejected")
	}
	h := sha256.New()
	if _, e = io.Copy(h, f); e != nil {
		return e
	}
	if hex.EncodeToString(h.Sum(nil)) != c.Artifact.SHA256 {
		return fmt.Errorf("archive digest rejected")
	}
	return nil
}
