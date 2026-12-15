package app

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
)

// Only sealed files from this run enter the compressor. Leave the plain
// journal in place on any failure, including interruption during verification.
func compressStationFile(path string) error {
	in, err := os.Open(path)
	if err != nil {
		return err
	}
	defer in.Close()
	initial, err := in.Stat()
	if err != nil {
		return err
	}
	if !initial.Mode().IsRegular() {
		return errors.New("expected a regular station archive")
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	f, err := os.CreateTemp(filepath.Dir(path), ".compress-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	// Level 4 reduced both observation and coverage archives on the
	// station replay without changing the JSONL or gzip reader contract.
	writer, _ := gzip.NewWriterLevel(f, 4)
	digest := sha256.New()
	size, err := io.Copy(io.MultiWriter(writer, digest), in)
	if err = errors.Join(err, writer.Close(), f.Sync(), f.Close()); err != nil {
		return err
	}
	check, err := os.Open(f.Name())
	if err != nil {
		return err
	}
	defer check.Close()
	reader, err := gzip.NewReader(check)
	if err != nil {
		return err
	}
	restored := sha256.New()
	n, err := io.Copy(restored, reader)
	if err = errors.Join(err, reader.Close()); err != nil {
		return err
	}
	if n != size || size != initial.Size() || !bytes.Equal(digest.Sum(nil), restored.Sum(nil)) {
		return errors.New("station archive verification failed")
	}
	// Hard link publishes without replacing a file from another writer.
	if err = os.Link(f.Name(), path+".gz"); err != nil {
		return err
	}
	if err = dir.Sync(); err != nil {
		return err
	}
	current, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !os.SameFile(initial, current) || current.Size() != size || !current.ModTime().Equal(initial.ModTime()) {
		return errors.New("station archive changed during compression")
	}
	if err = os.Remove(path); err != nil {
		return err
	}
	return dir.Sync()
}

// Capture readers inspect a 4 MiB tail. Keep at least that much plus
// one complete line live. Seal only the prefix, under the append lock.
func sealStationCoverage(parent string, threshold, tail int64) (string, error) {
	archiveMu.Lock()
	defer archiveMu.Unlock()
	path := filepath.Join(parent, "capture-intervals.jsonl")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("unexpected capture journal type")
	}
	if info.Size() < threshold || info.Size() <= tail {
		return "", nil
	}
	// Leave pre-existing oversized journals alone rather than load them
	// wholesale into RAM while the receiver is running.
	if info.Size() > 128<<20 {
		return "", fmt.Errorf("capture log exceeds safe station rollover size")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if int64(len(data)) != info.Size() {
		return "", errors.New("capture journal changed during rollover")
	}
	split := bytes.LastIndexByte(data[:int64(len(data))-tail], '\n') + 1
	if split <= 0 {
		return "", nil
	}
	dir, err := os.MkdirTemp(parent, "coverage-")
	if err != nil {
		return "", err
	}
	sealed := filepath.Join(dir, filepath.Base(path))
	if err = writeDurableFile(sealed, data[:split]); err != nil {
		return "", err
	}
	for _, name := range []string{dir, parent} {
		d, err := os.Open(name)
		if err != nil {
			return "", err
		}
		if err = errors.Join(d.Sync(), d.Close()); err != nil {
			return "", err
		}
	}
	if err = writeBytesAtomic(path, data[split:]); err != nil {
		return "", err
	}
	return sealed, nil
}

// Queue filenames only. At most two files are being compressed and up
// to eight more can wait without blocking a receiver on disk throughput.
// Interrupted or excess work remains readable as ordinary JSONL.
type stationCompressor struct {
	slots    chan struct{}
	pending  chan struct{}
	compress func(string) error
}

var stationArchives = stationCompressor{slots: make(chan struct{}, 2), pending: make(chan struct{}, 10), compress: compressStationFile}

func (c *stationCompressor) enqueue(path string) bool {
	select {
	case c.pending <- struct{}{}:
		go func() {
			c.slots <- struct{}{}
			defer func() { <-c.slots; <-c.pending }()
			if err := c.compress(path); err != nil {
				log.Printf("Station compression: %v", err)
			}
		}()
		return true
	default:
		return false
	}
}
func queueStationCompression(path string) {
	if !stationArchives.enqueue(path) {
		log.Print("Station compression queue full, keeping uncompressed archive")
	}
}
