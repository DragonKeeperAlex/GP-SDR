package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
)

func TestGroup4CompleteSearchPagingAndDecodeFilter(t *testing.T) {
	m := &MapperManager{records: map[string]MapperFrequencyRecord{}, jobs: map[string]MapperJob{}}
	for i := 0; i < 6100; i++ {
		key := fmt.Sprint(i)
		m.records[key] = MapperFrequencyRecord{FrequencyHz: 100e6 + float64(i)*12500, Name: fmt.Sprint("row", i), LastSeen: time.Unix(int64(i), 0)}
	}
	old := m.records["0"]
	old.Name = "oldest needle"
	m.records["0"] = old
	candidate := m.records["1"]
	candidate.CandidateDecoder = "dsd-fme"
	candidate.DetectionStatus = "candidate"
	m.records["1"] = candidate
	confirmed := m.records["2"]
	confirmed.DetectionStatus = "confirmed"
	confirmed.IdentificationVerified = true
	m.records["2"] = confirmed
	page, err := m.QueryRecords(MapperRecordQuery{Search: "oldest needle"})
	if err != nil || page.Total != 6100 || page.Matched != 1 || page.Records[0].ID != "0" {
		t.Fatal("search was capped before filtering", page, err)
	}
	page, err = m.QueryRecords(MapperRecordQuery{State: "decoded"})
	if err != nil || page.Matched != 1 || page.Records[0].ID != "2" {
		t.Fatal("candidate passed successful-decode filter", page, err)
	}
	first, _ := m.QueryRecords(MapperRecordQuery{Sort: "frequency", Limit: 100})
	next, _ := m.QueryRecords(MapperRecordQuery{Sort: "frequency", Limit: 100, Offset: *first.NextOffset, Revision: first.Revision})
	if len(next.Records) != 100 || first.Records[99].ID == next.Records[0].ID {
		t.Fatal("paging repeated/dropped a boundary")
	}
	m.Observe(200e6, false, -90, -95, "", "", "", "")
	if _, err = m.QueryRecords(MapperRecordQuery{Revision: first.Revision + 1}); err != nil {
		t.Fatal("current revision unexpectedly rejected", err)
	}
	if _, err = m.QueryRecords(MapperRecordQuery{Revision: 999}); err == nil {
		t.Fatal("stale paging revision accepted")
	}
	server := NewServer(&Runtime{mapper: m}, fstest.MapFS{}, "127.0.0.1", 8073, "fixture")
	request := httptest.NewRequest("GET", "/api/mapper/records?q=oldest+needle&limit=100", nil)
	request.Header.Set("X-GP-SDR-Token", "fixture")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != 200 || !strings.Contains(response.Body.String(), "oldest needle") {
		t.Fatal("HTTP search not wired", response.Code, response.Body.String())
	}
}
func TestGroup4ScopedJournalRestartAndQuietChecks(t *testing.T) {
	root := t.TempDir()
	if e := os.MkdirAll(filepath.Join(root, "Data"), 0700); e != nil {
		t.Fatal(e)
	}
	original := MapperFrequencyRecord{FrequencyHz: 145e6, Name: "Historical aggregate", Checks: 4, Hits: 2, Location: &ObservationLocation{Latitude: 1, Longitude: 2}}
	legacy, _ := json.Marshal(map[string]MapperFrequencyRecord{"145000000": original})
	path := filepath.Join(root, "Data", "mapper-records.json")
	os.WriteFile(path, legacy, 0600)
	m := NewMapperManager(root, nil)
	m.persistRecords()
	read, _ := os.ReadFile(path)
	if !bytes.Equal(read, legacy) {
		t.Fatal("idle migration changed historical snapshot")
	}
	a := MapperConfig{IncludeLocation: true, Latitude: ptr(37.701234), Longitude: ptr(-121.761234), LocationPrecision: "approximate", LocationLabel: "A", SystemID: "system-a", SiteID: "site-1"}
	b := a
	b.Latitude = ptr(34.05222)
	b.Longitude = ptr(-118.24333)
	b.LocationLabel = "B"
	b.SystemID = "system-b"
	m.ObserveJob("a", "radio", a, 145e6, true, -30, -80, "NFM", "", "Site A", "")
	m.ObserveJob("b", "radio", b, 145e6, false, -90, -95, "NFM", "", "", "")
	keyA, keyB := mapperScopeKey(145e6, a), mapperScopeKey(145e6, b)
	if keyA == keyB || len(m.records) != 3 {
		t.Fatal("areas merged")
	}
	m.SetTranscript(145e6, "only A", keyA)
	if m.records[keyA].LastTranscript != "only A" || m.records[keyB].LastTranscript != "" || m.records[keyB].Checks != 1 || m.records[keyB].Hits != 0 {
		t.Fatal("scope or quiet denominator lost")
	}
	if m.records["145000000"].Name != original.Name || m.records["145000000"].Checks != 4 {
		t.Fatal("legacy history replaced")
	}
	m.persistRecords()
	before, _ := os.Stat(path)
	m.persistRecords()
	after, _ := os.Stat(path)
	if before.ModTime() != after.ModTime() {
		t.Fatal("unchanged snapshot rewritten")
	}
	m.ObserveJob("a", "radio", a, 145e6, false, -95, -96, "NFM", "", "", "") // journaled beyond checkpoint
	reloaded := NewMapperManager(root, nil)
	if reloaded.records[keyA].Checks != 2 || reloaded.records[keyA].LastTranscript != "only A" {
		t.Fatal("journal restart lost checks or checkpoint metadata")
	}
	reloaded.persistRecords()
	again := NewMapperManager(root, nil)
	if again.records[keyA].Checks != 2 {
		t.Fatal("replayed observations twice")
	}
	raw, _ := os.ReadFile(m.observationsPath)
	if strings.Contains(string(raw), "37.701234") || strings.Contains(string(raw), "121.761234") {
		t.Fatal("journal bypassed location precision")
	}
	reloaded.ClearRecords()
	if len(NewMapperManager(root, nil).records) != 0 {
		t.Fatal("clear resurrected journaled records")
	}
	reloaded.ObserveJob("b", "radio", b, 145e6, false, -90, -95, "NFM", "", "", "")
	reloaded.persistRecords()
	last := NewMapperManager(root, nil)
	if len(last.records) != 1 || last.records[keyB].Checks != 1 {
		t.Fatal("post-clear checkpoint replay duplicated old history")
	}
	// A corrupt tail is preserved and blocks new admission rather than being overwritten.
	f, _ := os.OpenFile(m.observationsPath, os.O_APPEND|os.O_WRONLY, 0600)
	f.Write([]byte("broken tail"))
	f.Close()
	bad := NewMapperManager(root, nil)
	beforeRaw, _ := os.ReadFile(m.observationsPath)
	bad.Observe(300e6, true, -20, -80, "AM", "", "", "")
	bad.persistRecords()
	afterRaw, _ := os.ReadFile(m.observationsPath)
	if bad.recoveryError() == nil || !bytes.Equal(beforeRaw, afterRaw) {
		t.Fatal("corrupt raw journal was overwritten")
	}
}
func TestGroup4RFScoreUsesOnlyReviewedIndependentSources(t *testing.T) {
	sample := func(id, label string, x float64) ConfirmedSignalSample {
		return ConfirmedSignalSample{ID: id, EventID: id, Modulation: label, ReviewStatus: "confirmed", RFFeatures: []float64{x, 0, 0, 0, 0, 0, 0}}
	}
	samples := []ConfirmedSignalSample{sample("a1", "A", 0), sample("a2", "A", 10), sample("b1", "B", 6), sample("b2", "B", 7)}
	excluded := sample("excluded", "A", math.NaN())
	unreviewed := sample("unreviewed", "B", 8)
	unreviewed.ReviewStatus = ""
	report, err := trainRFClassifier(append(samples, excluded, unreviewed))
	if err != nil || report.Samples != 4 || report.HeldOutCount != 4 || report.Correct != 1 || report.Accuracy != .25 || report.Abstained != 1 || report.Excluded != 2 {
		t.Fatal("independent hand-calculated score differs", report, err)
	}
	samples[0].EventID = "shared"
	samples[1].EventID = "shared"
	grouped, _ := trainRFClassifier(samples)
	if grouped.Correct > report.Correct {
		t.Fatal("same source leaked into validation")
	}
	singleton := sample("c1", "C", 30)
	withSingleton, _ := trainRFClassifier(append(samples, singleton))
	if withSingleton.HeldOutCount != 5 {
		t.Fatal("singleton silently omitted from denominator")
	}
	if _, err = trainRFClassifier([]ConfirmedSignalSample{unreviewed, excluded}); err == nil {
		t.Fatal("unreviewed/nonfinite samples trained a model")
	}
}
func TestGroup4HomeGuardFailsClosedAndRefreshesAtAdmission(t *testing.T) {
	var guardBad atomic.Bool
	var generations atomic.Int32
	home := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/guard/status":
			if guardBad.Load() {
				http.NotFound(w, r)
				return
			}
			w.Write([]byte(`{"paused":false}`))
		case "/api/tags":
			w.Write([]byte(`{"models":[{"name":"home"}]}`))
		default:
			generations.Add(1)
			w.Write([]byte(computeFixture))
		}
	}))
	defer home.Close()
	a := NewLocalAIAnalyzer(t.TempDir())
	cfg := normalizeLocalAIConfig(LocalAIConfig{ComputeMode: "deferred", RemoteEndpoint: home.URL, RemoteModel: "home"})
	if s := a.homeCompute(context.Background(), cfg); !s.Available {
		t.Fatal("guarded fixture unavailable", s)
	}
	guardBad.Store(true)
	if _, err := a.analyzePreferred(context.Background(), TransmissionEvent{ID: "saved"}, cfg); err == nil || generations.Load() != 0 {
		t.Fatal("cached readiness bypassed missing guard")
	}
	if s := a.homeCompute(context.Background(), cfg, true); s.State != "unguarded" || s.Available {
		t.Fatal("missing guard was ready", s)
	}
	q := NewDeepAnalysisQueue(t.TempDir(), a)
	q.Enqueue(TransmissionEvent{ID: "queued"})
	q.Process(context.Background(), LocalAIConfig{RemoteEnabled: true, RemoteEndpoint: home.URL, RemoteModel: "home"}, 1)
	if q.List()[0].Status != "retry" || generations.Load() != 0 {
		t.Fatal("legacy queue bypassed guard")
	}
}
func TestGroup4ImageArtifactSurvivesTemporaryCleanupAndRestart(t *testing.T) {
	root := t.TempDir()
	store, err := NewEventStore(filepath.Join(root, "Data"))
	if err != nil {
		t.Fatal(err)
	}
	var encoded bytes.Buffer
	png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 4, 4)))
	fixture := filepath.Join(t.TempDir(), "expected.png")
	os.WriteFile(fixture, encoded.Bytes(), 0600)
	decoder := filepath.Join(t.TempDir(), "headless-fixture")
	os.WriteFile(decoder, []byte("#!/bin/sh\ncp '"+fixture+"' \"$3\"\n"), 0700)
	messages, err := runImageAudioDecoder(context.Background(), decoder, "sstv", make([]int16, 480), 48000, "-o")
	if err != nil || len(messages) != 1 {
		t.Fatal("fixture decode bridge failed", err)
	}
	temporary := messages[0].ArtifactPath
	if err = store.Append(TransmissionEvent{ID: "image-event", DecoderMessages: messages}); err != nil {
		t.Fatal(err)
	}
	os.Remove(temporary)
	reloaded, err := NewEventStore(filepath.Join(root, "Data"))
	if err != nil {
		t.Fatal(err)
	}
	event, ok := reloaded.Get("image-event")
	if !ok || !strings.Contains(event.DecoderMessages[0].ArtifactPath, filepath.Join(root, "Images")) {
		t.Fatal("image not durable")
	}
	server := NewServer(&Runtime{Events: reloaded, dataDirectory: root}, fstest.MapFS{}, "127.0.0.1", 8073, "fixture")
	request := httptest.NewRequest("GET", "/api/images?id=image-event&index=0", nil)
	request.Header.Set("X-GP-SDR-Token", "fixture")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != 200 || checkedPNG(response.Body.Bytes()) != nil {
		t.Fatal("saved image cannot be reviewed", response.Code)
	}
	os.WriteFile(decoder, []byte("#!/bin/sh\nprintf 'not a PNG' > \"$3\"\n"), 0700)
	if _, err = runImageAudioDecoder(context.Background(), decoder, "sstv", make([]int16, 480), 48000, "-o"); err == nil {
		t.Fatal("negative output was declared a decoded image")
	}
	for _, executable := range []string{"qsstv", "QSSTV.exe"} {
		if _, err = runImageAudioDecoder(context.Background(), filepath.Join(filepath.Dir(decoder), executable), "sstv", make([]int16, 480), 48000, "-o"); err == nil || !strings.Contains(err.Error(), "interactive desktop") {
			t.Fatalf("headless QSSTV readiness overstated for %s: %v", executable, err)
		}
	}
}
func TestGroup4ScheduledPhasesClockRestartAndReservation(t *testing.T) {
	r := group3Runtime(t)
	var ticks atomic.Int64
	r.mapperNow = func() time.Time { return time.Unix(1000+ticks.Add(1), 0) }
	cfg := MapperConfig{Mode: "discovery", DeviceID: "simulator-0", StartHz: 145e6, EndHz: 145e6, StepHz: 12500, DwellMilliseconds: 100, ScheduleEnabled: true, DiscoveryDurationSeconds: 5, IdentifyDurationSeconds: 5, IdentifyMinimumHits: 1, DecipherListenSeconds: 5, ScheduleRepeat: false, AnalysisPolicy: "manual"}
	job, err := r.mapper.SaveJob(MapperJob{Name: "clocked schedule", Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.StartMapperJob(job.ID); err != nil {
		t.Fatal(err)
	}
	r.mu.RLock()
	handle := r.mapperJobs[job.ID]
	r.mu.RUnlock()
	if handle == nil {
		t.Fatal("missing live schedule")
	}
	if err = r.Tune(TunerRequest{DeviceID: "simulator-0", FrequencyHz: 145e6, Mode: "am"}); err == nil {
		t.Fatal("overlapping workflow bypassed scheduled receiver lease")
	}
	select {
	case <-handle.done:
	case <-time.After(6 * time.Second):
		r.StopAllMapperJobs()
		t.Fatal("clocked schedule failed to end")
	}
	records := r.mapper.RecordSnapshot()
	if len(records) != 1 || records[0].DiscoveryChecks == 0 || records[0].IdentifyChecks == 0 || !r.receiverOwnership.idle() {
		t.Fatal("schedule skipped a phase or leaked ownership", records)
	}
	job, _ = r.mapper.Job(job.ID)
	job.State = "running"
	job.Progress.Running = true
	r.mapper.jobs[job.ID] = job
	r.mapper.persistJobs()
	reloaded := NewMapperManager(r.dataDirectory, nil)
	saved, _ := reloaded.Job(job.ID)
	if saved.State != "idle" || saved.Progress.Running || !strings.Contains(saved.LastError, "Interrupted") || !saved.Config.ScheduleEnabled {
		t.Fatal("restart resumed fictitious scheduled work", saved)
	}
}

func TestGroup4ConcurrentSearchCheckpointAndObservation(t *testing.T) {
	m := NewMapperManager(t.TempDir(), nil)
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			m.Observe(145e6+float64(i%5)*12500, i%2 == 0, -40, -80, "NFM", "", "fixture", "")
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			m.Status(false)
			if _, err := m.QueryRecords(MapperRecordQuery{Limit: 10}); err != nil {
				t.Error(err)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 15; i++ {
			m.persistRecords()
		}
	}()
	wg.Wait()
	m.persistRecords()
	reloaded := NewMapperManager(filepath.Dir(filepath.Dir(m.recordsPath)), nil)
	total := 0
	for _, r := range reloaded.RecordSnapshot() {
		total += r.Checks
	}
	if total != 100 {
		t.Fatal("concurrent checkpoint lost observations", total)
	}
}
func TestGroup4ReceiverLossStopsWithoutClaimingQuietAndCanBeReassigned(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for i := 0; i < 3; i++ {
			c, e := listener.Accept()
			if e != nil {
				return
			}
			c.Close()
		}
	}()
	r := group3Runtime(t)
	r.demo = false
	d := SDRDevice{ID: "broken-loopback-fixture", Name: "owned EOF fixture", Kind: "RTL-TCP", Host: "127.0.0.1", Port: listener.Addr().(*net.TCPAddr).Port, Connected: true, Available: true, SampleRateLimit: ptr(225000.0)}
	r.devices = []SDRDevice{d}
	job, err := r.mapper.SaveJob(MapperJob{Name: "receiver loss fixture", Config: MapperConfig{Mode: "discovery", DeviceID: d.ID, StartHz: 145e6, EndHz: 145e6, StepHz: 12500, DwellMilliseconds: 100, SampleRateHz: 0, AnalysisPolicy: "manual"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.StartMapperJob(job.ID); err != nil {
		t.Fatal(err)
	}
	r.mu.RLock()
	handle := r.mapperJobs[job.ID]
	r.mu.RUnlock()
	select {
	case <-handle.done:
	case <-time.After(5 * time.Second):
		r.StopAllMapperJobs()
		t.Fatal("receiver failure retried indefinitely")
	}
	failed, _ := r.mapper.Job(job.ID)
	if failed.State != "error" || !strings.Contains(failed.LastError, "three captures") || !r.receiverOwnership.idle() || len(r.mapper.RecordSnapshot()) != 0 {
		t.Fatal("receiver loss was falsely quiet/successful or leaked its lease", failed)
	}
	r.demo = true
	r.devices = []SDRDevice{{ID: "simulator-0", Name: "Synthetic receiver", Kind: "Simulator", Connected: true, Available: true}}
	job.Config.DeviceID = "simulator-0"
	job, err = r.mapper.SaveJob(job)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.StartMapperJob(job.ID); err != nil {
		t.Fatal("reassignment to an eligible receiver failed", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(r.mapper.RecordSnapshot()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	r.StopAllMapperJobs()
	if len(r.mapper.RecordSnapshot()) == 0 || !r.receiverOwnership.idle() {
		t.Fatal("replacement receiver did not collect/release")
	}
}

func TestGroup4RawObservationAdmissionNeverDeletesHistory(t *testing.T) {
	m := NewMapperManager(t.TempDir(), nil)
	m.Observe(145e6, true, -30, -80, "AM", "", "fixture", "")
	before, _ := os.ReadFile(m.observationsPath)
	m.observationLimitBytes = int64(len(before))
	m.Observe(146e6, true, -30, -80, "AM", "", "new", "")
	after, _ := os.ReadFile(m.observationsPath)
	if !bytes.Equal(before, after) || len(m.records) != 1 || m.recoveryError() == nil {
		t.Fatal("raw observation quota deleted data or falsely admitted a check")
	}
}

func TestGroup4JournalSequenceSurvivesClockReversalAndAheadJobCheckpoint(t *testing.T) {
	root := t.TempDir()
	m := NewMapperManager(root, nil)
	m.jobs["job"] = MapperJob{ID: "job"}
	m.ObserveJob("job", "radio", MapperConfig{}, 145e6, true, -30, -80, "NFM", "", "first", "")
	m.persistRecords()
	ob := MapperObservation{Sequence: 2, SchemaVersion: 2, RecordID: "145000000", At: time.Now().Add(-24 * time.Hour), JobID: "job", FrequencyHz: 145e6, SignalDBFS: -90, NoiseDBFS: -95}
	m.mu.Lock()
	err := m.appendObservationLocked(ob)
	if err == nil {
		m.applyObservationLocked(ob)
	}
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	m.persistJobs() // job checkpoint can reach disk before record checkpoint
	reloaded := NewMapperManager(root, nil)
	if reloaded.recoveryError() != nil || reloaded.records["145000000"].Checks != 2 || reloaded.jobs["job"].Progress.ChecksCompleted != 2 {
		t.Fatalf("sequence recovery failed: records=%+v jobs=%+v error=%v", reloaded.records, reloaded.jobs, reloaded.recoveryError())
	}
	reloaded.persistRecords()
	twice := NewMapperManager(root, nil)
	if twice.records["145000000"].Checks != 2 || twice.jobs["job"].Progress.ChecksCompleted != 2 {
		t.Fatal("recovery duplicated observations or job counters")
	}
}

func TestGroup4UploadProgressKeepsSameFrequencyScopesSeparate(t *testing.T) {
	m := NewMapperManager(t.TempDir(), nil)
	now := time.Now()
	m.finishUpload([]MapperFrequencyRecord{{ID: "145000000@site-a", FrequencyHz: 145e6, LastSeen: now}, {ID: "145000000@site-b", FrequencyHz: 145e6, LastSeen: now.Add(time.Second)}}, nil)
	if len(m.lastSeen) != 2 || !m.lastSeen["145000000@site-a"].Equal(now) || !m.lastSeen["145000000@site-b"].Equal(now.Add(time.Second)) {
		t.Fatal("upload tracking merged scopes", m.lastSeen)
	}
}

func TestGroup4HistoricalFrameReconciliationDoesNotDirtyIdenticalSnapshot(t *testing.T) {
	root := t.TempDir()
	events, err := NewEventStore(filepath.Join(root, "Data"))
	if err != nil {
		t.Fatal(err)
	}
	for i, summary := range []string{"first valid frame", "newest valid frame"} {
		err = events.Append(TransmissionEvent{ID: fmt.Sprint(i), FrequencyHz: 433920000, RequestedDecoder: "rtl-433", DecoderMessages: []DecoderMessage{{Protocol: "Sensor", Summary: summary, Confidence: .99}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	records := map[string]MapperFrequencyRecord{"433920000": {FrequencyHz: 433920000, Checks: 3, Hits: 2}}
	if reconcileMapperDecoderFrames(records, events) != 1 {
		t.Fatal("initial reconciliation not counted")
	}
	data, _ := json.Marshal(records)
	os.WriteFile(filepath.Join(root, "Data", "mapper-records.json"), data, 0600)
	reloaded := NewMapperManager(root, events)
	reloaded.persistRecords()
	after, _ := os.ReadFile(filepath.Join(root, "Data", "mapper-records.json"))
	if !bytes.Equal(data, after) || reconcileMapperDecoderFrames(reloaded.records, events) != 0 {
		t.Fatal("identical historical evidence rewrote snapshot")
	}
}

func TestGroup4ArchivedJournalResumesBeyondCheckpointSequence(t *testing.T) {
	root := t.TempDir()
	m := NewMapperManager(root, nil)
	m.jobs["job"] = MapperJob{ID: "job"}
	for i := 0; i < 3; i++ {
		m.ObserveJob("job", "radio", MapperConfig{}, 145e6, true, -30, -80, "NFM", "", "", "")
	}
	m.persistRecords()
	m.persistJobs()
	if err := os.Rename(m.observationsPath, m.observationsPath+".archived"); err != nil {
		t.Fatal(err)
	}
	resumed := NewMapperManager(root, nil)
	resumed.ObserveJob("job", "radio", MapperConfig{}, 145e6, false, -90, -95, "NFM", "", "", "")
	if resumed.records["145000000"].LastObservationSequence != 4 || resumed.jobs["job"].Progress.ChecksCompleted != 4 {
		t.Fatal("archived journal reset sequence or skipped job progress")
	}
	resumed.persistRecords()
	resumed.persistJobs()
	again := NewMapperManager(root, nil)
	if again.records["145000000"].Checks != 4 || again.jobs["job"].Progress.ChecksCompleted != 4 {
		t.Fatal("archived journal resume did not survive restart")
	}
}
func TestGroup4OversizedRawEntryIsNeverAdmittedBeyondReplayLimit(t *testing.T) {
	m := NewMapperManager(t.TempDir(), nil)
	m.Observe(145e6, true, -30, -80, "NFM", "", "", strings.Repeat("x", 1<<20))
	if len(m.records) != 0 || m.recoveryError() == nil {
		t.Fatal("oversized unreplayable observation admitted")
	}
	if _, err := os.Stat(m.observationsPath); !os.IsNotExist(err) {
		t.Fatal("oversized entry wrote to journal")
	}
}

func TestGroup4RFHoldoutConnectsPartiallyPopulatedSourceAliases(t *testing.T) {
	samples := []ConfirmedSignalSample{
		{ID: "a", IQPath: "iq-a", AudioPath: "shared-audio", Modulation: "A", ReviewStatus: "confirmed", RFFeatures: []float64{1, 0, 0, 0, 0, 0, 0}},
		{ID: "b", AudioPath: "shared-audio", EventID: "shared-event", Modulation: "A", ReviewStatus: "confirmed", RFFeatures: []float64{1, 0, 0, 0, 0, 0, 0}},
		{ID: "c", EventID: "shared-event", Modulation: "A", ReviewStatus: "confirmed", RFFeatures: []float64{1, 0, 0, 0, 0, 0, 0}},
		{ID: "d", EventID: "independent", Modulation: "B", ReviewStatus: "confirmed", RFFeatures: []float64{10, 0, 0, 0, 0, 0, 0}},
	}
	report, err := trainRFClassifier(samples)
	// Holding out any A removes all three aliases, leaving only B; the B
	// holdout leaves only A. The independent score must therefore be 0/4.
	if err != nil || report.Correct != 0 || report.HeldOutCount != 4 || report.Accuracy != 0 {
		t.Fatal("source aliases leaked into held-out training", report, err)
	}
}
