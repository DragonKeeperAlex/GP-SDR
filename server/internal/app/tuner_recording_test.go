package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func recordingTestRuntime(t *testing.T) *Runtime {
	t.Helper()
	root := t.TempDir()
	store, err := NewEventStore(filepath.Join(root, "Data"))
	if err != nil {
		t.Fatal(err)
	}
	return &Runtime{dataDirectory: root, Events: store}
}

func TestTunerRecordingPreservesRawIQAndAudioOnShortStop(t *testing.T) {
	for _, format := range []SampleFormat{ComplexSigned8, ComplexUnsigned8} {
		t.Run(string(format), func(t *testing.T) {
			r := recordingTestRuntime(t)
			rec := &tunerRecording{runtime: r, device: SDRDevice{ID: "radio"}, request: TunerRequest{FrequencyHz: 146520000, Mode: "nfm", BandwidthHz: 12500, RecordAudio: true, RecordIQ: true}, spec: CaptureSpec{CenterFrequencyHz: 146600000, SampleRateHz: 1000000}}
			raw := bytes.Repeat([]byte{0, 127, 128, 255}, 12500)
			audio := []int16{100, -200, 300, -400}
			if err := rec.append(raw, format, audio, 16000); err != nil {
				t.Fatal(err)
			}
			if len(r.Events.Recent(10)) != 0 {
				t.Fatal("published unfinished media")
			}
			if err := rec.finish(); err != nil {
				t.Fatal(err)
			}
			if err := rec.finish(); err != nil {
				t.Fatal(err)
			}
			events := r.Events.Recent(10)
			if len(events) != 1 {
				t.Fatalf("duplicate/lost event: %d", len(events))
			}
			e := events[0]
			if e.AudioPath == nil || e.IQPath == nil || *e.IQPath == "" || e.DeviceID != "radio" {
				t.Fatalf("missing media/identity: %+v", e)
			}
			got, err := os.ReadFile(*e.IQPath)
			if err != nil || !bytes.Equal(got, raw) {
				t.Fatalf("raw receiver bytes changed: %v", err)
			}
			data, err := os.ReadFile(iqMetadataPath(*e.IQPath))
			if err != nil {
				t.Fatal(err)
			}
			var m IQCaptureMetadata
			if err := json.Unmarshal(data, &m); err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(raw)
			if m.Format != format || m.SampleBytes != len(raw) || m.SHA256 != hex.EncodeToString(sum[:]) || m.EventID != e.ID || m.CenterFrequencyHz != 146600000 || m.SampleRateHz != 1000000 {
				t.Fatalf("wrong metadata: %+v", m)
			}
			pcm, rate, err := readPCM16WAV(*e.AudioPath)
			if err != nil || rate != 16000 || len(pcm) != len(audio) || pcm[1] != -200 {
				t.Fatalf("wrong audio %v %v %v", pcm, rate, err)
			}
			if _, err := os.Stat(*e.IQPath + ".part"); !os.IsNotExist(err) {
				t.Fatal("unfinished IQ left after normal stop")
			}
		})
	}
}

func TestTunerRecordingSegmentsAndHonorsDisabledSwitches(t *testing.T) {
	r := recordingTestRuntime(t)
	rec := &tunerRecording{runtime: r, request: TunerRequest{RecordAudio: true, Mode: "am", FrequencyHz: 120000000}, spec: CaptureSpec{SampleRateHz: 1000000}}
	for i := 0; i < 201; i++ {
		if err := rec.append(nil, ComplexSigned8, []int16{int16(i)}, 16000); err != nil {
			t.Fatal(err)
		}
	}
	if len(r.Events.Recent(10)) != 1 || len(rec.audio) != 1 {
		t.Fatal("segment bound was not applied")
	}
	if err := rec.finish(); err != nil {
		t.Fatal(err)
	}
	events := r.Events.Recent(10)
	if len(events) != 2 || *events[0].AudioPath == *events[1].AudioPath {
		t.Fatal("segments collided")
	}
	for _, e := range events {
		if e.IQPath != nil {
			t.Fatal("disabled IQ was written")
		}
	}
	rec.request.RecordAudio = false
	if err := rec.append([]byte{1, 2}, ComplexSigned8, []int16{1}, 16000); err != nil {
		t.Fatal(err)
	}
	if err := rec.finish(); err != nil {
		t.Fatal(err)
	}
	if len(r.Events.Recent(10)) != 2 {
		t.Fatal("disabled recorder produced media")
	}
}

