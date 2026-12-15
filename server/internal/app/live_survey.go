package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type surveyTarget struct {
	FrequencyHz float64
	BandwidthHz float64
	Mode        string
	Label       string
	Dwell       time.Duration
	Decoder     *string
}

type surveyTargetBatch struct {
	Targets    []surveyTarget
	SampleRate int
}

const (
	// This prefilter precedes classification and the configured detection margin.
	surveyPreliminaryMarginDB = 3.0
	mapperQuietWriteLimit     = 64
)

type mapperRunContext struct {
	Radio               *stationRadio
	RadioIndex          int
	Health              *stationHealth
	WindowIndex         int
	Visit               int
	Stream              *stationStream
	Failure             error
	ReceiverSession     string
	PreviousCapture     *CaptureInterval
	NativeSchedule      bool
	ConsecutiveFailures *int
	Capture             CaptureInterval
	JobID               string
	SessionID           uint64
	Config              MapperConfig
	Identification      mapperIdentification
	Tuning              *mapperAdaptiveTuning
}

func surveyTargets(profile ScanProfile) []surveyTarget {
	targets := make([]surveyTarget, 0, len(profile.Channels)+256)
	for _, channel := range profile.Channels {
		if !channel.Enabled {
			continue
		}
		mode := strings.ToLower(channel.Mode)
		if (mode == "digital" || mode == "p25" || mode == "dmr") && channel.Decoder == nil {
			continue
		}
		targets = append(targets, surveyTarget{FrequencyHz: channel.FrequencyHz, BandwidthHz: channel.BandwidthHz,
			Mode: mode, Label: channel.Name, Dwell: defaultChannelDwell(channel.Decoder), Decoder: channel.Decoder})
	}
	for _, scanRange := range profile.Ranges {
		if !scanRange.Enabled {
			continue
		}
		for frequency := scanRange.StartHz; frequency <= scanRange.EndHz; frequency += scanRange.StepHz {
			dwell := time.Duration(scanRange.DwellMilliseconds) * time.Millisecond
			if dwell < 200*time.Millisecond {
				dwell = 200 * time.Millisecond
			}
			targets = append(targets, surveyTarget{FrequencyHz: frequency, BandwidthHz: maxFloat(scanRange.StepHz, 12_500),
				Mode: scanRange.PreferredMode, Label: scanRange.Name, Dwell: dwell, Decoder: scanRange.Decoder})
		}
	}
	return targets
}

// defaultChannelDwell gives finite-file decoders enough contiguous evidence
// for a real frame. The old 450 ms generic survey window was appropriate for
// energy discovery, but routinely starved packet decoders such as dump1090.
// Explicit Mapper and range timing remain user-controlled.
func defaultChannelDwell(decoder *string) time.Duration {
	switch canonicalDecoderID(stringValue(decoder)) {
	case "dump1090":
		return 2 * time.Second
	case "rtl-433", "ais", "acarsdec":
		return 3 * time.Second
	case "dsd-fme", "multimon-ng":
		return 2500 * time.Millisecond
	default:
		return 450 * time.Millisecond
	}
}

func liveSampleRate(device SDRDevice, target surveyTarget) int {
	if device.Kind == "HackRF" {
		// Keep useful guard room for multiple software VFOs and DC-spike avoidance.
		// Ten MS/s remains substantially lighter than forcing the 20 MS/s ceiling
		// during every always-on scan.
		return 10_000_000
	}
	if canonicalDecoderID(stringValue(target.Decoder)) == "dump1090" {
		return 2_400_000
	}
	if target.Mode == "wfm" || target.Mode == "fm" {
		return 1_000_000
	}
	return 1_000_000
}

func automaticTunerSampleRate(device SDRDevice, request TunerRequest, fallback int) int {
	if request.HardwareCenterHz <= 0 {
		return fallback
	}
	required := (math.Abs(request.FrequencyHz-request.HardwareCenterHz) + request.BandwidthHz/2) / .44
	minimum, maximum := 225_000, maximumCaptureRate(device)
	if device.Kind == "HackRF" && !strings.HasPrefix(device.Driver, "SoapySDR:") {
		minimum = 10_000_000
	}
	if device.Kind == "RTL-SDR" && !strings.HasPrefix(device.Driver, "SoapySDR:") {
		maximum = 3_200_000
	}
	if device.SampleRateLimit != nil {
		maximum = int(math.Min(float64(maximum), *device.SampleRateLimit))
	}
	for _, rate := range selectableCaptureRates() {
		if rate >= minimum && rate <= maximum && float64(rate) >= required {
			return rate
		}
	}
	return fallback
}

func supportedUserSampleRate(rate int) bool {
	for _, supported := range append([]int{0}, selectableCaptureRates()...) {
		if rate == supported {
			return true
		}
	}
	return false
}

func compatibleUserSampleRate(device SDRDevice, requested, automatic int) int {
	if device.Kind == "HackRF" {
		automatic = max(automatic, minimumHackRFSampleRate)
		if requested > 0 && requested < minimumHackRFSampleRate {
			return minimumHackRFSampleRate
		}
	}
	if requested == 0 {
		return automatic
	}
	maximum := maximumCaptureRate(device)
	if device.Kind == "RTL-SDR" && !strings.HasPrefix(device.Driver, "SoapySDR:") {
		maximum = 3_200_000
	}
	if device.SampleRateLimit != nil {
		maximum = int(math.Min(float64(maximum), *device.SampleRateLimit))
	}
	if requested > maximum || (device.Kind == "HackRF" && requested < minimumHackRFSampleRate) {
		return automatic
	}
	return requested
}

func maximumCaptureRate(device SDRDevice) int {
	maximum := 20_000_000
	if device.SampleRateLimit != nil && *device.SampleRateLimit > 0 {
		maximum = int(*device.SampleRateLimit)
	}
	if strings.EqualFold(device.Kind, "RTL-SDR") || strings.EqualFold(device.Kind, "RTL-TCP") {
		maximum = min(maximum, 3_200_000)
	}
	if strings.EqualFold(device.Kind, "HackRF") {
		maximum = min(maximum, 20_000_000)
	}
	return maximum
}

func selectableCaptureRates() []int {
	return []int{1_000_000, 2_000_000, 2_400_000, 3_200_000, 4_000_000, 5_000_000, 8_000_000, 10_000_000, 12_000_000, 16_000_000, 18_000_000, 20_000_000, 24_000_000, 30_720_000, 32_000_000, 40_000_000, 50_000_000, 61_440_000}
}

func surveyCaptureSpec(device SDRDevice, target surveyTarget, sampleRate int) CaptureSpec {
	tuningOffset := surveyTuningOffset(sampleRate, target)
	spec := CaptureSpec{CenterFrequencyHz: int64(math.Round(target.FrequencyHz + tuningOffset)), SampleRateHz: sampleRate, GainDB: 20}
	// HackRF needs both IF (LNA) and baseband (VGA) gain for useful unattended
	// discovery. VGA-only scanning was about 24 dB less sensitive than the tuner
	// whenever the user had not saved a device calibration yet.
	if device.Kind == "HackRF" && !strings.HasPrefix(device.Driver, "SoapySDR:") {
		spec.LNAGainDB = 24
		spec.VGAGainDB = 20
	}
	if calibration := device.Calibration; calibration != nil {
		spec.PPMCorrection = calibration.PPMCorrection
		spec.LNAGainDB, spec.VGAGainDB = calibration.LNAGainDB, calibration.VGAGainDB
		spec.AmpEnabled = calibration.AmpEnabled
	}
	return spec
}

func mapperBatchSampleRate(device SDRDevice, config MapperConfig, targets []surveyTarget) int {
	if stationAudioMode(config.ScanStrategy) {
		rate := min(8_000_000, maximumCaptureRate(device))
		if device.Kind == "RTL-SDR" {
			rate = min(rate, 2_400_000)
		}
		return compatibleUserSampleRate(device, config.SampleRateHz, rate)
	}
	if config.ScanStrategy != "" && config.SampleRateHz == 0 && os.Getenv("GPSDR_STATION_WIDE") == "1" {
		if device.Kind == "HackRF" && maximumCaptureRate(device) >= 18_000_000 {
			return 18_000_000
		}
		if stationTezuka(device) && maximumCaptureRate(device) >= 32_000_000 {
			return 32_000_000
		}
	}
	automatic := 1_000_000
	for _, target := range targets {
		if candidate := liveSampleRate(device, target); candidate > automatic {
			automatic = candidate
		}
	}
	return compatibleUserSampleRate(device, config.SampleRateHz, automatic)
}

func mapperTargetsFitSampleWindow(targets []surveyTarget, sampleRate int) bool {
	if len(targets) == 0 || sampleRate <= 0 {
		return false
	}
	minimum, maximum := math.MaxFloat64, -math.MaxFloat64
	for _, target := range targets {
		bandwidth := math.Max(target.BandwidthHz, 12_500)
		// Local activity detection samples noise as far as two channel widths
		// from the target, so that evidence must fit in the usable passband too.
		minimum = math.Min(minimum, target.FrequencyHz-bandwidth*2)
		maximum = math.Max(maximum, target.FrequencyHz+bandwidth*2)
	}
	return maximum-minimum <= float64(sampleRate)*.84
}

func mapperJobTargetBatches(job MapperJob, device SDRDevice, targets []surveyTarget) []surveyTargetBatch {
	limit := job.Config.ConcurrentChannels
	if limit == 0 {
		limit = defaultMapperConcurrentChannels(job.Config.Mode)
	}
	limit = maxInt(1, minInt(mapperChannelLimit(job.Config), limit))
	ordered := append([]surveyTarget(nil), targets...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].FrequencyHz < ordered[j].FrequencyHz })
	batches := make([]surveyTargetBatch, 0, (len(ordered)+limit-1)/limit)
	fitsWindow := func(targets []surveyTarget, rate int) bool {
		if job.Config.ScanStrategy != "" && rate >= 16000000 {
			// Reserve enough tuning slack to move DC by 50 kHz on alternate passes.
			rate -= int(math.Ceil(2 * stationShiftHz / .84))
		}
		return mapperTargetsFitSampleWindow(targets, rate)
	}
	for len(ordered) > 0 {
		count := 1
		if job.Config.ScanStrategy != "" {
			// Fixed-rate windows grow monotonically with their outer bounds.
			rate := mapperBatchSampleRate(device, job.Config, ordered[:1])
			if job.Config.SampleRateHz != 0 || rate >= 16_000_000 {
				count = max(1, sort.Search(min(limit, len(ordered)), func(i int) bool {
					return !fitsWindow(ordered[:i+1], rate)
				}))
			}
		}
		for count < len(ordered) && count < limit {
			candidate := ordered[:count+1]
			rate := mapperBatchSampleRate(device, job.Config, candidate)
			if !fitsWindow(candidate, rate) {
				break
			}
			count++
		}
		group := append([]surveyTarget(nil), ordered[:count]...)
		batches = append(batches, surveyTargetBatch{Targets: group, SampleRate: mapperBatchSampleRate(device, job.Config, group)})
		ordered = ordered[count:]
	}
	return batches
}

func mapperBatchCaptureSpec(device SDRDevice, batch surveyTargetBatch) (CaptureSpec, bool) {
	if len(batch.Targets) == 0 || batch.SampleRate <= 0 {
		return CaptureSpec{}, false
	}
	if len(batch.Targets) == 1 {
		return surveyCaptureSpec(device, batch.Targets[0], batch.SampleRate), true
	}
	minimum, maximum := math.MaxFloat64, -math.MaxFloat64
	for _, target := range batch.Targets {
		bandwidth := math.Max(target.BandwidthHz, 12_500)
		minimum = math.Min(minimum, target.FrequencyHz-bandwidth*2)
		maximum = math.Max(maximum, target.FrequencyHz+bandwidth*2)
	}
	halfUsable := float64(batch.SampleRate) * .42
	lowerCenter, upperCenter := maximum-halfUsable, minimum+halfUsable
	lowerCenter = max(lowerCenter, device.FrequencyMinimumHz)
	if device.FrequencyMaximumHz > 0 {
		upperCenter = min(upperCenter, device.FrequencyMaximumHz)
	}
	if lowerCenter > upperCenter {
		return CaptureSpec{}, false
	}
	clampCenter := func(value float64) float64 { return math.Max(lowerCenter, math.Min(upperCenter, value)) }
	midpoint := (minimum + maximum) / 2
	candidates := []float64{lowerCenter, upperCenter, midpoint, clampCenter(maximum + float64(batch.SampleRate)/8), clampCenter(minimum - float64(batch.SampleRate)/8)}
	for _, target := range batch.Targets {
		guard := math.Max(50_000, target.BandwidthHz*2.5)
		candidates = append(candidates, clampCenter(target.FrequencyHz-guard), clampCenter(target.FrequencyHz+guard))
	}
	// Keep narrow lists away from the passband edge. Moving farther
	// than the DC guard provides no benefit on a sparsely occupied window.
	center, bestDistance := midpoint, -1.0
	guardDistance := max(50000.0, float64(batch.SampleRate)/8)
	sorted := sort.SliceIsSorted(batch.Targets, func(i, j int) bool { return batch.Targets[i].FrequencyHz < batch.Targets[j].FrequencyHz })
	for _, candidate := range candidates {
		nearest := math.MaxFloat64
		nearby := batch.Targets
		if sorted {
			j := sort.Search(len(nearby), func(j int) bool { return nearby[j].FrequencyHz >= candidate })
			nearby = nearby[max(0, j-1):min(len(nearby), j+1)]
		}
		for _, target := range nearby {
			nearest = math.Min(nearest, math.Abs(candidate-target.FrequencyHz))
		}
		nearest = min(nearest, guardDistance)
		if nearest > bestDistance || (nearest == bestDistance && math.Abs(candidate-midpoint) < math.Abs(center-midpoint)) {
			center, bestDistance = candidate, nearest
		}
	}
	spec := surveyCaptureSpec(device, batch.Targets[0], batch.SampleRate)
	spec.CenterFrequencyHz = int64(math.Round(center))
	return spec, true
}

