package app

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func liveComputeFixture(t *testing.T, configure func(*testing.T, *Runtime, string), paused *atomic.Bool, generate http.HandlerFunc) *Runtime {
	t.Helper()
	home := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/guard/status":
			if paused != nil && paused.Load() {
				w.Write([]byte(`{"paused":true,"reason":"desktop active"}`))
				return
			}
			w.Write([]byte(`{"paused":false}`))
		case "/api/tags":
			w.Write([]byte(`{"models":[{"name":"fixture"}]}`))
		case "/api/generate":
			generate(w, req)
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(home.Close)
	r := recordingTestRuntime(t)
	r.localAI = NewLocalAIAnalyzer(r.dataDirectory)
	r.localAI.config = normalizeLocalAIConfig(LocalAIConfig{ComputeMode: "deferred", RemoteEndpoint: home.URL, RemoteModel: "fixture"})
	r.deepQueue = NewDeepAnalysisQueue(r.dataDirectory, r.localAI)
	if configure != nil {
		configure(t, r, home.URL)
	}
	return r
}

func startLiveAnalysisFixture(t *testing.T, r *Runtime, event TransmissionEvent) (chan struct{}, <-chan struct{}) {
	t.Helper()
	if !r.analysisWork.claim(event, "live") {
		t.Fatal("could not admit fixture")
	}
	event.AnalysisStatus, event.AnalysisPolicy = "running", "live"
	if err := r.Events.Append(event); err != nil {
		t.Fatal(err)
	}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		r.deepAnalyzeMapperEvent(stop, event, DecoderCandidate{}, false, nil, 0, CaptureSpec{}, false)
	}()
	return stop, done
}

func awaitLiveFixture(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for live analysis")
	}
}

func TestLiveModelTelemetryAndEvidenceSeparation(t *testing.T) {
	requested, release := make(chan struct{}), make(chan struct{})
	r := liveComputeFixture(t, nil, nil, func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		if strings.Contains(string(body), "private-fixture-path") {
			t.Error("model input included a local media path")
		}
		close(requested)
		select {
		case <-release:
			w.Write([]byte(computeFixture))
		case <-req.Context().Done():
		}
	})
	event := TransmissionEvent{ID: "live-success", FrequencyHz: 146e6, ProtocolName: ptr("Decoded fixture"), Modulation: "NFM",
		Analysis:        &SignalIntelligence{Engine: "DSP", Confidence: .7, EstimatedDeviationHz: 3000},
		DecoderMessages: []DecoderMessage{{Protocol: "Decoded fixture", Summary: "fixture payload"}},
		AudioPath:       ptr("private-fixture-path/audio.wav"), SignalDBFS: -47, NoiseDBFS: -70}
	stop, done := startLiveAnalysisFixture(t, r, event)
	defer close(stop)
	awaitLiveFixture(t, requested)
	batch := r.DeferredAnalysisStatus()
	local := r.LocalAIStatus()
	if batch.Running || batch.Completed != 0 || batch.Pending != 0 || len(batch.Active) != 0 ||
		len(batch.LiveAnalysis.Active) != 1 || len(local.LiveAnalysis.Active) != 1 ||
		local.LiveAnalysis.Active[0].Target != "home" || local.LiveAnalysis.Active[0].Stage != "requesting model" ||
		local.RemoteQueue.Pending != 0 {
		t.Fatalf("direct work missing or reported in the wrong scope: %+v %+v", batch, local.LiveAnalysis)
	}
	close(release)
	awaitLiveFixture(t, done)
	live := r.analysisWork.snapshot()
	got, _ := r.Events.Get(event.ID)
	if len(live.Active) != 0 || live.ModelSuccess != 1 || live.LatestSuccess == nil || live.LatestSuccess.Target != "home" ||
		got.AnalysisStatus != "complete" || got.ModelSuggestion == nil || got.ModelSuggestionAt == nil ||
		got.Analysis == nil || got.Analysis.EstimatedDeviationHz != 3000 || got.SignalDBFS != -47 ||
		got.Modulation != "NFM" || stringValue(got.ProtocolName) != "Decoded fixture" {
		t.Fatalf("suggestion or evidence commit incorrect: %+v %+v", live, got)
	}
	reopened, err := NewEventStore(filepath.Join(r.dataDirectory, "Data"))
	if err != nil {
		t.Fatal(err)
	}
	saved, _ := reopened.Get(event.ID)
	if saved.ModelSuggestion == nil || saved.AnalysisStatus != "complete" || saved.Analysis.Engine != "DSP" {
		t.Fatalf("suggestion and completion must survive reopen: %+v", saved)
	}
}

