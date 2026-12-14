package app

import (
	"errors"
	"fmt"
	"math"
	"math/cmplx"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/fstest"
	"time"
)

func nativeFixtureJob(deviceID string) MapperJob {
	return MapperJob{Name: "Native fixture", Config: MapperConfig{
		DeviceID: deviceID, Mode: "discovery", DwellMilliseconds: 100, ConcurrentChannels: 2,
		Ranges: []MapperPlanRange{{144e6, 144.05e6, 25e3}, {440e6, 440.025e6, 25e3}},
	}}
}

func TestNativeMapperPlanValidationAndMeasuredCost(t *testing.T) {
	device := group3Device("native-fixture")
	job := nativeFixtureJob(device.ID)
	config, err := validateMapperScanConfig(job.Config)
	if err != nil {
		t.Fatal(err)
	}
	job.Config = config
	schedule, err := newMapperBatchScheduler(job, device)
	if err != nil {
		t.Fatal(err)
	}
	if schedule.totalTargets != 5 || schedule.totalBatches != 3 {
		t.Fatalf("unexpected plan size: %+v", schedule)
	}
	var visits [2]int
	var cursor []int
	for range 12 {
		index, batch := schedule.pick()
		visits[index]++
		if index == 0 {
			cursor = append(cursor, batch.batchIndex)
		}
		schedule.charge(index, time.Duration(1+index*2)*time.Second, true)
	}
	if visits != [2]int{9, 3} {
		t.Fatalf("unequal wall-time service: %v", visits)
	}
	for i, batch := range cursor {
		if batch != i%2 {
			t.Fatalf("range lost its independent cursor: %v", cursor)
		}
	}
	if schedule.passes != 3 {
		t.Fatalf("complete passes = %d, want 3", schedule.passes)
	}
	index, batch := schedule.pick()
	schedule.charge(index, 0, false)
	if got := schedule.ranges[index].batches[schedule.ranges[index].next]; got.batchIndex != batch.batchIndex {
		t.Fatal("an unevaluated batch advanced its range")
	}

	invalid := nativeFixtureJob(device.ID).Config
	invalid.Ranges[1].StartHz = invalid.Ranges[0].EndHz
	if _, err := validateMapperScanConfig(invalid); err == nil {
		t.Fatal("overlapping ranges accepted")
	}
	invalid = nativeFixtureJob(device.ID).Config
	invalid.Ranges[0].StepHz = math.SmallestNonzeroFloat64
	if _, err := validateMapperScanConfig(invalid); err == nil {
		t.Fatal("unbounded tiny step accepted")
	}
	invalid = nativeFixtureJob(device.ID).Config
	invalid.Ranges[1] = MapperPlanRange{7e9, 7e9, 25e3}
	job.Config, err = validateMapperScanConfig(invalid)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := newMapperBatchScheduler(job, device); err == nil {
		t.Fatal("unsupported receiver range accepted")
	}
}