// measureSurveyTarget compares power inside the channel being tested with
// nearby spectrum. Using raw capture power (or the largest individual IQ
// sample) makes normal wideband noise look active and attributes one signal to
// every tuning step covered by the SDR's much wider capture bandwidth.
func surveyTuningOffset(sampleRate int, target surveyTarget) float64 {
	// Direct-conversion receivers commonly have a fixed center spur. Keep the
	// desired channel one eighth of the sampled span away from DC, leaving ample
	// room for both the signal and adjacent-noise windows.
	offset := float64(sampleRate) / 8
	// The local noise estimator samples from one to two channel bandwidths on
	// either side of the target. Keep receiver DC beyond that entire window;
	// otherwise a wide-FM target at the old 1/8-span offset treated the center
	// spur as noise and could never clear squelch.
	minimum := target.BandwidthHz * 2.5
	if minimum < 50_000 {
		minimum = 50_000
	}
	if offset < minimum {
		offset = minimum
	}
	maximum := float64(sampleRate)*.42 - target.BandwidthHz/2
	if maximum > 0 && offset > maximum {
		offset = maximum
	}
	return offset
}

func measureSurveyTarget(data []byte, format SampleFormat, sampleRate int, centerFrequency float64, target surveyTarget) (ChannelSpectrumLevel, bool, error) {
	bandwidth := target.BandwidthHz
	if bandwidth <= 0 {
		bandwidth = 12_500
	}
	// Keep room on both sides for a local noise estimate. Wide steps describe
	// scan spacing, not permission to treat the entire SDR passband as a hit.
	maximumBandwidth := float64(sampleRate) / 4
	if bandwidth > maximumBandwidth {
		bandwidth = maximumBandwidth
	}
	const channelID = "survey-target"
	levels, err := MeasureChannelSpectrum(data, format, sampleRate, centerFrequency, []ChannelDefinition{{
		ID: channelID, FrequencyHz: target.FrequencyHz, BandwidthHz: bandwidth,
	}})
	if err != nil {
		return ChannelSpectrumLevel{}, false, err
	}
	level, measured := levels[channelID]
	// A real narrow carrier or FM pilot can occupy only a few FFT bins inside a
	// wide channel. Band-average power alone then misses it even when it is far
	// above the local floor. Discount the peak by a conservative 12 dB before
	// using it, which keeps random-noise peaks closed while retaining sparse RF.
	if peakAdjusted := level.PeakDB - 12; peakAdjusted > level.SignalDB {
		level.SignalDB = peakAdjusted
	}
	return level, measured, nil
}

func captureWindow(device SDRDevice, spec CaptureSpec, duration time.Duration, stop <-chan struct{}) ([]byte, SampleFormat, error) {
	startupAllowance := 4 * time.Second
	// Pluto's Soapy driver enumerates USB and network contexts before opening
	// a stream. Measured cold starts exceed the normal four-second allowance.
	if device.Kind == "PlutoSDR" && strings.HasPrefix(device.Driver, "SoapySDR:") {
		startupAllowance = 20 * time.Second
	}
	stream, err := StartIQStream(device, spec)
	if err != nil {
		return nil, "", err
	}
	byteCount := int64(float64(spec.SampleRateHz*2) * duration.Seconds())
	if byteCount < 4096 {
		byteCount = 4096
	}
	data := make([]byte, byteCount)
	type result struct {
		count int
		err   error
	}
	done := make(chan result, 1)
	go func() {
		count, readErr := io.ReadFull(stream.Reader, data)
		done <- result{count: count, err: readErr}
	}()
	select {
	case <-stop:
		_ = stream.Close()
		return nil, stream.Format, fmt.Errorf("survey stopped")
	case outcome := <-done:
		_ = stream.Close()
		if outcome.err != nil {
			return data[:outcome.count], stream.Format, fmt.Errorf("incomplete capture: %d of %d bytes: %w", outcome.count, byteCount, outcome.err)
		}
		return data[:outcome.count], stream.Format, nil
	case <-time.After(duration + startupAllowance):
		_ = stream.Close()
		return nil, stream.Format, fmt.Errorf("receiver did not provide samples within %.1f seconds", (duration + startupAllowance).Seconds())
	}
}

func (r *Runtime) liveSurveyLoop(stop <-chan struct{}, profile ScanProfile, device SDRDevice) {
	targets := surveyTargets(profile)
	if len(targets) == 0 {
		r.setRuntimeError("This profile has no analog channels or enabled scan frequencies.")
		return
	}
	isMapper := profile.ID == "mapper-session" && r.mapper != nil
	mapperConfig := MapperConfig{}
	var mapperSessionID uint64
	if isMapper {
		mapperConfig = r.mapper.Config()
		mapperSessionID = r.mapper.BeginSession(mapperConfig.Mode, len(targets))
		defer r.mapper.EndSession(mapperSessionID)
	}
	for {
		for index, target := range targets {
			select {
			case <-stop:
				return
			default:
			}
			listenFor := time.Duration(0)
			if isMapper && mapperConfig.Mode == "decipher" {
				listenFor = time.Duration(mapperConfig.DecipherListenSeconds) * time.Second
				// Whisper needs a meaningful speech window. Keep each capture bounded
				// for responsive Stop behavior while allowing up to 15 seconds of
				// continuous radio audio for local transcription and callsign parsing.
				target.Dwell = minDuration(listenFor, 15*time.Second)
			}
			if isMapper {
				r.mapper.BeginTarget(mapperSessionID, index, len(targets), target.FrequencyHz, target.Label, listenFor)
			}
			deadline := time.Now().Add(listenFor)
			for {
				var mapperRun *mapperRunContext
				if isMapper {
					mapperRun = &mapperRunContext{SessionID: mapperSessionID, Config: mapperConfig}
				}
				if !r.processSurveyTarget(stop, profile, device, target, mapperRun) {
					return
				}
				if listenFor == 0 || !time.Now().Before(deadline) {
					break
				}
			}
		}
		if isMapper {
			r.mapper.CompletePass(mapperSessionID)
		}
	}
}

func mapperJobTargets(job MapperJob, records []MapperFrequencyRecord) ([]surveyTarget, error) {
	config := job.Config
	if config.Mode == "decipher" {
		eligible := make([]MapperFrequencyRecord, 0, len(records))
		cutoff := time.Time{}
		if config.IdentifySeenWithinHours > 0 {
			cutoff = time.Now().Add(-time.Duration(config.IdentifySeenWithinHours) * time.Hour)
		}
		for _, record := range records {
			if (config.IncludeLocation || config.SystemID != "" || config.SiteID != "") && record.ID != "" && record.ID != mapperScopeKey(record.FrequencyHz, config) {
				continue
			}
			hits, _, occupancy := mapperIdentifyHistory(record, config.IdentifyHitSource)
			if hits < config.IdentifyMinimumHits || occupancy < config.IdentifyMinimumOccupancy ||
				config.StartHz > 0 && record.FrequencyHz < config.StartHz || config.EndHz > 0 && record.FrequencyHz > config.EndHz ||
				!cutoff.IsZero() && record.LastSeen.Before(cutoff) {
				continue
			}
			eligible = append(eligible, record)
		}
		sort.SliceStable(eligible, func(i, j int) bool {
			a, b := eligible[i], eligible[j]
			aHits, _, aOccupancy := mapperIdentifyHistory(a, config.IdentifyHitSource)
			bHits, _, bOccupancy := mapperIdentifyHistory(b, config.IdentifyHitSource)
			switch config.IdentifyOrder {
			case "recent":
				return a.LastSeen.After(b.LastSeen)
			case "oldest":
				return a.LastSeen.Before(b.LastSeen)
			case "occupancy":
				return aOccupancy > bOccupancy || aOccupancy == bOccupancy && aHits > bHits
			case "frequency":
				return a.FrequencyHz < b.FrequencyHz
			default:
				return aHits > bHits || aHits == bHits && a.LastSeen.After(b.LastSeen)
			}
		})
		if config.IdentifyMaximumChannels > 0 && len(eligible) > config.IdentifyMaximumChannels {
			eligible = eligible[:config.IdentifyMaximumChannels]
		}
		targets := make([]surveyTarget, 0, len(eligible))
		for _, record := range eligible {
			mode := strings.ToLower(strings.TrimSpace(record.Modulation))
			if config.PreferredMode != "" && config.PreferredMode != "auto" {
				mode = config.PreferredMode
			}
			if mode != "am" && mode != "wfm" && mode != "nfm" {
				mode = "auto"
			}
			bandwidth := 12_500.0
			if mode == "wfm" {
				bandwidth = 180_000
			}
			label := firstNonEmpty(record.Name, record.ProtocolName, "Mapped frequency")
			var decoder *string
			if config.PreferredDecoder != "" {
				value := config.PreferredDecoder
				decoder = &value
			} else if record.CandidateDecoder != "" {
				value := record.CandidateDecoder
				decoder = &value
			}
			bandwidth = decoderBandwidthHz(stringValue(decoder), bandwidth)
			targets = append(targets, surveyTarget{FrequencyHz: record.FrequencyHz, BandwidthHz: bandwidth, Mode: mode, Label: label, Dwell: 15 * time.Second, Decoder: decoder})
		}
		if len(targets) == 0 {
			return nil, errors.New("Identify has no frequencies matching its hit, occupancy, age, and range filters. Lower a filter or run Discovery longer.")
		}
		return targets, nil
	}
	if config.StepHz <= 0 || config.EndHz < config.StartHz {
		return nil, errors.New("the Mapper discovery range is invalid")
	}
	count := int(math.Floor((config.EndHz-config.StartHz)/config.StepHz)) + 1
	if count <= 0 || count > 1_000_000 {
		return nil, errors.New("this Mapper job exceeds one million tuning steps; increase the step size or split the range between receivers")
	}
	targets := make([]surveyTarget, 0, count)
	dwell := time.Duration(config.DwellMilliseconds) * time.Millisecond
	if len(config.Ranges) == 0 {
		for frequency := config.StartHz; frequency <= config.EndHz+config.StepHz*.001; frequency += config.StepHz {
			targets = append(targets, mapperDiscoveryTarget(job, frequency, dwell))
		}
		return targets, nil
	}
	for index := 0; index < count; index++ {
		frequency := config.StartHz + float64(index)*config.StepHz
		if frequency > config.EndHz {
			break
		}
		targets = append(targets, mapperDiscoveryTarget(job, frequency, dwell))
	}
	return targets, nil
}

// mapperDetectionBandwidth keeps the frequency grid independent from the RF
// width examined around each point. A fine 12.5 kHz grid is useful for locating
// narrow channels, but it must not truncate a 180–200 kHz broadcast FM signal
// or the IQ evidence retained for later classification.
func mapperDetectionBandwidth(config MapperConfig, frequencyHz float64) float64 {
	if config.DetectionBandwidthHz > 0 {
		return config.DetectionBandwidthHz
	}
	mode := strings.ToLower(strings.TrimSpace(config.PreferredMode))
	if mode == "wfm" || mode == "fm" {
		return 200_000
	}
	if mode == "am" {
		return math.Max(config.StepHz, 10_000)
	}
	if mode == "nfm" || mode == "digital" || mode == "p25" || mode == "dmr" {
		return math.Max(config.StepHz, 12_500)
	}
	decoder := canonicalDecoderID(config.PreferredDecoder)
	if decoder != "" && decoder != "auto" {
		return decoderBandwidthHz(decoder, config.StepHz)
	}
	// Automatic mode uses known allocation widths where there is a strong,
	// universal convention. Elsewhere it uses a modest 25 kHz minimum so a
	// fine scan grid does not reduce every unknown signal to one FFT sliver.
	switch {
	case frequencyHz >= 87_500_000 && frequencyHz <= 108_000_000:
		// North-American FM centers sit on the odd 100 kHz points. Measuring
		// the full channel only there prevents one wide station from becoming
		// sixteen duplicate hits when the scan grid is 12.5 kHz.
		if math.Abs(math.Mod(frequencyHz, 200_000)-100_000) <= math.Max(1, config.StepHz*.1) {
			return 200_000
		}
		return math.Max(config.StepHz, 25_000)
	case frequencyHz >= 530_000 && frequencyHz <= 1_710_000:
		return 10_000
	case frequencyHz >= 118_000_000 && frequencyHz <= 137_000_000:
		return 25_000
	case math.Abs(frequencyHz-1_090_000_000) <= math.Max(1, config.StepHz*.49):
		return 2_000_000
	default:
		return math.Max(config.StepHz, 25_000)
	}
}

func mapperDiscoveryTarget(job MapperJob, frequency float64, dwell time.Duration) surveyTarget {
	config := job.Config
	return surveyTarget{FrequencyHz: frequency, BandwidthHz: mapperDetectionBandwidth(config, frequency),
		Mode: firstNonEmpty(config.PreferredMode, "auto"), Label: job.Name, Dwell: dwell, Decoder: optionalString(config.PreferredDecoder)}
}

