package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNativeMapperPauseFollowsReplacementTuners(t *testing.T) {
	for _, editPausedPlan := range []bool{false, true} {
		name := "resume after release"
		if editPausedPlan {
			name = "editing cancels resume"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv("GPSDR_MAPPER_NATIVE_SCHEDULER", "1")
			r := group3Runtime(t)
			device := group3Device("mapper-retune-fixture")
			alias := device
			alias.ID = "mapper-retune-alias"
			other := group3Device("independent-fixture")
			r.mu.Lock()
			r.devices = []SDRDevice{device, alias, other}
			r.mu.Unlock()

			var clock atomic.Int64
			epoch := time.Date(2026, 11, 20, 4, 0, 0, 0, time.UTC)
			r.mapperNow = func() time.Time { return epoch.Add(time.Duration(clock.Add(1)) * time.Second) }
			started := make(chan string, 8)
			r.mapperCapture = func(device SDRDevice, _ CaptureSpec, _ time.Duration, stop <-chan struct{}) ([]byte, SampleFormat, error) {
				started <- device.ID
				<-stop
				return nil, ComplexSigned8, errors.New("cancelled fixture capture")
			}
			job, err := r.SaveMapperJob(nativeFixtureJob(device.ID))
			if err != nil {
				t.Fatal(err)
			}
			otherJob, err := r.SaveMapperJob(nativeFixtureJob(other.ID))
			if err != nil {
				t.Fatal(err)
			}
			for _, fixture := range []MapperJob{job, otherJob} {
				if _, err := r.StartMapperJob(fixture.ID); err != nil {
					t.Fatal(err)
				}
				waitMapperFixtureDevice(t, started, fixture.Config.DeviceID)
			}

			request := TunerRequest{DeviceID: alias.ID, FrequencyHz: 146e6, Mode: "nfm"}
			preview, err := r.MapperTakeoverPreview(request)
			if err != nil {
				t.Fatal(err)
			}
			request.MapperTakeoverRevision = preview.Revision
			if err := r.Tune(request); err != nil {
				t.Fatal(err)
			}
			clock.Add(20)
			// Change both frequency and transport ID. The physical owner
			// is still the same tuner, even though its stream has closed.
			retune := TunerRequest{DeviceID: device.ID, FrequencyHz: 147e6, Mode: "nfm"}
			if err := r.Tune(retune); err != nil {
				t.Fatal(err)
			}
			retune.DeviceID = alias.ID
			retune.FrequencyHz = 148e6
			if err := r.Tune(retune); err != nil {
				t.Fatal(err)
			}
			if saved, _ := r.MapperJob(job.ID); saved.State != "paused" || saved.NativeIntent.Revision != preview.Revision {
				t.Fatalf("replacing tuner changed pause intent: %+v", saved)
			}
			if got := r.receiverOwnership.owner(other); got != "Mapper "+otherJob.ID {
				t.Fatalf("takeover displaced the other receiver: %q", got)
			}

			if editPausedPlan {
				job.Name = "Updated during tune"
				if job, err = r.SaveMapperJob(job); err != nil {
					t.Fatal(err)
				}
			}
			clock.Add(20)
			r.Stop()
			if !editPausedPlan {
				waitMapperFixtureDevice(t, started, device.ID)
			}
			gap := waitForMapperManualGap(t, r, job.ID)
			if gap.End.Sub(gap.Start) < 40*time.Second {
				t.Fatalf("gap ended at a retune instead of final release: %+v", gap)
			}
			if editPausedPlan {
				r.workflowMu.Lock()
				saved, _ := r.MapperJob(job.ID)
				owner := r.receiverOwnership.owner(device)
				r.workflowMu.Unlock()
				if saved.Name != job.Name || saved.NativeIntent != nil || owner != "" {
					t.Fatalf("edited plan restored stale intent: %q %+v", owner, saved)
				}
			}
		})
	}
}

