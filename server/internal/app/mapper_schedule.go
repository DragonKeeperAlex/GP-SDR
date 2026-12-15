package app

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type MapperPlanRange struct {
	StartHz float64 `json:"startHz"`
	EndHz   float64 `json:"endHz"`
	StepHz  float64 `json:"stepHz"`
}

type mapperIntent struct {
	Revision string     `json:"revision"`
	State    string     `json:"state"`
	PausedAt *time.Time `json:"pausedAt,omitempty"`
}

const (
	mapperIntentRunning = "running"
	mapperIntentManual  = "paused_manual"
	mapperIntentStopped = "stopped"
)

func stationTezuka(d SDRDevice) bool {
	return d.Kind == "PlutoSDR" && strings.HasPrefix(d.Driver, "SoapySDR:") && strings.Contains(soapyDeviceArguments(d), "tezuka_format=CS8")
}
func mapperChannelLimit(c MapperConfig) int {
	if len(c.Ranges) == 0 {
		return 1024
	}
	if c.ScanStrategy != "" {
		return 4096
	}
	return 128
}

type signalHold struct {
	index     int
	frequency float64
	until     time.Time
}

// Stay with the original channel. A second carrier cannot reset the timer.
func (h *signalHold) keep(index int, channels []mapperChannelCoverage, now time.Time, seconds int) bool {
	for _, ch := range channels {
		if !ch.Active {
			continue
		}
		if h.frequency == 0 {
			*h = signalHold{index, ch.FrequencyHz, now.Add(time.Duration(seconds) * time.Second)}
			return true
		}
		if h.frequency == ch.FrequencyHz && now.Before(h.until) {
			return true
		}
	}
	*h = signalHold{}
	return false
}
func validateMapperPlan(config MapperConfig) (MapperConfig, error) {
	if stationAudioMode(config.ScanStrategy) {
		if config.DwellMilliseconds > 250 {
			return config, errors.New("use 20–250 ms frames for live audio")
		}
		config.PreferredMode = "nfm"
		config.DetectionBandwidthHz = 12500
		if config.ScanStrategy == "monitor" {
			if len(config.Ranges) > 4 {
				return config, errors.New("choose up to four monitor channels")
			}
			for _, r := range config.Ranges {
				if r.StartHz != r.EndHz {
					return config, errors.New("choose individual monitor frequencies or use Radio Scan for ranges")
				}
			}
		}
	}
	if config.ScanStrategy != "" {
		if (config.ScanStrategy != "fast" && config.ScanStrategy != "hold" && !stationAudioMode(config.ScanStrategy)) || len(config.Ranges) == 0 || config.TimedFT8 || config.PreferredDecoder != "" {
			return config, errors.New("select a valid range or channel list without a dedicated decoder")
		}
		if config.MaxHoldSeconds == 0 {
			config.MaxHoldSeconds = 15
		}
		if config.MaxHoldSeconds < 1 || config.MaxHoldSeconds > 300 {
			return config, errors.New("maximum hold must be 1 to 300 seconds")
		}
	}
	if config.TimedFT8 {
		if len(config.Ranges) != 1 || config.Ranges[0].StartHz != config.Ranges[0].EndHz || config.PreferredDecoder != "" {
			return config, errors.New("timed FT8 needs a single USB dial frequency")
		}
		config.SampleRateHz = 8_000_000
		config.ConcurrentChannels = 1
	}
	if len(config.Ranges) == 0 {
		if config.ResumeOnRestart {
			return config, errors.New("restart intent requires a native Mapper plan")
		}
		return config, nil
	}
	if len(config.Ranges) > 256 {
		return config, errors.New("a scan list supports at most 256 channels")
	}
	if len(config.Ranges) > 8 {
		for _, segment := range config.Ranges {
			if segment.StartHz != segment.EndHz {
				return config, errors.New("use up to eight ranges or a list of up to 256 individual frequencies")
			}
		}
	}
	if config.Mode != "discovery" || config.ScheduleEnabled || config.UseAllReceivers ||
		config.DwellMilliseconds > 5_000 || config.ConcurrentChannels > mapperChannelLimit(config) {
		return config, errors.New("native Mapper requires Discovery, one pinned receiver, up to five seconds per batch and a valid channel count")
	}
	config.Ranges = slices.Clone(config.Ranges)
	var total float64
	for i, segment := range config.Ranges {
		if !isFinitePositive(segment.StartHz) || !isFinitePositive(segment.EndHz) ||
			segment.EndHz < segment.StartHz || !isFinitePositive(segment.StepHz) {
			return config, errors.New("each Mapper range needs ordered positive frequencies and a positive step")
		}
		for _, earlier := range config.Ranges[:i] {
			if earlier.StartHz <= segment.EndHz && segment.StartHz <= earlier.EndHz {
				return config, errors.New("native Mapper ranges must be disjoint")
			}
		}
		total += math.Floor((segment.EndHz-segment.StartHz)/segment.StepHz) + 1
		if total > 50_000 || (segment.EndHz > segment.StartHz && segment.EndHz-segment.StepHz == segment.EndHz) {
			return config, errors.New("native Mapper supports up to 50,000 distinct tuning steps")
		}
	}
	first := config.Ranges[0]
	config.StartHz, config.EndHz, config.StepHz = first.StartHz, first.EndHz, first.StepHz
	return config, nil
}