func mapperIdentifyHistory(record MapperFrequencyRecord, source string) (hits, checks int, occupancy float64) {
	hits, checks = record.DiscoveryHits, record.DiscoveryChecks
	if source == "combined" {
		hits, checks = record.Hits, record.Checks
	} else if hits == 0 && checks == 0 {
		// Records created before per-workflow counters were added retain their
		// combined history so upgrades never silently discard existing data.
		hits, checks = record.Hits, record.Checks
	}
	if checks > 0 {
		occupancy = float64(hits) / float64(checks)
	}
	return hits, checks, occupancy
}

func (r *Runtime) mapperJobLoop(job MapperJob, device SDRDevice, handle *mapperJobRuntime) {
	var runError error
	defer func() {
		if handle.release != nil {
			handle.release()
		}
		r.mu.Lock()
		if r.mapperJobs[job.ID] == handle {
			delete(r.mapperJobs, job.ID)
		}
		shuttingDown, preempted := r.shuttingDown, handle.preempted
		if handle.done != nil {
			close(handle.done)
		}
		r.mu.Unlock()
		// Receiver ownership ends before optional analysis examines saved
		// files. Queue backlog and analysis locks cannot delay confirmed stop.
		if !shuttingDown && !preempted && runError == nil && job.Config.AnalysisPolicy == "after-job" {
			_, _ = r.StartDeferredAnalysis(job.ID, 0)
		}
	}()
	if handle.scheduler != nil {
		sessionID, err := r.runNativeMapper(job, device, handle)
		runError = err
		r.finishMapperJob(job.ID, sessionID, err)
		return
	}
	if !job.Config.ScheduleEnabled {
		_, sessionID, err := r.mapperJobPhase(job, device, handle, 0)
		runError = err
		r.finishMapperJob(job.ID, sessionID, err)
		return
	}
	phases := []struct {
		mode     string
		duration time.Duration
	}{
		{"discovery", time.Duration(job.Config.DiscoveryDurationSeconds) * time.Second},
		{"decipher", time.Duration(job.Config.IdentifyDurationSeconds) * time.Second},
	}
	for {
		for _, phase := range phases {
			phaseJob := job
			phaseJob.Config.Mode = phase.mode
			stopped, sessionID, err := r.mapperJobPhase(phaseJob, device, handle, phase.duration)
			if stopped || err != nil {
				runError = err
				r.finishMapperJob(job.ID, sessionID, err)
				return
			}
		}
		if !job.Config.ScheduleRepeat {
			r.finishMapperJob(job.ID, 0, nil)
			return
		}
	}
}

// mapperJobPhase owns one bounded Discovery or Identify phase. A zero duration
// preserves the traditional loop-until-stopped behavior.
func (r *Runtime) mapperJobPhase(job MapperJob, device SDRDevice, handle *mapperJobRuntime, phaseDuration time.Duration) (bool, uint64, error) {
	if err := r.mapper.recoveryError(); err != nil {
		return false, 0, err
	}
	targets, err := mapperJobTargets(job, r.mapper.RecordSnapshot())
	if err != nil {
		return false, 0, err
	}
	config := job.Config
	batches := mapperJobTargetBatches(job, device, targets)
	if len(batches) == 0 {
		return false, 0, errors.New("Mapper could not create a receiver pass for these frequencies")
	}
	sessionID := r.mapper.BeginJobSession(job.ID, len(targets), len(batches))
	phaseEnds := time.Time{}
	if phaseDuration > 0 {
		phaseEnds = r.mapperTime().Add(phaseDuration)
	}
	var phaseEndsPointer *time.Time
	if !phaseEnds.IsZero() {
		phaseEndsPointer = &phaseEnds
	}
	r.mapper.SetJobPhase(job.ID, sessionID, config.Mode, phaseEndsPointer)
	tuning := newMapperAdaptiveTuning(device, config)
	// Deferred analysis must retain a compact demodulated artifact for every hit;
	// otherwise known analog/digital activity could be impossible to revisit after
	// the receiver has moved on. IQ remains reserved for unknown/ambiguous signals
	// and is governed by the independent IQ storage cap.
	profile := mapperSurveyProfile(job)
	failures := 0
	var previous CaptureInterval
	for {
		if err := r.mapper.recoveryError(); err != nil {
			return false, sessionID, err
		}
		targetIndex := 0
		for batchIndex, batch := range batches {
			if err := r.mapper.recoveryError(); err != nil {
				return false, sessionID, err
			}
			if !phaseEnds.IsZero() && !r.mapperTime().Before(phaseEnds) {
				r.mapper.EndJobSession(job.ID, sessionID)
				return false, 0, nil
			}
			select {
			case <-handle.stop:
				return true, sessionID, nil
			default:
			}
			listenFor := time.Duration(0)
			if config.Mode == "decipher" {
				listenFor = time.Duration(config.DecipherListenSeconds) * time.Second
				for index := range batch.Targets {
					batch.Targets[index].Dwell = minDuration(listenFor, 15*time.Second)
				}
			} else if config.Mode == "adaptive" {
				listenFor = time.Duration(config.DwellMilliseconds) * time.Millisecond
				for index := range batch.Targets {
					// Long observation windows are processed in bounded pieces so a
					// one-week channel watch never allocates a week of IQ in memory.
					batch.Targets[index].Dwell = minDuration(listenFor, 5*time.Second)
				}
			}
			frequencies := make([]float64, 0, len(batch.Targets))
			for _, target := range batch.Targets {
				frequencies = append(frequencies, target.FrequencyHz)
			}
			label := batch.Targets[0].Label
			if len(batch.Targets) > 1 {
				label = fmt.Sprintf("%d channels in %.1f MHz capture", len(batch.Targets), float64(batch.SampleRate)/1e6)
			}
			r.mapper.BeginJobBatch(job.ID, sessionID, batchIndex, len(batches), targetIndex, len(targets), frequencies, label, listenFor)
			deadline := r.mapperTime().Add(listenFor)
			for {
				if device.Kind == "Simulator" {
					wait := batch.Targets[0].Dwell
					if wait > 500*time.Millisecond {
						wait = 500 * time.Millisecond
					}
					select {
					case <-handle.stop:
						return true, sessionID, nil
					case <-time.After(wait):
					}
					// Every simulated receiver exposes one stable active target per
					// pass so concurrent-job and provenance behavior is testable even
					// when a job contains fewer than four frequencies.
					for offset, target := range batch.Targets {
						active := targetIndex+offset == int(sessionID%uint64(len(targets)))
						identity := r.identifyMapperFrequencyAt(target.FrequencyHz, observationLocation(config))
						r.mapper.ObserveJob(job.ID, device.ID, config, target.FrequencyHz, active, -46+rand.Float64()*14, -84+rand.Float64()*4, identity.Mode, identity.Protocol, identity.Name, "")
						if active {
							r.mapper.SetIdentificationEvidence(target.FrequencyHz, identity.Source, identity.Confidence, identity.Verified, identity.Reason, identity.DistanceMiles, mapperScopeKey(target.FrequencyHz, config))
						}
					}
				} else {
					run := &mapperRunContext{JobID: job.ID, SessionID: sessionID, Config: config, Tuning: tuning,
						ConsecutiveFailures: &failures, ReceiverSession: handle.session, PreviousCapture: &previous}
					if !r.processSurveyBatch(handle.stop, profile, device, batch, run) {
						return true, sessionID, run.Failure
					}
					previous = run.Capture
				}
				if listenFor == 0 || !r.mapperTime().Before(deadline) {
					break
				}
			}
			targetIndex += len(batch.Targets)
		}
		r.mapper.CompleteJobPass(job.ID, sessionID)
	}
}

func mapperSurveyProfile(job MapperJob) ScanProfile {
	config := job.Config
	recordForLater := config.AnalysisPolicy == "manual" || config.AnalysisPolicy == "after-job"
	return ScanProfile{ID: "mapper-job-" + job.ID, Name: job.Name, Settings: SurveySettings{NoiseMarginDB: config.NoiseMarginDB,
		RecordAudio: recordForLater || len(config.Ranges) > 0 || config.Mode == "decipher" || config.Mode == "adaptive", RecordIQForUnknown: true, TranscribeVoice: config.Transcribe}}
}

func (r *Runtime) finishMapperJob(id string, sessionID uint64, runError error) {
	r.mapper.persistRecords()
	if sessionID != 0 {
		r.mapper.EndJobSession(id, sessionID)
	}
	if runError != nil {
		r.mapper.SetJobError(id, runError.Error())
	}
}

// processSurveyTarget captures one short window. Identify mode calls this
// repeatedly for the selected per-channel listen period, keeping memory use
// bounded and Stop responsive even when the period is measured in days.
func (r *Runtime) processSurveyTarget(stop <-chan struct{}, profile ScanProfile, device SDRDevice, target surveyTarget, mapperRun *mapperRunContext) bool {
	rate := liveSampleRate(device, target)
	if mapperRun != nil {
		rate = compatibleUserSampleRate(device, mapperRun.Config.SampleRateHz, rate)
	} else {
		// Saved-profile and Band Monitor controls must affect the sequential
		// survey path as well as the wideband-bank path. Without this, a one
		// channel Band Monitor silently fell back to its automatic rate.
		rate = compatibleUserSampleRate(device, profile.Settings.SampleRateHz, rate)
	}
	return r.processSurveyBatch(stop, profile, device, surveyTargetBatch{Targets: []surveyTarget{target}, SampleRate: rate}, mapperRun)
}

