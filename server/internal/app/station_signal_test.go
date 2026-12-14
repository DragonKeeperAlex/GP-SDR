package app

import (
	"os"
	"testing"
	"time"
)

// Exercise the same short discovery batch used by the station. Optional home
// analysis sends only metadata from the generated tone in a temporary store.
func TestStationSyntheticCapture(t *testing.T) {
	device, batch, format, data := mapperDutyFixture(t, 128, 8_000_000, 1, 250*time.Millisecond)
	r := newMapperDutyRuntime(t, format, data)
	endpoint := os.Getenv("GPSDR_REMOTE_AI_TEST_ENDPOINT")
	model := os.Getenv("GPSDR_REMOTE_AI_TEST_MODEL")
	if endpoint != "" && model != "" {
		if err := validateLocalAIEndpoint(endpoint); err != nil {
			t.Fatal(err)
		}
		r.localAI = NewLocalAIAnalyzer(r.dataDirectory)
		r.localAI.config = normalizeLocalAIConfig(LocalAIConfig{ComputeMode: "deferred", RemoteEndpoint: endpoint, RemoteModel: model, ContextLength: 4096})
		r.deepQueue = NewDeepAnalysisQueue(r.dataDirectory, r.localAI)
	}
	job := MapperJob{ID: "synthetic", Config: MapperConfig{Mode: "discovery", AnalysisPolicy: "live", CapturePolicy: "channel", RejectedIQPolicy: "quarantine", Ranges: []MapperPlanRange{{batch.Targets[0].FrequencyHz, batch.Targets[127].FrequencyHz, 25000}}}}
	run := &mapperRunContext{JobID: job.ID, Config: job.Config, NativeSchedule: true, ReceiverSession: "offline"}
	start := time.Now()
	if !r.processSurveyBatch(nil, mapperSurveyProfile(job), device, batch, run) {
		t.Fatal(run.Failure)
	}
	elapsed := time.Since(start)
	if len(run.Capture.Coverage.Channels) != 128 || run.Capture.Coverage.Outcome != "evaluated" {
		t.Fatal("incomplete batch")
	}
	events := r.Events.Recent(10)
	if len(events) != 1 || events[0].FrequencyHz != batch.Targets[65].FrequencyHz {
		t.Fatalf("expected a single hit on the generated carrier, got %d events", len(events))
	}
	deadline := time.Now().Add(90 * time.Second)
	for len(r.analysisWork.snapshot().Active) > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	event, ok := r.Events.Get(events[0].ID)
	if !ok || event.AnalysisStatus != "complete" || event.IQPath == nil || event.AudioPath == nil {
		t.Fatalf("expected saved IQ and audio, state %q, error %q", event.AnalysisStatus, event.AnalysisError)
	}
	if r.localAI != nil && (event.ModelSuggestion == nil || event.ModelSuggestion.Summary == "") {
		t.Fatal("missing model suggestion")
	}
	if r.Events.latestMapperClip(event.FrequencyHz, event.MapperRecordKey, job.ID) != event.ID {
		t.Fatal("saved audio missing from Mapper")
	}
	t.Logf("128 checks, one hit; batch %s, including analysis %s, home result %t", elapsed, time.Since(start), event.ModelSuggestion != nil)
}

func TestStationFT8Evidence(t *testing.T) {
	output := "123445 -11 0.1 1200 ~ CQ W1AW FN31\n123430 -7 -0.1 1500 ~ OLD\n123445 -9 0.0 1100 ~ BAD ?\n<DecodeFinished>"
	frames := parseFT8(output, "123445")
	if len(frames) != 1 || frames[0].Summary != "CQ W1AW FN31" {
		t.Fatalf("unexpected FT8 evidence: %+v", frames)
	}
	config := nativeFixtureJob("rx").Config
	config.TimedFT8 = true
	if _, err := validateMapperScanConfig(config); err == nil {
		t.Fatal("timed FT8 accepted an ordinary sweep")
	}
}