type mapperScheduleBatch struct {
	surveyTargetBatch
	batchIndex  int
	targetIndex int
}

type mapperRangeCursor struct {
	entries []int
	batches []mapperScheduleBatch
	next    int
	passes  int
	cost    time.Duration
}

type mapperBatchScheduler struct {
	ranges       []mapperRangeCursor
	nextTie      int
	totalTargets int
	totalBatches int
	passes       int
}

func deviceTunesBetween(device SDRDevice, start, end float64) bool {
	return (device.FrequencyMinimumHz <= 0 || start >= device.FrequencyMinimumHz) &&
		(device.FrequencyMaximumHz <= 0 || end <= device.FrequencyMaximumHz)
}

func newMapperBatchScheduler(job MapperJob, device SDRDevice) (*mapperBatchScheduler, error) {
	if job.Config.TimedFT8 {
		dial := job.Config.StartHz
		if device.Kind != "HackRF" || strings.HasPrefix(device.Driver, "SoapySDR:") || dial < 1.5e6 || !deviceTunesBetween(device, dial-500000, dial+3600) {
			return nil, errors.New("timed FT8 needs a native HackRF with tuning room 500 kHz below the dial")
		}
		if _, err := stationJT9(); err != nil {
			return nil, err
		}
	}
	scheduler := &mapperBatchScheduler{}
	// A channel list can share one wideband capture across nearby entries.
	// A true range retains an independent cursor and wall-time allocation.
	channels := make(map[float64]int)
	var singles []surveyTarget
	for entry, segment := range job.Config.Ranges {
		if !deviceTunesBetween(device, segment.StartHz, segment.EndHz) {
			return nil, fmt.Errorf("Mapper range %.3f–%.3f MHz is outside the pinned receiver's tuning limits", segment.StartHz/1e6, segment.EndHz/1e6)
		}
		rangeJob := job
		rangeJob.Config.StartHz, rangeJob.Config.EndHz, rangeJob.Config.StepHz = segment.StartHz, segment.EndHz, segment.StepHz
		targets, err := mapperJobTargets(rangeJob, nil)
		if err != nil {
			return nil, err
		}
		if segment.StartHz == segment.EndHz {
			channels[segment.StartHz] = entry
			singles = append(singles, targets[0])
			continue
		}
		scheduler.ranges = append(scheduler.ranges, mapperRangeCursor{entries: []int{entry}})
		for _, batch := range mapperJobTargetBatches(rangeJob, device, targets) {
			if err := scheduler.addBatch(job, device, batch); err != nil {
				return nil, err
			}
		}
	}
	for _, batch := range mapperJobTargetBatches(job, device, singles) {
		var entries []int
		for _, target := range batch.Targets {
			entries = append(entries, channels[target.FrequencyHz])
		}
		scheduler.ranges = append(scheduler.ranges, mapperRangeCursor{entries: entries})
		if err := scheduler.addBatch(job, device, batch); err != nil {
			return nil, err
		}
	}
	if job.Config.ScanStrategy == "monitor" && scheduler.totalBatches != 1 {
		return nil, errors.New("these channels need more than one tuning window. Choose closer peaks, increase the sample rate or use Radio Scan")
	}
	return scheduler, nil
}