func TestTunerRecordingCapAndAudioFailureAreVisible(t *testing.T) {
	r := recordingTestRuntime(t)
	r.storagePolicy.IQCapBytes = 4100
	rec := &tunerRecording{runtime: r, request: TunerRequest{RecordIQ: true, FrequencyHz: 146520000}, spec: CaptureSpec{SampleRateHz: 1000000}}
	if err := rec.append(make([]byte, 5000), ComplexSigned8, nil, 0); err == nil {
		t.Fatal("IQ capacity was ignored")
	}
	if err := rec.finish(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.dataDirectory, "Recordings"), []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	rec.request = TunerRequest{RecordAudio: true, FrequencyHz: 146520000}
	if err := rec.append(nil, ComplexSigned8, []int16{1, 2}, 16000); err != nil {
		t.Fatal(err)
	}
	if err := rec.finish(); err == nil {
		t.Fatal("write failure hidden")
	}
	events := r.Events.Recent(10)
	if len(events) != 1 || len(events[0].MediaIssues) == 0 || events[0].AudioPath != nil {
		t.Fatal("failed media advertised as saved")
	}
}

func TestStopWaitsForReceiverRecordingFinalization(t *testing.T) {
	r := recordingTestRuntime(t)
	r.running = true
	r.stop = make(chan struct{})
	r.receiverDone = make(chan struct{})
	stop, done := r.stop, r.receiverDone
	go func() {
		<-stop
		_ = r.Events.Append(TransmissionEvent{ID: "final", StartedAt: time.Now()})
		close(done)
	}()
	r.Stop()
	if len(r.Events.Recent(10)) != 1 || r.running {
		t.Fatal("Stop returned before recording metadata was saved")
	}
}

