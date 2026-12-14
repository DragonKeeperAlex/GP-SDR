package main

import (
	"archive/zip"
	"gpsdr.local/gpsdr/internal/releasepolicy"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func zipFixture(t *testing.T, entries map[string]string, links map[string]string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fixture.zip")
	f, _ := os.Create(p)
	z := zip.NewWriter(f)
	for name, data := range entries {
		h := &zip.FileHeader{Name: name, Method: zip.Deflate}
		h.SetMode(0644)
		w, _ := z.CreateHeader(h)
		w.Write([]byte(data))
	}
	for name, target := range links {
		h := &zip.FileHeader{Name: name}
		h.SetMode(os.ModeSymlink | 0777)
		w, _ := z.CreateHeader(h)
		w.Write([]byte(target))
	}
	z.Close()
	f.Close()
	return p
}
func TestArchiveExtractionBoundary(t *testing.T) {
	p := zipFixture(t, map[string]string{"GP-SDR.app/Contents/Info.plist": "fixture", "GP-SDR.app/Contents/bin/tool": "fixture"}, map[string]string{"GP-SDR.app/Contents/tool": "bin/tool"})
	if e := extract(p, t.TempDir()); e != nil {
		t.Fatal("legitimate internal link rejected", e)
	}
	for _, test := range []struct{ files, links map[string]string }{{map[string]string{"../escape": "bad"}, nil}, {map[string]string{"Other.app/a": "bad"}, nil}, {map[string]string{"GP-SDR.app/A": "a", "GP-SDR.app/a": "b"}, nil}, {nil, map[string]string{"GP-SDR.app/link": "../../outside"}}, {nil, map[string]string{"GP-SDR.app/a": "b", "GP-SDR.app/b": "a"}}} {
		if e := extract(zipFixture(t, test.files, test.links), t.TempDir()); e == nil {
			t.Fatal("malformed/escaping archive accepted", test)
		}
	}
}
func TestAdHocSignatureCannotImpersonatePinnedPublisher(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS signature fixture")
	}
	root := filepath.Join(t.TempDir(), "GP-SDR.app")
	os.MkdirAll(filepath.Join(root, "Contents/MacOS"), 0700)
	data, e := os.ReadFile("/usr/bin/true")
	if e != nil {
		t.Fatal(e)
	}
	os.WriteFile(filepath.Join(root, "Contents/MacOS/fixture"), data, 0700)
	plist := `<?xml version="1.0"?><plist version="1.0"><dict><key>CFBundleIdentifier</key><string>app.gp-sdr.desktop</string><key>CFBundleExecutable</key><string>fixture</string><key>CFBundlePackageType</key><string>APPL</string></dict></plist>`
	os.WriteFile(filepath.Join(root, "Contents/Info.plist"), []byte(plist), 0600)
	if b, e := exec.Command("/usr/bin/codesign", "--force", "--deep", "--sign", "-", root).CombinedOutput(); e != nil {
		t.Fatalf("fixture ad-hoc signing failed: %s %v", b, e)
	}
	if e = exec.Command("/usr/bin/codesign", "--verify", "--deep", "--strict", root).Run(); e != nil {
		t.Fatal("original weak verification did not accept fixture", e)
	}
	c := releasepolicy.Candidate{Manifest: releasepolicy.Manifest{Publisher: "ABCDE12345", Version: "1.5.0-rc35", Sequence: 35}}
	if verifyBundle(root, c) == nil {
		t.Fatal("ad hoc signer impersonated pinned publisher")
	}
}