func (scheduler *mapperBatchScheduler) addBatch(job MapperJob, device SDRDevice, batch surveyTargetBatch) error {
	cursor := &scheduler.ranges[len(scheduler.ranges)-1]
	spec, ok := mapperBatchCaptureSpec(device, batch)
	if !ok || !deviceTunesBetween(device, float64(spec.CenterFrequencyHz), float64(spec.CenterFrequencyHz)) {
		return errors.New("a native Mapper batch cannot be tuned inside the pinned receiver's limits")
	}
	if spec.SampleRateHz > maximumCaptureRate(device) ||
		(job.Config.SampleRateHz != 0 && spec.SampleRateHz != job.Config.SampleRateHz) ||
		(device.SampleRateMinimumHz > 0 && float64(spec.SampleRateHz) < device.SampleRateMinimumHz) {
		return errors.New("native Mapper sample rate is unsupported by the pinned receiver")
	}
	cursor.batches = append(cursor.batches, mapperScheduleBatch{batch, scheduler.totalBatches, scheduler.totalTargets})
	scheduler.totalBatches++
	scheduler.totalTargets += len(batch.Targets)
	return nil
}

// Select the least-served range by measured wall time. Ties rotate in plan
// order. Each range advances its own cursor and can wrap independently.
func (s *mapperBatchScheduler) pick() (int, mapperScheduleBatch) {
	best := s.nextTie
	for i := 1; i < len(s.ranges); i++ {
		candidate := (s.nextTie + i) % len(s.ranges)
		if s.ranges[candidate].cost < s.ranges[best].cost {
			best = candidate
		}
	}
	rangeCursor := s.ranges[best]
	return best, rangeCursor.batches[rangeCursor.next]
}

func (s *mapperBatchScheduler) charge(index int, cost time.Duration, advance bool) bool {
	selected := &s.ranges[index]
	selected.cost += max(cost, time.Millisecond)
	s.nextTie = (index + 1) % len(s.ranges)
	if advance {
		selected.next++
		if selected.next == len(selected.batches) {
			selected.next = 0
			selected.passes++
		}
	}
	minimumCost, passes := selected.cost, selected.passes
	for _, cursor := range s.ranges {
		minimumCost = min(minimumCost, cursor.cost)
		passes = min(passes, cursor.passes)
	}
	for i := range s.ranges {
		s.ranges[i].cost -= minimumCost
	}
	completed := passes > s.passes
	s.passes = passes
	return completed
}

func (m *MapperManager) changeMapperIntent(id string, intent *mapperIntent) error {
	m.jobsPersistMu.Lock()
	defer m.jobsPersistMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	jobs := make(map[string]MapperJob, len(m.jobs))
	changed := false
	for key, job := range m.jobs {
		if (id == "" || id == key) && len(job.Config.Ranges) != 0 &&
			!(intent.State == mapperIntentStopped && (job.NativeIntent == nil || job.NativeIntent.State == mapperIntentStopped)) {
			job.NativeIntent = intent
			if intent.State == mapperIntentStopped && job.State == "paused" {
				job.State, job.LastError = "idle", ""
			}
			changed = true
		}
		jobs[key] = job
	}
	if !changed {
		return nil
	}
	if message := m.loadErrors[m.jobsPath]; message != "" {
		return errors.New(message)
	}
	if err := writeMapperJobs(m.jobsPath, jobs); err != nil {
		m.lastError = "save Mapper intent: " + err.Error()
		return errors.New(m.lastError)
	}
	m.jobs = jobs
	return nil
}

func (r *Runtime) recoverNativeMapperPlans() {
	if !r.nativeMapperEnabled {
		return
	}
	for _, job := range r.mapper.Jobs() {
		if !job.Config.ResumeOnRestart || job.NativeIntent == nil || job.NativeIntent.State != mapperIntentRunning {
			continue
		}
		if _, err := r.StartMapperJob(job.ID); err != nil {
			r.mapper.SetJobError(job.ID, "Saved running intent could not resume: "+err.Error())
		}
	}
}

