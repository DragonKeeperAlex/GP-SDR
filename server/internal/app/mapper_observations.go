package app

import (
	"bufio"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

type MapperObservation struct {
	SignalHint    string               `json:"signalHint,omitempty"`
	CaptureID     string               `json:"captureID,omitempty"`
	BandwidthHz   float64              `json:"bandwidthHz,omitempty"`
	SampleCount   int                  `json:"sampleCount,omitempty"`
	Sequence      uint64               `json:"sequence"`
	Clear         bool                 `json:"clear,omitempty"`
	SchemaVersion int                  `json:"schemaVersion"`
	RecordID      string               `json:"recordID"`
	At            time.Time            `json:"at"`
	JobID         string               `json:"jobID,omitempty"`
	DeviceID      string               `json:"deviceID,omitempty"`
	Config        MapperConfig         `json:"-"`
	Mode          string               `json:"mode,omitempty"`
	Location      *ObservationLocation `json:"location,omitempty"`
	SystemID      string               `json:"systemID,omitempty"`
	SiteID        string               `json:"siteID,omitempty"`
	FrequencyHz   float64              `json:"frequencyHz"`
	Active        bool                 `json:"active"`
	SignalDBFS    float64              `json:"signalDBFS"`
	NoiseDBFS     float64              `json:"noiseDBFS"`
	Modulation    string               `json:"modulation,omitempty"`
	Protocol      string               `json:"protocol,omitempty"`
	Name          string               `json:"name,omitempty"`
	Transcript    string               `json:"transcript,omitempty"`
}

func mapperScopeKey(frequency float64, config MapperConfig) string {
	base := fmt.Sprintf("%.0f", frequency)
	location := observationLocation(config)
	if location == nil && config.SystemID == "" && config.SiteID == "" {
		return base
	}
	data, _ := json.Marshal(struct {
		Location     *ObservationLocation
		System, Site string
	}{location, config.SystemID, config.SiteID})
	return fmt.Sprintf("%s@%x", base, sha256.Sum256(data))
}
func mapperEvidenceKey(frequency float64, keys ...string) string {
	if len(keys) > 0 && keys[0] != "" {
		return keys[0]
	}
	return fmt.Sprintf("%.0f", frequency)
}
func (m *MapperManager) appendObservationLocked(ob MapperObservation) error {
	_, err := m.appendObservationsLocked([]MapperObservation{ob})
	return err
}

// appendObservationsLocked preserves the JSONL layout and sequence ordering.
// If encoding or capacity rejects a row, append the valid prefix, just as
// sequential writes would. An unsuccessful write is never reported as saved.
func (m *MapperManager) appendObservationsLocked(observations []MapperObservation) (int, error) {
	if m.observationsPath == "" {
		for index := range observations {
			ob := &observations[index]
			if ob.Sequence == 0 {
				ob.Sequence = m.observationSequence + 1
			}
			m.observationSequence = ob.Sequence
		}
		return len(observations), nil
	}

	limit := m.observationLimitBytes
	if limit == 0 {
		limit = 1 << 30
	}
	var payload []byte
	var rowErr error
	sequence := m.observationSequence
	saved := 0
	for index := range observations {
		ob := &observations[index]
		if ob.Sequence == 0 {
			ob.Sequence = sequence + 1
		}
		ob.Mode = ob.Config.Mode
		ob.Location = observationLocation(ob.Config)
		ob.SystemID = ob.Config.SystemID
		ob.SiteID = ob.Config.SiteID
		data, err := json.Marshal(ob)
		if err != nil {
			rowErr = err
			break
		}
		if len(data)+1 >= 1<<20 {
			rowErr = fmt.Errorf("raw observation exceeds the 1 MiB replay limit; existing history preserved")
			break
		}
		if m.observationBytes+int64(len(payload)+len(data)+1) > limit {
			rowErr = fmt.Errorf("raw observation history reached its %d-byte admission limit; collection paused and existing history preserved; archive the log with a matching checkpoint before resuming", limit)
			break
		}
		payload = append(append(payload, data...), '\n')
		sequence = ob.Sequence
		saved++
	}
	if saved == 0 {
		return 0, rowErr
	}
	f, err := os.OpenFile(m.observationsPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return 0, err
	}
	n, err := writeMapperObservations(f, payload)
	m.observationBytes += int64(n)
	if err != nil {
		return 0, err
	}
	m.observationSequence = sequence
	return saved, rowErr
}

func writeMapperObservations(f io.WriteCloser, payload []byte) (int, error) {
	n, err := f.Write(payload)
	if err == nil && n != len(payload) {
		err = io.ErrShortWrite
	}
	closeErr := f.Close()
	if err != nil {
		return n, err
	}
	return n, closeErr
}
func (m *MapperManager) replayObservations() error {
	f, err := os.Open(m.observationsPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	scan := func(apply bool, cut uint64) (uint64, error) {
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 4096), 1<<20)
		previous := uint64(0)
		for scanner.Scan() {
			var ob MapperObservation
			if err := json.Unmarshal(scanner.Bytes(), &ob); err != nil {
				return cut, fmt.Errorf("raw observation journal preserved: %w", err)
			}
			if ob.SchemaVersion != 2 || ob.At.IsZero() || ob.Sequence <= previous || (!ob.Clear && ob.RecordID == "") {
				return cut, fmt.Errorf("unsupported or unordered raw observation journal entry")
			}
			previous = ob.Sequence
			if !apply {
				m.observationSequence = max(m.observationSequence, ob.Sequence)
				if ob.Clear {
					cut = ob.Sequence
				}
				continue
			}
			if ob.Clear || ob.Sequence <= cut {
				continue
			}
			ob.Config = MapperConfig{Mode: ob.Mode, SystemID: ob.SystemID, SiteID: ob.SiteID}
			if ob.Location != nil {
				ob.Config.IncludeLocation = true
				ob.Config.Latitude = ptr(ob.Location.Latitude)
				ob.Config.Longitude = ptr(ob.Location.Longitude)
				ob.Config.LocationLabel = ob.Location.Label
				ob.Config.LocationPrecision = ob.Location.Precision
			}
			if ob.Sequence > m.records[ob.RecordID].LastObservationSequence {
				m.applyObservationLocked(ob)
			}
		}
		return cut, scanner.Err()
	}
	cut, err := scan(false, 0)
	if err != nil {
		return err
	}
	if cut != 0 {
		newer := false
		for _, r := range m.records {
			if r.LastObservationSequence > cut {
				newer = true
				break
			}
		}
		if !newer {
			m.records = map[string]MapperFrequencyRecord{}
			m.recordsRevision++
		}
	}
	if _, err = f.Seek(0, 0); err != nil {
		return err
	}
	_, err = scan(true, cut)
	return err
}

