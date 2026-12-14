package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestGroup1RejectedStartsPreserveSessionAndMedia(t *testing.T) {
	for _, kind := range []string{"no-receiver", "conflict", "unsupported", "empty-window", "mapper-conflict"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			old := filepath.Join(root, "Recordings", "2020-01-01", "old.wav")
			os.MkdirAll(filepath.Dir(old), 0700)
			os.WriteFile(old, []byte("keep"), 0600)
			active := ScanProfile{ID: "existing"}
			stop := make(chan struct{})
			dev := SDRDevice{ID: "radio", Connected: true, Available: true}
			r := &Runtime{dataDirectory: root, running: true, active: &active, stop: stop, devices: []SDRDevice{dev}, mapperJobs: make(map[string]*mapperJobRuntime)}
			id := "radio"
			p := ScanProfile{ID: "new", Channels: []ChannelDefinition{{ID: "ch", Enabled: true, Mode: "nfm", FrequencyHz: 146520000}}, DeviceAssignments: []DeviceAssignment{{ID: "rx", DeviceID: &id}}, Settings: SurveySettings{MaxRecordingDays: 1}}
			switch kind {
			case "no-receiver":
				r.devices = nil
			case "conflict":
				p.DeviceAssignments = append(p.DeviceAssignments, DeviceAssignment{ID: "dup", DeviceID: &id})
			case "unsupported":
				p.Channels[0].Mode = "unsupported"
			case "empty-window":
				p.Channels = nil
			case "mapper-conflict":
				r.mapperJobs["collecting"] = &mapperJobRuntime{deviceID: id}
			}
			if err := r.startProfile(p, nil); err == nil {
				t.Fatal("invalid Start accepted")
			}
			if !r.running || r.active.ID != "existing" || r.stop != stop {
				t.Fatal("rejected Start changed session")
			}
			select {
			case <-stop:
				t.Fatal("rejected Start stopped receiver")
			default:
			}
			if b, e := os.ReadFile(old); e != nil || string(b) != "keep" {
				t.Fatal("rejected Start removed media", e)
			}
		})
	}
}

func TestGroup1MapperBadSnapshotsRemainUnchanged(t *testing.T) {
	for _, name := range []string{"mapper-records.json", "mapper-jobs.json", "mapper.json"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "Data", name)
			os.MkdirAll(filepath.Dir(path), 0700)
			original := []byte(`{"partial": {"frequencyHz": 145000000}, "torn":`)
			os.WriteFile(path, original, 0600)
			for restart := 0; restart < 2; restart++ {
				m := NewMapperManager(root, nil)
				m.persistRecords()
				m.persistJobs()
				if _, err := m.SaveJob(MapperJob{}); err == nil {
					t.Fatal("recovery mode allowed a job write")
				}
				if err := m.DeleteJob("partial"); err == nil {
					t.Fatal("recovery mode allowed job deletion")
				}
				m.ClearRecords()
				if len(m.Status().RecoveryErrors) != 1 {
					t.Fatal("load failure not visible")
				}
				if b, e := os.ReadFile(path); e != nil || !bytes.Equal(b, original) {
					t.Fatal("recovery snapshot overwritten", e)
				}
			}
		})
	}
	// A transient read failure must still inhibit replacement when the mount returns.
	root := t.TempDir()
	path := filepath.Join(root, "Data", "mapper-records.json")
	os.MkdirAll(path, 0700)
	m := NewMapperManager(root, nil)
	os.Remove(path)
	os.WriteFile(path, []byte(`{"saved":{}}`), 0600)
	m.persistRecords()
	b, _ := os.ReadFile(path)
	if string(b) != `{"saved":{}}` {
		t.Fatal("transient read failure allowed overwrite")
	}
}

