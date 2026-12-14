package app

import (
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"
)

type MediaRecoveryReport struct {
	PartialRecovered        int       `json:"partialRecovered"`
	PartialQuarantined      int       `json:"partialQuarantined"`
	CheckedAt               time.Time `json:"checkedAt"`
	Recovered               int       `json:"recovered"`
	Relinked                int       `json:"relinked"`
	Missing                 int       `json:"missing"`
	Unavailable             int       `json:"unavailable"`
	Invalid                 int       `json:"invalid"`
	Requeued                int       `json:"requeued"`
	TranscriptsCleaned      int       `json:"transcriptsCleaned"`
	DecoderEvidenceCleaned  int       `json:"decoderEvidenceCleaned"`
	CallsignsCleaned        int       `json:"callsignsCleaned"`
	AnalysisStatesRecovered int       `json:"analysisStatesRecovered"`
}

// ReconcileMedia runs before receiver/analysis workers start. It never deletes
// payloads or invents decoder evidence, identities, locations, or signal levels.
func (s *EventStore) ReconcileMedia(root string) (MediaRecoveryReport, error) {
	report := MediaRecoveryReport{CheckedAt: time.Now().UTC()}
	if err := recoverTunerParts(root, &report); err != nil {
		return report, err
	}
	files := map[string]string{}
	ambiguous := map[string]bool{}
	var iqFiles, wavFiles []string
	for _, folder := range []string{"IQ", "Recordings"} {
		err := filepath.WalkDir(filepath.Join(root, folder), func(path string, entry fs.DirEntry, err error) error {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if entry.Type()&os.ModeSymlink != 0 {
				return nil
			}
			if entry.IsDir() {
				return nil
			}
			ext := filepath.Ext(path)
			if ext != ".cs8" && ext != ".cu8" && ext != ".wav" {
				return nil
			}
			if _, exists := files[entry.Name()]; exists {
				ambiguous[entry.Name()] = true
			}
			files[entry.Name()] = path
			if ext == ".wav" {
				wavFiles = append(wavFiles, path)
			} else {
				iqFiles = append(iqFiles, path)
			}
			return nil
		})
		if err != nil {
			return report, err
		}
	}
	newEvents := []TransmissionEvent{}
	recoverEvent := func(event TransmissionEvent) {
		if _, exists := s.positions[event.ID]; exists {
			return
		}
		s.positions[event.ID] = len(s.events)
		s.events = append(s.events, event)
		newEvents = append(newEvents, event)
		report.Recovered++
	}
	referenced := map[string]bool{}
	updatedEvents := make([]TransmissionEvent, 0)
	for index := range s.events {
		before := s.events[index]
		event := before
		requiresReanalysis := false
		if event.AnalysisStatus != "unavailable" {
			event.MediaIssues = nil
		}
		hadMediaReference := event.AudioPath != nil || event.IQPath != nil
		filteredMessages := validDecoderMessages(event.DecoderMessages)
		if len(filteredMessages) != len(event.DecoderMessages) {
			report.DecoderEvidenceCleaned++
			event.DecoderMessages = filteredMessages
			event.Analysis = nil
			requiresReanalysis = true
			if len(filteredMessages) == 0 {
				event.ProtocolName = nil
				event.Confidence = minFloat(event.Confidence, .72)
			}
		}
		validCallsigns := ExtractCallsigns(strings.Join(event.Callsigns, " "))
		if len(event.Callsigns) > 0 && !reflect.DeepEqual(validCallsigns, event.Callsigns) {
			event.Callsigns = validCallsigns
			report.CallsignsCleaned++
		}
		if event.Analysis != nil {
			validAnalysisCallsigns := ExtractCallsigns(strings.Join(event.Analysis.Callsigns, " "))
			if len(event.Analysis.Callsigns) > 0 && !reflect.DeepEqual(validAnalysisCallsigns, event.Analysis.Callsigns) {
				analysis := *event.Analysis
				analysis.Callsigns = validAnalysisCallsigns
				event.Analysis = &analysis
				report.CallsignsCleaned++
			}
		}
		if event.Transcript != nil {
			cleaned := cleanRadioTranscript(*event.Transcript)
			if cleaned != *event.Transcript {
				report.TranscriptsCleaned++
				if cleaned == "" {
					event.Transcript = nil
				} else {
					event.Transcript = ptr(cleaned)
				}
				event.Analysis = nil
				requiresReanalysis = true
			}
		}
		for _, field := range []**string{&event.AudioPath, &event.IQPath} {
			if *field == nil || **field == "" {
				continue
			}
			path := **field
			if _, err := os.Stat(path); err != nil {
				name := filepath.Base(path)
				if replacement, ok := files[name]; ok && !ambiguous[name] {
					*field = ptr(replacement)
					path = replacement
					report.Relinked++
				} else {
					event.MediaIssues = append(event.MediaIssues, "Missing recording: "+path)
					*field = nil
					report.Missing++
				}
			}
			referenced[path] = true
		}
		if event.AnalysisStatus == "running" || (event.AnalysisStatus == "error" && (event.AnalysisError == "context canceled" || event.AnalysisError == "context deadline exceeded")) {
			event.AnalysisStatus, event.AnalysisError, event.AnalysisCompletedAt = "pending", "", nil
			report.Requeued++
		}
		// Preliminary DSP/classifier metadata is not a completed deferred
		// workflow. Only the analysis worker may publish completion. Repair the
		// unambiguous archive-only rows mislabeled by older startup recovery.
		if event.AnalysisStatus == "complete" && event.Analysis != nil && event.Analysis.Engine == "deferred" &&
			(event.AnalysisPolicy == "manual" || event.AnalysisPolicy == "after-job") && event.AudioPath == nil && event.IQPath != nil {
			event.AnalysisStatus, event.AnalysisError, event.AnalysisCompletedAt = "pending", "", nil
			report.Requeued++
		}
		if requiresReanalysis && (event.AudioPath != nil || event.IQPath != nil) {
			event.AnalysisStatus, event.AnalysisError, event.AnalysisCompletedAt = "pending", "", nil
			report.Requeued++
		}
		// Retention may legitimately remove old payloads. Once every referenced
		// payload is gone, keep the journal row for history but remove it from
		// the analysis queue so every future run does not fail it again.
		if hadMediaReference && event.AudioPath == nil && event.IQPath == nil {
			event.AnalysisStatus = "unavailable"
			event.AnalysisError = "source recording was removed by retention cleanup"
			event.AnalysisCompletedAt = nil
			report.Unavailable++
		}
		if !reflect.DeepEqual(before, event) {
			s.events[index] = event
			updatedEvents = append(updatedEvents, event)
		}
	}
	if err := appendDurableJSONBatch(s.updatesPath(), updatedEvents); err != nil {
		return report, err
	}
	for _, path := range iqFiles {
		if referenced[path] {
			continue
		}
		encoded, err := os.ReadFile(iqMetadataPath(path))
		if err != nil {
			report.Invalid++
			continue
		}
		var meta IQCaptureMetadata
		info, statErr := os.Stat(path)
		if json.Unmarshal(encoded, &meta) != nil || statErr != nil || meta.SampleRateHz <= 0 || meta.SampleBytes <= 0 || int64(meta.SampleBytes) != info.Size() {
			report.Invalid++
			continue
		}
		if meta.LifecycleStatus == "archived-original" && meta.EventID == "" {
			continue
		} // Shared interval, not an invented channel event.
		if index, ok := s.positions[meta.EventID]; ok {
			event := s.events[index]
			if event.IQPath == nil || !fileExists(*event.IQPath) {
				event.IQPath = ptr(path)
				if err := appendDurableJSON(s.updatesPath(), event); err != nil {
					return report, err
				}
				s.events[index] = event
				report.Relinked++
			}
			continue
		}
		event := recoveredEvent(root, path)
		if meta.EventID != "" {
			event.ID = meta.EventID
		}
		event.IQPath, event.StartedAt, event.FrequencyHz = ptr(path), meta.CapturedAt, meta.FrequencyHz
		event.DurationSeconds = float64(meta.SampleBytes) / float64(2*meta.SampleRateHz)
		recoverEvent(event)
	}
	for _, path := range wavFiles {
		if referenced[path] {
			continue
		}
		event := recoveredEvent(root, path)
		if _, exists := s.positions[event.ID]; exists {
			continue
		}
		// GP-SDR's canonical PCM WAV header; leave unfamiliar formats untouched.
		file, err := os.Open(path)
		if err != nil {
			return report, err
		}
		header := make([]byte, 44)
		_, err = io.ReadFull(file, header)
		info, statErr := file.Stat()
		file.Close()
		parts := strings.Split(filepath.Base(path), "-")
		if err != nil || statErr != nil || string(header[:4]) != "RIFF" || string(header[8:12]) != "WAVE" || string(header[36:40]) != "data" || binary.LittleEndian.Uint16(header[20:22]) != 1 || len(parts) < 3 {
			report.Invalid++
			continue
		}
		byteRate := binary.LittleEndian.Uint32(header[28:32])
		size := binary.LittleEndian.Uint32(header[40:44])
		at, timeErr := time.Parse("20060102T150405.000Z", parts[0])
		freq, freqErr := strconv.ParseFloat(parts[1], 64)
		if byteRate == 0 || int64(size)+44 > info.Size() || timeErr != nil || freqErr != nil {
			report.Invalid++
			continue
		}
		event.AudioPath, event.FrequencyHz = ptr(path), freq
		// Finalized orphan analog recordings remain available for transcription.
		event.TranscriptionRequested = strings.Contains(filepath.Base(path), "-nfm-") || strings.Contains(filepath.Base(path), "-am-") || strings.Contains(filepath.Base(path), "-wfm-")
		event.DurationSeconds = float64(size) / float64(byteRate)
		event.StartedAt = at.Add(-time.Duration(event.DurationSeconds * float64(time.Second)))
		recoverEvent(event)
	}
	if len(newEvents) > 0 {
		file, err := os.OpenFile(s.path, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return report, err
		}
		writer := bufio.NewWriterSize(file, 256*1024)
		encoder := json.NewEncoder(writer)
		for _, event := range newEvents {
			if err = encoder.Encode(event); err != nil {
				break
			}
		}
		if err == nil {
			err = writer.Flush()
		}
		if err == nil {
			err = file.Sync()
		}
		err = errors.Join(err, file.Close())
		if err != nil {
			return report, err
		}
		for _, event := range newEvents {
			s.aggregate(event)
		}
	}
	s.rebuildSearchIndexLocked()
	encoded, err := json.MarshalIndent(report, "", "  ")
	if err == nil {
		err = os.WriteFile(filepath.Join(root, "Data", "media-recovery.json"), encoded, 0600)
	}
	return report, err
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// ReconcileRemovedMedia is the lightweight runtime counterpart to startup
// recovery. Storage cleanup can remove capped files while GP-SDR remains open;
// clear those paths immediately so a later Analyze run does not retry them as
// missing-file failures.
func (s *EventStore) ReconcileRemovedMedia() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	updated := 0
	for index := range s.events {
		event := s.events[index]
		removed := make([]string, 0, 2)
		if event.AudioPath != nil && !fileExists(*event.AudioPath) {
			removed = append(removed, "Missing recording: "+*event.AudioPath)
			event.AudioPath = nil
		}
		if event.IQPath != nil && !fileExists(*event.IQPath) {
			removed = append(removed, "Missing recording: "+*event.IQPath)
			event.IQPath = nil
		}
		if len(removed) == 0 {
			continue
		}
		event.MediaIssues = mergeUniqueStrings(event.MediaIssues, removed)
		if event.AudioPath == nil && event.IQPath == nil && (event.AnalysisStatus == "pending" || event.AnalysisStatus == "running" || event.AnalysisStatus == waitingForModel) {
			event.AnalysisStatus = "unavailable"
			event.AnalysisError = "source recording was removed by retention cleanup"
			event.AnalysisCompletedAt = nil
		}
		if err := s.commitEventLocked(index, event); err != nil {
			return updated, err
		}
		updated++
	}
	return updated, nil
}
func recoveredEvent(root, path string) TransmissionEvent {
	relative, _ := filepath.Rel(root, path)
	hash := sha256.Sum256([]byte(relative))
	return TransmissionEvent{ID: "recovered-" + hex.EncodeToString(hash[:16]), Recovered: true, Modulation: "UNKNOWN",
		Label: ptr("Recovered recording · original event metadata unavailable"), AnalysisPolicy: "manual", AnalysisStatus: "pending", IQRetentionPolicy: "quarantine"}
}