func (m *MapperManager) syncObservations() error {
	if m.observationsPath == "" {
		return nil
	}
	f, err := os.OpenFile(m.observationsPath, os.O_WRONLY, 0600)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
func (m *MapperManager) initializeObservationSchema(dataDirectory string) {
	m.observationsPath = filepath.Join(dataDirectory, "Data", "mapper-observations.jsonl")
	m.observationLimitBytes = 1 << 30
	for _, record := range m.records {
		m.observationSequence = max(m.observationSequence, record.LastObservationSequence)
	}
	for _, job := range m.jobs {
		m.observationSequence = max(m.observationSequence, job.Progress.LastObservationSequence)
	}
	if info, err := os.Stat(m.observationsPath); err == nil {
		m.observationBytes = info.Size()
	}
	if len(m.loadErrors) > 0 {
		return
	}
	if err := m.replayObservations(); err != nil {
		m.loadErrors[m.observationsPath] = err.Error()
		m.lastError = err.Error()
		return
	}
	schema := []byte(`{"schemaVersion":2,"legacy":"Original aggregate records remain intact; their historical area and sampling coverage cannot be reconstructed. New observations are journaled and scoped by location and configured system/site. Snapshot checkpoints sync the journal; power-loss acceptance remains open."}`)
	path := filepath.Join(dataDirectory, "Data", "mapper-observation-schema.json")
	if _, err := os.Stat(path); os.IsNotExist(err) {
		if err = writeBytesAtomic(path, schema); err != nil {
			m.loadErrors[path] = err.Error()
			m.lastError = err.Error()
		}
	}
}

// rotateStationJournal checkpoints both readers of the observation sequence
// before sealing the old journal. An interruption before rename replays the
// same journal against the saved per-record high water marks.
func (m *MapperManager) rotateStationJournal() error {
	compact := os.Getenv("GPSDR_STATION_COMPRESS") == "1"
	m.mu.RLock()
	threshold := m.observationLimitBytes * 9 / 10
	if compact {
		threshold = min(threshold, 64<<20)
	}
	due := m.observationLimitBytes > 0 && m.observationBytes >= threshold
	m.mu.RUnlock()
	if !due {
		return nil
	}

	m.persistMu.Lock()
	defer m.persistMu.Unlock()
	m.jobsPersistMu.Lock()
	defer m.jobsPersistMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.observationBytes < threshold {
		return nil
	}
	if len(m.loadErrors) != 0 {
		return fmt.Errorf("cannot checkpoint an unhealthy Mapper journal")
	}
	info, err := os.Lstat(m.observationsPath)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != m.observationBytes {
		return fmt.Errorf("observation journal changed outside Mapper")
	}
	var last uint64
	for _, record := range m.records {
		last = max(last, record.LastObservationSequence)
	}
	if last == 0 || last != m.observationSequence {
		return fmt.Errorf("observation checkpoint does not cover the journal tail")
	}
	if err := m.syncObservations(); err != nil {
		return err
	}
	data, err := json.Marshal(m.records)
	if err != nil {
		return err
	}
	if err = writeBytesAtomic(m.recordsPath, data); err != nil {
		return err
	}
	if err = writeMapperJobs(m.jobsPath, m.jobs); err != nil {
		return err
	}
	parent := filepath.Dir(m.observationsPath)
	dir, err := os.Open(parent)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err = dir.Sync(); err != nil {
		return err
	}
	archive, err := os.MkdirTemp(parent, fmt.Sprintf("observations-through-%d-", last))
	if err != nil {
		return err
	}
	if err = os.Rename(m.observationsPath, filepath.Join(archive, filepath.Base(m.observationsPath))); err != nil {
		return err
	}
	m.observationBytes = 0
	m.persistedRevision = m.recordsRevision
	sealed, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer sealed.Close()
	if err = sealed.Sync(); err != nil {
		return err
	}
	if err = dir.Sync(); err != nil {
		return err
	}
	if compact {
		queueStationCompression(filepath.Join(archive, filepath.Base(m.observationsPath)))
	}
	return nil
}