// processSurveyBatch captures one IQ window and fans it out through a bounded
// number of software VFOs. Every target therefore observes the same instant in
// time without opening competing receiver processes or multiplying USB load.
func (r *Runtime) processSurveyBatch(stop <-chan struct{}, profile ScanProfile, device SDRDevice, batch surveyTargetBatch, mapperRun *mapperRunContext) bool {
	spec, ok := mapperBatchCaptureSpec(device, batch)
	if !ok {
		return r.captureFailure(mapperRun, errors.New("Mapper channels do not fit inside the selected receiver bandwidth"))
	}
	if mapperRun != nil && mapperRun.NativeSchedule && mapperRun.Radio == nil && mapperRun.Config.ScanStrategy != "" {
		spec = stationShift(spec, device, batch, mapperRun.Visit)
	}
	if mapperRun != nil && mapperRun.Tuning != nil {
		spec = mapperRun.Tuning.apply(spec)
	} else {
		spec = applySurveyProfileControls(spec, profile.Settings)
	}
	duration := time.Duration(0)
	for _, target := range batch.Targets {
		if target.Dwell > duration {
			duration = target.Dwell
		}
	}
	clock := time.Now
	if mapperRun != nil {
		clock = r.mapperTime
	}
	batchStart := clock()
	capture := captureWindow
	if mapperRun != nil && mapperRun.Stream != nil {
		capture = mapperRun.Stream.capture
	}
	if mapperRun != nil && mapperRun.Radio != nil {
		capture = mapperRun.Radio.capture
	}
	if r.mapperCapture != nil {
		capture = r.mapperCapture
	}
	data, format, err := capture(device, spec, duration, stop)
	receivedAt := clock()
	stopped := surveyStopped(stop)
	if mapperRun != nil {
		mapperRun.Capture = newMapperCapture(mapperRun, device, spec, batch, batchStart, receivedAt)
		mapperRun.Capture.setMapperSamples(format, len(data), spec.SampleRateHz)
	}
	if err != nil {
		if mapperRun != nil {
			interval := &mapperRun.Capture
			interval.Error = err.Error()
			interval.Coverage.Outcome = "failed"
			if stopped {
				interval.Coverage.Outcome = "cancelled"
			}
			if writeErr := r.commitMapperCoverage(mapperRun, spec, max(0, clock().Sub(batchStart))); writeErr != nil {
				return r.captureFailure(mapperRun, writeErr)
			}
		}
		if stopped {
			return false
		}
		r.setRuntimeError(err.Error())
		if mapperRun != nil && mapperRun.ConsecutiveFailures != nil {
			*mapperRun.ConsecutiveFailures++
			if *mapperRun.ConsecutiveFailures >= 3 {
				return r.captureFailure(mapperRun, fmt.Errorf("receiver unavailable after three captures: %w", err))
			}
		}
		select {
		case <-stop:
			return false
		case <-time.After(350 * time.Millisecond):
		}
		return true
	}
	format = DetectSampleFormat(data, format)
	if mapperRun != nil {
		if mapperRun.ConsecutiveFailures != nil && !mapperRun.NativeSchedule {
			*mapperRun.ConsecutiveFailures = 0
		}
		interval := &mapperRun.Capture
		interval.setMapperSamples(format, len(data), spec.SampleRateHz)
		if mapperRun.Config.CapturePolicy == "archive" {
			// Preserve original bytes before IQ correction. This acquisition
			// record has no evaluated channels. A later record shares its ID.
			interval.Coverage.Outcome = "acquired"
			if err := writeCaptureInterval(r.dataDirectory, interval, spec, format, data, true, r.StorageStatus().Policy.IQCapBytes); err != nil {
				return r.captureFailure(mapperRun, err)
			}
		}
	}
	// Preserve raw ADC integrity before DC/IQ correction can cosmetically hide
	// a stuck component from the live telemetry.
	inputWarning := iqInputWarning(data, format)
	if mapperRun != nil && mapperRun.Tuning != nil && r.mapper != nil {
		status := mapperRun.Tuning.observe(data, format)
		r.mapper.UpdateJobTuning(mapperRun.JobID, mapperRun.SessionID, status)
	}
	// DC removal is the safe scan default, even before a receiver-specific
	// calibration has been saved. It suppresses the HackRF/RTL center spur.
	removeDC, iqGain, iqPhase, iqSwap := true, 1.0, 0.0, false
	if calibration := device.Calibration; calibration != nil {
		removeDC, iqGain, iqPhase, iqSwap = calibration.DCRemoval, calibration.IQGain, calibration.IQPhase, calibration.IQSwap
	}
	ApplyIQCorrection(data, format, removeDC, iqGain, iqPhase, iqSwap)
	r.updateSpectrum(device.ID, spec, data, format)
	// Measure every software VFO from one shared FFT. Previously each target
	// repeated the same FFT before discovering whether it was quiet, which made
	// wide HackRF captures CPU-bound long before they reached the RF bandwidth
	// limit. Demodulation and classification remain per-hit below.
	definitions := make([]ChannelDefinition, 0, len(batch.Targets))
	for index, target := range batch.Targets {
		bandwidth := surveyDetectorBandwidth(target, spec.SampleRateHz)
		definitions = append(definitions, ChannelDefinition{ID: fmt.Sprintf("mapper-%d", index), FrequencyHz: target.FrequencyHz, BandwidthHz: bandwidth})
	}
	measure := MeasureChannelSpectrum
	quick := mapperRun != nil && mapperRun.NativeSchedule && mapperRun.Config.ScanStrategy != ""
	if quick {
		measure = stationSpectrum
	}
	levels, spectrumErr := measure(data, format, spec.SampleRateHz, float64(spec.CenterFrequencyHz), definitions)
	keepRunning := true
	if mapperRun != nil && inputWarning != "" {
		spectrumErr = errors.New(inputWarning)
	}
	if spectrumErr != nil {
		r.setRuntimeError(spectrumErr.Error())
		if mapperRun != nil {
			mapperRun.Capture.Error = spectrumErr.Error()
		}
	} else {
		var hints map[int]string
		if quick {
			if mapperRun.Health != nil && !surveyStopped(stop) {
				changed, reset := mapperRun.Health.observe(mapperRun.WindowIndex, definitions, levels, receivedAt, mapperRun.Stream != nil && mapperRun.Stream.cmd != nil)
				if reset {
					mapperRun.Stream.close()
				}
				if changed {
					r.mapper.recordStationHealth(mapperRun)
				}
			}
			if mapperRun.Radio == nil {
				hints = stationHints(data, format, spec, definitions, levels, mapperRun.Visit)
			}
		}
		var quiet []MapperObservation
		if mapperRun != nil && r.mapper != nil {
			quiet = make([]MapperObservation, 0, min(len(batch.Targets), mapperQuietWriteLimit))
		}
		flushQuiet := func() bool {
			saved := r.saveMapperQuietChecks(mapperRun, quiet)
			quiet = quiet[:0]
			return saved
		}
		for index, target := range batch.Targets {
			if surveyStopped(stop) {
				keepRunning = false
				break
			}
			level, measured := levels[definitions[index].ID]
			if peakAdjusted := level.PeakDB - 12; peakAdjusted > level.SignalDB {
				level.SignalDB = peakAdjusted
			}
			if quick && !measured {
				keepRunning = r.captureFailure(mapperRun, errors.New("channel outside measured spectrum"))
				break
			}
			if quiet != nil && measured && (quick || level.SignalDB-level.NoiseDB < surveyPreliminaryMarginDB) {
				active := quick && level.SignalDB-level.NoiseDB >= mapperDetectionMargin(mapperRun.Config, level, SignalIntelligence{})
				r.clearRuntimeError()
				r.updateMixerActivity(target.FrequencyHz, 0, false)
				capture := &mapperRun.Capture
				quiet = append(quiet, newMapperObservation(mapperRun.JobID, device.ID, mapperRun.Config,
					target.FrequencyHz, active, level.SignalDB, level.NoiseDB, "", "", "", "", capture,
					surveyDetectorBandwidth(target, capture.SampleRateHz)))
				if active {
					quiet[len(quiet)-1].SignalHint = hints[index]
				}
				if len(quiet) == cap(quiet) && !flushQuiet() {
					keepRunning = false
					break
				}
				continue
			}
			// Keep the observation order and commit quiet checks before any
			// per-hit activity can publish evidence or stop the batch.
			if !flushQuiet() || !r.processSurveyTargetCapture(stop, profile, device, target, mapperRun, spec, data, format, inputWarning, &level, measured) {
				keepRunning = false
				break
			}
		}
		// On Stop, retain the successfully measured prefix and only report
		// those channels as evaluated.
		if !flushQuiet() {
			keepRunning = false
		}
	}
	if mapperRun != nil {
		interval := &mapperRun.Capture
		switch len(interval.Coverage.Channels) {
		case len(batch.Targets):
			interval.Coverage.Outcome = "evaluated"
		case 0:
			interval.Coverage.Outcome = "failed"
			if surveyStopped(stop) {
				interval.Coverage.Outcome = "cancelled"
			}
		default:
			interval.Coverage.Outcome = "partly_evaluated"
		}
		if mapperRun.NativeSchedule {
			// Charge mandatory capture work through its durable checkpoint.
			if err := r.mapper.syncObservations(); err != nil {
				return r.captureFailure(mapperRun, err)
			}
		}
		if err := r.commitMapperCoverage(mapperRun, spec, max(0, clock().Sub(batchStart))); err != nil {
			return r.captureFailure(mapperRun, err)
		}
		if keepRunning && mapperRun.Radio != nil && interval.Coverage.Outcome == "evaluated" && !surveyStopped(stop) {
			if err := mapperRun.Radio.publish(r.audioHub, mapperRun, data, format, spec, clock()); err != nil {
				return r.captureFailure(mapperRun, err)
			}
		}
		if mapperRun.NativeSchedule && mapperRun.ConsecutiveFailures != nil && keepRunning {
			if interval.Coverage.Outcome == "evaluated" {
				*mapperRun.ConsecutiveFailures = 0
			} else {
				*mapperRun.ConsecutiveFailures++
				if *mapperRun.ConsecutiveFailures >= 3 {
					return r.captureFailure(mapperRun, errors.New("three consecutive Mapper batches were not fully evaluated"))
				}
			}
		}
	}
	return keepRunning
}

func applySurveyProfileControls(spec CaptureSpec, settings SurveySettings) CaptureSpec {
	if settings.GainDB > 0 {
		spec.GainDB = settings.GainDB
	}
	if settings.LNAGainDB != nil {
		spec.LNAGainDB = *settings.LNAGainDB
	}
	if settings.VGAGainDB != nil {
		spec.VGAGainDB = *settings.VGAGainDB
		spec.IndependentGains = true
	}
	if settings.AmpEnabled != nil {
		spec.AmpEnabled = *settings.AmpEnabled
	}
	spec.AutoGain = settings.AutoGain
	return spec
}

