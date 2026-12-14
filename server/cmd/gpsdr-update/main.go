// gpsdr-update is a bundled, offline verifier/installer. Trust comes only from
// the running signed native bundle's pinned policy, never from a web message.
package main

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"gpsdr.local/gpsdr/internal/releasepolicy"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

func main() {
	if e := run(); e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
}
func run() error {
	if len(os.Args) < 2 {
		return errors.New("expected manifest, prepare, install or recover")
	}
	command := os.Args[1]
	f := flag.NewFlagSet(command, flag.ContinueOnError)
	manifest := f.String("manifest", "", "signed envelope")
	archive := f.String("archive", "", "archive")
	key := f.String("key", "", "pinned Ed25519 key")
	team := f.String("publisher", "", "pinned Apple Team ID")
	current := f.String("current-version", "", "native installed version")
	floor := f.String("floor", "", "native accepted version floor")
	expected := f.String("version", "", "expected release version")
	artifact := f.String("artifact", "", "exact asset name")
	seq := f.Uint64("minimum-sequence", 0, "accepted sequence floor")
	target := f.String("target", "", "installed app path")
	journal := f.String("journal", "", "private transaction journal")
	waitPID := f.Int("wait-pid", 0, "native parent pid")
	manifestURL := f.String("manifest-url", "", "signed manifest HTTPS URL")
	archiveURL := f.String("archive-url", "", "package HTTPS URL")
	directory := f.String("directory", "", "private native download directory")
	if e := f.Parse(os.Args[2:]); e != nil {
		return e
	}
	if f.NArg() != 0 {
		return errors.New("unexpected arguments")
	}
	if command == "recover" {
		if *journal == "" {
			return errors.New("journal required")
		}
		restored, e := releasepolicy.Recover(*journal, atomicSwap)
		if e != nil {
			return e
		}
		return json.NewEncoder(os.Stdout).Encode(map[string]bool{"restored": restored})
	}
	p := releasepolicy.Policy{PublicKey: *key, Publisher: *team, Current: *current, Floor: *floor, Expected: *expected, Artifact: *artifact, MinimumSequence: *seq}
	if command == "check" {
		c, e := releasepolicy.CheckRelease(nil, releasepolicy.LatestReleaseURL, p)
		if e != nil {
			return e
		}
		return json.NewEncoder(os.Stdout).Encode(c)
	}
	if command == "prepare-url" {
		info, e := os.Lstat(*directory)
		if e != nil {
			return e
		}
		if !filepath.IsAbs(*directory) || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
			return errors.New("private download directory required")
		}
		if _, e = releasepolicy.DownloadRelease(nil, *manifestURL, *archiveURL, *directory, p); e != nil {
			return e
		}
		*manifest = filepath.Join(*directory, "release-manifest.json")
		*archive = filepath.Join(*directory, "package.zip")
	}
	if command != "manifest" && command != "prepare" && command != "prepare-url" && command != "install" {
		return errors.New("unsupported update command")
	}
	data, e := readLimited(*manifest, 1<<20)
	if e != nil {
		return e
	}
	c, e := releasepolicy.Authenticate(data, p)
	if e != nil {
		return e
	}
	if command == "manifest" {
		return json.NewEncoder(os.Stdout).Encode(c)
	}
	if runtime.GOOS != "darwin" {
		return errors.New("native app replacement is supported only on macOS")
	}
	if e = releasepolicy.VerifyArchive(*archive, c); e != nil {
		return e
	}
	stage, e := os.MkdirTemp(filepath.Dir(*archive), "verified-")
	if e != nil {
		return e
	}
	defer os.RemoveAll(stage)
	if e = extract(*archive, stage); e != nil {
		return e
	}
	app := filepath.Join(stage, "GP-SDR.app")
	verify := func(path string) error { return verifyBundle(path, c) }
	if e = verify(app); e != nil {
		return e
	}
	if command == "prepare" || command == "prepare-url" {
		return json.NewEncoder(os.Stdout).Encode(c)
	}
	if *target == "" || !filepath.IsAbs(*target) || !strings.EqualFold(filepath.Ext(*target), ".app") || *journal == "" || *waitPID <= 1 {
		return errors.New("native install paths/parent are required")
	}
	// Stage on the destination filesystem before waiting for the app to exit.
	parent := filepath.Dir(*target)
	unique, e := os.MkdirTemp(parent, ".gp-sdr-update-")
	if e != nil {
		return e
	}
	defer os.RemoveAll(unique)
	prepared := unique + ".app"
	backup := unique + "-previous.app"
	failed := unique + "-failed.app"
	if e = exec.Command("/usr/bin/ditto", app, prepared).Run(); e != nil {
		return e
	}
	// Once journaled this path may hold the original app after an exchange.
	// Preserve it on all failures; recovery, never a deferred cleanup, owns it.
	if e = verify(prepared); e != nil {
		return e
	}
	deadline := time.Now().Add(3 * time.Minute)
	for exec.Command("/bin/kill", "-0", strconv.Itoa(*waitPID)).Run() == nil {
		if time.Now().After(deadline) {
			return errors.New("native parent did not exit; original app unchanged")
		}
		time.Sleep(200 * time.Millisecond)
	}
	t := releasepolicy.Transaction{Current: *target, Prepared: prepared, Backup: backup, Failed: failed}
	e = releasepolicy.Install(*journal, t, verify, func(path string) error { return exec.Command("/usr/bin/open", path).Run() }, atomicSwap, func(string) error { return nil })
	if e != nil {
		_, _ = releasepolicy.Recover(*journal, atomicSwap)
		_ = exec.Command("/usr/bin/open", *target).Run()
	}
	return e
}
func readLimited(path string, limit int64) ([]byte, error) {
	f, e := os.Open(path)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	b, e := io.ReadAll(io.LimitReader(f, limit+1))
	if int64(len(b)) > limit {
		return nil, errors.New("input too large")
	}
	return b, e
}
func verifyBundle(path string, c releasepolicy.Candidate) error {
	team := c.Manifest.Publisher
	for _, r := range team {
		if !(r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			return errors.New("invalid pinned publisher identifier")
		}
	}
	if len(team) != 10 {
		return errors.New("Apple Team ID must contain ten uppercase letters/digits")
	}
	requirement := `anchor apple generic and identifier "app.gp-sdr.desktop" and certificate leaf[subject.OU] = "` + team + `"`
	if e := exec.Command("/usr/bin/codesign", "--verify", "--deep", "--strict", "--test-requirement", requirement, path).Run(); e != nil {
		return fmt.Errorf("expected code-signing publisher rejected: %w", e)
	}
	plist := filepath.Join(path, "Contents", "Info.plist")
	for field, want := range map[string]string{"CFBundleIdentifier": "app.gp-sdr.desktop", "GPSDRReleaseVersion": c.Manifest.Version, "GPSDRReleaseSequence": strconv.FormatUint(c.Manifest.Sequence, 10), "GPSDRUpdatePublisher": team} {
		b, e := exec.Command("/usr/bin/plutil", "-extract", field, "raw", "-o", "-", plist).Output()
		if e != nil || strings.TrimSpace(string(b)) != want {
			return fmt.Errorf("signed bundle %s does not match authenticated manifest", field)
		}
	}
	return nil
}
func extract(archive, root string) error {
	z, e := zip.OpenReader(archive)
	if e != nil {
		return e
	}
	defer z.Close()
	if len(z.File) > 100000 {
		return errors.New("archive has too many entries")
	}
	seen := map[string]bool{}
	var size uint64
	links := []*zip.File{}
	for _, f := range z.File {
		name := strings.TrimSuffix(f.Name, "/")
		clean := filepath.ToSlash(filepath.Clean(name))
		key := strings.ToLower(clean)
		if clean != name || strings.ContainsAny(name, `\:`) || !(name == "GP-SDR.app" || strings.HasPrefix(name, "GP-SDR.app/")) || seen[key] {
			return errors.New("unsafe or duplicate archive path")
		}
		seen[key] = true
		size += f.UncompressedSize64
		if size > 2<<30 || f.UncompressedSize64 > 256<<20 {
			return errors.New("unpacked archive limit exceeded")
		}
		if f.Mode()&os.ModeSymlink != 0 {
			links = append(links, f)
			continue
		}
		if !f.Mode().IsRegular() && !f.FileInfo().IsDir() {
			return errors.New("unsupported archive entry")
		}
		dest := filepath.Join(root, filepath.FromSlash(name))
		if f.FileInfo().IsDir() {
			if e = os.MkdirAll(dest, 0755); e != nil {
				return e
			}
			continue
		}
		if e = os.MkdirAll(filepath.Dir(dest), 0755); e != nil {
			return e
		}
		r, e := f.Open()
		if e != nil {
			return e
		}
		mode := os.FileMode(0644)
		if f.Mode()&0111 != 0 {
			mode = 0755
		}
		w, e := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if e != nil {
			r.Close()
			return e
		}
		_, e = io.Copy(w, io.LimitReader(r, 256<<20+1))
		ce := w.Close()
		r.Close()
		if e != nil {
			return e
		}
		if ce != nil {
			return ce
		}
	}
	for _, f := range links {
		r, e := f.Open()
		if e != nil {
			return e
		}
		b, e := io.ReadAll(io.LimitReader(r, 4097))
		r.Close()
		if e != nil || len(b) > 4096 {
			return errors.New("invalid symlink")
		}
		target := string(b)
		resolved := filepath.ToSlash(filepath.Clean(filepath.Join(filepath.Dir(f.Name), target)))
		if filepath.IsAbs(target) || strings.ContainsAny(target, `\:`) || !strings.HasPrefix(resolved, "GP-SDR.app/") {
			return errors.New("archive symlink escapes app")
		}
		dest := filepath.Join(root, f.Name)
		if e = os.MkdirAll(filepath.Dir(dest), 0755); e != nil {
			return e
		}
		if e = os.Symlink(target, dest); e != nil {
			return e
		}
	}
	realRoot, e := filepath.EvalSymlinks(filepath.Join(root, "GP-SDR.app"))
	if e != nil {
		return e
	}
	for _, link := range links {
		actual, e := filepath.EvalSymlinks(filepath.Join(root, link.Name))
		if e != nil {
			return e
		}
		rel, e := filepath.Rel(realRoot, actual)
		if e != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return errors.New("resolved archive link escapes app")
		}
	}
	return nil
}

func atomicSwap(a, b string) error {
	executable, e := os.Executable()
	if e != nil {
		return e
	}
	helper := filepath.Join(filepath.Dir(executable), "gpsdr-atomic-swap")
	return exec.Command(helper, a, b).Run()
}
