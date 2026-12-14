package app

import (
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"time"
)

var errMapperTakeoverConflict = errors.New("Mapper allocation changed or the receiver has not confirmed release")

type MapperTakeoverPreview struct {
	DeviceID string            `json:"deviceID"`
	JobID    string            `json:"jobID"`
	JobName  string            `json:"jobName"`
	Revision string            `json:"revision"`
	Ranges   []MapperPlanRange `json:"interruptedRanges"`
	Impact   string            `json:"impact"`
}

type mapperTakeover struct {
	preview MapperTakeoverPreview
	handle  *mapperJobRuntime
	device  SDRDevice
}

func tunerCaptureSpec(device SDRDevice, request TunerRequest) (CaptureSpec, error) {
	rate := request.SampleRateHz
	if rate == 0 {
		rate = liveSampleRate(device, surveyTarget{Mode: request.Mode})
		rate = automaticTunerSampleRate(device, request, rate)
	}
	if device.Kind == "HackRF" {
		rate = max(rate, minimumHackRFSampleRate)
	}
	if device.Kind == "RTL-SDR" && (rate < 225_000 || rate > 3_200_000) && !strings.HasPrefix(device.Driver, "SoapySDR:") {
		rate = 1_000_000
	}
	center := request.HardwareCenterHz
	if center <= 0 {
		center = request.FrequencyHz + surveyTuningOffset(rate, surveyTarget{FrequencyHz: request.FrequencyHz, BandwidthHz: request.BandwidthHz, Mode: request.Mode})
	}
	if math.Abs(request.FrequencyHz-center)+request.BandwidthHz/2 > float64(rate)*.44 {
		return CaptureSpec{}, fmt.Errorf("Listen VFO %.6f MHz is outside the usable passband around hardware center %.6f MHz", request.FrequencyHz/1e6, center/1e6)
	}
	return CaptureSpec{CenterFrequencyHz: int64(math.Round(center)), SampleRateHz: rate, GainDB: request.GainDB,
		IndependentGains: true, PPMCorrection: request.PPMCorrection, LNAGainDB: request.LNAGainDB, VGAGainDB: request.VGAGainDB,
		AmpEnabled: request.AmpEnabled, AntennaPower: request.AntennaPower, AutoGain: request.AutoGain}, nil
}

func (r *Runtime) MapperTakeoverPreview(request TunerRequest) (MapperTakeoverPreview, error) {
	r.workflowMu.Lock()
	defer r.workflowMu.Unlock()
	normalized, err := r.validateTunerRequest(request)
	if err != nil {
		return MapperTakeoverPreview{}, err
	}
	takeover, err := r.mapperTakeoverFor(normalized)
	if err != nil {
		return MapperTakeoverPreview{}, err
	}
	return takeover.preview, nil
}

// Called under workflowMu for both preview and commit. No hardware is opened
// by validation. The token identifies a single running lease, including aliases.
func (r *Runtime) mapperTakeoverFor(request TunerRequest) (mapperTakeover, error) {
	if request.DeviceID == "" || request.LockCenter {
		return mapperTakeover{}, errors.New("Mapper takeover requires a pinned receiver and hardware tuning")
	}
	var device SDRDevice
	for _, candidate := range r.Devices() {
		if candidate.ID == request.DeviceID {
			device = candidate
			break
		}
	}
	if err := receiverUsable(device); err != nil {
		return mapperTakeover{}, err
	}
	r.mu.RLock()
	liveBusy := r.running || (r.receiverDone != nil && !surveyStopped(r.receiverDone)) ||
		(r.p25MonitorDone != nil && !surveyStopped(r.p25MonitorDone)) || r.shuttingDown
	var jobID string
	var handle *mapperJobRuntime
	for id, candidate := range r.mapperJobs {
		if candidate.deviceKey == receiverKey(device) && candidate.scheduler != nil && !candidate.stopping {
			jobID, handle = id, candidate
			break
		}
	}
	r.mu.RUnlock()
	if liveBusy || handle == nil || r.receiverOwnership.owner(device) != "Mapper "+jobID {
		return mapperTakeover{}, errMapperTakeoverConflict
	}
	if !supportedUserSampleRate(request.SampleRateHz) || !isFinitePositive(request.BandwidthHz) ||
		(request.HardwareCenterHz != 0 && !isFinitePositive(request.HardwareCenterHz)) {
		return mapperTakeover{}, errors.New("enter a supported sample rate, finite hardware center and positive bandwidth")
	}
	spec, err := tunerCaptureSpec(device, request)
	if err != nil {
		return mapperTakeover{}, err
	}
	if spec.SampleRateHz > maximumCaptureRate(device) || float64(spec.SampleRateHz) < device.SampleRateMinimumHz ||
		(request.SampleRateHz != 0 && request.SampleRateHz != spec.SampleRateHz) ||
		!deviceTunesBetween(device, request.FrequencyHz-request.BandwidthHz/2, request.FrequencyHz+request.BandwidthHz/2) ||
		!deviceTunesBetween(device, float64(spec.CenterFrequencyHz), float64(spec.CenterFrequencyHz)) || spec.CenterFrequencyHz <= 0 {
		return mapperTakeover{}, errors.New("requested tuner settings are outside the selected receiver's tuning limits")
	}
	if !r.demo && device.Kind != "RTL-TCP" && device.Driver != "Android USB" {
		if _, err := BuildCaptureCommand(device, spec); err != nil {
			return mapperTakeover{}, err
		}
	}
	if err := r.preflightTakeoverRecording(request, spec); err != nil {
		return mapperTakeover{}, err
	}
	job, ok := r.mapper.Job(jobID)
	if !ok || job.NativeIntent == nil || job.NativeIntent.Revision != handle.session || job.NativeIntent.State != mapperIntentRunning {
		return mapperTakeover{}, errMapperTakeoverConflict
	}
	return mapperTakeover{preview: MapperTakeoverPreview{
		DeviceID: device.ID, JobID: job.ID, JobName: job.Name, Revision: handle.session, Ranges: job.Config.Ranges,
		Impact: "Mapper coverage for these ranges pauses until the tuner releases the receiver. Other Mapper receivers keep collecting.",
	}, handle: handle, device: device}, nil
}