func (r *Runtime) processSurveyTargetCapture(stop <-chan struct{}, profile ScanProfile, device SDRDevice, target surveyTarget, mapperRun *mapperRunContext, spec CaptureSpec, data []byte, format SampleFormat, inputWarning string, measuredLevel *ChannelSpectrumLevel, measured bool) bool {
	rate := spec.SampleRateHz
	level := ChannelSpectrumLevel{}
	if measuredLevel != nil {
		level = *measuredLevel
	} else {
		var err error
		level, measured, err = measureSurveyTarget(data, format, rate, float64(spec.CenterFrequencyHz), target)
		if err != nil {
			r.setRuntimeError(err.Error())
			return true
		}
	}
	// Use the inexpensive shared spectrum result to reject noise before running
	// per-channel classification and demodulation.
	// Three dB is only a cheap prefilter. The configured sensitivity and the
	// adaptive noise margin are applied after classification below; using the
	// final threshold here would discard weak signals before Auto could examine
	// them.
	preliminarySNR := level.SignalDB - level.NoiseDB
	if !measured || preliminarySNR < surveyPreliminaryMarginDB {
		r.clearRuntimeError()
		r.updateMixerActivity(target.FrequencyHz, 0, false)
		if measured && mapperRun != nil && r.mapper != nil {
			if !r.observeSurveyChannel(mapperRun, device, target, false, level, "", "", "") {
				return r.captureFailure(mapperRun, r.mapper.recoveryError())
			}
		}
		return true
	}
	deferredArchive := mapperRun != nil && mapperRun.Config.CapturePolicy == "archive" && mapperRun.Config.AnalysisPolicy != "live" && mapperRun.Config.AnalysisPolicy != ""
	analysis := SignalIntelligence{Modulation: "UNKNOWN", Engine: "deferred", Summary: "Original IQ saved; waveform analysis deferred"}
	if !deferredArchive {
		analysis = AnalyzeSignalIQ(data, format, rate, target.FrequencyHz-float64(spec.CenterFrequencyHz), target.BandwidthHz)
		r.mu.RLock()
		analysis = applyRFClassifier(TransmissionEvent{FrequencyHz: target.FrequencyHz, BandwidthHz: target.BandwidthHz, SignalDBFS: level.SignalDB, NoiseDBFS: level.NoiseDB, Modulation: analysis.Modulation, Analysis: &analysis}, analysis, r.rfClassifier)
		r.mu.RUnlock()
	}
	if mapperRun != nil {
		mapperRun.Identification = r.identifyMapperFrequencyAt(target.FrequencyHz, observationLocation(mapperRun.Config))
		assignedDecoder := cmp.Or(mapperRun.Config.PreferredDecoder, stringValue(target.Decoder), mapperRun.Identification.Decoder)
		target.Decoder = optionalString(mapperDecoderRequest(target.FrequencyHz, assignedDecoder, &analysis))
	}
	demodulationMode := demodulationModeForDecoder(target.Mode, stringValue(target.Decoder))
	if strings.EqualFold(demodulationMode, "auto") || strings.TrimSpace(demodulationMode) == "" {
		demodulationMode = strings.ToLower(analysis.Modulation)
		if demodulationMode != "am" && demodulationMode != "wfm" && demodulationMode != "nfm" {
			demodulationMode = "nfm"
		}
	}
	result := DemodulationResult{}
	if !deferredArchive {
		var err error
		audioMode := demodulationMode
		// DSD needs flat discriminator baseband, without speech de-emphasis.
		if mapperRun != nil && canonicalDecoderID(stringValue(target.Decoder)) == "dsd-fme" {
			audioMode = "discriminator"
		}
		result, err = DemodulateIQ(data, format, rate, target.FrequencyHz-float64(spec.CenterFrequencyHz), audioMode)
		if err != nil {
			return r.captureFailure(mapperRun, err)
		}
	}
	if mapperRun != nil && !deferredArchive {
		switch stringValue(target.Decoder) {
		case "dsd-fme":
			if p25Sync(result.Audio, result.AudioRateHz) {
				target.Decoder = optionalString("p25p1")
			}
		case "":
			// A C4FM signal can look like NFM to the broad classifier. Check
			// the raw phase discriminator before committing a voice-only label.
			if mapperRun.Config.PreferredMode == "auto" && target.BandwidthHz >= 10000 && target.BandwidthHz <= 25000 && level.SignalDB-level.NoiseDB >= 10 {
				preview := data[:min(len(data), rate)]
				flat, err := DemodulateIQ(preview, format, rate, target.FrequencyHz-float64(spec.CenterFrequencyHz), "discriminator")
				if err == nil && p25Sync(flat.Audio, flat.AudioRateHz) {
					if len(preview) < len(data) {
						flat, err = DemodulateIQ(data, format, rate, target.FrequencyHz-float64(spec.CenterFrequencyHz), "discriminator")
					}
					if err == nil {
						target.Decoder = optionalString("p25p1")
						result = flat
					}
				}
			}
		}
	}
	margin := profile.Settings.NoiseMarginDB
	if mapperRun != nil {
		margin = mapperDetectionMargin(mapperRun.Config, level, analysis)
		if mapperRun.Tuning != nil && r.mapper != nil {
			r.mapper.UpdateJobTuning(mapperRun.JobID, mapperRun.SessionID, mapperRun.Tuning.setNoiseMargin(margin))
		}
	} else if margin < 6 {
		margin = 6
	}
	snr := level.SignalDB - level.NoiseDB
	// A complete capture and measurement clears transient USB/EOF notices even
	// when this particular channel is only noise. Otherwise one brief receiver
	// reset can leave the whole app showing an error indefinitely.
	r.clearRuntimeError()
	active := measured && snr >= margin
	telemetry := ReceiverTelemetry{DeviceID: device.ID, HardwareCenterHz: float64(spec.CenterFrequencyHz), ListenFrequencyHz: target.FrequencyHz,
		SampleRateHz: spec.SampleRateHz, SignalDBFS: level.SignalDB, NoiseDBFS: level.NoiseDB, PeakDBFS: level.PeakDB,
		ClippedPercent: clippedIQPercent(data, format), InputWarning: inputWarning, SignalDetected: active, SquelchOpen: active, AutoGain: spec.AutoGain, GainDB: spec.GainDB, LNAGainDB: spec.LNAGainDB, VGAGainDB: spec.VGAGainDB, AmpEnabled: spec.AmpEnabled}
	telemetry.Overloaded = telemetry.ClippedPercent >= .5
	r.updateReceiverTelemetry(telemetry, &analysis)
	if !active {
		r.updateMixerActivity(target.FrequencyHz, 0, false)
		// Band Monitor is a listener, not merely a scanner. Publish the selected
		// analog channel even when scan squelch is closed, but do not turn quiet
		// RF into events, recordings, or Mapper hits.
		if profile.Settings.MonitorOpen && !deferredArchive && len(result.Audio) > 0 && r.audioHub != nil {
			applyAudioAGC(result.Audio)
			channelID := r.mixerChannelID(target.FrequencyHz)
			if channelID == "" {
				channelID = "band-monitor-channel"
			}
			r.audioHub.Publish(AudioFrame{ChannelID: channelID, SampleRate: result.AudioRateHz, Samples: result.Audio})
		}
		if measured && mapperRun != nil && r.mapper != nil {
			if !r.observeSurveyChannel(mapperRun, device, target, false, level, "", "", "") {
				return r.captureFailure(mapperRun, r.mapper.recoveryError())
			}
		}
		return true
	}
	label := target.Label
	mode := strings.ToUpper(target.Mode)
	if mode == "" || mode == "AUTO" {
		mode = analysis.Modulation
		if (mode == "UNKNOWN" || mode == "CARRIER") && !deferredArchive {
			mode = strings.ToUpper(demodulationMode)
		}
	}
	protocol := target.Decoder
	confidence := .72
	identificationSource := ""
	candidate, hasCandidate := decoderCandidate(target.FrequencyHz, stringValue(target.Decoder))
	if mapperRun != nil {
		identity := mapperRun.Identification
		if identity.Name != "" {
			label = identity.Name
		}
		if identity.Mode != "" {
			mode = identity.Mode
		}
		if identity.Protocol != "" {
			protocol = &identity.Protocol
		}
		confidence = math.Max(confidence, identity.Confidence)
		identificationSource = identity.Source
	}
	if hasCandidate {
		if mapperRun == nil || !mapperRun.Identification.Verified || mapperRun.Identification.Protocol == "" {
			protocol = &candidate.Protocol
			if label == "" || label == target.Label {
				label = candidate.Label
			}
			if mode == "" || mode == "AUTO" || mode == "NFM" {
				mode = candidate.Mode
			}
		}
		if identificationSource == "" {
			identificationSource = "Decoder target · " + candidate.DecoderID
		}
	}
	if mapperRun != nil && r.mapper != nil {
		protocolName := ""
		if protocol != nil {
			protocolName = *protocol
		}
		if !r.observeSurveyChannel(mapperRun, device, target, true, level, mode, protocolName, label) {
			return r.captureFailure(mapperRun, r.mapper.recoveryError())
		}
		identity := mapperRun.Identification
		r.mapper.SetIdentificationEvidence(target.FrequencyHz, identificationSource, confidence, identity.Verified, identity.Reason, identity.DistanceMiles, mapperScopeKey(target.FrequencyHz, mapperRun.Config))
		r.mapper.SetSignalIntelligence(target.FrequencyHz, analysis, mapperScopeKey(target.FrequencyHz, mapperRun.Config))
		if hasCandidate {
			r.mapper.SetDecoderEvidence(target.FrequencyHz, candidate.DecoderID, "candidate", candidate.Reason, r.decoderReady(candidate.DecoderID), mapperScopeKey(target.FrequencyHz, mapperRun.Config))
		}
	}
	mixerLevel := clamp((snr-margin)/24+.1, .08, 1)
	r.updateMixerActivity(target.FrequencyHz, mixerLevel, true)
	if channelID := r.mixerChannelID(target.FrequencyHz); channelID != "" && r.audioHub != nil {
		r.audioHub.Publish(AudioFrame{ChannelID: channelID, SampleRate: result.AudioRateHz, Samples: result.Audio})
	}
	event := TransmissionEvent{ID: NewID(), StartedAt: time.Now().Add(-time.Duration(sampleBufferSeconds(format, len(data), rate) * float64(time.Second))), DurationSeconds: sampleBufferSeconds(format, len(data), rate),
		FrequencyHz: target.FrequencyHz, BandwidthHz: target.BandwidthHz, SignalDBFS: level.SignalDB,
		NoiseDBFS: level.NoiseDB, Modulation: mode, ProtocolName: protocol, Label: &label,
		DeviceID: device.ID, Confidence: math.Max(confidence, analysis.Confidence), Analysis: &analysis}
	analyzeHit := mapperRun != nil && (mapperRun.NativeSchedule || mapperRun.Config.Mode == "adaptive")
	if mapperRun != nil {
		event.MapperRecordKey = mapperScopeKey(event.FrequencyHz, mapperRun.Config)
		event.MapperJobID = mapperRun.JobID
		event.CaptureID = mapperRun.Capture.ID
		event.CapturePolicy = mapperRun.Config.CapturePolicy
		if !mapperRun.Capture.ReceivedAt.IsZero() {
			event.StartedAt = mapperRun.Capture.ReceivedAt
			if mapperRun.Capture.Coverage != nil {
				event.CaptureTiming = mapperRun.Capture.Coverage.Timing
			}
		}
		event.RequestedDecoder = stringValue(target.Decoder)
		event.AnalysisPolicy = firstNonEmpty(mapperRun.Config.AnalysisPolicy, "live")
		event.IQRetentionPolicy = firstNonEmpty(mapperRun.Config.RejectedIQPolicy, "quarantine")
		if event.AnalysisPolicy != "live" || analyzeHit {
			event.AnalysisStatus = "pending"
		}
	}
	if (mode == "NFM" || mode == "FM") && len(result.Audio) > 0 {
		if tone, _, detected := DetectCTCSS(result.Audio, result.AudioRateHz); detected {
			event.CTCSSHz = &tone
		}
	}
	if mapperRun != nil && r.mapper != nil {
		event.Location = observationLocation(mapperRun.Config)
	}
	if profile.Settings.RecordAudio && len(result.Audio) > 0 {
		filename := fmt.Sprintf("%s-%.0f-%s-%s.wav", time.Now().UTC().Format("20060102T150405.000Z"), target.FrequencyHz, strings.ToLower(mode), event.ID)
		path := filepath.Join(r.dataDirectory, "Recordings", time.Now().UTC().Format("2006-01-02"), filename)
		if err := WriteMonoWAV(path, result.Audio, result.AudioRateHz); err == nil {
			event.AudioPath = &path
		} else {
			return r.captureFailure(mapperRun, fmt.Errorf("audio write: %w", err))
		}
	}
	unknownProtocol := mapperRun != nil || protocol == nil || strings.Contains(strings.ToLower(stringValue(protocol)), "candidate") || analysis.Modulation == "UNKNOWN"
	evidenceSpec := spec
	if mapperRun != nil && mapperRun.Capture.IQPath != "" {
		event.IQPath = ptr(mapperRun.Capture.IQPath)
	} else if profile.Settings.RecordIQForUnknown && unknownProtocol && len(data) > 0 {
		maximumBytes := len(data) // retain the complete observed interval
		if maximumBytes > len(data) {
			maximumBytes = len(data)
		}
		originalRate, originalBytes := spec.SampleRateHz, maximumBytes
		evidenceBandwidth := target.BandwidthHz
		if hasCandidate && decoderNeedsIQ(candidate.DecoderID) {
			evidenceBandwidth = decoderBandwidthHz(candidate.DecoderID, evidenceBandwidth)
		}
		compacted, compactedSpec, compactedFormat := compactIQEvidence(data[:maximumBytes], format, spec, target.FrequencyHz, evidenceBandwidth)
		evidenceSpec = compactedSpec
		if path, writeErr := writeIQEvidence(r.dataDirectory, target.FrequencyHz, compactedSpec, compactedFormat, compacted); writeErr == nil {
			event.IQPath = &path
			if err := setIQCaptureOrigin(path, originalRate, originalBytes); err != nil {
				return r.captureFailure(mapperRun, err)
			}
		} else {
			return r.captureFailure(mapperRun, fmt.Errorf("IQ write: %w", writeErr))
		}
	}
	deferAnalysis := mapperRun != nil && mapperRun.Config.AnalysisPolicy != "" && mapperRun.Config.AnalysisPolicy != "live"
	event.TranscriptionRequested = !deferAnalysis && !analyzeHit && profile.Settings.TranscribeVoice && event.AudioPath != nil
	liveAdaptive := !deferAnalysis && analyzeHit && event.IQPath != nil
	admitted := liveAdaptive && r.analysisWork.claim(event, "live")
	if admitted {
		event.AnalysisStatus = "running"
	}
	if err := r.Events.Append(event); err != nil {
		if admitted {
			r.analysisWork.finishLive(event.ID, "failed", "event storage: "+err.Error())
			r.releaseAnalysis(event.ID)
		}
		return r.captureFailure(mapperRun, err)
	}
	if liveAdaptive {
		if admitted {
			go r.deepAnalyzeMapperEvent(stop, event, candidate, hasCandidate && r.decoderReady(candidate.DecoderID), result.Audio, result.AudioRateHz, evidenceSpec, profile.Settings.TranscribeVoice)
		}
	} else if !deferAnalysis && hasCandidate && r.decoderReady(candidate.DecoderID) {
		decoderIQPath := stringValue(event.IQPath)
		decoderIQCleanup := func() {}
		if decoderIQPath == "" && decoderNeedsIQ(candidate.DecoderID) {
			var temporaryIQErr error
			decoderIQPath, decoderIQCleanup, temporaryIQErr = writeTransientDecoderIQ(data, format)
			if temporaryIQErr != nil {
				r.setRuntimeError("live decoder IQ: " + temporaryIQErr.Error())
			}
		}
		go func() {
			defer decoderIQCleanup()
			r.decodeEvent(stop, event, candidate.DecoderID, result.Audio, result.AudioRateHz, evidenceSpec, decoderIQPath)
		}()
	}
	if !deferAnalysis && !liveAdaptive && profile.Settings.TranscribeVoice && event.AudioPath != nil {
		go r.transcribeEvent(stop, event.ID, event.FrequencyHz, *event.AudioPath)
	}
	return true
}

func (r *Runtime) deepAnalyzeMapperEvent(stop <-chan struct{}, event TransmissionEvent, candidate DecoderCandidate, decode bool, audio []int16, audioRate int, spec CaptureSpec, transcribe bool) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	defer r.releaseAnalysis(event.ID)
	outcome, note, modelTarget := "", "", ""
	defer func() {
		if outcome == "success" {
			r.analysisWork.stage(event.ID, "model suggestion saved", modelTarget)
		}
		r.analysisWork.finishLive(event.ID, outcome, note)
	}()
	stage := func(stage, target string) { r.analysisWork.stage(event.ID, stage, target) }
	fail := func(err error) {
		state := "error"
		outcome, note = "failed", err.Error()
		var deferred deferredModelError
		switch {
		case errors.As(err, &deferred):
			state, outcome = waitingForModel, "deferred"
		case ctx.Err() != nil:
			state, outcome = "pending", "canceled"
		default:
			r.setRuntimeError("IQ evidence analysis: " + note)
		}
		if commitErr := r.Events.UpdateAnalysisStatus(event.ID, state, note); commitErr != nil {
			outcome, note = "failed", "analysis storage: "+commitErr.Error()
			r.setRuntimeError(note)
		}
	}
	if err := ctx.Err(); err != nil {
		fail(err)
		return
	}
	if decode {
		stage("decoding", "station")
		messages, err := runCandidateDecoder(ctx, candidate.DecoderID, audio, audioRate, stringValue(event.IQPath), event.FrequencyHz, spec)
		if len(messages) > 0 {
			if err = r.Events.UpdateDecoderMessages(event.ID, messages); err != nil {
				fail(err)
				return
			}
			if r.mapper != nil {
				r.mapper.SetDecodedMessages(event.FrequencyHz, candidate.DecoderID, messages, event.MapperRecordKey)
			}
		} else if err != nil {
			fail(err)
			return
		}
	}
	if transcribe && event.AudioPath != nil && r.transcriber != nil {
		stage("transcribing", "station")
		text, err := r.transcriber.Transcribe(ctx, *event.AudioPath)
		if err != nil {
			fail(err)
			return
		}
		if text != "" {
			if err = r.Events.UpdateTranscript(event.ID, text); err != nil {
				fail(err)
				return
			}
			if r.mapper != nil {
				r.mapper.SetTranscript(event.FrequencyHz, text, event.MapperRecordKey)
			}
		}
	}
	var config LocalAIConfig
	if r.localAI != nil {
		r.localAI.mu.RLock()
		config = normalizeLocalAIConfig(r.localAI.config)
		r.localAI.mu.RUnlock()
	}
	if err := ctx.Err(); err != nil {
		fail(err)
		return
	}
	if config.Enabled {
		current, ok := r.Events.Get(event.ID)
		if !ok {
			fail(ErrNotFound)
			return
		}
		suggestion, err := r.localAI.analyzeRouted(ctx, current, config, stage, func(e TransmissionEvent) error {
			if r.deepQueue == nil {
				return errors.New("home analysis queue is unavailable")
			}
			_, _, err := r.deepQueue.enqueue(e, true)
			return err
		})
		if err != nil {
			fail(err)
			return
		}
		if err := ctx.Err(); err != nil {
			fail(err)
			return
		}
		modelTarget = "local"
		if strings.HasPrefix(suggestion.Engine, "GP-SDR home model · ") {
			modelTarget = "home"
		}
		stage("committing model suggestion", modelTarget)
		at := time.Now().UTC()
		if _, err := r.Events.updateModelSuggestion(event.ID, suggestion, at, true); err != nil {
			fail(err)
			return
		}
		if r.mapper != nil {
			r.mapper.setModelSuggestion(event.FrequencyHz, suggestion, at, event.MapperRecordKey)
		}
		outcome = "success"
	} else if err := r.Events.UpdateAnalysisStatus(event.ID, "complete", ""); err != nil {
		fail(err)
		return
	}
	stage("finalizing evidence", "station")
	if err := r.finalizeDeferredEvidence(event); err != nil {
		// Once the suggestion is durable, report a retention failure separately
		// and preserve its input for reconciliation.
		r.setRuntimeError("Live analysis retention: " + err.Error())
	}
}