func waitMapperFixtureDevice(t *testing.T, started <-chan string, want string) {
	t.Helper()
	select {
	case got := <-started:
		if got != want {
			t.Fatalf("receiver %q started, want %q", got, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("receiver %q did not start", want)
	}
}

func waitForMapperManualGap(t *testing.T, r *Runtime, id string) mapperCoverageGap {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		captures, _, err := readMapperCaptureTail(r.dataDirectory)
		if err != nil {
			t.Fatal(err)
		}
		for _, capture := range captures {
			if gap := capture.Coverage.Gap; capture.JobID == id && gap != nil && gap.Reason == "paused_manual" {
				return *gap
			}
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("manual gap was not checkpointed")
	return mapperCoverageGap{}
}

func TestNativeMapperReleasedBeforeAfterJobAnalysis(t *testing.T) {
	t.Setenv("GPSDR_MAPPER_NATIVE_SCHEDULER", "1")
	r := group3Runtime(t)
	device := group3Device("analysis-backlogged-fixture")
	r.mu.Lock()
	r.devices = []SDRDevice{device}
	r.mu.Unlock()
	started := make(chan string, 1)
	r.mapperCapture = func(device SDRDevice, _ CaptureSpec, _ time.Duration, stop <-chan struct{}) ([]byte, SampleFormat, error) {
		started <- device.ID
		<-stop
		return nil, ComplexSigned8, errors.New("cancelled fixture capture")
	}
	job := nativeFixtureJob(device.ID)
	job.Config.AnalysisPolicy = "after-job"
	job, err := r.SaveMapperJob(job)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.StartMapperJob(job.ID); err != nil {
		t.Fatal(err)
	}
	waitMapperFixtureDevice(t, started, device.ID)
	r.analysisMu.Lock()
	defer r.analysisMu.Unlock()
	stopped := make(chan struct{})
	go func() {
		r.StopMapperJob(job.ID)
		close(stopped)
	}()
	awaitNativeFixture(t, stopped, "receiver release while analysis is blocked")
	if got := r.receiverOwnership.owner(device); got != "" {
		t.Fatalf("optional analysis retained receiver ownership: %q", got)
	}
	if err := r.Tune(TunerRequest{DeviceID: device.ID, FrequencyHz: 146e6, Mode: "nfm"}); err != nil {
		t.Fatalf("manual tuning blocked by after-job analysis: %v", err)
	}
	r.Stop()
}

func TestNativeMapperTakeoverRejectsUnavailableRecordingBudget(t *testing.T) {
	t.Setenv("GPSDR_MAPPER_NATIVE_SCHEDULER", "1")
	r := group3Runtime(t)
	device := group3Device("recording-budget-fixture")
	r.mu.Lock()
	r.devices = []SDRDevice{device}
	r.storagePolicy.IQCapBytes = 2
	r.mu.Unlock()
	started := make(chan string, 1)
	r.mapperCapture = func(device SDRDevice, _ CaptureSpec, _ time.Duration, stop <-chan struct{}) ([]byte, SampleFormat, error) {
		started <- device.ID
		<-stop
		return nil, ComplexSigned8, errors.New("cancelled fixture capture")
	}
	job, err := r.SaveMapperJob(nativeFixtureJob(device.ID))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.StartMapperJob(job.ID); err != nil {
		t.Fatal(err)
	}
	waitMapperFixtureDevice(t, started, device.ID)
	request := TunerRequest{DeviceID: device.ID, FrequencyHz: 146e6, Mode: "nfm"}
	preview, err := r.MapperTakeoverPreview(request)
	if err != nil {
		t.Fatal(err)
	}
	request.MapperTakeoverRevision = preview.Revision
	request.RecordIQ = true
	if err := r.Tune(request); err == nil || !strings.Contains(err.Error(), "cannot admit") {
		t.Fatalf("takeover accepted record intent past the quota: %v", err)
	}
	saved, _ := r.MapperJob(job.ID)
	if r.receiverOwnership.owner(device) != "Mapper "+job.ID ||
		saved.NativeIntent.State != mapperIntentRunning || saved.NativeIntent.Revision != preview.Revision {
		t.Fatalf("rejected request changed the running plan: %+v", saved)
	}
}

func TestNativeMapperPersistsSampleCountAndRetuneGap(t *testing.T) {
	r := group3Runtime(t)
	device := group3Device("coverage-retune-fixture")
	job, err := r.SaveMapperJob(nativeFixtureJob(device.ID))
	if err != nil {
		t.Fatal(err)
	}
	var clock atomic.Int64
	epoch := time.Date(2026, 11, 20, 4, 0, 0, 0, time.UTC)
	r.mapperNow = func() time.Time { return epoch.Add(time.Duration(clock.Add(1)) * time.Second) }
	const sampleRate = 8_000_000
	const samples = 16_384
	r.mapperCapture = func(_ SDRDevice, _ CaptureSpec, _ time.Duration, _ <-chan struct{}) ([]byte, SampleFormat, error) {
		return bytes.Repeat([]byte{128, 128}, samples), ComplexUnsigned8, nil
	}
	profile := mapperSurveyProfile(job)
	sessionID := r.mapper.BeginJobSession(job.ID, 2, 2)
	defer r.mapper.EndJobSession(job.ID, sessionID)
	var previous CaptureInterval
	for _, frequency := range []float64{144e6, 440e6} {
		batch := surveyTargetBatch{
			Targets:    []surveyTarget{{FrequencyHz: frequency, BandwidthHz: 25e3, Dwell: 100 * time.Millisecond}},
			SampleRate: sampleRate,
		}
		run := &mapperRunContext{JobID: job.ID, SessionID: sessionID, Config: job.Config, ReceiverSession: "fixture-session",
			PreviousCapture: &previous, NativeSchedule: true}
		if !r.processSurveyBatch(make(chan struct{}), profile, device, batch, run) {
			t.Fatalf("quiet fixture capture stopped unexpectedly: %v", run.Failure)
		}
		previous = run.Capture
	}
	captures, _, err := readMapperCaptureTail(r.dataDirectory)
	if err != nil || len(captures) != 2 {
		t.Fatalf("read capture tail: %d captures, %v", len(captures), err)
	}
	first, second := captures[0], captures[1]
	if first.SampleSeconds != float64(samples)/sampleRate || first.Coverage.SampleCount != samples ||
		first.Coverage.Format != ComplexUnsigned8 || first.Coverage.SampleTime != nil || first.Coverage.Continuity != "unknown" {
		t.Fatalf("wrong sample provenance: %+v %+v", first, first.Coverage)
	}
	if gap := second.Coverage.Gap; gap == nil || gap.Reason != "before_retune" ||
		!gap.Start.Equal(first.ReceivedAt) || !gap.End.Equal(second.RequestedAt) {
		t.Fatalf("incorrect pre-retune gap: %+v", gap)
	}
	start, end := first.RequestedAt, second.ReceivedAt.Add(time.Second)
	report, err := r.MapperChannelCoverage(job.ID, 144e6, 25e3, start, end)
	if err != nil || report.Visits != 1 || report.UnplacedVisits != 1 ||
		report.ObservedSeconds != 0 || report.Coverage != nil || report.Occupancy != nil ||
		report.ExplicitUnobservedSeconds <= 0 || report.UnknownSeconds <= 0 {
		t.Fatalf("incorrect observed/unknown split: %+v; %v", report, err)
	}

	journal, err := os.ReadFile(filepath.Join(r.dataDirectory, "Data", "mapper-observations.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	line, _, _ := bytes.Cut(journal, []byte("\n"))
	var observation MapperObservation
	if err := json.Unmarshal(line, &observation); err != nil {
		t.Fatal(err)
	}
	if observation.CaptureID != first.ID || observation.BandwidthHz != 25e3 ||
		observation.SampleCount != samples || observation.Active {
		t.Fatalf("incorrect observation/capture link: %+v", observation)
	}
}
