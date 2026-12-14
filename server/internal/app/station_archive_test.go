package app

import (
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestStationArchive(t *testing.T) {
	parent := t.TempDir()
	original := append(bytes.Repeat([]byte("{\"id\":1}\n"), 500), []byte("torn")...)
	path := filepath.Join(parent, "capture-intervals.jsonl")
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	sealed, err := sealStationCoverage(parent, 1024, 256)
	if err != nil {
		t.Fatal(err)
	}
	tail, err := os.ReadFile(path)
	if err != nil || len(tail) < 256 || tail[0] != '{' {
		t.Fatal(err, len(tail))
	}
	if err := compressStationFile(sealed); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(sealed + ".gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	reader, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	prefix, err := io.ReadAll(reader)
	if err != nil || !bytes.Equal(original, append(prefix, tail...)) {
		t.Fatal("archive + live tail changed", err)
	}
	if err = os.WriteFile(sealed, original, 0600); err != nil {
		t.Fatal(err)
	}
	if compressStationFile(sealed) == nil {
		t.Fatal("overwrote preexisting archive")
	}
	saved, err := os.ReadFile(sealed)
	if err != nil || !bytes.Equal(original, saved) {
		t.Fatal("source not retained on error")
	}
}
