package app

import (
	"errors"
	"fmt"
	"math"
	"strings"
)

// The same immutable plan selects memories, configures IQ, and describes the UI.
type BandCaptureWindow struct {
	DeviceID             string  `json:"deviceID"`
	CenterHz             float64 `json:"centerHz"`
	RequestedRateHz      int     `json:"requestedRateHz"`
	AppliedRateHz        int     `json:"appliedRateHz"`
	StartHz              float64 `json:"startHz"`
	EndHz                float64 `json:"endHz"`
	SelectedChannels     int     `json:"selectedChannels"`
	TotalEnabledChannels int     `json:"totalEnabledChannels"`
	Note                 string  `json:"note"`
}

func deriveBandWindow(channels []ChannelDefinition, center float64, requested int, d SDRDevice) (BandCaptureWindow, []ChannelDefinition, error) {
	w := BandCaptureWindow{DeviceID: d.ID, RequestedRateHz: requested}
	if math.IsNaN(center) || math.IsInf(center, 0) || center < 0 || requested < 0 {
		return w, nil, errors.New("invalid receiver center or sample rate")
	}
	minimum, maximum := math.MaxFloat64, 0.0
	for _, ch := range channels {
		if ch.Enabled {
			minimum = math.Min(minimum, ch.FrequencyHz)
			maximum = math.Max(maximum, ch.FrequencyHz)
			w.TotalEnabledChannels++
		}
	}
	if w.TotalEnabledChannels == 0 {
		return w, nil, errors.New("no enabled channels in this bank")
	}
	if center == 0 {
		mid := (minimum + maximum) / 2
		distance := math.MaxFloat64
		for _, ch := range channels {
			if ch.Enabled && math.Abs(ch.FrequencyHz-mid) < distance {
				center = ch.FrequencyHz
				distance = math.Abs(ch.FrequencyHz - mid)
			}
		}
	}
	if !isFinitePositive(center) || (d.FrequencyMinimumHz > 0 && center < d.FrequencyMinimumHz) || (d.FrequencyMaximumHz > 0 && center > d.FrequencyMaximumHz) {
		return w, nil, errors.New("selected capture center is outside the receiver range")
	}
	rate := requested
	if rate == 0 {
		rate = maximumCaptureRate(d)
	}
	rate = min(rate, maximumCaptureRate(d))
	floor := max(225000, int(d.SampleRateMinimumHz))
	if strings.EqualFold(d.Kind, "HackRF") {
		floor = max(floor, minimumHackRFSampleRate)
	}
	if maximumCaptureRate(d) < floor {
		return w, nil, errors.New("receiver rate limit is below its supported minimum")
	}
	rate = max(rate, floor)
	w.CenterHz = math.Round(center)
	w.AppliedRateHz = rate
	w.StartHz = w.CenterHz - float64(rate)*.72/2
	w.EndHz = w.CenterHz + float64(rate)*.72/2
	w.Note = "Continuous capture inside this window. Other channels are not monitored; moving the window introduces a gap."
	if requested > 0 && rate != requested {
		w.Note = fmt.Sprintf("Requested %d samples/s; applied receiver limit %d. ", requested, rate) + w.Note
	}
	selected := []ChannelDefinition{}
	for _, ch := range channels {
		if !ch.Enabled {
			continue
		}
		half := math.Max(ch.BandwidthHz, 1) / 2
		if ch.FrequencyHz-half < w.StartHz || ch.FrequencyHz+half > w.EndHz {
			continue
		}
		if (d.FrequencyMinimumHz > 0 && ch.FrequencyHz-half < d.FrequencyMinimumHz) || (d.FrequencyMaximumHz > 0 && ch.FrequencyHz+half > d.FrequencyMaximumHz) {
			continue
		}
		selected = append(selected, ch)
	}
	w.SelectedChannels = len(selected)
	if len(selected) == 0 {
		return w, nil, errors.New("no complete enabled channel fits inside the selected receiver window")
	}
	return w, selected, nil
}
