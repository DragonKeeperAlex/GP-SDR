package app

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"
)

const mapperCoverageVersion = 1

// These are detector channel bands, not a claim about calibrated passband.
type mapperChannelCoverage struct {
	FrequencyHz float64 `json:"frequencyHz"`
	BandwidthHz float64 `json:"bandwidthHz"`
	Active      bool    `json:"active"`
	// Peak-hold supplies a visit decision. A detector with sample timing
	// may also report complete active spans. Nil means unknown timing and
	// an empty array means the detector measured no active duration.
	ActiveSpans *[]mapperWallInterval `json:"activeSpans,omitempty"`
}

type mapperWallInterval struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

type mapperCoverageGap struct {
	mapperWallInterval
	Reason string `json:"reason"`
}

type mapperCaptureCoverage struct {
	Version     int                     `json:"version"`
	Session     string                  `json:"session,omitempty"`
	ReceiverKey string                  `json:"receiverKey"`
	Outcome     string                  `json:"outcome"`
	Timing      string                  `json:"timing"`
	Continuity  string                  `json:"continuity"`
	Format      SampleFormat            `json:"format,omitempty"`
	SampleCount int                     `json:"sampleCount"`
	Channels    []mapperChannelCoverage `json:"channels,omitempty"`
	Gap         *mapperCoverageGap      `json:"gap,omitempty"`
	// Only a time-qualified adapter can supply these wall-clock coordinates.
	SampleTime *mapperWallInterval `json:"sampleTime,omitempty"`
}

type mapperCaptureStatus struct {
	Rate          int          `json:"sampleRateHz"`
	Outcome       string       `json:"outcome"`
	SampleSeconds float64      `json:"sampleSeconds"`
	Timing        string       `json:"timing"`
	Evaluated     [][2]float64 `json:"evaluatedHz,omitempty"`
	ReceivedAt    time.Time    `json:"receivedAt"`
	BatchSeconds  float64      `json:"batchSeconds"`
}

func evaluatedBands(channels []mapperChannelCoverage) [][2]float64 {
	bands := make([][2]float64, 0, len(channels))
	for _, ch := range channels {
		bands = append(bands, [2]float64{ch.FrequencyHz - ch.BandwidthHz/2, ch.FrequencyHz + ch.BandwidthHz/2})
	}
	sort.Slice(bands, func(i, j int) bool { return bands[i][0] < bands[j][0] })
	merged := bands[:0]
	for _, band := range bands {
		if end := len(merged) - 1; end >= 0 && band[0] <= merged[end][1] {
			merged[end][1] = max(merged[end][1], band[1])
		} else {
			merged = append(merged, band)
		}
	}
	return merged
}

type mapperChannelReport struct {
	Start                     time.Time           `json:"start"`
	End                       time.Time           `json:"end"`
	JobID                     string              `json:"jobID"`
	FrequencyHz               float64             `json:"frequencyHz"`
	MinimumBandwidthHz        float64             `json:"minimumBandwidthHz"`
	State                     string              `json:"state"`
	Visits                    int                 `json:"evaluatedVisits"`
	UnplacedVisits            int                 `json:"unplacedVisits"`
	ObservedSeconds           float64             `json:"observedSeconds"`
	UnknownSeconds            float64             `json:"unknownSeconds"`
	ExplicitUnobservedSeconds float64             `json:"explicitUnobservedSeconds"`
	Coverage                  *float64            `json:"verifiedCoverageFraction"`
	Occupancy                 *float64            `json:"verifiedSampledOccupancy"`
	RevisitMedianSeconds      *float64            `json:"hostRevisitMedianSeconds"`
	RevisitP95Seconds         *float64            `json:"hostRevisitP95Seconds"`
	RevisitCount              int                 `json:"hostRevisitCount"`
	BoundedJournalTail        bool                `json:"boundedJournalTail"`
	Gaps                      []mapperCoverageGap `json:"gaps"`
	Latest                    *CaptureInterval    `json:"latestEvaluatedCapture,omitempty"`
}

func unionMapperWallSeconds(spans []mapperWallInterval, window mapperWallInterval) float64 {
	spans = slices.Clone(spans)
	sort.Slice(spans, func(i, j int) bool { return spans[i].Start.Before(spans[j].Start) })
	var duration time.Duration
	cursor := window.Start
	for _, span := range spans {
		start, end := span.Start, span.End
		if start.Before(cursor) {
			start = cursor
		}
		if end.After(window.End) {
			end = window.End
		}
		if end.After(start) {
			duration += end.Sub(start)
			cursor = end
		}
	}
	return duration.Seconds()
}