func TestNativeMapperTakeoverWaitsForReleaseAndHonorsExplicitStop(t *testing.T) {
	t.Setenv("GPSDR_MAPPER_NATIVE_SCHEDULER", "")
	r := group3Runtime(t)
	mapperDevice := group3Device("native-fixture")
	alias := mapperDevice
	alias.ID = "alternate-id"
	r.mu.Lock()
	r.devices = []SDRDevice{mapperDevice, alias}
	r.mu.Unlock()

	job, err := r.SaveMapperJob(nativeFixtureJob(mapperDevice.ID))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.StartMapperJob(job.ID); err == nil || !r.receiverOwnership.idle() {
		t.Fatal("native scheduler should be disabled without opt-in")
	}
	r.nativeMapperEnabled = true
	started := make(chan struct{}, 4)
	cancelled := make(chan struct{}, 4)
	release := make(chan struct{})
	var unlock sync.Once
	unblock := func() { unlock.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	r.mapperCapture = func(_ SDRDevice, _ CaptureSpec, _ time.Duration, stop <-chan struct{}) ([]byte, SampleFormat, error) {
		started <- struct{}{}
		<-stop
		cancelled <- struct{}{}
		<-release
		return []byte{1, 2, 3, 4}, ComplexSigned8, errors.New("fixture cancelled before reading a full batch")
	}
	if _, err := r.StartMapperJob(job.ID); err != nil {
		t.Fatal(err)
	}
	awaitNativeFixture(t, started, "initial Mapper capture")

	request := TunerRequest{DeviceID: alias.ID, FrequencyHz: 146e6, Mode: "nfm", MapperTakeoverRevision: "stale"}
	if err := r.Tune(request); !errors.Is(err, errMapperTakeoverConflict) {
		t.Fatalf("stale takeover returned %v", err)
	}
	request.MapperTakeoverRevision = ""
	invalid := request
	invalid.HardwareCenterHz = 700e6
	if _, err := r.MapperTakeoverPreview(invalid); err == nil {
		t.Fatal("invalid tuner passband accepted")
	}
	preview, err := r.MapperTakeoverPreview(request)
	if err != nil || preview.JobID != job.ID || preview.DeviceID != alias.ID || len(preview.Ranges) != 2 {
		t.Fatalf("bad takeover preview: %+v: %v", preview, err)
	}
	request.MapperTakeoverRevision = preview.Revision
	tuned := make(chan error, 1)
	go func() { tuned <- r.Tune(request) }()
	awaitNativeFixture(t, cancelled, "requested cancellation")
	if got := r.receiverOwnership.owner(alias); got != "Mapper "+job.ID {
		t.Fatalf("receiver ownership changed before confirmed release: %q", got)
	}
	select {
	case err := <-tuned:
		t.Fatalf("takeover returned before release: %v", err)
	default:
	}
	unblock()
	select {
	case err := <-tuned:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("takeover did not complete")
	}
	if got := r.receiverOwnership.owner(mapperDevice); got != "Live / Tuner / P25" {
		t.Fatalf("tuner did not acquire physical receiver: %q", got)
	}
	r.Stop()
	awaitNativeFixture(t, started, "resumed Mapper capture")
	paused, _ := r.mapper.Job(job.ID)
	if paused.NativeIntent == nil || paused.NativeIntent.Revision == preview.Revision || paused.NativeIntent.State != mapperIntentRunning {
		t.Fatalf("resume did not acquire a fresh intent: %+v", paused.NativeIntent)
	}

	preview, err = r.MapperTakeoverPreview(request)
	if err != nil {
		t.Fatal(err)
	}
	request.MapperTakeoverRevision = preview.Revision
	if err := r.Tune(request); err != nil {
		t.Fatal(err)
	}
	r.StopMapperJob(job.ID)
	r.Stop()
	// Synchronize with the asynchronous release callback through its durable gap.
	deadline := time.Now().Add(5 * time.Second)
	for {
		captures, _, err := readMapperCaptureTail(r.dataDirectory)
		if err != nil {
			t.Fatal(err)
		}
		gaps := 0
		for _, capture := range captures {
			if gap := capture.Coverage.Gap; gap != nil && gap.Reason == "paused_manual" {
				gaps++
			}
		}
		if gaps == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("manual handoff gaps were not journaled")
		}
		time.Sleep(time.Millisecond)
	}
	r.workflowMu.Lock()
	defer r.workflowMu.Unlock()
	if !r.receiverOwnership.idle() {
		t.Fatal("manual release resumed an explicitly stopped plan")
	}
	reopened := NewMapperManager(r.dataDirectory, r.Events)
	saved, _ := reopened.Job(job.ID)
	if saved.NativeIntent == nil || saved.NativeIntent.State != mapperIntentStopped {
		t.Fatalf("stop intent was not durable: %+v", saved.NativeIntent)
	}
}