type MapperRangeVisit struct {
	LastBatchAt time.Time `json:"lastBatchAt"`
	Passes      int       `json:"passes"`
	NextBatch   int       `json:"nextBatch"`
	Batches     int       `json:"batches"`
}

// Snapshot progress after an evaluated batch. Published slices are immutable
// because HTTP readers retain job snapshots after the manager lock is released.
func (m *MapperManager) recordRangeVisit(id string, session uint64, cursor mapperRangeCursor, at time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	job, ok := m.jobs[id]
	if !ok || m.jobSessions[id] != session {
		return
	}
	visits := make([]MapperRangeVisit, len(job.Config.Ranges))
	copy(visits, job.Progress.RangeVisits)
	for _, index := range cursor.entries {
		visits[index] = MapperRangeVisit{at, cursor.passes, cursor.next + 1, len(cursor.batches)}
	}
	job.Progress.RangeVisits = visits
	m.jobs[id] = job
}

func (r *Runtime) runNativeMapper(job MapperJob, device SDRDevice, handle *mapperJobRuntime) (sessionID uint64, runError error) {
	scheduler := handle.scheduler
	sessionID = r.mapper.BeginJobSession(job.ID, scheduler.totalTargets, scheduler.totalBatches)
	r.mapper.SetJobPhase(job.ID, sessionID, job.Config.Mode, nil)
	config := job.Config
	profile := mapperSurveyProfile(job)
	tuning := newMapperAdaptiveTuning(device, config)
	failures := 0
	var previous CaptureInterval
	var hold signalHold
	var health stationHealth
	var radio stationRadio
	defer radio.close()
	var stream stationStream
	guard, err := newStationStorageGuardFromEnv(r.dataDirectory)
	if err != nil {
		return sessionID, err
	}
	defer stream.close()
	lastVisits := make([]time.Time, scheduler.totalBatches)
	rollover := os.Getenv("GPSDR_STATION_ROLLOVER") == "1"
	var nextStorageCheck time.Time
	for !surveyStopped(handle.stop) {
		if time.Now().After(nextStorageCheck) && r.dataDirectory != "" {
			if err := guard.Check(); err != nil {
				return sessionID, err
			}
			r.refreshStorageStatus()
			if r.StorageStatus().TotalBytes >= 100_000_000_000 {
				return sessionID, errors.New("station storage reached 100 GB, scan stopped to preserve existing captures")
			}
			if rollover && os.Getenv("GPSDR_STATION_COMPRESS") == "1" {
				path, err := sealStationCoverage(filepath.Join(r.dataDirectory, "Data"), 32<<20, 5<<20)
				if err != nil {
					return sessionID, fmt.Errorf("station coverage rollover: %w", err)
				}
				if path != "" {
					queueStationCompression(path)
				}
			}
			nextStorageCheck = time.Now().Add(5 * time.Second)
		}
		if err := r.mapper.recoveryError(); err != nil {
			return sessionID, err
		}
		if rollover {
			if err := r.mapper.rotateStationJournal(); err != nil {
				return sessionID, fmt.Errorf("station journal rollover: %w", err)
			}
		}
		index, batch := scheduler.pick()
		label := fmt.Sprintf("Range %d of %d", index+1, len(scheduler.ranges))
		if config.ScanStrategy == "radio" && radio.hold.frequency != 0 {
			index = radio.hold.index
			cursor := scheduler.ranges[index]
			batch = cursor.batches[cursor.next]
			label = fmt.Sprintf("Holding %.6f MHz until %s", radio.hold.frequency/1e6, radio.hold.until.Format("15:04:05"))
		}
		if hold.frequency != 0 {
			index = hold.index
			cursor := scheduler.ranges[index]
			batch = cursor.batches[cursor.next]
			label = fmt.Sprintf("Holding %.6f MHz until %s", hold.frequency/1e6, hold.until.Format("15:04:05"))
		}
		frequencies := make([]float64, 0, len(batch.Targets))
		for _, target := range batch.Targets {
			frequencies = append(frequencies, target.FrequencyHz)
		}
		r.mapper.BeginJobBatch(job.ID, sessionID, batch.batchIndex, scheduler.totalBatches, batch.targetIndex, scheduler.totalTargets,
			frequencies, label, 0)
		start := r.mapperTime()
		run := &mapperRunContext{Health: &health, WindowIndex: batch.batchIndex, Visit: scheduler.ranges[index].passes, JobID: job.ID, SessionID: sessionID, ReceiverSession: handle.session, Config: config,
			Tuning: tuning, ConsecutiveFailures: &failures, PreviousCapture: &previous, NativeSchedule: true}
		if stationAudioMode(config.ScanStrategy) {
			run.Radio = &radio
			run.RadioIndex = index
		} else if config.ScanStrategy != "" && stationTezuka(device) && os.Getenv("GPSDR_STATION_WINDOWS") == "1" {
			run.Stream = &stream
		}
		if device.Kind == "Simulator" {
			simDwell := batch.Targets[0].Dwell
			if hold.frequency != 0 {
				simDwell = min(simDwell, hold.until.Sub(start))
			}
			select {
			case <-handle.stop:
				return sessionID, nil
			case <-time.After(simDwell):
			}
			var simulated []mapperChannelCoverage
			for offset, target := range batch.Targets {
				active := batch.targetIndex+offset == int(sessionID%uint64(scheduler.totalTargets))
				simulated = append(simulated, mapperChannelCoverage{FrequencyHz: target.FrequencyHz, Active: active})
				r.mapper.ObserveJob(job.ID, device.ID, config, target.FrequencyHz, active, -48, -84, "Simulated", "", "Demo signal", "")
			}
			waiting := config.ScanStrategy == "hold" && hold.keep(index, simulated, r.mapperTime(), config.MaxHoldSeconds)
			if scheduler.charge(index, r.mapperTime().Sub(start), !waiting) {
				r.mapper.CompleteJobPass(job.ID, sessionID)
			}
			r.mapper.recordRangeVisit(job.ID, sessionID, scheduler.ranges[index], r.mapperTime())
			continue
		}
		if config.TimedFT8 {
			if err := r.ft8Window(handle.stop, device, batch.surveyTargetBatch, run); err != nil {
				return sessionID, err
			}
			if run.Capture.Coverage == nil || surveyStopped(handle.stop) {
				return sessionID, nil
			}
		} else {
			stop := handle.stop
			if hold.frequency != 0 {
				remaining := hold.until.Sub(start)
				// Do not launch a capture we already expect to cancel. A
				// mid-frame timeout forces a cold reopen of the Pluto.
				estimate := batch.Targets[0].Dwell
				if run.Stream != nil {
					estimate += 450 * time.Millisecond
				}
				if remaining <= estimate {
					select {
					case <-stop:
						return sessionID, nil
					case <-time.After(max(0, remaining)):
					}
					hold = signalHold{}
					if scheduler.charge(index, r.mapperTime().Sub(start), true) {
						r.mapper.CompleteJobPass(job.ID, sessionID)
					}
					r.mapper.recordRangeVisit(job.ID, sessionID, scheduler.ranges[index], r.mapperTime())
					continue
				}
				bounded := make(chan struct{})
				done := make(chan struct{})
				timer := time.NewTimer(remaining)
				go func() {
					select {
					case <-timer.C:
					case <-handle.stop:
					case <-done:
						return
					}
					close(bounded)
				}()
				deferStop := func() { timer.Stop(); close(done) }
				ok := r.processSurveyBatch(bounded, profile, device, batch.surveyTargetBatch, run)
				deferStop()
				if !ok && (run.Failure != nil || surveyStopped(stop)) {
					return sessionID, run.Failure
				}
				if !ok && !r.mapperTime().Before(hold.until) {
					hold = signalHold{}
					if scheduler.charge(index, r.mapperTime().Sub(start), true) {
						r.mapper.CompleteJobPass(job.ID, sessionID)
					}
					r.mapper.recordRangeVisit(job.ID, sessionID, scheduler.ranges[index], r.mapperTime())
					continue
				}
				if !ok {
					return sessionID, run.Failure
				}
			} else if !r.processSurveyBatch(stop, profile, device, batch.surveyTargetBatch, run) {
				return sessionID, run.Failure
			}
		}
		previous = run.Capture
		evaluated := run.Capture.Coverage.Outcome == "evaluated"
		if evaluated {
			last := lastVisits[batch.batchIndex]
			lastVisits[batch.batchIndex] = start
			if !last.IsZero() && start.After(last) {
				r.mapper.recordMapperRevisit(job.ID, sessionID, start.Sub(last))
			}
		}
		advance := evaluated
		if config.ScanStrategy == "radio" && radio.hold.frequency != 0 {
			advance = false
		}
		if config.ScanStrategy == "hold" {
			if evaluated {
				advance = !hold.keep(index, run.Capture.Coverage.Channels, r.mapperTime(), config.MaxHoldSeconds)
			} else if hold.frequency != 0 && !r.mapperTime().Before(hold.until) {
				hold = signalHold{}
				advance = true
			}
		}
		complete := scheduler.charge(index, r.mapperTime().Sub(start), advance)
		if evaluated {
			r.mapper.recordRangeVisit(job.ID, sessionID, scheduler.ranges[index], r.mapperTime())
		}
		if complete {
			r.mapper.CompleteJobPass(job.ID, sessionID)
		}
	}
	return sessionID, nil
}

