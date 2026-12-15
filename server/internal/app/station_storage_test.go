package app

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStationStorageGuard(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "Data")
	if err := os.Mkdir(data, 0700); err != nil {
		t.Fatal(err)
	}
	put := func(name, value string) {
		t.Helper()
		p := filepath.Join(data, name)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	put("mapper-observations.jsonl", "1234")
	put("coverage-1/capture-intervals.jsonl.gz", "123")
	put("observations-through-1/mapper-observations.jsonl", "12")
	put("other.dat", "1234567890")
	used, err := stationStorageUsage(data)
	if err != nil || used != 9 {
		t.Fatalf("usage %d: %v", used, err)
	}
	g := newStationStorageGuard(root, 10, 9)
	g.capacity = func(string) (uint64, uint64, error) { return 0, 100, nil }
	if g.Check() == nil {
		t.Fatal("quota should stop")
	}
	g.quota = 10
	if err := g.Check(); err != nil {
		t.Fatal(err)
	}
	g.capacity = func(string) (uint64, uint64, error) { return 0, 9, nil }
	if g.Check() == nil {
		t.Fatal("reserve should stop")
	}
	if _, err := os.Stat(filepath.Join(data, "mapper-observations.jsonl")); err != nil {
		t.Fatal(err)
	}
}

func TestStationStorageConfig(t *testing.T) {
	t.Setenv("GPSDR_STATION_RESERVE_BYTES", "0")
	t.Setenv("GPSDR_STATION_QUOTA_BYTES", "-1")
	if _, err := newStationStorageGuardFromEnv(t.TempDir()); err == nil {
		t.Fatal("invalid quota accepted")
	}
	t.Setenv("GPSDR_STATION_QUOTA_BYTES", "0")
	g, err := newStationStorageGuardFromEnv(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	g.capacity = func(string) (uint64, uint64, error) { return 700 << 30, 20 << 30, nil }
	if g.Check() == nil {
		t.Fatal("lost existing 30 GB reserve")
	}
	g.capacity = func(string) (uint64, uint64, error) { return 700 << 30, 40 << 30, nil }
	if err := g.Check(); err != nil {
		t.Fatal(err)
	}
}