func (r *Runtime) decodeEvent(stop <-chan struct{}, event TransmissionEvent, decoderID string, audio []int16, audioRate int, spec CaptureSpec, suppliedIQPath string) {
	decoderContext, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-stop:
			cancel()
		case <-decoderContext.Done():
		}
	}()
	iqPath := suppliedIQPath
	if iqPath == "" && event.IQPath != nil {
		iqPath = *event.IQPath
	}
	var messages []DecoderMessage
	if canonicalDecoderID(decoderID) == "dsd-fme" {
		hint := digitalVoiceDecoderHint(decoderID, event.Modulation, stringValue(event.ProtocolName))
		decoded, _ := runDSDFME(decoderContext, hint, audio, audioRate)
		messages = decoded.Messages
		if len(decoded.Audio) > 0 && decoded.SampleRate > 0 && r.audioHub != nil {
			channelID := r.mixerChannelID(event.FrequencyHz)
			if channelID == "" {
				channelID = "quick-tune-channel"
			}
			r.audioHub.Publish(AudioFrame{ChannelID: channelID, SampleRate: decoded.SampleRate, Samples: decoded.Audio})
		}
	} else {
		messages, _ = runCandidateDecoder(decoderContext, decoderID, audio, audioRate, iqPath, event.FrequencyHz, spec)
	}
	// Several command-line decoders return a non-zero exit code after EOF even
	// when they emitted valid frames. Parsed frames are the authoritative result.
	if len(messages) == 0 {
		return
	}
	if err := r.Events.UpdateDecoderMessages(event.ID, messages); err != nil {
		r.setRuntimeError("Decoder result storage: " + err.Error())
		return
	}
	if r.mapper != nil {
		r.mapper.SetDecodedMessages(event.FrequencyHz, decoderID, messages, event.MapperRecordKey)
	}
	r.analyzeEventWithLocalAI(decoderContext, event.ID, event.FrequencyHz)
}

func (r *Runtime) analyzeEventWithLocalAI(ctx context.Context, eventID string, frequencyHz float64) {
	if r.localAI == nil {
		return
	}
	if !r.analysisWork.claim(TransmissionEvent{ID: eventID}, "decoder") {
		return
	}
	defer r.releaseAnalysis(eventID)
	event, ok := r.Events.Get(eventID)
	if !ok {
		return
	}
	analysis, err := r.localAI.Analyze(ctx, event)
	if err != nil {
		r.localAI.mu.RLock()
		remoteEnabled := r.localAI.config.RemoteEnabled
		r.localAI.mu.RUnlock()
		if ctx.Err() == nil && remoteEnabled && r.deepQueue != nil {
			if _, _, queueErr := r.deepQueue.Enqueue(event); queueErr == nil {
				go r.ProcessDeepAnalysis(context.Background(), 1)
			}
		}
		return
	}
	at := time.Now().UTC()
	if _, err := r.Events.updateModelSuggestion(eventID, analysis, at, false); err != nil {
		r.setRuntimeError("Analysis result storage: " + err.Error())
		return
	}
	if r.mapper != nil {
		r.mapper.setModelSuggestion(frequencyHz, analysis, at, event.MapperRecordKey)
	}
}

type mapperIdentification struct {
	Decoder       string
	Name          string
	Mode          string
	Protocol      string
	Confidence    float64
	Source        string
	Verified      bool
	Reason        string
	DistanceMiles *float64
}

func (r *Runtime) identifyMapperFrequency(frequencyHz float64) (name, mode, protocol string, confidence float64, source string) {
	identity := r.identifyMapperFrequencyAt(frequencyHz, nil)
	return identity.Name, identity.Mode, identity.Protocol, identity.Confidence, identity.Source
}

func (r *Runtime) identifyMapperFrequencyAt(frequencyHz float64, location *ObservationLocation) mapperIdentification {
	profiles := r.Profiles.All()
	// Qualified references outrank ordinary saved profiles at the same frequency.
	sort.SliceStable(profiles, func(i, j int) bool {
		iVerified, _, _, _ := radioReferenceProfileEligibility(profiles[i], location)
		jVerified, _, _, _ := radioReferenceProfileEligibility(profiles[j], location)
		return iVerified && !jVerified
	})
	for _, profile := range profiles {
		if profile.ID == "mapper-session" {
			continue
		}
		profileSource := "Saved profile · " + profile.Name
		verified, reason, distance, allowed := false, "", (*float64)(nil), true
		if strings.HasPrefix(profile.ID, "localdb-") {
			profileSource = "Local database · " + profile.Name
		} else if strings.Contains(strings.ToLower(profile.Summary), "radioreference") {
			profileSource = "RadioReference import · " + profile.Name
			verified, reason, distance, allowed = radioReferenceProfileEligibility(profile, location)
			if !allowed {
				continue
			}
		}
		for _, channel := range profile.Channels {
			if math.Abs(channel.FrequencyHz-frequencyHz) > 1 {
				continue
			}
			channelMode := strings.ToUpper(channel.Mode)
			channelProtocol := ""
			if assigned := strings.TrimSpace(stringValue(channel.Decoder)); assigned != "" {
				channelProtocol = assigned
				if candidate, ok := decoderCandidate(frequencyHz, channelProtocol); ok {
					source := profileSource
					protocol := candidate.Protocol
					if verified {
						protocol = strings.TrimSuffix(protocol, " candidate")
					} else {
						source = "Decoder target · " + candidate.DecoderID
					}
					return mapperIdentification{Name: firstNonEmpty(channel.Name, candidate.Label), Mode: candidate.Mode, Protocol: protocol, Decoder: candidate.DecoderID,
						Confidence: map[bool]float64{true: .98, false: .64}[verified], Source: source, Verified: verified, Reason: reason, DistanceMiles: distance}
				}
			}
			if channelProtocol == "" {
				if channelMode == "AM" {
					channelProtocol = "Analog AM"
				} else if channelMode == "WFM" || channelMode == "NFM" || channelMode == "FM" {
					channelProtocol = "Analog FM"
				}
			}
			decoder := ""
			if verified && digitalVoiceProtocol(channelMode) != "Digital voice" {
				decoder = decoderForMode(channelMode)
				if protocol := digitalVoiceProtocol(channelMode); protocol != "" {
					channelProtocol = protocol
					decoder = strings.ToLower(channelMode)
				} else if decoder != "" {
					channelProtocol = strings.TrimSuffix(candidateForDecoder(decoder, frequencyHz/1e6, true).Protocol, " candidate")
				}
			}
			return mapperIdentification{Name: channel.Name, Mode: channelMode, Protocol: channelProtocol, Decoder: decoder, Confidence: .98,
				Source: profileSource, Verified: verified, Reason: reason, DistanceMiles: distance}
		}
		for _, system := range profile.P25Systems {
			for _, controlFrequency := range system.ControlChannelsHz {
				if math.Abs(controlFrequency-frequencyHz) <= 1 {
					decoder := ""
					if verified {
						decoder = "p25"
					}
					return mapperIdentification{Name: system.Name, Mode: "DIGITAL", Protocol: "P25 trunked control", Decoder: decoder, Confidence: .99,
						Source: profileSource, Verified: verified, Reason: reason, DistanceMiles: distance}
				}
			}
		}
	}
	name, mode, protocol, confidence := identifyMappedFrequency(frequencyHz)
	source := ""
	if candidate, ok := decoderCandidate(frequencyHz, ""); ok {
		if name == "" {
			name = candidate.Label
		}
		if mode == "" {
			mode = candidate.Mode
		}
		protocol = candidate.Protocol
		confidence = math.Max(confidence, .64)
		if source == "" {
			source = "Built-in decoder target · " + candidate.DecoderID
		}
	}
	if name != "" {
		if source == "" {
			source = "Built-in US band plan"
		}
	}
	return mapperIdentification{Name: name, Mode: mode, Protocol: protocol, Confidence: confidence, Source: source}
}

func radioReferenceProfileEligibility(profile ScanProfile, location *ObservationLocation) (verified bool, reason string, distanceMiles *float64, allowed bool) {
	area := profile.ReferenceArea
	if area == nil || !strings.EqualFold(strings.TrimSpace(area.Provider), "RadioReference") || location == nil {
		return false, "", nil, false
	}
	distance := haversineMiles(location.Latitude, location.Longitude, area.Latitude, area.Longitude)
	allowedRadius := math.Max(5, area.RadiusMiles)
	if location.Precision == "city" {
		allowedRadius += 10
	} else if location.Precision == "approximate" {
		allowedRadius += 2
	}
	if distance > allowedRadius {
		return false, "", &distance, false
	}
	reason = fmt.Sprintf("RadioReference frequency match %.1f miles from the imported %s area", distance, firstNonEmpty(area.Label, profile.Name))
	return true, reason, &distance, true
}

func identifyMappedFrequency(frequencyHz float64) (name, mode, protocol string, confidence float64) {
	MHz := frequencyHz / 1e6
	switch {
	case MHz >= 88 && MHz <= 108:
		return "FM broadcast", "WFM", "Analog FM", .9
	case MHz >= 108 && MHz < 118:
		return "Aircraft navigation", "AM", "Aviation", .7
	case MHz >= 118 && MHz <= 137:
		return "Aircraft voice", "AM", "Aviation AM", .85
	case math.Abs(MHz-1090) <= .5:
		return "Aircraft transponder", "DIGITAL", "ADS-B / Mode S candidate", .72
	case MHz >= 162.4 && MHz <= 162.55:
		return "NOAA Weather Radio", "NFM", "Analog FM", .9
	case MHz >= 462.5 && MHz <= 467.75:
		return "GMRS / FRS", "NFM", "Analog or digital land mobile", .75
	case MHz >= 769 && MHz <= 775:
		return "700 MHz public safety", "DIGITAL", "Likely P25", .78
	case MHz >= 851 && MHz <= 869:
		return "800 MHz trunked radio", "DIGITAL", "P25 or land mobile", .72
	}
	return "", "", "", 0
}

func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func (r *Runtime) decoderReady(requested string) bool {
	id := canonicalDecoderID(requested)
	if id == "multimon-ng" && len(multimonModes(requested)) == 0 {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, decoder := range r.decoders {
		if decoder.ID == id {
			return decoder.State == "ready"
		}
	}
	return false
}

func (r *Runtime) mixerChannelID(frequencyHz float64) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, item := range r.mixer {
		if math.Abs(item.Channel.FrequencyHz-frequencyHz) < 1 {
			return item.ID
		}
	}
	return ""
}

// Queue survives receiver Stop; saved intent lets startup recover enqueue failures.
func (r *Runtime) transcribeEvent(stop <-chan struct{}, eventID string, frequencyHz float64, wavPath string) {
	if r.analogTranscription == nil {
		return
	}
	if err := r.analogTranscription.enqueue(eventID, false); err != nil {
		r.setRuntimeError("Queue transcription: " + err.Error())
	}
}

func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

type widebandTransmission struct {
	channel   ChannelDefinition
	startedAt time.Time
	audio     []int16
	audioRate int
	signalDB  float64
	noiseDB   float64
}

type tunerDecoderBatchResult struct {
	frequencyHz float64
	mode        string
	messages    []DecoderMessage
	audio       []int16
	audioRate   int
}