func nativeMapperEnabled() bool {
	return strings.TrimSpace(os.Getenv("GPSDR_MAPPER_NATIVE_SCHEDULER")) == "1"
}

type mapperPlanPreview struct {
	Rate       int    `json:"sampleRateHz,omitempty"`
	ReceiverID string `json:"receiverID"`
	Owner      string `json:"currentOwner,omitempty"`
	Batches    []int  `json:"batchesPerRange"`
	Windows    int    `json:"captureWindows"`
	Targets    int    `json:"totalTargets"`
	Enabled    bool   `json:"nativeSchedulerEnabled"`
}

func (r *Runtime) previewNativeMapperPlan(job MapperJob) (mapperPlanPreview, error) {
	config, err := validateMapperScanConfig(job.Config)
	if err != nil {
		return mapperPlanPreview{}, err
	}
	if len(config.Ranges) == 0 {
		return mapperPlanPreview{}, errors.New("at least one native Mapper range is required")
	}
	job.Config = config
	for _, device := range r.Devices() {
		if device.ID != config.DeviceID {
			continue
		}
		if err := receiverUsable(device); err != nil {
			return mapperPlanPreview{}, err
		}
		schedule, err := newMapperBatchScheduler(job, device)
		if err != nil {
			return mapperPlanPreview{}, err
		}
		preview := mapperPlanPreview{Windows: schedule.totalBatches, Batches: make([]int, len(config.Ranges)), ReceiverID: device.ID, Owner: device.Owner, Targets: schedule.totalTargets, Enabled: r.nativeMapperEnabled}
		for _, segment := range schedule.ranges {
			for _, b := range segment.batches {
				preview.Rate = max(preview.Rate, b.SampleRate)
			}
			for _, index := range segment.entries {
				preview.Batches[index] = len(segment.batches)
			}
		}
		return preview, nil
	}
	return mapperPlanPreview{}, errors.New("the pinned Mapper receiver is unavailable")
}

// Claim the pinned physical receiver for an admitted native plan even while
// its stream is paused or failed. The real lease remains owned only by its
// active worker. A saved disabled-auto-restart plan does not block a legacy
// job after a server restart unless it is paused for manual work.
func (r *Runtime) nativeMapperIntentOwner(device SDRDevice, except string) string {
	for _, job := range r.mapper.Jobs() {
		if job.ID == except || job.NativeIntent == nil || job.NativeIntent.State == mapperIntentStopped {
			continue
		}
		if !job.Config.ResumeOnRestart && job.State == "idle" {
			continue
		}
		for _, candidate := range r.Devices() {
			if candidate.ID == job.Config.DeviceID && receiverKey(candidate) == receiverKey(device) {
				return job.ID
			}
		}
	}
	return ""
}
