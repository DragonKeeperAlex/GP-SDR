package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Five-second segments bound RAM and the amount of unfinalized media. IQ is
// streamed to disk, never accumulated at the full receiver sample rate in RAM.
type tunerRecording struct {
	runtime   *Runtime
	request   TunerRequest
	device    SDRDevice
	spec      CaptureSpec
	format    SampleFormat
	started   time.Time
	audio     []int16
	audioRate int
	iq        *os.File
	iqPath    string
	iqBytes   int
	iqHash    hash.Hash
	eventID   string
	frames    int
}

func (t *tunerRecording) append(raw []byte, format SampleFormat, audio []int16, rate int) error {
	if !t.request.RecordAudio && !t.request.RecordIQ {
		return nil
	}
	if t.started.IsZero() {
		t.started = time.Now().Add(-25 * time.Millisecond)
		t.format = format
		t.eventID = NewID()
	}
	if t.request.RecordIQ && len(raw) > 0 {
		if t.iq == nil {
			dir := filepath.Join(t.runtime.dataDirectory, "IQ", "Pending", t.started.UTC().Format("2006-01-02"))
			if err := os.MkdirAll(dir, 0700); err != nil {
				return err
			}
			ext := ".cs8"
			if format == ComplexUnsigned8 {
				ext = ".cu8"
			}
			t.iqPath = filepath.Join(dir, fmt.Sprintf("%s-%.0f-tuner-%s%s", t.started.UTC().Format("20060102T150405.000Z"), t.request.FrequencyHz, NewID(), ext))
			var err error
			t.iq, err = os.OpenFile(t.iqPath+".part", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err != nil {
				return err
			}
			t.iqHash = sha256.New()
			// Persist identity and capture settings before the first payload write.
			meta := IQCaptureMetadata{EventID: t.eventID, FrequencyHz: t.request.FrequencyHz, CenterFrequencyHz: t.spec.CenterFrequencyHz,
				SampleRateHz: t.spec.SampleRateHz, Format: format, CapturedAt: t.started, LifecycleStatus: "recording-partial"}
			if err := writeJSONAtomic(iqMetadataPath(t.iqPath), meta); err != nil {
				t.iq.Close()
				t.iq = nil
				return err
			}

		}
		if err := t.reserveIQ(len(raw)); err != nil {
			return err
		}
		n, err := t.iq.Write(raw)
		t.iqBytes += n
		_, _ = t.iqHash.Write(raw[:n])
		if err != nil {
			return err
		}
		if t.frames%40 == 0 {
			if err := t.iq.Sync(); err != nil {
				return err
			}
		}
	}
	if t.request.RecordAudio && len(audio) > 0 {
		t.audio = append(t.audio, audio...)
		t.audioRate = rate
	}
	t.frames++
	if t.frames >= 200 {
		return t.finish()
	}
	return nil
}

func (t *tunerRecording) reserveIQ(n int) error {
	t.runtime.mu.RLock()
	capBytes := t.runtime.storagePolicy.IQCapBytes
	t.runtime.mu.RUnlock()
	archiveMu.Lock()
	defer archiveMu.Unlock()
	root := filepath.Join(t.runtime.dataDirectory, "IQ")
	used, ok := archiveSizes[root]
	if !ok {
		used = directoryBytes(root)
	}
	if capBytes > 0 && used+int64(n)+4096 > capBytes {
		return errors.New("IQ storage limit reached; saved recordings preserved")
	}
	archiveSizes[root] = used + int64(n)
	return nil
}

func (t *tunerRecording) finish() error {
	if t.started.IsZero() {
		return nil
	}
	// Reset even after failure: preserve partial evidence without retrying the
	// same PCM segment as a second event during deferred shutdown cleanup.
	defer func() {
		t.started = time.Time{}
		t.audio = nil
		t.frames = 0
		t.iq = nil
		t.iqPath = ""
		t.iqBytes = 0
		t.iqHash = nil
	}()
	duration := float64(t.frames) * .025
	if len(t.audio) > 0 && t.audioRate > 0 {
		duration = float64(len(t.audio)) / float64(t.audioRate)
	}
	label := "Tuner recording"
	event := TransmissionEvent{ID: t.eventID, StartedAt: t.started, DurationSeconds: duration, FrequencyHz: t.request.FrequencyHz,
		BandwidthHz: t.request.BandwidthHz, Modulation: strings.ToUpper(t.request.Mode), DeviceID: t.device.ID, Label: &label,
		AnalysisPolicy: "manual", AnalysisStatus: "pending"}
	var failures []error
	if t.iq != nil {
		err := errors.Join(t.iq.Sync(), t.iq.Close())
		if err == nil && t.iqBytes > 0 {
			event.IQPath = ptr(t.iqPath)
			meta := IQCaptureMetadata{FrequencyHz: t.request.FrequencyHz, CenterFrequencyHz: t.spec.CenterFrequencyHz,
				SampleRateHz: t.spec.SampleRateHz, Format: t.format, CapturedAt: t.started, SampleBytes: t.iqBytes,
				OriginalRateHz: t.spec.SampleRateHz, OriginalBytes: t.iqBytes, LifecycleStatus: "pending-analysis",
				SHA256: hex.EncodeToString(t.iqHash.Sum(nil)), EventID: event.ID}
			data, encodeErr := json.MarshalIndent(meta, "", "  ")
			if encodeErr != nil {
				err = encodeErr
			} else {
				err = writeBytesAtomic(iqMetadataPath(t.iqPath), data)
			}
			if err == nil {
				err = os.Rename(t.iqPath+".part", t.iqPath)
			}
			if err != nil {
				event.IQPath = nil
			}
			event.DurationSeconds = float64(t.iqBytes) / float64(2*t.spec.SampleRateHz)
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("IQ: %w", err))
		}
	}
	if len(t.audio) > 0 {
		path := filepath.Join(t.runtime.dataDirectory, "Recordings", t.started.UTC().Format("2006-01-02"),
			fmt.Sprintf("%s-%.0f-tuner-%s.wav", t.started.UTC().Format("20060102T150405.000Z"), t.request.FrequencyHz, event.ID))
		if err := WriteMonoWAV(path, t.audio, t.audioRate); err != nil {
			failures = append(failures, fmt.Errorf("audio: %w", err))
		} else {
			event.AudioPath = &path
		}
	}
	for _, err := range failures {
		event.MediaIssues = append(event.MediaIssues, err.Error())
	}
	if event.AudioPath != nil || event.IQPath != nil || len(failures) > 0 {
		if err := t.runtime.Events.Append(event); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}
