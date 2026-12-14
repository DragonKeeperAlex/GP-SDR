package app

import (
	"maps"
	"testing"
	"time"
)

func TestStationSignalHold(t *testing.T) {
	var h signalHold
	now := time.Unix(100, 0)
	channels := []mapperChannelCoverage{{FrequencyHz: 1, Active: true}, {FrequencyHz: 2, Active: true}}
	if !h.keep(3, channels, now, 5) || h.frequency != 1 || h.index != 3 {
		t.Fatal(h)
	}
	if !h.keep(3, channels, now.Add(4*time.Second), 5) || h.keep(3, channels, now.Add(5*time.Second), 5) {
		t.Fatal("deadline extended")
	}
	h.keep(3, channels, now, 5)
	if h.keep(3, channels[1:], now.Add(time.Second), 5) || h.frequency != 0 {
		t.Fatal("second carrier renewed hold")
	}
}
func TestStationWideFFT(t *testing.T) {
	device, batch, format, data := mapperDutyFixture(t, 1000, 32_000_000, 1, 41*time.Millisecond)
	spec, _ := mapperBatchCaptureSpec(device, batch)
	channels := []ChannelDefinition{{ID: "tone", FrequencyHz: batch.Targets[501].FrequencyHz, BandwidthHz: 12500}}
	serial, err := spectrumPlan(data, format, batch.SampleRate, float64(spec.CenterFrequencyHz), channels, &wideDetector, wideDetector.transform, 1)
	if err != nil {
		t.Fatal(err)
	}
	parallel, err := spectrumPlan(data, format, batch.SampleRate, float64(spec.CenterFrequencyHz), channels, &wideDetector, wideDetector.transform, 6)
	if err != nil || !maps.Equal(serial, parallel) {
		t.Fatal("peak levels changed", err)
	}
	r := newMapperDutyRuntime(t, format, data)
	job := MapperJob{ID: "wide", Config: MapperConfig{Mode: "discovery", ScanStrategy: "fast", Sensitivity: "balanced"}}
	run := &mapperRunContext{JobID: job.ID, Config: job.Config, NativeSchedule: true, ReceiverSession: "offline"}
	if !r.processSurveyBatch(nil, mapperSurveyProfile(job), device, batch, run) {
		t.Fatal(run.Failure)
	}
	got := run.Capture.Coverage.Channels
	if len(got) != 1000 || !got[501].Active || got[900].Active || len(r.Events.Recent(10)) != 0 {
		t.Fatal("incorrect wideband hits or unexpected decoder work")
	}
}
func TestStationStrategyValidation(t *testing.T) {
	c := MapperConfig{Mode: "discovery", ScanStrategy: "hold", DeviceID: "a", DwellMilliseconds: 40, Ranges: []MapperPlanRange{{130e6, 200e6, 12500}}}
	valid, err := validateMapperScanConfig(c)
	if err != nil || valid.MaxHoldSeconds != 15 || valid.ConcurrentChannels != 4096 {
		t.Fatal(valid, err)
	}
	c.MaxHoldSeconds = 301
	if _, err := validateMapperScanConfig(c); err == nil {
		t.Fatal("unbounded hold")
	}
	c.MaxHoldSeconds = 1
	c.ScanStrategy = "bogus"
	if _, err := validateMapperScanConfig(c); err == nil {
		t.Fatal("unknown strategy")
	}
}
func TestStationHackRF40m(t *testing.T) {
	t.Setenv("GPSDR_STATION_WIDE", "1")
	cfg, err := validateMapperScanConfig(MapperConfig{DeviceID: "hf", Mode: "discovery", ScanStrategy: "fast", DwellMilliseconds: 40, Ranges: []MapperPlanRange{{7e6, 7.3e6, 5000}}, DetectionBandwidthHz: 5000})
	if err != nil {
		t.Fatal(err)
	}
	d := SDRDevice{Kind: "HackRF", FrequencyMinimumHz: 1e6, FrequencyMaximumHz: 6e9}
	s, err := newMapperBatchScheduler(MapperJob{Config: cfg}, d)
	if err != nil {
		t.Fatal(err)
	}
	_, batch := s.pick()
	if batch.SampleRate != 18e6 || len(batch.Targets) != 61 {
		t.Fatal("expected one 18 MS/s window")
	}
}
