package app

import (
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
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

func TestStationCompressionBackpressure(t *testing.T) {
	started := make(chan string, 2)
	release := make(chan struct{})
	c := stationCompressor{slots: make(chan struct{}, 1), pending: make(chan struct{}, 2), compress: func(path string) error {
		started <- path
		<-release
		return nil
	}}
	defer close(release)
	if !c.enqueue("one") {
		t.Fatal("first file rejected")
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("worker did not start")
	}
	if !c.enqueue("two") || c.enqueue("three") {
		t.Fatal("unbounded or dropped pending work")
	}
	select {
	case <-started:
		t.Fatal("worker limit exceeded")
	default:
	}
	release <- struct{}{}
	select {
	case path := <-started:
		if path != "two" {
			t.Fatal(path)
		}
	case <-time.After(time.Second):
		t.Fatal("queue not drained")
	}
}
