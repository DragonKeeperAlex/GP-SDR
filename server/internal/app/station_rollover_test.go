package app

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestStationJournalRollover(t *testing.T) {
	root := t.TempDir()
	manager := NewMapperManager(root, nil)
	job, err := manager.SaveJob(nativeFixtureJob("simulator-0"))
	if err != nil {
		t.Fatal(err)
	}
	observe := func(m *MapperManager) {
		m.ObserveJob(job.ID, job.Config.DeviceID, job.Config, 144e6, true, -42, -83, "NFM", "", "", "")
	}
	observe(manager)
	raw, err := os.ReadFile(manager.observationsPath)
	if err != nil {
		t.Fatal(err)
	}
	manager.observationLimitBytes = int64(len(raw))
	goodPath := manager.jobsPath
	manager.jobsPath = filepath.Join(manager.observationsPath, "fail")
	if err = manager.rotateStationJournal(); err == nil {
		t.Fatal("missing job checkpoint accepted")
	}
	if original, err := os.ReadFile(manager.observationsPath); err != nil || !bytes.Equal(original, raw) {
		t.Fatal("journal changed on failure")
	}
	manager.jobsPath = goodPath
	if err = manager.rotateStationJournal(); err != nil {
		t.Fatal(err)
	}
	archives, err := filepath.Glob(filepath.Join(root, "Data", "observations-through-*", "mapper-observations.jsonl"))
	if err != nil || len(archives) != 1 {
		t.Fatal(archives, err)
	}
	if saved, err := os.ReadFile(archives[0]); err != nil || !bytes.Equal(saved, raw) {
		t.Fatal("sealed journal changed")
	}
	restored := NewMapperManager(root, nil)
	if restored.observationSequence != 1 || restored.observationBytes != 0 {
		t.Fatal("checkpoint not recovered")
	}
	observe(restored)
	after := NewMapperManager(root, nil)
	status := after.Status()
	if after.observationSequence != 2 || status.TotalHits != 2 || status.TotalChecks != 2 {
		t.Fatalf("replay lost or duplicated hits: %+v", status)
	}
}
