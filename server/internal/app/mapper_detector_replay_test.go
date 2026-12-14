package app

import (
	"crypto/sha256"
	"math"
	"strconv"
	"testing"
	"time"
)

const replayCenterHz = 450_000_000

// A known burst ends with the buffer. The odd hop alignment exercises the
// final shifted FFT frame. All signal bytes are generated locally.
func mapperDetectorReplay(rate int, duration time.Duration, channelCount int, format SampleFormat) ([]byte, []ChannelDefinition, int) {
	samples := int(time.Duration(rate)*duration/time.Second) + 7
	data := make([]byte, samples*2)
	channels := make([]ChannelDefinition, channelCount)
	for i := range channels {
		channels[i] = ChannelDefinition{ID: strconv.Itoa(i), FrequencyHz: replayCenterHz + float64(i-channelCount/2)*25_000, BandwidthHz: 25_000}
	}
	active := channelCount/2 + 6
	burstOffsetHz := channels[active].FrequencyHz - replayCenterHz
	burstStart := samples - detectorFFTSize*5
	var seed uint32 = 374914287
	for sample := range samples {
		seed = seed*1664525 + 1013904223
		i := int(seed>>24)%13 - 6
		q := int(seed>>16&255)%13 - 6
		if sample >= burstStart {
			phase := 2 * math.Pi * burstOffsetHz * float64(sample-burstStart) / float64(rate)
			sine, cosine := math.Sincos(phase)
			i += int(65 * cosine)
			q += int(65 * sine)
		}
		if format == ComplexUnsigned8 {
			i += 128
			q += 128
		}
		data[sample*2], data[sample*2+1] = byte(i), byte(q)
	}
	return data, channels, active
}

func TestMapperDetectorReplayMatchesLevelsAndDecisions(t *testing.T) {
	for _, format := range []SampleFormat{ComplexSigned8, ComplexUnsigned8} {
		t.Run(string(format), func(t *testing.T) {
			const rate = 16_000_000
			data, channels, active := mapperDetectorReplay(rate, 20*time.Millisecond, 128, format)
			t.Logf("replay SHA-256: %x", sha256.Sum256(data))
			want, err := measureChannelSpectrum(data, format, rate, replayCenterHz, channels, fftInPlace)
			if err != nil {
				t.Fatal(err)
			}
			got, err := MeasureChannelSpectrum(data, format, rate, replayCenterHz, channels)
			if err != nil || len(got) != len(channels) || len(want) != len(channels) {
				t.Fatalf("incomplete replay results: %d/%d, error %v", len(got), len(want), err)
			}
			snr := func(level ChannelSpectrumLevel) float64 { return max(level.SignalDB, level.PeakDB-12) - level.NoiseDB }
			for _, ch := range channels {
				left, right := want[ch.ID], got[ch.ID]
				if math.Abs(left.SignalDB-right.SignalDB) > 1e-8 || math.Abs(left.NoiseDB-right.NoiseDB) > 1e-8 || math.Abs(left.PeakDB-right.PeakDB) > 1e-8 ||
					(snr(left) >= 3) != (snr(right) >= 3) {
					t.Fatalf("channel %s differed: baseline %+v, optimized %+v", ch.ID, left, right)
				}
			}
			if snr(got[channels[active].ID]) < 15 || snr(got[channels[0].ID]) >= 3 {
				t.Fatalf("fixture expected strong burst and quiet channel: burst %.2f dB, quiet %.2f dB",
					snr(got[channels[active].ID]), snr(got[channels[0].ID]))
			}
		})
	}
}

func BenchmarkMapperDetectorReplay(b *testing.B) {
	for _, scenario := range []struct {
		name     string
		rate     int
		dwell    time.Duration
		channels int
	}{
		{"8MSps_250ms_32ch", 8_000_000, 250 * time.Millisecond, 32},
		{"16MSps_5s_128ch", 16_000_000, 5 * time.Second, 128},
	} {
		b.Run(scenario.name, func(b *testing.B) {
			data, channels, _ := mapperDetectorReplay(scenario.rate, scenario.dwell, scenario.channels, ComplexSigned8)
			for _, method := range []struct {
				name      string
				transform func([]complex128)
			}{
				{"baseline", fftInPlace}, {"planned", detectorFFT.transform},
			} {
				b.Run(method.name, func(b *testing.B) {
					b.SetBytes(int64(len(data)))
					b.ReportAllocs()
					b.ResetTimer()
					for range b.N {
						levels, err := measureChannelSpectrum(data, ComplexSigned8, scenario.rate, replayCenterHz, channels, method.transform)
						if err != nil || len(levels) != len(channels) {
							b.Fatalf("replay returned %d levels: %v", len(levels), err)
						}
					}
				})
			}
		})
	}
}
