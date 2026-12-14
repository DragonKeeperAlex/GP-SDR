package releasepolicy

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func fixture(t *testing.T) ([]byte, Policy, ed25519.PrivateKey, Manifest, string) {
	t.Helper()
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	data := []byte("fixture archive, not a real application")
	sum := sha256.Sum256(data)
	path := filepath.Join(t.TempDir(), "package.zip")
	os.WriteFile(path, data, 0600)
	m := Manifest{Schema: 1, Version: "1.5.0-rc35", Sequence: 35, Publisher: "ABCDE12345", Artifacts: []Artifact{{Name: "GP-SDR-1.5.0-rc35-macos-universal.zip", SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data))}}}
	p := Policy{PublicKey: base64.StdEncoding.EncodeToString(pub), Publisher: m.Publisher, Current: "1.5.0-rc34", Floor: "1.5.0-rc33", Expected: m.Version, Artifact: m.Artifacts[0].Name, MinimumSequence: 34}
	return sign(t, key, m), p, key, m, path
}
func sign(t *testing.T, key ed25519.PrivateKey, m Manifest) []byte {
	t.Helper()
	raw, e := json.Marshal(m)
	if e != nil {
		t.Fatal(e)
	}
	b, _ := json.Marshal(Envelope{Payload: base64.StdEncoding.EncodeToString(raw), Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(key, raw))})
	return b
}
func TestAuthenticatedReleaseAndArchiveControls(t *testing.T) {
	data, p, key, m, path := fixture(t)
	c, e := Authenticate(data, p)
	if e != nil || VerifyArchive(path, c) != nil {
		t.Fatal("legitimate authenticated fixture rejected", e)
	}
	tests := map[string]func() ([]byte, Policy){
		"wrong key": func() ([]byte, Policy) {
			q := p
			q.PublicKey = base64.StdEncoding.EncodeToString(make([]byte, 32))
			return data, q
		},
		"missing trust":                func() ([]byte, Policy) { q := p; q.PublicKey = ""; return data, q },
		"wrong publisher":              func() ([]byte, Policy) { q := p; q.Publisher = "WRONG12345"; return data, q },
		"old version":                  func() ([]byte, Policy) { q := p; q.Current = "1.5.0"; return data, q },
		"equal version":                func() ([]byte, Policy) { q := p; q.Current = m.Version; return data, q },
		"floor replay":                 func() ([]byte, Policy) { q := p; q.Floor = "1.5.0-rc36"; return data, q },
		"sequence replay":              func() ([]byte, Policy) { q := p; q.MinimumSequence = 35; return data, q },
		"substituted metadata version": func() ([]byte, Policy) { q := p; q.Expected = "1.6.0"; return data, q },
		"suffix filename":              func() ([]byte, Policy) { q := p; q.Artifact = "untrusted-" + p.Artifact; return data, q },
		"modified envelope":            func() ([]byte, Policy) { b := append([]byte(nil), data...); b[len(b)/2] ^= 1; return b, p },
		"signed malformed version": func() ([]byte, Policy) {
			m := m
			m.Version = "1.5.0-rc035"
			q := p
			q.Expected = m.Version
			return sign(t, key, m), q
		},
		"signed duplicate artifacts": func() ([]byte, Policy) {
			m := m
			m.Artifacts = append(m.Artifacts, m.Artifacts[0])
			return sign(t, key, m), p
		},
		"signed traversal artifact": func() ([]byte, Policy) {
			m := m
			m.Artifacts = []Artifact{{Name: "../evil.zip", SHA256: m.Artifacts[0].SHA256, Size: 1}}
			return sign(t, key, m), p
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			b, q := test()
			if _, e := Authenticate(b, q); e == nil {
				t.Fatal("untrusted release accepted")
			}
		})
	}
	raw, _ := os.ReadFile(path)
	raw[0] ^= 1
	os.WriteFile(path, raw, 0600)
	if VerifyArchive(path, c) == nil {
		t.Fatal("modified archive accepted")
	}
}
func TestReleaseVersionPolicy(t *testing.T) {
	for _, p := range [][2]string{{"1.5.0-rc10", "1.5.0-rc9"}, {"1.5.0", "1.5.0-rc99"}, {"1.6.0", "1.5.9"}, {"1.5.0-rc.10", "1.5.0-rc.9"}} {
		if c, e := Compare(p[0], p[1]); e != nil || c != 1 {
			t.Fatal(p, c, e)
		}
	}
	if c, e := Compare("1.5.0+new", "1.5.0+old"); c != 0 || e != nil {
		t.Fatal("build metadata bypassed replay floor")
	}
	for _, bad := range []string{"v1.5.0", "1.5", "1.05.0", "1.5.0-rc01", "1.5.0;evil"} {
		if _, e := Compare(bad, "1.0.0"); e == nil {
			t.Fatal("malformed version accepted", bad)
		}
	}
}
func TestInterruptedInstallRecoveryKeepsOriginalAndData(t *testing.T) {
	for _, stop := range []string{"prepared", "exchanged-before-journal", "exchanged", "backed-up", "committed", "launch-failed", "wrong-signer"} {
		t.Run(stop, func(t *testing.T) {
			root := t.TempDir()
			swap := nativeSwap(t)
			current, prepared := filepath.Join(root, "GP-SDR.app"), filepath.Join(root, "new.app")
			os.Mkdir(current, 0700)
			os.WriteFile(filepath.Join(current, "version"), []byte("old"), 0600)
			os.Mkdir(prepared, 0700)
			os.WriteFile(filepath.Join(prepared, "version"), []byte("new"), 0600)
			data := filepath.Join(root, "Data")
			os.Mkdir(data, 0700)
			os.WriteFile(filepath.Join(data, "history"), []byte("preserved"), 0600)
			journal := filepath.Join(root, "install.json")
			tx := Transaction{Current: current, Prepared: prepared, Backup: filepath.Join(root, "old.app"), Failed: filepath.Join(root, "failed.app")}
			expected := errors.New("injected interruption")
			verify := func(string) error {
				if stop == "wrong-signer" {
					return expected
				}
				return nil
			}
			launch := func(string) error {
				if stop == "launch-failed" {
					return expected
				}
				return nil
			}
			e := Install(journal, tx, verify, launch, swap, func(phase string) error {
				if phase == stop {
					return expected
				}
				return nil
			})
			if e == nil {
				t.Fatal("failure injection not exercised")
			}
			if _, missing := os.Stat(current); missing != nil {
				t.Fatal("abrupt interruption removed launch path", stop, missing)
			}
			if _, e = Recover(journal, swap); e != nil {
				t.Fatal(e)
			}
			b, e := os.ReadFile(filepath.Join(current, "version"))
			want := "old"
			if stop == "committed" {
				want = "new"
			}
			if e != nil || string(b) != want {
				t.Fatal("recovery lost or replaced original", stop, string(b), e)
			}
			b, _ = os.ReadFile(filepath.Join(data, "history"))
			if string(b) != "preserved" {
				t.Fatal("user data changed")
			}
			if stop == "committed" {
				b, _ = os.ReadFile(filepath.Join(tx.Backup, "version"))
				if string(b) != "old" {
					t.Fatal("committed update deleted rollback")
				}
			}
		})
	}
}
func TestSuccessfulUpgradeRetainsRollback(t *testing.T) {
	root := t.TempDir()
	tx := Transaction{Current: filepath.Join(root, "GP-SDR.app"), Prepared: filepath.Join(root, "new.app"), Backup: filepath.Join(root, "old.app"), Failed: filepath.Join(root, "failed.app")}
	for _, p := range []string{tx.Current, tx.Prepared} {
		os.Mkdir(p, 0700)
	}
	verifyCalls, launchCalls := 0, 0
	e := Install(filepath.Join(root, "journal"), tx, func(string) error { verifyCalls++; return nil }, func(string) error { launchCalls++; return nil }, nativeSwap(t), func(string) error { return nil })
	if e != nil || verifyCalls != 1 || launchCalls != 1 || !exists(tx.Backup) || !exists(tx.Current) {
		t.Fatal("legitimate install or rollback retention failed", e)
	}
}