func widebandSpec(profile ScanProfile, device SDRDevice) (CaptureSpec, []ChannelDefinition, bool) {
	channels := make([]ChannelDefinition, 0)
	minimum, maximum, widest := math.MaxFloat64, 0.0, 0.0
	for _, channel := range profile.Channels {
		mode := strings.ToLower(channel.Mode)
		if !channel.Enabled || ((mode == "digital" || mode == "p25" || mode == "dmr") && channel.Decoder == nil) {
			continue
		}
		channels = append(channels, channel)
		minimum = math.Min(minimum, channel.FrequencyHz)
		maximum = math.Max(maximum, channel.FrequencyHz)
		widest = math.Max(widest, channel.BandwidthHz)
	}
	if len(channels) == 0 {
		return CaptureSpec{}, nil, false
	}
	required := maximum - minimum + math.Max(widest*2, 50_000)
	rates := selectableCaptureRates()
	minimumRate, maximumRate := 225_000, maximumCaptureRate(device)
	preferredMinimumRate := minimumRate
	if device.Kind == "HackRF" {
		// Automatic plans retain headroom; explicit rates must stay at least 8 MS/s.
		minimumRate = minimumHackRFSampleRate
		preferredMinimumRate = 10_000_000
	}
	if device.Kind == "RTL-SDR" && !strings.HasPrefix(device.Driver, "SoapySDR:") {
		maximumRate = 3_200_000
	}
	if device.SampleRateLimit != nil {
		maximumRate = int(math.Min(float64(maximumRate), *device.SampleRateLimit))
	}
	selectedRate := 0
	for _, rate := range rates {
		if rate >= preferredMinimumRate && rate <= maximumRate && float64(rate)*.86 >= required {
			selectedRate = rate
			break
		}
	}
	if w := profile.Settings.BandWindow; w != nil {
		selectedRate = w.AppliedRateHz
	}
	if selectedRate == 0 {
		return CaptureSpec{}, nil, false
	}
	if profile.Settings.SampleRateHz > 0 && profile.Settings.SampleRateHz >= minimumRate && profile.Settings.SampleRateHz <= maximumRate && float64(profile.Settings.SampleRateHz)*.86 >= required {
		selectedRate = profile.Settings.SampleRateHz
	}
	center := (minimum + maximum) / 2
	if w := profile.Settings.BandWindow; w != nil {
		center = w.CenterHz
		selectedRate = w.AppliedRateHz
	}
	spec := CaptureSpec{CenterFrequencyHz: int64(math.Round(center)), SampleRateHz: selectedRate, GainDB: 20, AutoGain: profile.Settings.AutoGain}
	if calibration := device.Calibration; calibration != nil {
		spec.PPMCorrection = calibration.PPMCorrection
		spec.LNAGainDB, spec.VGAGainDB = calibration.LNAGainDB, calibration.VGAGainDB
		spec.AmpEnabled = calibration.AmpEnabled
	}
	if profile.Settings.GainDB > 0 || profile.Settings.BandWindow != nil {
		spec.GainDB = profile.Settings.GainDB
	}
	if profile.Settings.LNAGainDB != nil {
		spec.LNAGainDB = *profile.Settings.LNAGainDB
	}
	if profile.Settings.VGAGainDB != nil {
		spec.VGAGainDB = *profile.Settings.VGAGainDB
		spec.IndependentGains = true
	}
	if profile.Settings.AmpEnabled != nil {
		spec.AmpEnabled = *profile.Settings.AmpEnabled
	}
	return spec, channels, true
}

func (r *Runtime) widebandBankLoop(stop <-chan struct{}, profile ScanProfile, device SDRDevice) {
	demodulators := make(map[string]*streamingDemodulator)
	spec, channels, ok := widebandSpec(profile, device)
	if !ok {
		r.setRuntimeError("This channel bank does not fit inside the assigned receiver bandwidth.")
		return
	}
	stream, err := StartIQStream(device, spec)
	if err != nil {
		r.setRuntimeError(err.Error())
		return
	}
	defer stream.Close()
	closed := make(chan struct{})
	defer close(closed)
	go func() {
		select {
		case <-stop:
			_ = stream.Close()
		case <-closed:
		}
	}()
	const frameDuration = 250 * time.Millisecond
	frameBytes := int(float64(spec.SampleRateHz*2) * frameDuration.Seconds())
	active := make(map[string]*widebandTransmission)
	finishAll := func() {
		for id, transmission := range active {
			r.finishWidebandTransmission(stop, profile, device, transmission)
			delete(active, id)
		}
	}
	defer finishAll()
	for {
		select {
		case <-stop:
			return
		default:
		}
		data := make([]byte, frameBytes)
		if _, err := io.ReadFull(stream.Reader, data); err != nil {
			select {
			case <-stop:
				return
			default:
				r.setRuntimeError("Wideband receiver: " + err.Error())
				return
			}
		}
		format := DetectSampleFormat(data, stream.Format)
		// Keep raw receiver health visible on the Band Monitor too. The monitor
		// previously updated spectrum/audio but left Hardware with stale or empty
		// applied-control information.
		inputWarning := iqInputWarning(data, format)
		clipped := clippedIQPercent(data, format)
		removeDC, iqGain, iqPhase, iqSwap := true, 1.0, 0.0, false
		if calibration := device.Calibration; calibration != nil {
			removeDC, iqGain, iqPhase, iqSwap = calibration.DCRemoval, calibration.IQGain, calibration.IQPhase, calibration.IQSwap
		}
		if profile.Settings.DCRemoval != nil {
			removeDC = *profile.Settings.DCRemoval
		}
		ApplyIQCorrection(data, format, removeDC, iqGain, iqPhase, iqSwap)
		r.updateSpectrum(device.ID, spec, data, format)
		levels, err := MeasureChannelSpectrum(data, format, spec.SampleRateHz, float64(spec.CenterFrequencyHz), channels)
		if err != nil {
			r.setRuntimeError(err.Error())
			continue
		}
		var strongest ChannelSpectrumLevel
		var strongestChannel ChannelDefinition
		anyActive := false
		for _, channel := range channels {
			level, measured := levels[channel.ID]
			if strongestChannel.ID == "" || level.SignalDB > strongest.SignalDB {
				strongest, strongestChannel = level, channel
			}
			snr := level.SignalDB - level.NoiseDB
			isActive := measured && snr >= profile.Settings.NoiseMarginDB
			anyActive = anyActive || isActive
			if !isActive {
				delete(demodulators, channel.ID)
				r.updateMixerActivity(channel.FrequencyHz, 0, false)
				if transmission := active[channel.ID]; transmission != nil {
					if !r.finishWidebandTransmission(stop, profile, device, transmission) {
						delete(active, channel.ID)
						return
					}
					delete(active, channel.ID)
				}
				continue
			}
			demodulator := demodulators[channel.ID]
			if demodulator == nil {
				demodulator = &streamingDemodulator{}
				demodulators[channel.ID] = demodulator
			}
			result, err := demodulator.Demodulate(data, format, spec.SampleRateHz,
				channel.FrequencyHz-float64(spec.CenterFrequencyHz), demodulationModeForDecoder(channel.Mode, stringValue(channel.Decoder)))
			if err != nil {
				r.setRuntimeError(err.Error())
				continue
			}
			transmission := active[channel.ID]
			if transmission == nil {
				transmission = &widebandTransmission{channel: channel, startedAt: time.Now().Add(-frameDuration),
					audioRate: result.AudioRateHz, signalDB: level.SignalDB, noiseDB: level.NoiseDB}
				active[channel.ID] = transmission
			}
			transmission.signalDB = math.Max(transmission.signalDB, level.SignalDB)
			transmission.noiseDB = level.NoiseDB
			if profile.Settings.RecordAudio || profile.Settings.TranscribeVoice || channel.Decoder != nil {
				transmission.audio = append(transmission.audio, result.Audio...)
			}
			mixerLevel := clamp((snr-profile.Settings.NoiseMarginDB)/24+.1, .08, 1)
			r.updateMixerActivity(channel.FrequencyHz, mixerLevel, true)
			if r.audioHub != nil && channel.Decoder == nil {
				r.audioHub.Publish(AudioFrame{ChannelID: channel.ID, SampleRate: result.AudioRateHz, Samples: result.Audio})
			}
			if time.Since(transmission.startedAt) >= 2*time.Minute {
				if !r.finishWidebandTransmission(stop, profile, device, transmission) {
					delete(active, channel.ID)
					return
				}
				delete(active, channel.ID)
			}
		}
		if strongestChannel.ID != "" {
			telemetry := ReceiverTelemetry{DeviceID: device.ID, HardwareCenterHz: float64(spec.CenterFrequencyHz), ListenFrequencyHz: strongestChannel.FrequencyHz,
				SampleRateHz: spec.SampleRateHz, SignalDBFS: strongest.SignalDB, NoiseDBFS: strongest.NoiseDB, PeakDBFS: strongest.PeakDB,
				ClippedPercent: clipped, Overloaded: clipped >= .5, InputWarning: inputWarning, SignalDetected: anyActive, SquelchOpen: anyActive,
				AutoGain: spec.AutoGain, GainDB: spec.GainDB, LNAGainDB: spec.LNAGainDB, VGAGainDB: spec.VGAGainDB, AmpEnabled: spec.AmpEnabled}
			r.updateReceiverTelemetry(telemetry, nil)
		}
		r.clearRuntimeError()
	}
}