func TestLiveModelCancelAndBoundedAdmission(t *testing.T) {
	requested := make(chan struct{})
	r := liveComputeFixture(t, nil, nil, func(w http.ResponseWriter, req *http.Request) {
		io.Copy(io.Discard, req.Body)
		close(requested)
		select {
		case <-req.Context().Done():
		case <-time.After(4 * time.Second):
		}
	})
	event := TransmissionEvent{ID: "live-canceled", FrequencyHz: 146e6}
	stop, done := startLiveAnalysisFixture(t, r, event)
	awaitLiveFixture(t, requested)
	for i := 1; i < maxLiveAnalysis; i++ {
		sibling := TransmissionEvent{ID: NewID(), FrequencyHz: float64(i)}
		if !r.analysisWork.claim(sibling, "live") {
			t.Fatal("slot missing below limit")
		}
		defer func() {
			r.analysisWork.finishLive(sibling.ID, "", "")
			r.releaseAnalysis(sibling.ID)
		}()
	}
	if r.analysisWork.claim(TransmissionEvent{ID: "overflow"}, "live") {
		t.Fatal("live work admitted above the limit")
	}
	if r.analysisWork.claim(event, "stored") || r.analysisWork.claim(event, "retry") {
		t.Fatal("active event claimed twice")
	}
	close(stop)
	awaitLiveFixture(t, done)
	current, _ := r.Events.Get(event.ID)
	status := r.analysisWork.snapshot()
	if current.AnalysisStatus != "pending" || current.ModelSuggestion != nil || status.Canceled != 1 ||
		status.Overflow != 1 || len(r.deepQueue.List()) != 0 {
		t.Fatalf("cancellation did not preserve input or clear work: %+v %+v", current, status)
	}
}