func TestNativeMapperRecoveryHonorsPersistedIntent(t *testing.T) {
	t.Setenv("GPSDR_MAPPER_NATIVE_SCHEDULER", "1")
	r := group3Runtime(t)
	device := group3Device("restart-fixture")
	r.mu.Lock()
	r.devices = []SDRDevice{device}
	r.mu.Unlock()
	var jobIDs []string
	for _, state := range []string{mapperIntentStopped, mapperIntentManual, mapperIntentRunning} {
		job := nativeFixtureJob(device.ID)
		job.Config.ResumeOnRestart = true
		job, err := r.SaveMapperJob(job)
		if err != nil {
			t.Fatal(err)
		}
		// Mark each plan as formerly started, including the one explicitly stopped.
		if err := r.mapper.changeMapperIntent(job.ID, &mapperIntent{Revision: "previous", State: mapperIntentRunning}); err != nil {
			t.Fatal(err)
		}
		if err := r.mapper.changeMapperIntent(job.ID, &mapperIntent{Revision: "previous", State: state}); err != nil {
			t.Fatal(err)
		}
		jobIDs = append(jobIDs, job.ID)
	}
	reopened := NewMapperManager(r.dataDirectory, r.Events)
	for i, state := range []string{mapperIntentStopped, mapperIntentManual, mapperIntentRunning} {
		job, _ := reopened.Job(jobIDs[i])
		if job.NativeIntent == nil || job.NativeIntent.State != state || (state == mapperIntentManual && job.State != "paused") {
			t.Fatalf("restart did not preserve %q intent: %+v", state, job)
		}
	}

	// Use separate pinned devices so each plan could acquire a lease if it
	// were incorrectly resumed. Only the previously running plan is eligible.
	r.mu.Lock()
	activeDevice := group3Device("active-fixture")
	r.devices = append(r.devices, activeDevice)
	r.mu.Unlock()
	original, _ := r.mapper.Job(jobIDs[2])
	original.Config.DeviceID = activeDevice.ID
	if _, err := r.SaveMapperJob(original); err != nil {
		t.Fatal(err)
	}
	if err := r.mapper.changeMapperIntent(original.ID, &mapperIntent{Revision: "previous", State: mapperIntentRunning}); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{}, 1)
	r.mapperCapture = func(_ SDRDevice, _ CaptureSpec, _ time.Duration, stop <-chan struct{}) ([]byte, SampleFormat, error) {
		started <- struct{}{}
		<-stop
		return nil, ComplexSigned8, errors.New("fixture cancelled")
	}
	r.recoverNativeMapperPlans()
	awaitNativeFixture(t, started, "restart recovery capture")
	if got := r.receiverOwnership.owner(activeDevice); got != "Mapper "+original.ID {
		t.Fatalf("saved running plan did not resume: %q", got)
	}
	if got := r.receiverOwnership.owner(device); got != "" {
		t.Fatalf("stopped or manually paused plan acquired a lease: %q", got)
	}
}

