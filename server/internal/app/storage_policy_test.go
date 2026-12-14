package app

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStoragePolicyCleanupIsBoundedAndOldestFirst(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 8, 22, 12, 0, 0, 0, time.Local)
	files := []struct {
		path string
		size int
		age  time.Duration
	}{
		{"Recordings/2026-08-20/old-a.wav", 10, 48 * time.Hour},
		{"Recordings/2026-08-21/old-b.wav", 10, 24 * time.Hour},
		{"Recordings/2026-08-22/active.wav", 10, 2 * time.Minute},
		{"Profiles/keep.json", 50, 48 * time.Hour},
	}
	for _, file := range files {
		path := filepath.Join(root, file.path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, make([]byte, file.size), 0o644); err != nil {
			t.Fatal(err)
		}
		modified := now.Add(-file.age)
		if err := os.Chtimes(path, modified, modified); err != nil {
			t.Fatal(err)
		}
	}
	result := enforceStoragePolicy(root, StoragePolicy{RecordingCapBytes: 15, IQCapBytes: 1_000, MaxCaptureDays: 0}, now)
	if result.FilesRemoved != 2 || result.BytesFreed != 20 {
		t.Fatalf("unexpected cleanup result: %+v", result)
	}
	for _, path := range []string{"Recordings/2026-08-22/active.wav", "Profiles/keep.json"} {
		if _, err := os.Stat(filepath.Join(root, path)); err != nil {
			t.Fatalf("cleanup removed protected data %s: %v", path, err)
		}
	}
}

func TestStorageCleanupNeverDeletesResultsOrEventHistory(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 9, 10, 12, 0, 0, 0, time.Local)
	results := []byte(`{"155250000":{"frequencyHz":155250000,"hits":42,"name":"Verified channel","identificationVerified":true}}`)
	events := []byte("{\"id\":\"event-1\",\"frequencyHz\":155250000,\"label\":\"Verified channel\"}\n")
	for relative, data := range map[string][]byte{
		"Data/mapper-records.json": results,
		"Data/events.jsonl":        events,
		"Data/event-updates.jsonl": []byte("{\"id\":\"event-1\",\"analysisStatus\":\"complete\"}\n"),
	} {
		path := filepath.Join(root, relative)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, relative := range []string{"Recordings/2026-09-01/old.wav", "IQ/Retained/2026-09-01/old.cu8"} {
		path := filepath.Join(root, relative)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, bytes.Repeat([]byte{1}, 64), 0o600); err != nil {
			t.Fatal(err)
		}
		old := now.Add(-48 * time.Hour)
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}

	result := enforceStoragePolicy(root, StoragePolicy{MaxCaptureDays: 1, RecordingCapBytes: 1, IQCapBytes: 1}, now)
	if result.FilesRemoved == 0 {
		t.Fatal("test did not remove any media")
	}
	for relative, want := range map[string][]byte{
		"Data/mapper-records.json": results,
		"Data/events.jsonl":        events,
		"Data/event-updates.jsonl": []byte("{\"id\":\"event-1\",\"analysisStatus\":\"complete\"}\n"),
	} {
		got, err := os.ReadFile(filepath.Join(root, relative))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("cleanup changed results data %s: err=%v", relative, err)
		}
	}
}