func TestGroup1FailedJournalUpdatesNeverPublish(t *testing.T) {
	r := recordingTestRuntime(t)
	e := TransmissionEvent{ID: "event", FrequencyHz: 145e6, AnalysisStatus: "pending", AudioPath: ptr("saved.wav")}
	r.Events.Append(e)
	os.Mkdir(r.Events.updatesPath(), 0700)
	updates := []func() error{
		func() error { return r.Events.UpdateTranscript(e.ID, "test speech") },
		func() error { return r.Events.UpdateAnalysis(e.ID, SignalIntelligence{Summary: "test"}) },
		func() error { return r.Events.UpdateAnalysisStatus(e.ID, "complete", "") },
		func() error { return r.Events.UpdateIQPath(e.ID, "changed.iq") },
		func() error { return r.Events.UpdateAudioPath(e.ID, "changed.wav") },
		func() error { return r.Events.UpdateDecoderMessages(e.ID, []DecoderMessage{{Protocol: "test"}}) },
	}
	for _, update := range updates {
		if err := update(); err == nil {
			t.Fatal("journal failure ignored")
		}
		got, _ := r.Events.Get(e.ID)
		if !reflect.DeepEqual(got, e) {
			t.Fatalf("failed update published: %+v", got)
		}
	}
	os.Remove(r.Events.updatesPath())
	reopened, err := NewEventStore(filepath.Dir(r.Events.path))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := reopened.Get(e.ID)
	if !reflect.DeepEqual(got, e) {
		t.Fatal("reopen changed failed event")
	}
}

func TestGroup1DeferredCommitFailurePreservesInputAndRetry(t *testing.T) {
	r := recordingTestRuntime(t)
	path := filepath.Join(r.dataDirectory, "Recordings", "2020-01-01", "saved.wav")
	WriteMonoWAV(path, []int16{1, 2, 3, 4}, 8000)
	e := TransmissionEvent{ID: "saved", FrequencyHz: 145e6, AudioPath: &path, AnalysisStatus: "pending"}
	r.Events.Append(e)
	os.Mkdir(r.Events.updatesPath(), 0700)
	r.processDeferredGroup([]TransmissionEvent{e}, make(chan struct{}))
	got, _ := r.Events.Get(e.ID)
	if got.AnalysisStatus != "pending" || r.analysisCompleted != 0 || !fileExists(path) {
		t.Fatal("failed commit advanced or removed input")
	}
	os.Remove(r.Events.updatesPath())
	// Fail on a missing dependency, reopen and retry the same durable event.
	os.Rename(path, path+".saved")
	r.processDeferredGroup([]TransmissionEvent{e}, make(chan struct{}))
	reopened, err := NewEventStore(filepath.Dir(r.Events.path))
	if err != nil {
		t.Fatal(err)
	}
	r.Events = reopened
	got, _ = r.Events.Get(e.ID)
	if got.AnalysisStatus != "error" || got.AnalysisError == "" {
		t.Fatal("failure reason was not durable")
	}
	os.Rename(path+".saved", path)
	if err := r.RetryStoredAnalysis([]string{e.ID}); err != nil {
		t.Fatal(err)
	}
	r.processDeferredGroup([]TransmissionEvent{e}, make(chan struct{}))
	got, _ = r.Events.Get(e.ID)
	if got.AnalysisStatus != "complete" || len(r.Events.events) != 1 {
		t.Fatal("retry failed or duplicated findings")
	}
}

func TestGroup1CleanupPinsQueuedMediaAndStopsIQAdmission(t *testing.T) {
	r := recordingTestRuntime(t)
	now := time.Now()
	old := now.Add(-90 * 24 * time.Hour)
	for _, relative := range []string{"IQ/Archive/2020-01-01/original.cu8", "IQ/Pending/2020-01-01/input.cu8", "IQ/Retained/2020-01-01/keep.cu8", "IQ/Quarantine/2020-01-01/retry.cu8", "Recordings/2020-01-01/queued.wav"} {
		path := filepath.Join(r.dataDirectory, relative)
		os.MkdirAll(filepath.Dir(path), 0700)
		os.WriteFile(path, []byte("preserve"), 0600)
		os.Chtimes(path, old, old)
	}
	iq := filepath.Join(r.dataDirectory, "IQ/Quarantine/2020-01-01/retry.cu8")
	audio := filepath.Join(r.dataDirectory, "Recordings/2020-01-01/queued.wav")
	r.Events.Append(TransmissionEvent{ID: "retry", IQPath: &iq, AudioPath: &audio, AnalysisStatus: "error", TranscriptionRequested: true})
	pins := r.Events.protectedMedia()
	result := enforceStoragePolicy(r.dataDirectory, StoragePolicy{IQCapBytes: 1, RecordingCapBytes: 1, MaxCaptureDays: 1, AutoRemoveQuarantine: true, QuarantineRetentionHours: 1}, now, pins)
	if result.FilesRemoved != 0 {
		t.Fatal("cleanup removed pinned media", result)
	}
	if result.LastError == "" {
		t.Fatal("over-cap preservation was not explained")
	}
	saveStoragePolicy(r.dataDirectory, StoragePolicy{IQCapBytes: 1})
	if _, err := writeIQEvidence(r.dataDirectory, 145e6, CaptureSpec{SampleRateHz: 250000}, ComplexUnsigned8, []byte{1, 2}); err == nil {
		t.Fatal("new IQ admitted above cap")
	}
}