func awaitNativeFixture(t *testing.T, ready <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestNativeMapperCoverageDistinguishesSampleTimeAndGaps(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	at := func(sec int) time.Time { return start.Add(time.Duration(sec) * time.Second) }
	window := mapperChannelReport{JobID: "fixture", FrequencyHz: 145e6, MinimumBandwidthHz: 10e3, Start: start, End: at(12)}
	evidence := func(from, to int, timing, continuity, session string, active bool) CaptureInterval {
		capture := CaptureInterval{JobID: window.JobID, RequestedAt: at(from), ReceivedAt: at(to), FrequenciesHz: []float64{145e6}}
		capture.Coverage = &mapperCaptureCoverage{
			Version: mapperCoverageVersion, ReceiverKey: "fixture", Outcome: "evaluated", Timing: timing,
			Continuity: continuity, Session: session, Channels: []mapperChannelCoverage{{FrequencyHz: 145e6, BandwidthHz: 12.5e3, Active: active}},
		}
		if timing == "sample_clock" {
			capture.Coverage.SampleTime = &mapperWallInterval{at(from), at(to)}
			spans := []mapperWallInterval{}
			if active {
				spans = append(spans, *capture.Coverage.SampleTime)
			}
			capture.Coverage.Channels[0].ActiveSpans = &spans
		}
		return capture
	}
	legacy := evidence(0, 12, "sample_clock", "verified", "old", true)
	legacy.Coverage = nil
	host := evidence(0, 2, "host_envelope", "unknown", "one", true)
	hostAgain := evidence(2, 3, "host_envelope", "unknown", "one", true)
	failed := evidence(8, 10, "host_envelope", "unknown", "two", false)
	failed.Coverage.Outcome, failed.Coverage.Channels = "failed", nil
	report := summarizeMapperChannel(window, []CaptureInterval{legacy, host, hostAgain,
		evidence(3, 6, "sample_clock", "verified", "one", true),
		evidence(5, 8, "sample_clock", "verified", "two", false), failed})
	if report.Visits != 4 || report.UnplacedVisits != 2 || report.ObservedSeconds != 5 ||
		report.ExplicitUnobservedSeconds != 2 || report.UnknownSeconds != 5 ||
		report.Coverage != nil || report.Occupancy == nil || *report.Occupancy != 3.0/5.0 || report.RevisitCount != 2 {
		t.Fatalf("incorrect coverage union: %+v", report)
	}
	peakHold := evidence(3, 6, "sample_clock", "verified", "one", true)
	peakHold.Coverage.Channels[0].ActiveSpans = nil
	report = summarizeMapperChannel(window, []CaptureInterval{peakHold})
	if report.ObservedSeconds != 3 || report.Occupancy != nil {
		t.Fatalf("peak-hold visit manufactured active duration: %+v", report)
	}

	report = summarizeMapperChannel(window, []CaptureInterval{legacy, host})
	if report.State != "evaluated_sample_time_unplaced" || report.UnknownSeconds != 12 || report.Occupancy != nil || report.Coverage != nil {
		t.Fatalf("host/sample counts manufactured RF coverage: %+v", report)
	}
}

func TestNativeMapperCoverageRecordsFailedDetectorAndLegacyJournal(t *testing.T) {
	r := group3Runtime(t)
	device := group3Device("native-fixture")
	job, err := r.SaveMapperJob(nativeFixtureJob(device.ID))
	if err != nil {
		t.Fatal(err)
	}
	spec := CaptureSpec{SampleRateHz: 8_000_000}
	legacy := CaptureInterval{ID: "legacy", JobID: job.ID, SampleSeconds: 1}
	if err := writeCaptureInterval(r.dataDirectory, &legacy, spec, ComplexSigned8, nil, false, 0); err != nil {
		t.Fatal(err)
	}
	var failures int
	batch := surveyTargetBatch{Targets: []surveyTarget{{FrequencyHz: 144e6, Dwell: time.Millisecond}}, SampleRate: spec.SampleRateHz}
	r.mapperCapture = func(_ SDRDevice, _ CaptureSpec, _ time.Duration, _ <-chan struct{}) ([]byte, SampleFormat, error) {
		return []byte{1, 2, 3, 4}, ComplexSigned8, nil
	}
	for i := 1; i <= 3; i++ {
		run := &mapperRunContext{JobID: job.ID, Config: job.Config, NativeSchedule: true, ConsecutiveFailures: &failures}
		keepRunning := r.processSurveyBatch(make(chan struct{}), mapperSurveyProfile(job), device, batch, run)
		if keepRunning != (i < 3) || failures != i {
			t.Fatalf("detector failure %d: running=%t, consecutive failures=%d", i, keepRunning, failures)
		}
	}
	captures, bounded, err := readMapperCaptureTail(r.dataDirectory)
	if err != nil || bounded || len(captures) != 3 {
		t.Fatalf("journal could not read around old records: %d %t %v", len(captures), bounded, err)
	}
	for _, capture := range captures {
		if capture.Coverage.Outcome != "failed" || len(capture.Coverage.Channels) != 0 ||
			capture.Coverage.SampleCount != 2 || capture.Coverage.SampleTime != nil || capture.Error == "" {
			t.Fatalf("untrusted detector coverage: %+v", capture)
		}
	}
	now := time.Now()
	s := NewServer(r, fstest.MapFS{}, "127.0.0.1", 8073, "coverage-fixture")
	recorder := httptest.NewRecorder()
	path := fmt.Sprintf("/api/v2/coverage?job=%s&frequencyHz=144000000&start=%s&end=%s",
		job.ID, now.Add(-time.Minute).UTC().Format(time.RFC3339), now.Add(time.Minute).UTC().Format(time.RFC3339))
	request := httptest.NewRequest(http.MethodGet, path, nil)
	request.Header.Set("X-GP-SDR-Token", "coverage-fixture")
	s.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("coverage API returned %d: %s", recorder.Code, recorder.Body)
	}
}