func TestLiveModelDeferredRetrySurvivesRestart(t *testing.T) {
	var paused atomic.Bool
	var generated atomic.Int32
	paused.Store(true)
	r := liveComputeFixture(t, nil, &paused, func(w http.ResponseWriter, _ *http.Request) {
		generated.Add(1)
		w.Write([]byte(computeFixture))
	})
	audio := filepath.Join(r.dataDirectory, "fixture.wav")
	if err := WriteMonoWAV(audio, []int16{1, 2, 3, 4}, 8000); err != nil {
		t.Fatal(err)
	}
	event := TransmissionEvent{ID: "live-deferred", FrequencyHz: 146e6, AudioPath: &audio}
	stop, done := startLiveAnalysisFixture(t, r, event)
	defer close(stop)
	awaitLiveFixture(t, done)
	waiting, _ := r.Events.Get(event.ID)
	status := r.analysisWork.snapshot()
	if waiting.AnalysisStatus != waitingForModel || status.Deferred != 1 || len(status.Active) != 0 ||
		status.LatestDeferred == nil || !strings.Contains(status.LatestDeferred.Note, "desktop active") ||
		r.deepQueue.summary().Pending != 1 || generated.Load() != 0 || !r.Events.protectedMedia()[audio] {
		t.Fatalf("paused PC did not persist and pin saved work: %+v %+v", waiting, status)
	}

	// Simulate interruption after the queue append and before the waiting
	// status commit. Startup media recovery sees the older running state.
	if err := r.Events.UpdateAnalysisStatus(event.ID, "running", ""); err != nil {
		t.Fatal(err)
	}
	events, err := NewEventStore(filepath.Join(r.dataDirectory, "Data"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := events.ReconcileMedia(r.dataDirectory); err != nil {
		t.Fatal(err)
	}
	reopened := &Runtime{Events: events, localAI: r.localAI, deepQueue: NewDeepAnalysisQueue(r.dataDirectory, r.localAI)}
	if err := reopened.recoverQueuedLiveAnalysis(); err != nil {
		t.Fatal(err)
	}
	if len(reopened.pendingStoredAnalysis("")) != 0 {
		t.Fatal("durable model retry reentered stored batch")
	}
	jobs := reopened.ProcessDeepAnalysis(context.Background(), 1)
	if jobs[0].Status != "retry" || jobs[0].NextAttemptAt == nil || generated.Load() != 0 {
		t.Fatalf("paused PC did not enter retry backoff: %+v", jobs)
	}
	paused.Store(false)
	past := time.Now().Add(-time.Minute)
	reopened.deepQueue.mu.Lock()
	reopened.deepQueue.jobs[0].NextAttemptAt = &past
	reopened.deepQueue.mu.Unlock()
	jobs = reopened.ProcessDeepAnalysis(context.Background(), 1)
	saved, _ := events.Get(event.ID)
	if !jobs[0].ResultApplied || saved.AnalysisStatus != "complete" || saved.ModelSuggestion == nil ||
		generated.Load() != 1 || reopened.analysisWork.snapshot().ModelSuccess != 0 {
		t.Fatalf("retry completion missing or counted as direct: %+v %+v", jobs, saved)
	}

	// Repeat the application after losing the queue's acknowledgement.
	sizeBefore, err := os.Stat(events.updatesPath())
	if err != nil {
		t.Fatal(err)
	}
	reopened.deepQueue.mu.Lock()
	reopened.deepQueue.jobs[0].ResultApplied = false
	err = reopened.deepQueue.saveLocked()
	reopened.deepQueue.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	jobs = reopened.ProcessDeepAnalysis(context.Background(), 1)
	sizeAfter, err := os.Stat(events.updatesPath())
	if err != nil || sizeAfter.Size() != sizeBefore.Size() || !jobs[0].ResultApplied || generated.Load() != 1 {
		t.Fatalf("replay duplicated a committed result: %+v %v", jobs, err)
	}
}

func TestLiveModelFailureAndOrphanReconciliation(t *testing.T) {
	var calls atomic.Int32
	requested, release := make(chan struct{}), make(chan struct{})
	r := liveComputeFixture(t, func(t *testing.T, r *Runtime, _ string) {
		// Fail to persist the retry after a genuine failed model request.
		r.deepQueue.path = t.TempDir()
	}, nil, func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		close(requested)
		select {
		case <-release:
			http.Error(w, "fixture failure", http.StatusServiceUnavailable)
		case <-req.Context().Done():
		}
	})
	event := TransmissionEvent{ID: "orphan", FrequencyHz: 146e6}
	stop, done := startLiveAnalysisFixture(t, r, event)
	defer close(stop)
	awaitLiveFixture(t, requested)

	// Recovery may see an old marker for an event now actively owned.
	r.analysisWork.mu.Lock()
	r.analysisWork.stale = map[string]struct{}{event.ID: {}}
	r.analysisWork.mu.Unlock()
	r.reconcileOrphanedAnalysis()
	if current, _ := r.Events.Get(event.ID); current.AnalysisStatus != "running" {
		t.Fatal("recovery requeued genuinely active work")
	}

	// Make only the final status commit fail while the request is running.
	if err := os.Mkdir(r.Events.updatesPath(), 0700); err != nil {
		t.Fatal(err)
	}
	close(release)
	awaitLiveFixture(t, done)
	failed := r.analysisWork.snapshot()
	if failed.Failed != 1 || failed.LatestFailure == nil || len(failed.Active) != 0 ||
		!strings.Contains(failed.LatestFailure.Note, "analysis storage") || calls.Load() != 1 {
		t.Fatalf("failed request not visible: %+v", failed)
	}
	if err := os.Remove(r.Events.updatesPath()); err != nil {
		t.Fatal(err)
	}
	r.reconcileOrphanedAnalysis()
	event, _ = r.Events.Get(event.ID)
	if event.AnalysisStatus != "pending" || calls.Load() != 1 {
		t.Fatalf("final status did not reconcile without inference: %+v", event)
	}
}

func TestLiveModelUnreachablePCQueuesWithoutFallback(t *testing.T) {
	offline := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	endpoint := offline.URL
	offline.Close()
	var fallbackCalls atomic.Int32
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/api/generate" {
			fallbackCalls.Add(1)
		}
		w.Write([]byte(computeFixture))
	}))
	defer local.Close()
	r := recordingTestRuntime(t)
	r.localAI = NewLocalAIAnalyzer(r.dataDirectory)
	r.localAI.config = normalizeLocalAIConfig(LocalAIConfig{ComputeMode: "deferred", RemoteEndpoint: endpoint, RemoteModel: "fixture", Endpoint: local.URL, Model: "local-fixture"})
	r.deepQueue = NewDeepAnalysisQueue(r.dataDirectory, r.localAI)
	event := TransmissionEvent{ID: "pc-offline", FrequencyHz: 146e6}
	stop, done := startLiveAnalysisFixture(t, r, event)
	defer close(stop)
	awaitLiveFixture(t, done)
	status := r.LocalAIStatus()
	if status.ComputeTarget != "waiting" || status.Home.State != "offline" || status.LiveAnalysis.Deferred != 1 ||
		status.RemoteQueue.Pending != 1 || fallbackCalls.Load() != 0 {
		t.Fatalf("home-only work fell back or was lost: %+v", status)
	}
}