func TestGroup1AnalogTranscriptionRetryRestartAndWriteFailure(t *testing.T) {
	r := recordingTestRuntime(t)
	path := filepath.Join(r.dataDirectory, "saved.wav")
	WriteMonoWAV(path, []int16{1, 2}, 8000)
	e := TransmissionEvent{ID: "analog", AudioPath: &path, TranscriptionRequested: true}
	r.Events.Append(e)
	makeQ := func(f func(context.Context, string) (string, error)) *P25TranscriptionQueue {
		return newTranscriptionQueue(r.dataDirectory, "analog-transcription-queue.json", r.Events, f, analogTranscriptionEligible, true)
	}
	q := makeQ(func(context.Context, string) (string, error) { return "", errors.New("dependency offline") })
	q.discover()
	q.processOne(context.Background())
	q = makeQ(func(context.Context, string) (string, error) { return "radio test", nil })
	if q.snapshot()[0].State != "failed" {
		t.Fatal("failed job lost after restart")
	}
	os.Mkdir(r.Events.updatesPath(), 0700)
	q.enqueue(e.ID, true)
	q.processOne(context.Background())
	got, _ := r.Events.Get(e.ID)
	if got.Transcript != nil || q.snapshot()[0].State != "failed" {
		t.Fatal("failed transcript write reported success")
	}
	os.Remove(r.Events.updatesPath())
	q.enqueue(e.ID, true)
	q.processOne(context.Background())
	reopened, err := NewEventStore(filepath.Dir(r.Events.path))
	if err != nil {
		t.Fatal(err)
	}
	got, _ = reopened.Get(e.ID)
	if stringValue(got.Transcript) != "radio test" || got.TranscriptionState != "complete" || len(reopened.events) != 1 {
		t.Fatal("transcript retry not durable or duplicated event")
	}
	q = makeQ(func(context.Context, string) (string, error) { t.Fatal("completed recording retried"); return "", nil })
	q.discover()
	if q.processOne(context.Background()) {
		t.Fatal("duplicate job")
	}
}

