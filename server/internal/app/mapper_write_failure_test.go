package app

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

type mapperFaultWriter struct {
	*os.File
	limit    int
	writeErr error
	closeErr error
}

func (f mapperFaultWriter) Write(data []byte) (int, error) {
	if f.limit < len(data) {
		n, err := f.File.Write(data[:f.limit])
		if err != nil {
			return n, err
		}
		return n, f.writeErr
	}
	return f.File.Write(data)
}

func (f mapperFaultWriter) Close() error {
	err := f.File.Close()
	if f.closeErr != nil {
		return f.closeErr
	}
	return err
}

func TestMapperObservationWriteFailuresPreserveJournalForRecovery(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		partial  bool
		writeErr error
		closeErr error
	}{
		{"short_write", true, nil, nil},
		{"write_error", true, errors.New("network write failed"), nil},
		{"close_error", false, nil, errors.New("network close failed")},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			root := t.TempDir()
			m := NewMapperManager(root, nil)
			m.Observe(145e6, false, -90, -95, "", "", "", "")
			prior, err := os.ReadFile(m.observationsPath)
			if err != nil {
				t.Fatal(err)
			}
			row := []byte(`{"schemaVersion":2,"recordID":"146000000","at":"2026-11-20T12:00:00Z","sequence":2,"frequencyHz":146000000,"active":false,"signalDBFS":-90,"noiseDBFS":-95}` + "\n")
			file, err := os.OpenFile(m.observationsPath, os.O_WRONLY|os.O_APPEND, 0600)
			if err != nil {
				t.Fatal(err)
			}
			limit := len(row)
			if scenario.partial {
				limit = len(row) / 2
			}
			n, err := writeMapperObservations(mapperFaultWriter{file, limit, scenario.writeErr, scenario.closeErr}, row)
			if err == nil || (scenario.writeErr == nil && scenario.closeErr == nil && !errors.Is(err, io.ErrShortWrite)) {
				t.Fatalf("expected failure, got %v", err)
			}
			raw, err := os.ReadFile(m.observationsPath)
			if err != nil || !bytes.Equal(raw, append(bytes.Clone(prior), row[:n]...)) {
				t.Fatal("journal bytes changed unexpectedly")
			}
			reopened := NewMapperManager(root, nil)
			if scenario.partial {
				if reopened.recoveryError() == nil {
					t.Fatal("torn row was accepted")
				}
				again, _ := os.ReadFile(filepath.Join(root, "Data", "mapper-observations.jsonl"))
				if !bytes.Equal(raw, again) {
					t.Fatal("torn journal was modified")
				}
			} else if reopened.recoveryError() != nil || len(reopened.RecordSnapshot()) != 2 {
				t.Fatalf("complete row could not be replayed after close error: %v", reopened.recoveryError())
			}
		})
	}
}
