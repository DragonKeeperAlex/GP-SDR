package app

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const stationDefaultReserve int64 = 8 << 30
const stationStorageScanInterval = 30 * time.Second
const stationStorageMaxEntries = 250000

// stationStorageGuard stops new visits before storage exhaustion. It never removes data.
type stationStorageGuard struct {
	root           string
	reserve, quota int64

	scanned  time.Time
	used     int64
	scanErr  error
	capacity func(string) (uint64, uint64, error)
	now      func() time.Time
}

func newStationStorageGuard(root string, reserveBytes, quotaBytes int64) *stationStorageGuard {
	if reserveBytes == 0 {
		reserveBytes = stationDefaultReserve
	}
	return &stationStorageGuard{root: root, reserve: reserveBytes, quota: quotaBytes, capacity: filesystemCapacity, now: time.Now}
}

func newStationStorageGuardFromEnv(root string) (*stationStorageGuard, error) {
	var limits [2]int64
	for i, key := range []string{"GPSDR_STATION_RESERVE_BYTES", "GPSDR_STATION_QUOTA_BYTES"} {
		if value := os.Getenv(key); value != "" {
			n, err := strconv.ParseInt(value, 10, 64)
			if err != nil || n < 0 {
				return nil, fmt.Errorf("invalid %s", key)
			}
			limits[i] = n
		}
	}
	return newStationStorageGuard(root, limits[0], limits[1]), nil
}

func (g *stationStorageGuard) Check() error {

	if g.reserve < 0 || g.quota < 0 {
		return errors.New("invalid station storage limits")
	}
	data := filepath.Join(g.root, "Data")
	total, free, err := g.capacity(data)
	if err != nil {
		return fmt.Errorf("station free space: %w", err)
	}
	reserve := max(uint64(g.reserve), min(total/10, uint64(30_000_000_000)))
	if free < reserve {
		return fmt.Errorf("station free space %d below reserve %d", free, reserve)
	}
	if g.quota == 0 {
		return nil
	}
	now := g.now()
	if g.scanned.IsZero() || now.Sub(g.scanned) >= stationStorageScanInterval || now.Before(g.scanned) {
		g.used, g.scanErr = stationStorageUsage(data)
		// Compression can publish .gz and unlink the sealed JSONL during the walk.
		if errors.Is(g.scanErr, os.ErrNotExist) {
			g.used, g.scanErr = stationStorageUsage(data)
		}
		g.scanned = now
	}
	if g.scanErr != nil {
		return fmt.Errorf("station storage accounting: %w", g.scanErr)
	}
	if g.used >= g.quota {
		return fmt.Errorf("station storage quota reached: %d of %d bytes", g.used, g.quota)
	}
	return nil
}

// Only the two station journals and their sealed archive directories count.
// Directory reads are capped; exceeding the cap fails closed rather than blocking visits.
func stationStorageUsage(data string) (int64, error) {
	var total int64
	count := 0
	var scan func(string, bool) error
	scan = func(dir string, root bool) error {
		f, err := os.Open(dir)
		if err != nil {
			return err
		}
		defer f.Close()
		for {
			entries, err := f.ReadDir(128)
			for _, e := range entries {
				count++
				if count > stationStorageMaxEntries {
					return errors.New("station archive entry limit exceeded")
				}
				name := e.Name()
				if root && e.IsDir() && (strings.HasPrefix(name, "observations-through-") || strings.HasPrefix(name, "coverage-")) {
					if err := scan(filepath.Join(dir, name), false); err != nil {
						return err
					}
					continue
				}
				if name != "mapper-observations.jsonl" && name != "mapper-observations.jsonl.gz" && name != "capture-intervals.jsonl" && name != "capture-intervals.jsonl.gz" {
					continue
				}
				info, err := e.Info()
				if err != nil {
					return err
				}
				if !info.Mode().IsRegular() {
					return errors.New("unexpected station journal type")
				}
				total += info.Size()
			}
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
		}
	}
	err := scan(data, true)
	return total, err
}
