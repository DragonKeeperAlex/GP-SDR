package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"gpsdr.local/gpsdr/internal/releasepolicy"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestOperatorSigningRoundTripAndWrongKeyRefusal(t *testing.T) {
	root := t.TempDir()
	binary := filepath.Join(root, "signer")
	if b, e := exec.Command("go", "build", "-o", binary, ".").CombinedOutput(); e != nil {
		t.Fatalf("build signer: %s %v", b, e)
	}
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	keyPath := filepath.Join(root, "fixture.key")
	os.WriteFile(keyPath, []byte(base64.StdEncoding.EncodeToString(key.Seed())), 0600)
	artifact := filepath.Join(root, "fixture.zip")
	os.WriteFile(artifact, []byte("fixture"), 0600)
	output := filepath.Join(root, "release-manifest.json")
	args := []string{"--key-file", keyPath, "--public-key", base64.StdEncoding.EncodeToString(pub), "--publisher", "ABCDE12345", "--version", "1.5.0-rc35", "--sequence", "35", "--output", output, artifact}
	if b, e := exec.Command(binary, args...).CombinedOutput(); e != nil {
		t.Fatalf("valid operator signing failed: %s %v", b, e)
	}
	raw, _ := os.ReadFile(output)
	c, e := releasepolicy.Authenticate(raw, releasepolicy.Policy{PublicKey: base64.StdEncoding.EncodeToString(pub), Publisher: "ABCDE12345", Current: "1.5.0-rc34", MinimumSequence: 34, Expected: "1.5.0-rc35", Artifact: "fixture.zip"})
	if e != nil || releasepolicy.VerifyArchive(artifact, c) != nil {
		t.Fatal("operator output rejected by actual consumer", e)
	}
	bad := append([]string(nil), args...)
	bad[3] = base64.StdEncoding.EncodeToString(make([]byte, 32))
	bad[11] = filepath.Join(root, "wrong-key.json")
	if e = exec.Command(binary, bad...).Run(); e == nil {
		t.Fatal("signer used a key different from pinned bundle key")
	}
}