func TestNativeMapperFFTMatchesBaseline(t *testing.T) {
	want := make([]complex128, detectorFFTSize)
	for i := range want {
		want[i] = complex(math.Sin(float64(i)*.817), math.Cos(float64(i)*.931))
	}
	got := append([]complex128(nil), want...)
	fftInPlace(want)
	detectorFFT.transform(got)
	for i := range want {
		if cmplx.Abs(got[i]-want[i]) > 1e-10 {
			t.Fatalf("FFT output differs at bin %d: got %v, want %v", i, got[i], want[i])
		}
	}
}

func BenchmarkNativeMapperFFT(b *testing.B) {
	source := make([]complex128, detectorFFTSize)
	for i := range source {
		source[i] = complex(math.Sin(float64(i)*.817), math.Cos(float64(i)*.931))
	}
	b.Run("baseline", func(b *testing.B) {
		buffer := make([]complex128, detectorFFTSize)
		for range b.N {
			copy(buffer, source)
			fftInPlace(buffer)
		}
	})
	b.Run("planned", func(b *testing.B) {
		buffer := make([]complex128, detectorFFTSize)
		for range b.N {
			copy(buffer, source)
			detectorFFT.transform(buffer)
		}
	})
}

func TestNativeMapperChannelListSharesWindowsAndTracksEveryEntry(t *testing.T) {
	t.Setenv("GPSDR_MAPPER_NATIVE_SCHEDULER", "1")
	r := mapperTestRuntime(t)
	job := nativeFixtureJob("simulator-0")
	job.Config.ConcurrentChannels = 0
	job.Config.Ranges = nil
	for i := 9; i >= 0; i-- {
		hz := 144e6 + float64(i)*12500
		job.Config.Ranges = append(job.Config.Ranges, MapperPlanRange{hz, hz, 12500})
	}
	job.Config.Ranges = append(job.Config.Ranges, MapperPlanRange{450e6, 450e6, 12500})
	preview, err := r.previewNativeMapperPlan(job)
	if err != nil || preview.Windows != 2 || preview.Targets != 11 || len(preview.Batches) != 11 {
		t.Fatalf("unexpected list plan %+v: %v", preview, err)
	}
	saved, err := r.SaveMapperJob(job)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.StartMapperJob(saved.ID); err != nil {
		t.Fatal(err)
	}
	result := waitForMapperJob(t, r, saved.ID, func(j MapperJob) bool { return j.Progress.PassesCompleted >= 1 })
	r.StopMapperJob(saved.ID)
	if len(result.Progress.RangeVisits) != 11 {
		t.Fatal("missing channel visits")
	}
	for i, visit := range result.Progress.RangeVisits {
		if visit.Passes < 1 || visit.LastBatchAt.IsZero() {
			t.Fatalf("channel %d never visited", i)
		}
	}
	hits, err := r.mapper.QueryRecords(MapperRecordQuery{State: "hits", JobID: saved.ID})
	if err != nil || hits.Matched != 1 || hits.Records[0].Hits == 0 {
		t.Fatalf("quiet checks leaked into detections: %d, %v", hits.Matched, err)
	}
}

func TestStationClipPreservesJobAndSiteScope(t *testing.T) {
	path := "saved.wav"
	s := EventStore{events: []TransmissionEvent{
		{ID: "match", MapperRecordKey: "site1", MapperJobID: "band", FrequencyHz: 145e6, AudioPath: &path},
		{ID: "different job", MapperRecordKey: "site1", MapperJobID: "other", FrequencyHz: 145e6, AudioPath: &path},
		{ID: "different site", MapperRecordKey: "site2", MapperJobID: "band", FrequencyHz: 145e6, AudioPath: &path},
	}}
	if got := s.latestMapperClip(145e6, "site1", "band"); got != "match" {
		t.Fatal(got)
	}
	if got := s.latestMapperClip(144e6, "site1", "band"); got != "" {
		t.Fatal(got)
	}
}
