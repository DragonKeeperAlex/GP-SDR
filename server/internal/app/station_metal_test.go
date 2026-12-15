//go:build darwin && cgo && metal

package app

import (
	"gpsdr.local/gpsdr/internal/metalfft"
	"math"
	"math/rand"
	"os"
	"testing"
	"time"
)

func TestStationMetal(t *testing.T) {
	if os.Getenv("GPSDR_TEST_METAL") != "1" {
		t.Skip("requires a Metal device")
	}
	for _, rate := range []int{18000000, 32000000} {
		d, b, _, data := mapperDutyFixture(t, 256, rate, 3, 40*time.Millisecond)
		rng := rand.New(rand.NewSource(17))
		for i := range data {
			data[i] += byte(rng.Intn(5) - 2)
		}
		spec, _ := mapperBatchCaptureSpec(d, b)
		channels := make([]ChannelDefinition, 256)
		for i, c := range b.Targets {
			channels[i] = ChannelDefinition{ID: string(rune(1000 + i)), FrequencyHz: c.FrequencyHz, BandwidthHz: 12500}
		}
		center := float64(spec.CenterFrequencyHz)
		t.Setenv("GPSDR_METAL", "0")
		start := time.Now()
		var cpu map[string]ChannelSpectrumLevel
		for n := 0; n < 5; n++ {
			cpu, _ = stationSpectrum(data, ComplexSigned8, rate, center, channels)
		}
		baseline := time.Since(start) / 5
		maxErr := 0.0
		for n := 0; n < 2; n++ {
			raw := metalfft.Peaks(data)
			if raw == nil {
				t.Fatal("no hardware result")
			}
			gpu := spectrumLevels(raw, rate, center, channels)
			for id, c := range cpu {
				g := gpu[id]
				maxErr = max(maxErr, math.Abs(g.SignalDB-c.SignalDB), math.Abs(g.NoiseDB-c.NoiseDB), math.Abs(g.PeakDB-c.PeakDB))
			}
		}
		if maxErr > .05 {
			t.Fatalf("CPU/GPU discrepancy %.6f dB", maxErr)
		}
		start = time.Now()
		for n := 0; n < 10; n++ {
			raw := metalfft.Peaks(data)
			if raw == nil {
				t.Fatal("GPU unavailable")
			}
			spectrumLevels(raw, rate, center, channels)
		}
		t.Logf("%d CPU %s Metal %s max error %.6f dB", rate, baseline, time.Since(start)/10, maxErr)
	}
}