func TestStoredAnalysisClearsCompletedRetentionStage(t *testing.T) {
	r := recordingTestRuntime(t)
	audio := filepath.Join(r.dataDirectory, "fixture.wav")
	if err := WriteMonoWAV(audio, []int16{1, 2, 3, 4}, 8000); err != nil {
		t.Fatal(err)
	}
	spec := CaptureSpec{SampleRateHz: 250_000, CenterFrequencyHz: 146_000_000}
	iq, err := writeIQEvidence(r.dataDirectory, 146e6, spec, ComplexSigned8, []byte{1, 2, 3, 4})
	if err != nil {
		t.Fatal(err)
	}
	event := TransmissionEvent{ID: "stored-retention", FrequencyHz: 146e6, AudioPath: &audio, IQPath: &iq,
		AnalysisStatus: "pending", IQRetentionPolicy: "quarantine", SignalDBFS: -75, NoiseDBFS: -77}
	if err := r.Events.Append(event); err != nil {
		t.Fatal(err)
	}
	r.processDeferredGroup([]TransmissionEvent{event}, make(chan struct{}))
	status := r.DeferredAnalysisStatus()
	current, _ := r.Events.Get(event.ID)
	if current.AnalysisStatus != "complete" || status.Completed != 1 || len(status.Active) != 0 || status.Current != nil ||
		len(status.LiveAnalysis.Active) != 0 || status.LiveAnalysis.ModelSuccess != 0 {
		t.Fatalf("stored retention still appears active: %+v %+v", status, current)
	}
}

func TestHistoricalModelAnalysisLoadsAsSuggestion(t *testing.T) {
	r := recordingTestRuntime(t)
	event := TransmissionEvent{ID: "legacy-model", Modulation: "NFM", SignalDBFS: -62, Analysis: &SignalIntelligence{Engine: "GP-SDR home model · legacy", Summary: "Legacy suggestion"}}
	if err := r.Events.Append(event); err != nil {
		t.Fatal(err)
	}
	events, err := NewEventStore(filepath.Join(r.dataDirectory, "Data"))
	if err != nil {
		t.Fatal(err)
	}
	saved, _ := events.Get(event.ID)
	if saved.ModelSuggestion == nil || saved.ModelSuggestion.Summary != "Legacy suggestion" ||
		saved.Analysis != nil || saved.Modulation != "NFM" || saved.SignalDBFS != -62 {
		t.Fatalf("historical suggestion lost or presented as measurement: %+v", saved)
	}
}
