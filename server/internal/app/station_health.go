package app

import (
	"fmt"
	"math"
	"sort"
	"time"
)

// Keep independent baselines for each scheduled window. A single quiet
// channel, burst or retune must not be mistaken for a receiver failure.
type stationFloor struct {
	baseline             float64
	samples, low, normal int
	degraded             bool
}
type stationHealth struct {
	windows          map[int]*stationFloor
	degraded, resets int
	nextReset        time.Time
}

func (h *stationHealth) observe(index int, defs []ChannelDefinition, levels map[string]ChannelSpectrumLevel, now time.Time, warm bool) (changed, reset bool) {
	if len(defs) < 32 {
		return
	}
	var sample [33]float64
	n := 0
	for i := 0; i < min(len(defs), len(sample)); i++ {
		d := defs[i*(len(defs)-1)/(min(len(defs), len(sample))-1)]
		if l, ok := levels[d.ID]; ok && !math.IsNaN(l.NoiseDB) && !math.IsInf(l.NoiseDB, 0) {
			sample[n] = l.NoiseDB
			n++
		}
	}
	if n < 24 {
		return
	}
	sort.Float64s(sample[:n])
	floor := sample[n/2]
	if h.windows == nil {
		h.windows = map[int]*stationFloor{}
	}
	w := h.windows[index]
	if w == nil {
		w = &stationFloor{}
		h.windows[index] = w
	}
	if w.samples < 12 {
		w.samples++
		w.baseline += (floor - w.baseline) / float64(w.samples)
		return
	}
	if floor <= w.baseline-12 {
		w.normal = 0
		w.low++
		if w.low == 4 && !w.degraded {
			w.degraded = true
			h.degraded++
			changed = true
			// At most one close per episode, and never reopen while stopping.
			if warm && !now.Before(h.nextReset) {
				h.nextReset = now.Add(5 * time.Minute)
				h.resets++
				reset = true
			}
		}
	} else {
		w.low = 0
		if floor >= w.baseline-6 {
			w.normal++
		} else {
			w.normal = 0
		}
		if w.degraded && w.normal >= 3 {
			w.degraded = false
			h.degraded--
			changed = true
		}
		if !w.degraded && math.Abs(floor-w.baseline) < 6 {
			w.baseline += (floor - w.baseline) / 32
		}
	}
	return
}

func (m *MapperManager) recordStationHealth(run *mapperRunContext) {
	m.mu.Lock()
	defer m.mu.Unlock()
	job, ok := m.jobs[run.JobID]
	if !ok || m.jobSessions[run.JobID] != run.SessionID {
		return
	}
	job.Progress.ReceiverWarning = ""
	if n := run.Health.degraded; n > 0 {
		job.Progress.ReceiverWarning = fmt.Sprintf("Noise floor fell ≥12 dB in %d scan window(s). Check reception.", n)
	}
	job.Progress.StreamResets = run.Health.resets
	m.jobs[job.ID] = job
}

// Alternate the LO so a real carrier that coincides with DC gets a clean
// measurement on the following pass. Keep both noise skirts inside the
// usable passband, even on devices with a restricted tuning range.
const stationShiftHz = 50000

func stationShift(spec CaptureSpec, device SDRDevice, batch surveyTargetBatch, visit int) CaptureSpec {
	if visit%2 == 0 || len(batch.Targets) < 2 || spec.SampleRateHz < 16000000 {
		return spec
	}
	half := float64(spec.SampleRateHz) * .42
	near := false
	for _, t := range batch.Targets {
		if math.Abs(t.FrequencyHz-float64(spec.CenterFrequencyHz)) <= math.Max(t.BandwidthHz, 12500) {
			near = true
			break
		}
	}
	if !near {
		return spec
	}
	for _, delta := range []int64{stationShiftHz, -stationShiftHz} {
		center := float64(spec.CenterFrequencyHz + delta)
		if !deviceTunesBetween(device, center, center) {
			continue
		}
		fits := true
		for _, t := range batch.Targets {
			if math.Abs(t.FrequencyHz-center)+2*math.Max(t.BandwidthHz, 12500) > half {
				fits = false
				break
			}
		}
		if fits {
			spec.CenterFrequencyHz += delta
			break
		}
	}
	return spec
}

// A narrow DC spike leaks into the two adjacent Hann bins. Limit just
// those three bins when the central peak stands above both shoulders.
func stationLevels(peaks []float64, rate int, center float64, channels []ChannelDefinition) map[string]ChannelSpectrumLevel {
	n := len(peaks)
	shoulder := max(peaks[2], peaks[n-2], peaks[3], peaks[n-3])
	if peaks[0] > 10*shoulder && peaks[0] >= max(peaks[1], peaks[n-1]) {
		peaks[0] = shoulder
		peaks[1] = min(peaks[1], shoulder)
		peaks[n-1] = min(peaks[n-1], shoulder)
	}
	return spectrumLevels(peaks, rate, center, channels)
}
