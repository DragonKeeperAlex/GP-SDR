package app

import (
	"fmt"
	"math"
	"testing"
	"time"
)

func TestStationFloorEpisode(t *testing.T) {
	var health stationHealth
	defs := make([]ChannelDefinition, 64)
	levels := map[string]ChannelSpectrumLevel{}
	now := time.Unix(1000, 0)
	check := func(index int, floor float64, warm, change, reset bool) {
		t.Helper()
		for i := range defs {
			id := fmt.Sprint(i)
			defs[i].ID = id
			levels[id] = ChannelSpectrumLevel{NoiseDB: floor}
		}
		levels["0"] = ChannelSpectrumLevel{NoiseDB: -130}
		c, r := health.observe(index, defs, levels, now, warm)
		if c != change || r != reset {
			t.Fatalf("window %d %.1f dB changed=%v reset=%v", index, floor, c, r)
		}
	}
	for i := 0; i < 12; i++ {
		check(0, -70, true, false, false)
		check(1, -90, true, false, false)
	}
	for i := 0; i < 3; i++ {
		check(0, -88, true, false, false)
	}
	check(0, -70, true, false, false)
	for i := 0; i < 3; i++ {
		check(0, -88, true, false, false)
		check(1, -90, true, false, false)
	}
	check(0, -88, true, true, true)
	for i := 0; i < 10; i++ {
		check(0, -88, true, false, false)
	}
	for i := 0; i < 3; i++ {
		check(0, -71, true, i == 2, false)
	}
	if health.degraded != 0 || health.resets != 1 {
		t.Fatal(health)
	}
	for i := 0; i < 4; i++ {
		check(0, -88, true, i == 3, false)
	}
	now = now.Add(6 * time.Minute)
	for i := 0; i < 4; i++ {
		check(1, -110, false, i == 3, false)
	}
	if health.degraded != 2 || health.resets != 1 {
		t.Fatal(health)
	}
}

func TestStationCenterAndRealTone(t *testing.T) {
	const n = 16384
	peaks := make([]float64, n)
	for i := range peaks {
		peaks[i] = 1
	}
	peaks[0], peaks[1], peaks[n-1], peaks[32] = 1e5, 2.5e4, 2.5e4, 1e4
	const center = 10535000
	channels := []ChannelDefinition{{ID: "dc", FrequencyHz: center, BandwidthHz: 5000}, {ID: "real", FrequencyHz: center + 32000, BandwidthHz: 5000}}
	levels := stationLevels(peaks, 16384000, center, channels)
	if levels["dc"].SignalDB > 1 || levels["real"].SignalDB < 20 {
		t.Fatal(levels)
	}
}

func TestStationAlternateSweep(t *testing.T) {
	t.Setenv("GPSDR_STATION_WIDE", "1")
	d := SDRDevice{Kind: "HackRF", FrequencyMinimumHz: 1e6, FrequencyMaximumHz: 6e9}
	cfg, err := validateMapperScanConfig(MapperConfig{DeviceID: "hf", Mode: "discovery", ScanStrategy: "fast", DwellMilliseconds: 40, Ranges: []MapperPlanRange{{3e6, 30e6, 5000}}, DetectionBandwidthHz: 5000})
	if err != nil {
		t.Fatal(err)
	}
	scheduler, err := newMapperBatchScheduler(MapperJob{Config: cfg}, d)
	if err != nil {
		t.Fatal(err)
	}
	if scheduler.totalBatches != 2 || scheduler.totalTargets != 5401 {
		t.Fatal(scheduler.totalBatches, scheduler.totalTargets)
	}
	for _, b := range scheduler.ranges[0].batches {
		spec, ok := mapperBatchCaptureSpec(d, b.surveyTargetBatch)
		alt := stationShift(spec, d, b.surveyTargetBatch, 1)
		if !ok || math.Abs(float64(alt.CenterFrequencyHz-spec.CenterFrequencyHz)) != stationShiftHz || stationShift(spec, d, b.surveyTargetBatch, 2) != spec {
			t.Fatal(spec, alt)
		}
		for _, target := range b.Targets {
			if math.Abs(target.FrequencyHz-float64(alt.CenterFrequencyHz))+25000 > float64(spec.SampleRateHz)*.42 {
				t.Fatal("target outside passband")
			}
		}
	}
}
