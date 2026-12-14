package app

import (
	"errors"
	"fmt"
	"math"
	"os"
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

func validateMapperPlan(config MapperConfig) (MapperConfig, error) {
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
		config.DwellMilliseconds > 5_000 || config.ConcurrentChannels > 128 {
		return config, errors.New("native Mapper requires Discovery, one pinned receiver, up to five seconds per batch and 128 channels")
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
	lastVisits := make([]time.Time, scheduler.totalBatches)
	rollover := os.Getenv("GPSDR_STATION_ROLLOVER") == "1"
	var nextStorageCheck time.Time
	for !surveyStopped(handle.stop) {
		if time.Now().After(nextStorageCheck) && r.dataDirectory != "" {
			r.refreshStorageStatus()
			total, free, err := filesystemCapacity(r.dataDirectory)
			if err != nil {
				return sessionID, fmt.Errorf("checking station storage: %w", err)
			}
			if r.StorageStatus().TotalBytes >= 100_000_000_000 {
				return sessionID, errors.New("station storage reached 100 GB, scan stopped to preserve existing captures")
			}
			if total > 0 && free < min(total/10, uint64(30_000_000_000)) {
				return sessionID, errors.New("low free space on station disk, scan stopped to preserve existing captures")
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
		frequencies := make([]float64, 0, len(batch.Targets))
		for _, target := range batch.Targets {
			frequencies = append(frequencies, target.FrequencyHz)
		}
		r.mapper.BeginJobBatch(job.ID, sessionID, batch.batchIndex, scheduler.totalBatches, batch.targetIndex, scheduler.totalTargets,
			frequencies, fmt.Sprintf("Range %d of %d", index+1, len(scheduler.ranges)), 0)
		start := r.mapperTime()
		run := &mapperRunContext{JobID: job.ID, SessionID: sessionID, ReceiverSession: handle.session, Config: config,
			Tuning: tuning, ConsecutiveFailures: &failures, PreviousCapture: &previous, NativeSchedule: true}
		if device.Kind == "Simulator" {
			select {
			case <-handle.stop:
				return sessionID, nil
			case <-time.After(batch.Targets[0].Dwell):
			}
			for offset, target := range batch.Targets {
				active := batch.targetIndex+offset == int(sessionID%uint64(scheduler.totalTargets))
				r.mapper.ObserveJob(job.ID, device.ID, config, target.FrequencyHz, active, -48, -84, "Simulated", "", "Demo signal", "")
			}
			if scheduler.charge(index, r.mapperTime().Sub(start), true) {
				r.mapper.CompleteJobPass(job.ID, sessionID)
			}
			r.mapper.recordRangeVisit(job.ID, sessionID, scheduler.ranges[index], r.mapperTime())
			continue
		}
		keepRunning := r.processSurveyBatch(handle.stop, profile, device, batch.surveyTargetBatch, run)
		if !keepRunning {
			return sessionID, run.Failure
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
		complete := scheduler.charge(index, r.mapperTime().Sub(start), evaluated)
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