func TestStoragePolicyRoundTripAndValidation(t *testing.T) {
	root := t.TempDir()
	want := StoragePolicy{AutoCleanup: true, MaxCaptureDays: 14, RecordingCapBytes: 8 * gibibyte, IQCapBytes: 4 * gibibyte, CaptureJournalCapBytes: 64 * 1024 * 1024}
	if err := saveStoragePolicy(root, want); err != nil {
		t.Fatal(err)
	}
	if got := loadStoragePolicy(root); got != want {
		t.Fatalf("storage policy did not round trip: got %+v want %+v", got, want)
	}
	if _, err := validateStoragePolicy(StoragePolicy{MaxCaptureDays: -1}); err == nil {
		t.Fatal("negative retention should be rejected")
	}
	legacy := []byte(`{"autoCleanup":false,"maxCaptureDays":30,"recordingCapBytes":0,"iqCapBytes":0}`)
	legacyPath := filepath.Join(root, "Data", "storage-policy.json")
	if err := os.WriteFile(legacyPath, legacy, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := loadStoragePolicy(root); got.CaptureJournalCapBytes != defaultCaptureJournalCapBytes {
		t.Fatalf("legacy storage policy did not receive safe capture-journal default: %+v", got)
	}
}

func TestCaptureIntervalJournalCompactionRetainsNewestCompleteRows(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "Data", "capture-intervals.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	rows := []string{"old-one\n", "old-two\n", "keep-three\n", "keep-four\n"}
	if err := os.WriteFile(path, []byte(strings.Join(rows, "")), 0o600); err != nil {
		t.Fatal(err)
	}
	removed, freed, err := compactCaptureIntervalJournal(root, int64(len(rows[2])+len(rows[3])))
	if err != nil || removed != 2 || freed != int64(len(rows[0])+len(rows[1])) {
		t.Fatalf("unexpected journal compaction: removed=%d freed=%d err=%v", removed, freed, err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != rows[2]+rows[3] {
		t.Fatalf("journal did not retain newest complete rows: %q err=%v", got, err)
	}
}

func TestCaptureIntervalJournalCompactionDropsTornFinalRow(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "Data", "capture-intervals.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	complete := "{\"id\":\"complete\"}\n"
	if err := os.WriteFile(path, []byte("{\"id\":\"old\"}\n"+complete+"{\"id\":"), 0o600); err != nil {
		t.Fatal(err)
	}
	removed, _, err := compactCaptureIntervalJournal(root, int64(len(complete)))
	if err != nil || removed != 1 {
		t.Fatalf("unexpected torn-row compaction: removed=%d err=%v", removed, err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != complete {
		t.Fatalf("torn final row survived compaction: %q err=%v", got, err)
	}
}

func TestRejectedIQExpiresBeforeRetainedEvidence(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 8, 23, 12, 0, 0, 0, time.Local)
	for _, relative := range []string{"IQ/Quarantine/2026-08-22/rejected.cu8", "IQ/Retained/2026-08-22/useful.cu8", "IQ/Pending/2026-08-23/analyzing.cu8"} {
		path := filepath.Join(root, relative)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("evidence"), 0o644); err != nil {
			t.Fatal(err)
		}
		modified := now.Add(-25 * time.Hour)
		if err := os.Chtimes(path, modified, modified); err != nil {
			t.Fatal(err)
		}
	}
	result := enforceQuarantinePolicy(root, StoragePolicy{AutoRemoveQuarantine: true, QuarantineRetentionHours: 24}, now)
	if result.FilesRemoved != 1 {
		t.Fatalf("expected one rejected IQ file removed, got %+v", result)
	}
	for _, relative := range []string{"IQ/Retained/2026-08-22/useful.cu8", "IQ/Pending/2026-08-23/analyzing.cu8"} {
		if _, err := os.Stat(filepath.Join(root, relative)); err != nil {
			t.Fatalf("protected IQ evidence was removed: %s", relative)
		}
	}
}

func TestIQCapIncludesArchiveAndPending(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	archive := filepath.Join(root, "IQ", "Archive", "2026-09-01", "wideband.cu8")
	pending := filepath.Join(root, "IQ", "Pending", "2026-09-01", "channel.cu8")
	for _, path := range []string{archive, pending} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, make([]byte, 64), 0o600); err != nil {
			t.Fatal(err)
		}
		old := now.Add(-48 * time.Hour)
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	result := enforceStoragePolicy(root, StoragePolicy{IQCapBytes: 64}, now)
	if result.FilesRemoved != 0 || !fileExists(archive) || result.LastError == "" {
		t.Fatalf("archive/pending preservation or capacity warning failed: %+v", result)
	}
	if !fileExists(pending) {
		t.Fatal("older archive should be removed before pending analysis evidence")
	}
}