func (r *Runtime) tunerLoop(stop <-chan struct{}, profile ScanProfile, device SDRDevice, request TunerRequest, updates <-chan TunerRequest) {
	demodulator := &streamingDemodulator{}
	spec, err := tunerCaptureSpec(device, request)
	if err != nil {
		r.setRuntimeError(err.Error())
		return
	}
	stream, err := StartIQStream(device, spec)
	if err != nil {
		r.setRuntimeError(err.Error())
		return
	}
	defer stream.Close()
	closed := make(chan struct{})
	defer close(closed)
	go func() {
		select {
		case <-stop:
			_ = stream.Close()
		case <-closed:
		}
	}()
	// A 25 ms tuner frame permits up to 40 fresh spectrum/waterfall updates per
	// second on performance-class machines. Lower UI rates still downsample this.
	const frameDuration = 25 * time.Millisecond
	frameBytes := int(float64(spec.SampleRateHz*2) * frameDuration.Seconds())
	noiseFloor := -150.0
	analysisFrames := 0
	latestAnalysis := SignalIntelligence{}
	decoderResults := make(chan tunerDecoderBatchResult, 1)
	decoderAudio := make([]int16, 0, 48_000*3)
	decoderIQ := make([]byte, 0, 2_400_000*2)
	decoderBusy := false
	recorder := &tunerRecording{runtime: r, request: request, device: device, spec: spec}
	defer func() {
		if err := recorder.finish(); err != nil {
			r.setRuntimeError("Tuner recording: " + err.Error())
		}
	}()
	for {
		select {
		case <-stop:
			return
		case next := <-updates:
			if err := recorder.finish(); err != nil {
				r.setRuntimeError("Tuner recording: " + err.Error())
				return
			}
			request.RecordAudio, request.RecordIQ = next.RecordAudio, next.RecordIQ
			recorder.request = next
			request.FrequencyHz, request.Mode, request.Decoder, request.BandwidthHz = next.FrequencyHz, next.Mode, next.Decoder, next.BandwidthHz
			request.SquelchDB, request.MonitorOpen, request.AutoGain = next.SquelchDB, next.MonitorOpen, next.AutoGain
			request.NoiseReduction = next.NoiseReduction
			noiseFloor = -150
			decoderAudio = decoderAudio[:0]
			decoderIQ = decoderIQ[:0]
		default:
		}
		select {
		case decoded := <-decoderResults:
			decoderBusy = false
			if math.Abs(decoded.frequencyHz-request.FrequencyHz) <= 1 && len(decoded.messages) > 0 {
				label := strings.ToUpper(decoded.mode) + " decoded"
				protocol := decoded.messages[0].Protocol
				event := TransmissionEvent{ID: NewID(), StartedAt: time.Now(), DurationSeconds: 2.5, FrequencyHz: request.FrequencyHz,
					BandwidthHz: request.BandwidthHz, Modulation: strings.ToUpper(request.Mode), ProtocolName: &protocol,
					Label: &label, DeviceID: device.ID, Confidence: decoded.messages[0].Confidence, DecoderMessages: decoded.messages}
				if request.RecordAudio && len(decoded.audio) > 0 && decoded.audioRate > 0 {
					path := filepath.Join(r.dataDirectory, "Recordings", event.StartedAt.UTC().Format("2006-01-02"), event.ID+"-tuner-decoded.wav")
					if err := WriteMonoWAV(path, decoded.audio, decoded.audioRate); err != nil {
						r.setRuntimeError("Tuner recording: " + err.Error())
						return
					}
					event.AudioPath = &path
					event.DurationSeconds = float64(len(decoded.audio)) / float64(decoded.audioRate)
				}
				event.TranscriptionRequested = profile.Settings.TranscribeVoice && event.AudioPath != nil
				if err := r.Events.Append(event); err != nil {
					r.setRuntimeError("Tuner event: " + err.Error())
					return
				}
				if r.mapper != nil {
					decoderID := strings.TrimSpace(request.Decoder)
					if decoderID == "" {
						decoderID = decoderForMode(request.Mode)
					}
					r.mapper.SetDecodedMessages(request.FrequencyHz, decoderID, decoded.messages)
				}
			}
			if math.Abs(decoded.frequencyHz-request.FrequencyHz) <= 1 && len(decoded.audio) > 0 && decoded.audioRate > 0 && r.audioHub != nil {
				r.audioHub.Publish(AudioFrame{ChannelID: "quick-tune-channel", SampleRate: decoded.audioRate, Samples: decoded.audio})
			}
		default:
		}
		data := make([]byte, frameBytes)
		if _, err := io.ReadFull(stream.Reader, data); err != nil {
			select {
			case <-stop:
				return
			default:
				// The pipe error alone is commonly just "unexpected EOF". Closing the
				// helper also collects its exit status and stderr, which contains the
				// actionable USB/device failure reported by hackrf_transfer or SoapySDR.
				if closeErr := stream.Close(); closeErr != nil {
					r.setRuntimeError("Tuner: " + closeErr.Error())
				} else {
					r.setRuntimeError("Tuner: " + err.Error())
				}
				return
			}
		}
		select {
		case <-stop:
			return
		default:
		}
		format := DetectSampleFormat(data, stream.Format)
		var rawRecording []byte
		if request.RecordIQ {
			rawRecording = append([]byte(nil), data...)
		}
		// Input integrity must be measured from the original ADC bytes. DC removal
		// intentionally recentres a pinned path and would otherwise conceal it.
		inputWarning := iqInputWarning(data, format)
		ApplyIQCorrection(data, format, request.IQDCRemoval, request.IQGain, request.IQPhase, request.IQSwap)
		r.updateSpectrum(device.ID, spec, data, format)
		analysisFrames++
		if analysisFrames == 1 || analysisFrames >= 10 {
			latestAnalysis = AnalyzeSignalIQ(data, format, spec.SampleRateHz, request.FrequencyHz-float64(spec.CenterFrequencyHz), request.BandwidthHz)
			r.mu.RLock()
			latestAnalysis = applyRFClassifier(TransmissionEvent{FrequencyHz: request.FrequencyHz, BandwidthHz: request.BandwidthHz, Modulation: latestAnalysis.Modulation, Analysis: &latestAnalysis}, latestAnalysis, r.rfClassifier)
			r.mu.RUnlock()
			analysisFrames = 1
		}
		decoderID := strings.TrimSpace(request.Decoder)
		if decoderID == "" {
			decoderID = decoderForMode(request.Mode)
		}
		demodulationMode := demodulationModeForDecoder(request.Mode, decoderID)
		if demodulationMode == "auto" {
			demodulationMode = strings.ToLower(latestAnalysis.Modulation)
			if demodulationMode != "am" && demodulationMode != "nfm" && demodulationMode != "wfm" {
				demodulationMode = "nfm"
			}
		}
		result, err := demodulator.Demodulate(data, format, spec.SampleRateHz, request.FrequencyHz-float64(spec.CenterFrequencyHz), demodulationMode)
		if err != nil {
			r.setRuntimeError(err.Error())
			continue
		}
		if noiseFloor <= -149 {
			noiseFloor = result.SignalDBFS
		}
		squelch := request.SquelchDB
		if squelch == 0 {
			squelch = profile.Settings.NoiseMarginDB
		}
		detected := result.SignalDBFS >= noiseFloor+squelch || result.PeakDBFS-result.NoiseDBFS >= squelch+6
		active := request.MonitorOpen || detected
		clipped := clippedIQPercent(data, format)
		telemetry := ReceiverTelemetry{RecordAudio: request.RecordAudio, RecordIQ: request.RecordIQ, DeviceID: device.ID, HardwareCenterHz: float64(spec.CenterFrequencyHz), ListenFrequencyHz: request.FrequencyHz,
			SampleRateHz: spec.SampleRateHz, SignalDBFS: result.SignalDBFS, NoiseDBFS: noiseFloor, PeakDBFS: result.PeakDBFS,
			ClippedPercent: clipped, Overloaded: clipped >= .5, InputWarning: inputWarning, SignalDetected: detected, SquelchOpen: active, AutoGain: spec.AutoGain, GainDB: spec.GainDB, LNAGainDB: spec.LNAGainDB, VGAGainDB: spec.VGAGainDB, AmpEnabled: spec.AmpEnabled}
		r.updateReceiverTelemetry(telemetry, &latestAnalysis)
		if !active {
			if err := recorder.finish(); err != nil {
				r.setRuntimeError("Tuner recording: " + err.Error())
				return
			}
			noiseFloor = noiseFloor*.96 + result.SignalDBFS*.04
			r.updateMixerActivity(request.FrequencyHz, 0, false)
			continue
		}
		r.clearRuntimeError()
		level := clamp((result.SignalDBFS-noiseFloor)/25, .08, 1)
		r.updateMixerActivity(request.FrequencyHz, level, true)
		if decoderID == "" {
			if request.AutoGain {
				applyAudioAGC(result.Audio)
			}
			applyNoiseReduction(result.Audio, result.AudioRateHz, request.NoiseReduction)
			if r.audioHub != nil {
				r.audioHub.Publish(AudioFrame{ChannelID: "quick-tune-channel", SampleRate: result.AudioRateHz, Samples: result.Audio})
			}
		}
		var recordedAudio []int16
		if decoderID == "" {
			recordedAudio = result.Audio
		}
		if err := recorder.append(rawRecording, format, recordedAudio, result.AudioRateHz); err != nil {
			r.setRuntimeError("Tuner recording: " + err.Error())
			return
		}
		if decoderID != "" && decoderNeedsIQ(decoderID) {
			// File-oriented decoders need more than a spectrum frame. Keep exactly
			// one bounded observation and one in-flight decoder job so a busy
			// decoder cannot turn a live tuner into an unbounded IQ recorder.
			if decoderBusy {
				decoderIQ = decoderIQ[:0]
			} else {
				decoderIQ = append(decoderIQ, data...)
				minimumBytes := int(float64(spec.SampleRateHz*2) * defaultChannelDwell(&decoderID).Seconds())
				if len(decoderIQ) >= minimumBytes {
					batch := append([]byte(nil), decoderIQ...)
					decoderIQ = decoderIQ[:0]
					decoderBusy = true
					frequency, mode, captureFormat := request.FrequencyHz, request.Mode, format
					go func(decoderID string) {
						decoded := tunerDecoderBatchResult{frequencyHz: frequency, mode: mode}
						path, cleanup, err := writeTransientDecoderIQ(batch, captureFormat)
						if err == nil {
							ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
							decoded.messages, _ = runCandidateDecoder(ctx, decoderID, nil, 0, path, frequency, spec)
							cancel()
							cleanup()
						}
						select {
						case decoderResults <- decoded:
						case <-stop:
						}
					}(decoderID)
				}
			}
		} else if decoderID != "" && (canonicalDecoderID(decoderID) == "dsd-fme" || canonicalDecoderID(decoderID) == "multimon-ng" || canonicalDecoderID(decoderID) == "acarsdec") {
			decoderAudio = append(decoderAudio, result.Audio...)
			minimumSamples := result.AudioRateHz * 5 / 2
			if len(decoderAudio) >= minimumSamples && !decoderBusy {
				batch := append([]int16(nil), decoderAudio...)
				decoderAudio = decoderAudio[:0]
				decoderBusy = true
				frequency, mode, rate := request.FrequencyHz, request.Mode, result.AudioRateHz
				go func(decoderID string) {
					decoded := tunerDecoderBatchResult{frequencyHz: frequency, mode: mode}
					ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
					defer cancel()
					if canonicalDecoderID(decoderID) == "dsd-fme" {
						result, _ := runDSDFME(ctx, mode, batch, rate)
						decoded.messages, decoded.audio, decoded.audioRate = result.Messages, result.Audio, result.SampleRate
					} else {
						decoded.messages, _ = runCandidateDecoder(ctx, decoderID, batch, rate, "", frequency, spec)
					}
					select {
					case decoderResults <- decoded:
					case <-stop:
					}
				}(decoderID)
			}
		}
	}
}

func clippedIQPercent(data []byte, format SampleFormat) float64 {
	if len(data) == 0 {
		return 0
	}
	clipped := 0
	for _, sample := range data {
		if format == ComplexUnsigned8 {
			if sample <= 1 || sample >= 254 {
				clipped++
			}
		} else {
			value := int8(sample)
			if value <= -127 || value >= 126 {
				clipped++
			}
		}
	}
	return float64(clipped) / float64(len(data)) * 100
}

// iqInputWarning identifies a broken or stuck raw quadrature path without
// treating a normal strong signal as a hardware fault. A healthy 8-bit I/Q
// stream can occasionally touch a rail, but it cannot keep one component at a
// rail for nearly every complex sample. This is evaluated before the next
// receiver setting is requested so the UI can direct the user to hardware,
// cable, or firmware investigation instead of suggesting more gain changes.
func iqInputWarning(data []byte, format SampleFormat) string {
	if len(data) < 2048 {
		return ""
	}
	var iRail, qRail, pairs int
	for index := 0; index+1 < len(data); index += 2 {
		i, q := int(data[index]), int(data[index+1])
		if format == ComplexSigned8 {
			i, q = int(int8(data[index])), int(int8(data[index+1]))
			if i <= -126 || i >= 125 {
				iRail++
			}
			if q <= -126 || q >= 125 {
				qRail++
			}
		} else {
			if i <= 1 || i >= 254 {
				iRail++
			}
			if q <= 1 || q >= 254 {
				qRail++
			}
		}
		pairs++
	}
	if pairs == 0 {
		return ""
	}
	iPercent := 100 * float64(iRail) / float64(pairs)
	qPercent := 100 * float64(qRail) / float64(pairs)
	if iPercent >= 95 || qPercent >= 95 {
		component := "I"
		percent := iPercent
		if qPercent > iPercent {
			component, percent = "Q", qPercent
		}
		return fmt.Sprintf("%s sample path is pinned at an ADC rail (%.1f%%); check receiver hardware, firmware, and USB power", component, percent)
	}
	return ""
}

// applyNoiseReduction is an entirely local, low-latency speech filter. It uses
// a gentle voice-band filter and downward expansion rather than a heavyweight
// ML runtime, so it remains responsive on both Intel and Apple Silicon Macs.
func applyNoiseReduction(samples []int16, sampleRate int, mode string) {
	if len(samples) == 0 || sampleRate <= 0 || mode == "" || mode == "off" {
		return
	}
	strength := 0.45
	if mode == "strong" {
		strength = 0.68
	}
	mean := 0.0
	for _, sample := range samples {
		mean += float64(sample)
	}
	mean /= float64(len(samples))
	rms := 0.0
	for _, sample := range samples {
		v := float64(sample) - mean
		rms += v * v
	}
	rms = math.Sqrt(rms / float64(len(samples)))
	gate := math.Max(90, rms*.18)
	alpha := math.Exp(-2 * math.Pi * 4200 / float64(sampleRate))
	low := 0.0
	for index, sample := range samples {
		v := float64(sample) - mean
		low = (1-alpha)*v + alpha*low
		if math.Abs(low) < gate {
			low *= 1 - strength
		}
		if low > 32767 {
			low = 32767
		}
		if low < -32768 {
			low = -32768
		}
		samples[index] = int16(low)
	}
}

func applyAudioAGC(samples []int16) {
	peak := 0
	for _, sample := range samples {
		value := int(sample)
		if value < 0 {
			value = -value
		}
		if value > peak {
			peak = value
		}
	}
	if peak < 256 {
		return
	}
	gain := 24000.0 / float64(peak)
	if gain > 8 {
		gain = 8
	}
	if gain < .25 {
		gain = .25
	}
	for index, sample := range samples {
		value := float64(sample) * gain
		if value > 32767 {
			value = 32767
		}
		if value < -32768 {
			value = -32768
		}
		samples[index] = int16(value)
	}
}

func (r *Runtime) finishWidebandTransmission(stop <-chan struct{}, profile ScanProfile, device SDRDevice, transmission *widebandTransmission) bool {
	if transmission == nil {
		return true
	}
	duration := time.Since(transmission.startedAt).Seconds()
	if transmission.audioRate > 0 && len(transmission.audio) > 0 {
		duration = float64(len(transmission.audio)) / float64(transmission.audioRate)
	}
	if duration < .1 {
		duration = .1
	}
	mode := strings.ToUpper(transmission.channel.Mode)
	if mode == "" || mode == "AUTO" {
		mode = "NFM"
	}
	label := transmission.channel.Name
	event := TransmissionEvent{ID: NewID(), StartedAt: transmission.startedAt, DurationSeconds: duration,
		FrequencyHz: transmission.channel.FrequencyHz, BandwidthHz: transmission.channel.BandwidthHz,
		SignalDBFS: transmission.signalDB, NoiseDBFS: transmission.noiseDB, Modulation: mode,
		ProtocolName: transmission.channel.Decoder, Label: &label, DeviceID: device.ID, Confidence: .82}
	if profile.Settings.RecordAudio && len(transmission.audio) > 0 {
		filename := fmt.Sprintf("%s-%.0f-%s-%s.wav", time.Now().UTC().Format("20060102T150405.000Z"), transmission.channel.FrequencyHz, strings.ToLower(mode), event.ID)
		path := filepath.Join(r.dataDirectory, "Recordings", time.Now().UTC().Format("2006-01-02"), filename)
		if err := WriteMonoWAV(path, transmission.audio, transmission.audioRate); err == nil {
			event.AudioPath = &path
		} else {
			event.MediaIssues = append(event.MediaIssues, "Audio recording failed: "+err.Error())
			r.setRuntimeError(event.MediaIssues[0])
		}
	}
	event.TranscriptionRequested = profile.Settings.TranscribeVoice && event.AudioPath != nil
	if err := r.Events.Append(event); err != nil {
		r.setRuntimeError(err.Error())
		return false
	}
	if len(event.MediaIssues) > 0 {
		return false
	}
	if transmission.channel.Decoder != nil && r.decoderReady(*transmission.channel.Decoder) {
		spec := CaptureSpec{CenterFrequencyHz: int64(math.Round(transmission.channel.FrequencyHz)), SampleRateHz: transmission.audioRate}
		go r.decodeEvent(stop, event, *transmission.channel.Decoder, transmission.audio, transmission.audioRate, spec, "")
	}
	if profile.Settings.TranscribeVoice && event.AudioPath != nil {
		go r.transcribeEvent(stop, event.ID, event.FrequencyHz, *event.AudioPath)
	}
	return true
}

func (r *Runtime) mapperTime() time.Time {
	if r.mapperNow != nil {
		return r.mapperNow()
	}
	return time.Now()
}