func nativeSwap(t *testing.T) Swap {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("macOS atomic exchange fixture")
	}
	helper := filepath.Join(t.TempDir(), "atomic-swap")
	if b, e := exec.Command("xcrun", "clang", "-O2", "../../../macos/GPSDRAtomicSwap.c", "-o", helper).CombinedOutput(); e != nil {
		t.Fatalf("build native exchange: %s %v", b, e)
	}
	return func(a, b string) error { return exec.Command(helper, a, b).Run() }
}

func TestKilledAtomicInstallRemainsLaunchable(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS installation fixture")
	}
	if root := os.Getenv("GPSDR_KILL_FIXTURE_ROOT"); root != "" {
		tx := Transaction{Current: filepath.Join(root, "Current.app"), Prepared: filepath.Join(root, "Prepared.app"), Backup: filepath.Join(root, "Backup.app"), Failed: filepath.Join(root, "Failed.app")}
		e := Install(filepath.Join(root, "journal"), tx, func(string) error { return nil }, func(string) error { return nil }, nativeSwap(t), func(phase string) error {
			if phase == os.Getenv("GPSDR_KILL_FIXTURE_PHASE") {
				process, _ := os.FindProcess(os.Getpid())
				_ = process.Kill()
				select {}
			}
			return nil
		})
		t.Fatalf("child was not killed: %v", e)
	}
	for _, phase := range []string{"exchanged-before-journal", "backed-up"} {
		t.Run(phase, func(t *testing.T) {
			root := t.TempDir()
			for _, pair := range [][2]string{{"Current.app", "old"}, {"Prepared.app", "new"}} {
				os.Mkdir(filepath.Join(root, pair[0]), 0700)
				os.WriteFile(filepath.Join(root, pair[0], "version"), []byte(pair[1]), 0600)
			}
			child := exec.Command(os.Args[0], "-test.run=^TestKilledAtomicInstallRemainsLaunchable$")
			child.Env = append(os.Environ(), "GPSDR_KILL_FIXTURE_ROOT="+root, "GPSDR_KILL_FIXTURE_PHASE="+phase)
			if output, e := child.CombinedOutput(); e == nil {
				t.Fatalf("expected killed child, got %s", output)
			}
			current := filepath.Join(root, "Current.app", "version")
			if b, e := os.ReadFile(current); e != nil || string(b) != "new" {
				t.Fatalf("launch path unavailable before recovery: %s %v", b, e)
			}
			if restored, e := Recover(filepath.Join(root, "journal"), nativeSwap(t)); e != nil || !restored {
				t.Fatal("interrupted update did not recover", restored, e)
			}
			if b, e := os.ReadFile(current); e != nil || string(b) != "old" {
				t.Fatal("original app not restored", string(b), e)
			}
		})
	}
}
