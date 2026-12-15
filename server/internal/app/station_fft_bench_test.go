package app

import (
	"fmt"
	"math"
	"testing"
	"time"

	"gpsdr.local/gpsdr/internal/metalfft"
)

func stationFFTBenchFixture(t testing.TB, rate int) ([]byte, []ChannelDefinition, float64) {
	t.Helper()
	d, batch, _, data := mapperDutyFixture(t, 256, rate, 3, 40*time.Millisecond)
	spec, ok := mapperBatchCaptureSpec(d, batch)
	if !ok {
		t.Fatal("invalid capture specification")
	}
	channels := make([]ChannelDefinition, len(batch.Targets))
	for i, c := range batch.Targets {
		channels[i] = ChannelDefinition{ID: fmt.Sprint(i), FrequencyHz: c.FrequencyHz, BandwidthHz: 12500}
	}
	return data, channels, float64(spec.CenterFrequencyHz)
}

func TestStationFFTBenchCorrectness(t *testing.T) {
	for _, rate := range []int{18_000_000, 32_000_000} {
		t.Run(fmt.Sprint(rate), func(t *testing.T) {
			data, channels, center := stationFFTBenchFixture(t, rate)
			t.Setenv("GPSDR_METAL", "0")
			cpu, err := stationSpectrum(data, ComplexSigned8, rate, center, channels)
			if err != nil {
				t.Fatal(err)
			}
			raw := metalfft.Peaks(data)
			if raw == nil {
				t.Skip("Metal FFT unavailable; build with -tags metal on a supported Mac")
			}
			gpu := stationLevels(raw, rate, center, channels)
			if len(cpu) != len(gpu) {
				t.Fatalf("channel count: CPU %d Metal %d", len(cpu), len(gpu))
			}
			for id, c := range cpu {
				g, ok := gpu[id]
				if !ok {
					t.Fatalf("missing channel %s", id)
				}
				for _, pair := range [][2]float64{{c.SignalDB, g.SignalDB}, {c.NoiseDB, g.NoiseDB}, {c.PeakDB, g.PeakDB}} {
					if math.IsNaN(pair[0]) || math.IsNaN(pair[1]) || math.IsInf(pair[0], 0) || math.IsInf(pair[1], 0) || math.Abs(pair[0]-pair[1]) > .05 {
						t.Fatalf("channel %s: CPU %v Metal %v", id, pair[0], pair[1])
					}
				}
			}
		})
	}
}

func BenchmarkStationWideFFT(b *testing.B) {
	for _, rate := range []int{18_000_000, 32_000_000} {
		b.Run(fmt.Sprint(rate), func(b *testing.B) {
			data, channels, center := stationFFTBenchFixture(b, rate)
			b.Run("CPU", func(b *testing.B) {
				b.Setenv("GPSDR_METAL", "0")
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					if _, err := stationSpectrum(data, ComplexSigned8, rate, center, channels); err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run("Metal", func(b *testing.B) {
				if metalfft.Peaks(data) == nil {
					b.Skip("Metal FFT unavailable; build with -tags metal on a supported Mac")
				}
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					raw := metalfft.Peaks(data)
					if raw == nil {
						b.Fatal("Metal FFT failed")
					}
					stationLevels(raw, rate, center, channels)
				}
			})
		})
	}
}