func summarizeMapperChannel(report mapperChannelReport, captures []CaptureInterval) mapperChannelReport {
	window := mapperWallInterval{report.Start, report.End}
	var observed, active, gaps []mapperWallInterval
	unknownActivity := false
	report.Gaps = []mapperCoverageGap{}
	type visit struct {
		receiver, session string
		bandwidth         float64
		at                time.Time
	}
	var visits []visit
	for _, capture := range captures {
		coverage := capture.Coverage
		if capture.JobID != report.JobID || coverage == nil || coverage.Version != mapperCoverageVersion || coverage.Outcome == "acquired" {
			continue
		}
		if coverage.Gap != nil && coverage.Gap.End.After(window.Start) && coverage.Gap.Start.Before(window.End) {
			gaps = append(gaps, coverage.Gap.mapperWallInterval)
			report.Gaps = append(report.Gaps, *coverage.Gap)
		}
		// Match a channel center and sufficient configured detector bandwidth.
		// Overlapping frequency bands are meaningful for spectrum coverage, but
		// a nearby channel's hit does not belong to this channel's occupancy.
		matched := false
		for _, channel := range coverage.Channels {
			if channel.FrequencyHz != report.FrequencyHz || channel.BandwidthHz < report.MinimumBandwidthHz {
				continue
			}
			matched = true
			sampleTime := coverage.SampleTime
			timeQualified := sampleTime != nil && coverage.Timing == "sample_clock" &&
				coverage.Continuity == "verified" && sampleTime.End.After(sampleTime.Start)
			if !capture.ReceivedAt.Before(window.Start) && capture.ReceivedAt.Before(window.End) {
				if report.Latest == nil || capture.ReceivedAt.After(report.Latest.ReceivedAt) {
					latest := capture
					latest.IQPath = ""
					report.Latest = &latest
				}
				report.Visits++
				if coverage.Session != "" && coverage.Timing != "host_clock_discontinuity" {
					visits = append(visits, visit{coverage.ReceiverKey, coverage.Session, channel.BandwidthHz, capture.ReceivedAt})
				}
				if !timeQualified {
					report.UnplacedVisits++
				}
			}
			if timeQualified && sampleTime.End.After(window.Start) && sampleTime.Start.Before(window.End) {
				observed = append(observed, *sampleTime)
				if channel.ActiveSpans == nil {
					unknownActivity = true
				} else {
					for _, span := range *channel.ActiveSpans {
						if span.Start.Before(sampleTime.Start) {
							span.Start = sampleTime.Start
						}
						if span.End.After(sampleTime.End) {
							span.End = sampleTime.End
						}
						if span.End.After(span.Start) {
							active = append(active, span)
						}
					}
				}
			}
			break
		}
		if !matched && coverage.Outcome != "unobserved" && capture.ReceivedAt.After(capture.RequestedAt) &&
			capture.ReceivedAt.After(window.Start) && capture.RequestedAt.Before(window.End) {
			reason := "outside_evaluated_targets"
			if slices.Contains(capture.FrequenciesHz, report.FrequencyHz) {
				reason = "target_unevaluated"
				if coverage.Outcome == "failed" || coverage.Outcome == "cancelled" {
					reason = coverage.Outcome
				}
			}
			gap := mapperCoverageGap{mapperWallInterval{capture.RequestedAt, capture.ReceivedAt}, reason}
			gaps = append(gaps, gap.mapperWallInterval)
			report.Gaps = append(report.Gaps, gap)
		}
	}
	report.ObservedSeconds = unionMapperWallSeconds(observed, window)
	report.ExplicitUnobservedSeconds = max(0, unionMapperWallSeconds(append(gaps, observed...), window)-report.ObservedSeconds)
	requested := window.End.Sub(window.Start).Seconds()
	report.UnknownSeconds = max(0, requested-report.ObservedSeconds-report.ExplicitUnobservedSeconds)
	if requested > 0 && report.UnknownSeconds < 1e-9 {
		report.Coverage = ptr(report.ObservedSeconds / requested)
	}
	if report.ObservedSeconds > 0 && !unknownActivity {
		report.Occupancy = ptr(unionMapperWallSeconds(active, window) / report.ObservedSeconds)
	}
	report.State = "unknown"
	switch {
	case report.ObservedSeconds > 0:
		report.State = "verified_observation"
	case report.Visits > 0:
		report.State = "evaluated_sample_time_unplaced"
	case requested > 0 && report.ExplicitUnobservedSeconds >= requested:
		report.State = "unobserved"
	}
	var revisits []float64
	type visitScope struct {
		receiver, session string
		bandwidth         float64
	}
	previous := make(map[visitScope]time.Time)
	for _, visit := range visits {
		scope := visitScope{visit.receiver, visit.session, visit.bandwidth}
		if last := previous[scope]; !last.IsZero() && last.Before(visit.at) {
			revisits = append(revisits, visit.at.Sub(last).Seconds())
		}
		previous[scope] = visit.at
	}
	sort.Float64s(revisits)
	report.RevisitCount = len(revisits)
	if len(revisits) > 0 {
		report.RevisitMedianSeconds = ptr(revisits[int(math.Ceil(float64(len(revisits))*.5))-1])
		report.RevisitP95Seconds = ptr(revisits[int(math.Ceil(float64(len(revisits))*.95))-1])
	}
	return report
}

