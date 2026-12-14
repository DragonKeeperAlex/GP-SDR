// gpsdr-sign-release is an offline operator tool. It never generates or uploads
// publisher credentials. Keep the existing private key outside the source tree.
package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"gpsdr.local/gpsdr/internal/releasepolicy"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

func main() {
	if e := run(); e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
}
func run() error {
	keyPath := flag.String("key-file", "", "private base64 Ed25519 seed/key outside source")
	public := flag.String("public-key", "", "pinned public key")
	publisher := flag.String("publisher", "", "Apple Team ID")
	version := flag.String("version", "", "complete release version")
	sequence := flag.Uint64("sequence", 0, "monotonic release sequence")
	output := flag.String("output", "", "new signed manifest path")
	flag.Parse()
	if *sequence == 0 || len(*publisher) != 10 || *output == "" || len(flag.Args()) == 0 {
		return errors.New("publisher, sequence, version, artifacts and output are required")
	}
	for _, c := range *publisher {
		if !(c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			return errors.New("invalid publisher")
		}
	}
	if _, e := releasepolicy.Compare(*version, "0.0.0"); e != nil {
		return e
	}
	info, e := os.Stat(*keyPath)
	if e != nil {
		return e
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 1024 {
		return errors.New("signing key file must be private and bounded")
	}
	data, e := os.ReadFile(*keyPath)
	if e != nil {
		return e
	}
	keyBytes, e := base64.StdEncoding.Strict().DecodeString(strings.TrimSpace(string(data)))
	if e != nil {
		return errors.New("invalid signing key encoding")
	}
	var key ed25519.PrivateKey
	if len(keyBytes) == ed25519.SeedSize {
		key = ed25519.NewKeyFromSeed(keyBytes)
	} else if len(keyBytes) == ed25519.PrivateKeySize {
		key = keyBytes
	} else {
		return errors.New("invalid signing key size")
	}
	if base64.StdEncoding.EncodeToString(key.Public().(ed25519.PublicKey)) != *public {
		return errors.New("private key does not match the pinned public key")
	}
	m := releasepolicy.Manifest{Schema: 1, Version: *version, Sequence: *sequence, Publisher: *publisher}
	names := append([]string(nil), flag.Args()...)
	sort.Strings(names)
	for _, path := range names {
		f, e := os.Open(path)
		if e != nil {
			return e
		}
		info, e := f.Stat()
		if e != nil {
			f.Close()
			return e
		}
		if !info.Mode().IsRegular() {
			f.Close()
			return errors.New("artifact must be a regular file")
		}
		hash := sha256.New()
		_, e = io.Copy(hash, f)
		f.Close()
		if e != nil {
			return e
		}
		m.Artifacts = append(m.Artifacts, releasepolicy.Artifact{Name: filepath.Base(path), SHA256: hex.EncodeToString(hash.Sum(nil)), Size: info.Size()})
	}
	payload, e := json.Marshal(m)
	if e != nil {
		return e
	}
	envelope, e := json.Marshal(releasepolicy.Envelope{Payload: base64.StdEncoding.EncodeToString(payload), Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(key, payload))})
	if e != nil {
		return e
	}
	// Reuse the actual consumer validation before creating the publishable file.
	_, e = releasepolicy.Authenticate(envelope, releasepolicy.Policy{PublicKey: *public, Publisher: *publisher, Current: "0.0.0-0", Expected: *version, Artifact: m.Artifacts[0].Name})
	if e != nil {
		return e
	}
	out, e := os.OpenFile(*output, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if e != nil {
		return e
	}
	_, e = out.Write(append(envelope, '\n'))
	if e == nil {
		e = out.Sync()
	}
	ce := out.Close()
	if e != nil {
		return e
	}
	return ce
}
