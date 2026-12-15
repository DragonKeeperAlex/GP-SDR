package app

import (
	"math"
	"sort"
	"sync"
)

// Correlate the Phase 1 C4FM frame sync with discriminator output at
// 10 samples/symbol. This is a routing hint, never proof of a valid frame.
func p25Sync(pcm []int16, rate int) bool {
	if rate < 9600 || len(pcm) < rate/200 {
		return false
	}
	samples := resamplePCM(pcm[:min(len(pcm), rate/2)], rate, 48000)
	const pattern uint64 = 0x5575f5ff77ff
	for start := 0; start+240 <= len(samples); start += 2 {
		var dot, power, sum float64
		for i := 0; i < 24; i++ {
			x := float64(samples[start+10*i+3]) + float64(samples[start+10*i+4]) + float64(samples[start+10*i+5])
			sign := 1.0
			if pattern>>(46-2*i)&2 != 0 {
				sign = -1
			}
			dot += sign * x
			power += x * x
			sum += x
		}
		// Remove DC from both streams before comparing. Sync has a
		// fixed sign distribution, so account for its nonzero mean.
		const n = 24
		variance := power - sum*sum/n
		const balance = -2.0
		covariance := dot - sum*balance/n
		if variance > 24*9 && covariance*covariance > .96*.96*(n-balance*balance/n)*variance {
			return true
		}
	}
	return false
}

// Keep classification cost independent of the number of active grid
// positions. Sample a strong isolated peak and rotate through the rest.
func stationHints(data []byte, format SampleFormat, spec CaptureSpec, defs []ChannelDefinition, levels map[string]ChannelSpectrumLevel, visit int) map[int]string {
	type peak struct {
		index int
		snr   float64
	}
	var peaks []peak
	for i, d := range defs {
		l, ok := levels[d.ID]
		if !ok || l.SignalDB-l.NoiseDB < 10 {
			continue
		}
		if math.Abs(d.FrequencyHz-float64(spec.CenterFrequencyHz)) < d.BandwidthHz/2 {
			continue
		}
		dominant := true
		for _, j := range []int{i - 1, i + 1} {
			if j >= 0 && j < len(defs) && math.Abs(d.FrequencyHz-defs[j].FrequencyHz) <= d.BandwidthHz && levels[defs[j].ID].SignalDB > l.SignalDB {
				dominant = false
			}
		}
		if dominant {
			peaks = append(peaks, peak{i, l.SignalDB - l.NoiseDB})
		}
	}
	if len(peaks) == 0 {
		return nil
	}
	sort.Slice(peaks, func(i, j int) bool { return peaks[i].snr > peaks[j].snr })
	picks := []int{peaks[0].index}
	if len(peaks) > 1 {
		picks = append(picks, peaks[1+visit%(len(peaks)-1)].index)
	}
	data = data[:min(len(data), 2*(spec.SampleRateHz/50))]
	var hints [2]string
	var wg sync.WaitGroup
	for k, i := range picks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d := defs[i]
			offset := d.FrequencyHz - float64(spec.CenterFrequencyHz)
			if d.BandwidthHz >= 10000 && d.BandwidthHz <= 25000 {
				flat, err := DemodulateIQ(data, format, spec.SampleRateHz, offset, "discriminator")
				if err == nil && p25Sync(flat.Audio, flat.AudioRateHz) {
					hints[k] = "P25 Phase 1 sync candidate"
					return
				}
			}
			analysis := AnalyzeSignalIQ(data, format, spec.SampleRateHz, offset, d.BandwidthHz)
			if analysis.Confidence >= .60 && analysis.Modulation != "UNKNOWN" {
				hints[k] = analysis.Modulation + " candidate"
			}
		}()
	}
	wg.Wait()
	result := map[int]string{}
	for k, i := range picks {
		if hints[k] != "" {
			result[i] = hints[k]
		}
	}
	return result
}