// Read a fixed-size snapshot of the retained diagnostics. Compaction replaces
// the file atomically, and appenders only extend it. A torn final line is
// omitted and reported as incomplete. Report consumers must show unknown
// coverage outside available evidence.
func readMapperCaptureTail(root string) ([]CaptureInterval, bool, error) {
	const maxBytes = 4 << 20
	file, err := os.Open(filepath.Join(root, "Data", "capture-intervals.jsonl"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, false, errors.New("capture journal is not a regular file")
	}
	offset := max(0, info.Size()-maxBytes)
	data, err := io.ReadAll(io.NewSectionReader(file, offset, info.Size()-offset))
	if err != nil {
		return nil, false, err
	}
	bounded := offset > 0
	if offset > 0 {
		_, data, _ = bytes.Cut(data, []byte("\n"))
	}
	if len(data) > 0 && data[len(data)-1] != '\n' {
		data = data[:bytes.LastIndexByte(data, '\n')+1]
		bounded = true
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 4096), maxBytes)
	var captures []CaptureInterval
	for scanner.Scan() {
		var capture CaptureInterval
		if err := json.Unmarshal(scanner.Bytes(), &capture); err != nil {
			return nil, bounded, fmt.Errorf("read capture journal: %w", err)
		}
		if capture.Coverage != nil {
			captures = append(captures, capture)
		}
	}
	return captures, bounded, scanner.Err()
}

func newMapperCapture(run *mapperRunContext, device SDRDevice, spec CaptureSpec, batch surveyTargetBatch, requested, received time.Time) CaptureInterval {
	coverage := &mapperCaptureCoverage{
		Version: mapperCoverageVersion, Session: run.ReceiverSession,
		ReceiverKey: receiverKey(device), Timing: "host_envelope", Continuity: "unknown",
	}
	if received.UTC().Before(requested.UTC()) {
		coverage.Timing = "host_clock_discontinuity"
	}
	previous := run.PreviousCapture
	if coverage.Timing == "host_envelope" && previous != nil && !previous.ReceivedAt.IsZero() && requested.After(previous.ReceivedAt) {
		reason := "between_captures"
		if spec.CenterFrequencyHz != previous.CenterFrequencyHz {
			// This period is known to be uncaptured. Exact LO settling time
			// inside the following host envelope is unavailable.
			reason = "before_retune"
		}
		coverage.Gap = &mapperCoverageGap{mapperWallInterval{previous.ReceivedAt, requested.UTC()}, reason}
	}
	interval := CaptureInterval{
		ID: NewID(), JobID: run.JobID, DeviceID: device.ID, Coverage: coverage,
		RequestedAt: requested.UTC(), ReceivedAt: received.UTC(),
		CenterFrequencyHz: spec.CenterFrequencyHz, SampleRateHz: spec.SampleRateHz,
		FrequenciesHz: make([]float64, 0, len(batch.Targets)),
	}
	for _, target := range batch.Targets {
		interval.FrequenciesHz = append(interval.FrequenciesHz, target.FrequencyHz)
	}
	return interval
}

func sampleBufferCount(format SampleFormat, sampleBytes int) int {
	switch format {
	case ComplexSigned8, ComplexUnsigned8:
		return sampleBytes / 2
	default:
		return 0
	}
}