func (r *Runtime) preflightTakeoverRecording(request TunerRequest, spec CaptureSpec) error {
	if !request.RecordAudio && !request.RecordIQ {
		return nil
	}
	_, free, err := filesystemCapacity(r.dataDirectory)
	if err != nil {
		return fmt.Errorf("recording storage unavailable: %w", err)
	}
	policy := r.StorageStatus().Policy
	var budget uint64 = 4096
	if request.RecordAudio {
		const segmentBytes = 5 * 48_000 * 2
		budget += segmentBytes
		if policy.RecordingCapBytes > 0 && directoryBytes(filepath.Join(r.dataDirectory, "Recordings"))+segmentBytes > policy.RecordingCapBytes {
			return errors.New("recording storage cannot admit a five-second audio segment")
		}
	}
	if request.RecordIQ {
		segmentBytes := int64(spec.SampleRateHz)*2*5 + 4096
		budget += uint64(segmentBytes)
		if policy.IQCapBytes > 0 && directoryBytes(filepath.Join(r.dataDirectory, "IQ"))+segmentBytes > policy.IQCapBytes {
			return errors.New("IQ storage cannot admit a five-second tuner segment")
		}
	}
	if free < budget {
		return errors.New("recording volume has insufficient free space for a tuner segment")
	}
	return nil
}

func (r *Runtime) pauseMapperForTakeover(takeover mapperTakeover) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	handle := takeover.handle
	jobID := takeover.preview.JobID
	if r.mapperJobs[jobID] != handle || handle.stopping {
		return errMapperTakeoverConflict
	}
	intent := &mapperIntent{Revision: handle.session, State: mapperIntentManual, PausedAt: ptr(r.mapperTime().UTC())}
	if err := r.mapper.changeMapperIntent(jobID, intent); err != nil {
		return err
	}
	handle.stopping, handle.preempted = true, true
	r.mapper.MarkJobStopping(jobID)
	close(handle.stop)
	return nil
}

// Receiver completion is a separate signal from requested cancellation. The
// original lease is released before this path, even after a timeout or failure.
func (r *Runtime) resumeMapperAfterTakeover(takeover mapperTakeover, after <-chan struct{}, releasedAt time.Time) {
	if releasedAt.IsZero() {
		<-takeover.handle.done
		releasedAt = r.mapperTime()
	}
	for {
		if after != nil {
			<-after
		}
		r.workflowMu.Lock()
		// A retune closes the old stream and opens its replacement under
		// workflowMu. Follow the new reservation if it has the same physical
		// receiver. A different receiver leaves this plan free to resume.
		after = r.mapperManualReceiverDone(takeover.device)
		if after == nil {
			break
		}
		r.workflowMu.Unlock()
	}
	defer r.workflowMu.Unlock()
	preview := takeover.preview
	endedAt := r.mapperTime()
	r.mu.RLock()
	shuttingDown := r.shuttingDown
	r.mu.RUnlock()
	// A separately authorized restart may already have acquired this
	// receiver while the watcher was queued. Avoid extending the old gap
	// into that new Mapper session.
	if endedAt.UTC().After(releasedAt.UTC()) && r.receiverOwnership.owner(takeover.device) != "Mapper "+preview.JobID {
		interval := CaptureInterval{
			ID: NewID(), JobID: preview.JobID, DeviceID: takeover.handle.deviceID,
			RequestedAt: releasedAt.UTC(), ReceivedAt: endedAt.UTC(),
			Coverage: &mapperCaptureCoverage{Version: mapperCoverageVersion, Session: preview.Revision,
				ReceiverKey: takeover.handle.deviceKey, Outcome: "unobserved", Timing: "host_envelope", Continuity: "unknown",
				Gap: &mapperCoverageGap{mapperWallInterval{releasedAt.UTC(), endedAt.UTC()}, "paused_manual"}},
		}
		if err := writeCaptureInterval(r.dataDirectory, &interval, CaptureSpec{}, "", nil, false, 0); err != nil {
			r.setRuntimeError("record Mapper handoff: " + err.Error())
			return
		}
	}
	job, ok := r.mapper.Job(preview.JobID)
	if shuttingDown || !ok || job.NativeIntent == nil ||
		job.NativeIntent.State != mapperIntentManual || job.NativeIntent.Revision != preview.Revision {
		return
	}
	if _, err := r.startMapperJobLocked(preview.JobID); err != nil {
		r.mapper.SetJobError(preview.JobID, "Paused Mapper plan could not resume: "+err.Error())
	}
}

// Called with workflowMu held so profile replacement cannot change the
// completion channel between the ownership check and selecting it.
func (r *Runtime) mapperManualReceiverDone(device SDRDevice) <-chan struct{} {
	if r.receiverOwnership.owner(device) != "Live / Tuner / P25" {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, done := range []chan struct{}{r.receiverDone, r.p25MonitorDone} {
		if done != nil && !surveyStopped(done) {
			return done
		}
	}
	return nil
}