func TestBandRecordingFailureCreatesIssueAndStopsCapture(t *testing.T) {
	r := recordingTestRuntime(t)
	if err := os.WriteFile(filepath.Join(r.dataDirectory, "Recordings"), []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	trans := &widebandTransmission{startedAt: time.Now(), channel: ChannelDefinition{FrequencyHz: 146520000, Mode: "nfm"}, audio: []int16{1, 2}, audioRate: 16000}
	if r.finishWidebandTransmission(nil, ScanProfile{Settings: SurveySettings{RecordAudio: true}}, SDRDevice{ID: "radio"}, trans) {
		t.Fatal("recording failure was ignored")
	}
	events := r.Events.Recent(10)
	if len(events) != 1 || len(events[0].MediaIssues) == 0 {
		t.Fatal("failed recording missing from history")
	}
}

func TestShutdownRecordingsDrainsDiscoveryAndPersistsFinalProgress(t *testing.T) {
	r := mapperTestRuntime(t)
	job := saveMapperTestJob(t, r, "shutdown capture", "simulator-0", "discovery", 150e6, 150.2e6)
	job.Config.AnalysisPolicy = "after-job"
	job, err := r.SaveMapperJob(job)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.StartMapperJob(job.ID); err != nil {
		t.Fatal(err)
	}
	waitForMapperJob(t, r, job.ID, func(j MapperJob) bool { return j.Progress.ChecksCompleted > 0 })
	if err := r.ShutdownRecordings(); err != nil {
		t.Fatal(err)
	}
	r.mu.RLock()
	active := len(r.mapperJobs)
	r.mu.RUnlock()
	if active != 0 {
		t.Fatal("discovery writers remain active")
	}
	restored := NewMapperManager(r.dataDirectory, r.Events)
	saved, ok := restored.Job(job.ID)
	if !ok || saved.State != "idle" || saved.Progress.ChecksCompleted == 0 {
		t.Fatalf("final progress not persisted: %+v", saved)
	}
	if _, err := r.StartMapperJob(job.ID); err == nil {
		t.Fatal("new capture accepted during shutdown")
	}
	if r.DeferredAnalysisStatus().Running {
		t.Fatal("shutdown started deferred analysis")
	}
}

func TestMapperJobSaveDoesNotWaitForLargeResultSnapshot(t *testing.T) {
	r := mapperTestRuntime(t)
	r.mapper.persistMu.Lock()
	finished := make(chan error, 1)
	go func() {
		_, err := r.SaveMapperJob(MapperJob{Name: "fast control", Config: MapperConfig{DwellMilliseconds: 200, Mode: "discovery", DeviceID: "simulator-0", StartHz: 150e6, EndHz: 150.1e6, StepHz: 100000}})
		finished <- err
	}()
	select {
	case err := <-finished:
		r.mapper.persistMu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		r.mapper.persistMu.Unlock()
		<-finished
		t.Fatal("job save waited behind results persistence")
	}
}

func TestMapperCompactSnapshotPreservesEvidenceAndCounters(t *testing.T) {
	r := mapperTestRuntime(t)
	config := MapperConfig{Mode: "discovery"}
	r.mapper.ObserveJob("", "radio", config, 146520000, true, -30, -80, "NFM", "", "Calling", "test speech")
	r.mapper.ObserveJob("", "radio", config, 146525000, false, -90, -91, "", "", "", "")
	r.mapper.mu.RLock()
	before, err := json.Marshal(r.mapper.records)
	r.mapper.mu.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
	r.mapper.persistRecords()
	after, err := os.ReadFile(r.mapper.recordsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("compact snapshot changed evidence")
	}
	restored := NewMapperManager(r.dataDirectory, r.Events)
	restored.mu.RLock()
	count := len(restored.records)
	calling := restored.records["146520000"]
	quiet := restored.records["146525000"]
	restored.mu.RUnlock()
	if count != 2 || calling.Hits != 1 || calling.LastTranscript != "test speech" || quiet.Checks != 1 {
		t.Fatal("evidence was not reloadable")
	}
}

func TestRestartPreservesDeferredQueueWithPreliminaryAnalysis(t *testing.T) {
	r := recordingTestRuntime(t)
	iq, err := writeIQEvidence(r.dataDirectory, 146520000, CaptureSpec{CenterFrequencyHz: 146520000, SampleRateHz: 1000000}, ComplexSigned8, []byte{1, 2, 3, 4})
	if err != nil {
		t.Fatal(err)
	}
	for _, policy := range []string{"manual", "after-job", "live"} {
		e := TransmissionEvent{ID: policy, StartedAt: time.Now(), MapperJobID: "capture-job", AnalysisPolicy: policy, AnalysisStatus: "pending", IQPath: ptr(iq), Analysis: &SignalIntelligence{Engine: "DSP", Modulation: "NFM", Confidence: .7}}
		if err := r.Events.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	completed := time.Now()
	repaired := TransmissionEvent{ID: "old-archive", StartedAt: time.Now(), MapperJobID: "capture-job", AnalysisPolicy: "manual", AnalysisStatus: "complete", AnalysisCompletedAt: &completed, IQPath: ptr(iq), Analysis: &SignalIntelligence{Engine: "deferred", Modulation: "UNKNOWN"}}
	if err := r.Events.Append(repaired); err != nil {
		t.Fatal(err)
	}
	genuine := repaired
	genuine.ID = "completed-worker"
	genuine.Analysis = &SignalIntelligence{Engine: "DSP", Modulation: "NFM"}
	if err := r.Events.Append(genuine); err != nil {
		t.Fatal(err)
	}
	for n := 0; n < 2; n++ {
		store, err := NewEventStore(filepath.Join(r.dataDirectory, "Data"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.ReconcileMedia(r.dataDirectory); err != nil {
			t.Fatal(err)
		}
		pending := store.PendingAnalysis(0, "capture-job")
		if len(pending) != 4 {
			t.Fatalf("restart lost deferred work: %+v", pending)
		}
		for _, e := range pending {
			if e.AnalysisCompletedAt != nil {
				t.Fatal("queued event has a false completion timestamp")
			}
		}
		e, _ := store.Get("completed-worker")
		if e.AnalysisStatus != "complete" {
			t.Fatal("genuine completed analysis was requeued")
		}
	}
}

func TestBandWAVCanRecoverWhenJournalCommitFails(t *testing.T) {
	r := recordingTestRuntime(t)
	r.Events.path = filepath.Join(r.dataDirectory, "missing-directory", "events.jsonl")
	trans := &widebandTransmission{startedAt: time.Now(), channel: ChannelDefinition{FrequencyHz: 146520000, Mode: "nfm"}, audio: []int16{100, -100, 50, -50}, audioRate: 16000}
	if r.finishWidebandTransmission(nil, ScanProfile{Settings: SurveySettings{RecordAudio: true}}, SDRDevice{ID: "radio"}, trans) {
		t.Fatal("journal failure hidden")
	}
	store, err := NewEventStore(filepath.Join(r.dataDirectory, "Data"))
	if err != nil {
		t.Fatal(err)
	}
	report, err := store.ReconcileMedia(r.dataDirectory)
	if err != nil {
		t.Fatal(err)
	}
	events := store.Recent(10)
	if report.Recovered != 1 || len(events) != 1 || events[0].FrequencyHz != 146520000 || events[0].AudioPath == nil {
		t.Fatalf("orphaned band audio not recoverable: %+v %+v", report, events)
	}
}