func sampleBufferSeconds(format SampleFormat, sampleBytes, rate int) float64 {
	if rate <= 0 {
		return 0
	}
	return float64(sampleBufferCount(format, sampleBytes)) / float64(rate)
}

func (capture *CaptureInterval) setMapperSamples(format SampleFormat, sampleBytes, rate int) {
	capture.Coverage.Format = format
	capture.Coverage.SampleCount = sampleBufferCount(format, sampleBytes)
	capture.SampleBytes = sampleBytes
	capture.SampleSeconds = sampleBufferSeconds(format, sampleBytes, rate)
}

func surveyStopped(stop <-chan struct{}) bool {
	select {
	case <-stop:
		return true
	default:
		return false
	}
}

func surveyDetectorBandwidth(target surveyTarget, rate int) float64 {
	bandwidth := target.BandwidthHz
	if bandwidth <= 0 {
		bandwidth = 12_500
	}
	return min(bandwidth, float64(rate)/4)
}

func (r *Runtime) observeSurveyChannel(run *mapperRunContext, device SDRDevice, target surveyTarget, active bool, level ChannelSpectrumLevel, mode, protocol, name string) bool {
	var capture *CaptureInterval
	var bandwidth float64
	if run.Capture.Coverage != nil {
		capture = &run.Capture
		bandwidth = surveyDetectorBandwidth(target, capture.SampleRateHz)
	}
	saved := r.mapper.observeMapperChannel(run.JobID, device.ID, run.Config, target.FrequencyHz, active, level.SignalDB, level.NoiseDB, mode, protocol, name, "", capture, bandwidth)
	if saved && capture != nil {
		capture.Coverage.Channels = append(capture.Coverage.Channels, mapperChannelCoverage{FrequencyHz: target.FrequencyHz, BandwidthHz: bandwidth, Active: active})
	}
	return saved
}

func (r *Runtime) saveMapperQuietChecks(run *mapperRunContext, observations []MapperObservation) bool {
	if len(observations) == 0 {
		return true
	}
	saved := r.mapper.saveMapperObservations(observations)
	coverage := run.Capture.Coverage
	for _, ob := range observations[:saved] {
		coverage.Channels = append(coverage.Channels, mapperChannelCoverage{FrequencyHz: ob.FrequencyHz, BandwidthHz: ob.BandwidthHz, Active: ob.Active})
	}
	if saved < len(observations) {
		return r.captureFailure(run, r.mapper.recoveryError())
	}
	return true
}

func (r *Runtime) commitMapperCoverage(run *mapperRunContext, spec CaptureSpec, cost time.Duration) error {
	capture := &run.Capture
	if err := writeCaptureInterval(r.dataDirectory, capture, spec, capture.Coverage.Format, nil, false, 0); err != nil {
		return err
	}
	status := &mapperCaptureStatus{
		Rate: spec.SampleRateHz, Outcome: capture.Coverage.Outcome, SampleSeconds: capture.SampleSeconds, Timing: capture.Coverage.Timing,
		ReceivedAt: capture.ReceivedAt, Evaluated: evaluatedBands(capture.Coverage.Channels), BatchSeconds: cost.Seconds(),
	}
	r.mapper.mu.Lock()
	defer r.mapper.mu.Unlock()
	if job, ok := r.mapper.jobs[run.JobID]; ok && r.mapper.jobSessions[run.JobID] == run.SessionID {
		job.Progress.CaptureCoverage = status
		r.mapper.jobs[run.JobID] = job
	}
	return nil
}

func (r *Runtime) MapperChannelCoverage(jobID string, frequency, bandwidth float64, start, end time.Time) (mapperChannelReport, error) {
	report := mapperChannelReport{JobID: jobID, FrequencyHz: frequency, MinimumBandwidthHz: bandwidth, Start: start, End: end}
	if _, ok := r.mapper.Job(jobID); !ok {
		return report, ErrNotFound
	}
	captures, bounded, err := readMapperCaptureTail(r.dataDirectory)
	if err != nil {
		return report, err
	}
	report.BoundedJournalTail = bounded
	return summarizeMapperChannel(report, captures), nil
}

func (m *MapperManager) recordMapperRevisit(jobID string, id uint64, revisit time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if job, ok := m.jobs[jobID]; ok && m.jobSessions[jobID] == id {
		job.Progress.HostRevisitSeconds = ptr(revisit.Seconds())
		m.jobs[jobID] = job
	}
}