// Called only during startup, before any recorder can own a .part file.
func recoverTunerParts(root string, report *MediaRecoveryReport) error {
	return filepath.WalkDir(filepath.Join(root, "IQ"), func(path string, entry fs.DirEntry, walkErr error) error {
		if errors.Is(walkErr, os.ErrNotExist) {
			return nil
		}
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 || !strings.HasSuffix(path, ".part") {
			return nil
		}
		final := strings.TrimSuffix(path, ".part")
		if !strings.Contains(filepath.Base(final), "-tuner-") {
			report.PartialQuarantined++
			return nil
		}
		data, err := os.ReadFile(iqMetadataPath(final))
		var meta IQCaptureMetadata
		if err != nil || json.Unmarshal(data, &meta) != nil || meta.SampleRateHz <= 0 || meta.EventID == "" || meta.CapturedAt.IsZero() || !isFinitePositive(meta.FrequencyHz) {
			report.PartialQuarantined++
			return nil
		}
		if _, err := os.Lstat(final); !errors.Is(err, os.ErrNotExist) {
			report.PartialQuarantined++
			return nil
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		info, err := file.Stat()
		if err != nil {
			file.Close()
			return err
		}
		if info.Size() < 2 || info.Size()%2 != 0 {
			file.Close()
			report.PartialQuarantined++
			return nil
		}
		hash := sha256.New()
		_, err = io.Copy(hash, file)
		file.Close()
		if err != nil {
			return err
		}
		meta.SampleBytes, meta.OriginalBytes = int(info.Size()), int(info.Size())
		meta.SHA256, meta.LifecycleStatus = hex.EncodeToString(hash.Sum(nil)), "pending-analysis"
		if err := writeJSONAtomic(iqMetadataPath(final), meta); err != nil {
			return fmt.Errorf("checkpoint recovery: %w", err)
		}
		if err := os.Rename(path, final); err != nil {
			return err
		}
		report.PartialRecovered++
		return nil
	})
}