func TestGroup1TunerKilledRecorderRecovery(t *testing.T) {
	if root := os.Getenv("GPSDR_TEST_PART_ROOT"); root != "" {
		rec := &tunerRecording{runtime: &Runtime{dataDirectory: root}, request: TunerRequest{RecordIQ: true, FrequencyHz: 146520000, Mode: "nfm"}, spec: CaptureSpec{SampleRateHz: 250000, CenterFrequencyHz: 146520000}}
		if err := rec.append([]byte{1, 2, 3, 4, 5, 6}, ComplexUnsigned8, nil, 0); err != nil {
			os.Exit(2)
		}
		os.WriteFile(filepath.Join(root, "ready"), []byte("ok"), 0600)
		for {
			time.Sleep(time.Second)
		}
	}
	r := recordingTestRuntime(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestGroup1TunerKilledRecorderRecovery$")
	cmd.Env = append(os.Environ(), "GPSDR_TEST_PART_ROOT="+r.dataDirectory)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	deadline := time.Now().Add(5 * time.Second)
	for !fileExists(filepath.Join(r.dataDirectory, "ready")) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !fileExists(filepath.Join(r.dataDirectory, "ready")) {
		t.Fatal("child did not checkpoint")
	}
	cmd.Process.Kill()
	cmd.Wait()
	report, err := r.Events.ReconcileMedia(r.dataDirectory)
	if err != nil {
		t.Fatal(err)
	}
	if report.PartialRecovered != 1 || report.Recovered != 1 {
		t.Fatalf("partial not recovered: %+v", report)
	}
	e := r.Events.events[0]
	b, err := os.ReadFile(*e.IQPath)
	if err != nil || !bytes.Equal(b, []byte{1, 2, 3, 4, 5, 6}) {
		t.Fatal("partial bytes changed", err)
	}
	var meta IQCaptureMetadata
	data, _ := os.ReadFile(iqMetadataPath(*e.IQPath))
	json.Unmarshal(data, &meta)
	if meta.SHA256 == "" || meta.EventID != e.ID || meta.SampleBytes != 6 {
		t.Fatal("partial identity missing")
	}
	again, err := r.Events.ReconcileMedia(r.dataDirectory)
	if err != nil || again.Recovered != 0 {
		t.Fatal("recovery duplicated media", err)
	}
}

func TestGroup1RetentionWaitsForDurablePathCommit(t *testing.T) {
	for _, policy := range []string{"delete", "quarantine"} {
		t.Run(policy, func(t *testing.T) {
			r := recordingTestRuntime(t)
			path, err := writeIQEvidence(r.dataDirectory, 145e6, CaptureSpec{SampleRateHz: 250000}, ComplexUnsigned8, []byte{1, 2, 3, 4})
			if err != nil {
				t.Fatal(err)
			}
			e := TransmissionEvent{ID: "done", IQPath: &path, AnalysisStatus: "complete", IQRetentionPolicy: policy, SignalDBFS: -70, NoiseDBFS: -72}
			r.Events.Append(e)
			os.Mkdir(r.Events.updatesPath(), 0700)
			if err := r.finalizeDeferredEvidence(e); err == nil {
				t.Fatal("retention ignored path commit failure")
			}
			if !fileExists(path) || !fileExists(iqMetadataPath(path)) {
				t.Fatal("failed path commit moved or deleted input")
			}
			got, _ := r.Events.Get(e.ID)
			if stringValue(got.IQPath) != path {
				t.Fatal("failed path commit changed pointer")
			}
		})
	}
}

func TestGroup1UnavailableStorageDoesNotAdvanceEvents(t *testing.T) {
	for _, fault := range []string{"read-only", "offline", "full"} {
		t.Run(fault, func(t *testing.T) {
			r := recordingTestRuntime(t)
			e := TransmissionEvent{ID: "pending", AnalysisStatus: "pending"}
			r.Events.Append(e)
			directory := filepath.Dir(r.Events.path)
			switch fault {
			case "read-only":
				os.Chmod(directory, 0500)
				defer os.Chmod(directory, 0700)
			case "offline":
				os.Rename(directory, directory+".offline")
				os.WriteFile(directory, []byte("unavailable mount"), 0600)
				defer func() { os.Remove(directory); os.Rename(directory+".offline", directory) }()
			case "full":
				if _, err := os.Stat("/dev/full"); err != nil {
					t.Skip("ENOSPC fixture requires Linux /dev/full")
				}
				if err := os.Symlink("/dev/full", r.Events.updatesPath()); err != nil {
					t.Fatal(err)
				}
			}
			if err := r.Events.UpdateAnalysisStatus(e.ID, "complete", ""); err == nil {
				t.Fatal("unavailable storage reported success")
			}
			got, _ := r.Events.Get(e.ID)
			if got.AnalysisStatus != "pending" {
				t.Fatal("uncommitted state was published")
			}
		})
	}
}

func TestGroup1AnalogQueueSurvivesMonitoringStop(t *testing.T) {
	r := recordingTestRuntime(t)
	path := filepath.Join(r.dataDirectory, "audio.wav")
	WriteMonoWAV(path, []int16{1, 2}, 8000)
	r.Events.Append(TransmissionEvent{ID: "queued", AudioPath: &path, TranscriptionRequested: true})
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	q := newTranscriptionQueue(r.dataDirectory, "analog-transcription-queue.json", r.Events, func(ctx context.Context, _ string) (string, error) {
		close(started)
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-release:
			return "radio speech", nil
		}
	}, analogTranscriptionEligible, true)
	q.onComplete = func(string) { close(done) }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go q.run(ctx)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("queue did not start")
	}
	r.running = true
	r.stop = make(chan struct{})
	r.Stop()
	close(release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("monitoring Stop interrupted saved transcription")
	}
}
