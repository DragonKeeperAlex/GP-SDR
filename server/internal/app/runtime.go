package app

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type Runtime struct {
	mapperNow           func() time.Time
	nativeMapperEnabled bool
	mapperCapture       func(SDRDevice, CaptureSpec, time.Duration, <-chan struct{}) ([]byte, SampleFormat, error)
	workflowMu          sync.Mutex
	receiverOwnership   receiverOwnership
	analogTranscription *P25TranscriptionQueue
	p25Transcription    *P25TranscriptionQueue
	mediaRecovery       MediaRecoveryReport
	mu                  sync.RWMutex
	Profiles            *ProfileStore
	Events              *EventStore
	devices             []SDRDevice
	decoders            []DecoderDescriptor
	mixer               []MixerChannel
	plan                []ReceiverPlanItem
	running             bool
	startedAt           *time.Time
	active              *ScanProfile
	stop                chan struct{}
	p25MonitorDone      chan struct{}
	receiverDone        chan struct{}
	shuttingDown        bool
	demo                bool
	webAddress          string
	dataDirectory       string
	transcriber         *Transcriber
	localAI             *LocalAIAnalyzer
	learning            *SignalLearningLibrary
	rfClassifier        *RFClassifierModel
	deepQueue           *DeepAnalysisQueue
	deepWorkMu          sync.Mutex
	lastError           *string
	droppedSamples      uint64
	op25                *OP25Manager
	radioReference      *radioReferenceClient
	audioHub            *AudioHub
	installer           *Installer
	rangeSync           *RangeSyncManager
	calibrations        *CalibrationStore
	characterization    *CharacterizationManager
	mapper              *MapperManager
	mapperJobs          map[string]*mapperJobRuntime
	remoteReceivers     *RemoteReceiverStore
	localDatabase       *LocalDatabaseManager
	spectrum            SpectrumSnapshot
	deviceSpectra       map[string]SpectrumSnapshot
	spectrumAnalyzer    *spectrumAnalyzerState
	fpv                 *fpvReceiverState
	tuning              bool
	tunerUpdates        chan TunerRequest
	tunerHardware       *TunerRequest
	lastAnalysis        *SignalIntelligence
	receiverTelemetry   *ReceiverTelemetry
	storage             StorageStatus
	storageRefreshing   bool
	storagePolicy       StoragePolicy
	storageCleanup      StorageCleanupResult
	storagePruning      bool
	analysisWork        analysisWork
	analysisMu          sync.RWMutex
	analysisRunning     bool
	analysisStop        chan struct{}
	analysisStartedAt   *time.Time
	analysisFinishedAt  *time.Time
	analysisCompleted   int
	analysisFailed      int
	analysisLastError   string
	analysisTotal       int
	analysisGroups      int
	analysisGroupsDone  int
	analysisCurrent     *DeferredAnalysisCurrent
	analysisActive      map[string]DeferredAnalysisCurrent
	analysisConcurrency int
	analysisLog         []DeferredAnalysisLogEntry
}

type mapperJobRuntime struct {
	session   string
	deviceKey string
	scheduler *mapperBatchScheduler
	preempted bool
	release   func()
	done      chan struct{}
	deviceID  string
	stop      chan struct{}
	stopping  bool
}

func NewRuntime(dataDirectory, webAddress string, demo bool) (*Runtime, error) {
	if _, err := removeOrphanedAtomicWriteTemps(filepath.Join(dataDirectory, "Data")); err != nil {
		return nil, fmt.Errorf("atomic snapshot recovery: %w", err)
	}
	profiles, err := NewProfileStore(filepath.Join(dataDirectory, "Profiles"))
	if err != nil {
		return nil, err
	}
	events, err := NewEventStore(filepath.Join(dataDirectory, "Data"))
	if err != nil {
		return nil, err
	}
	recovery, err := events.ReconcileMedia(dataDirectory)
	if err != nil {
		return nil, fmt.Errorf("recording recovery: %w", err)
	}
	calibrations, err := NewCalibrationStore(filepath.Join(dataDirectory, "Data", "device-calibrations.json"))
	if err != nil {
		return nil, err
	}
	remoteReceivers, err := NewRemoteReceiverStore(filepath.Join(dataDirectory, "Data", "remote-receivers.json"))
	if err != nil {
		return nil, err
	}
	learning := NewSignalLearningLibrary(dataDirectory)
	localAI := NewLocalAIAnalyzer(dataDirectory, learning)
	localAI.SetReferenceProfiles(profiles)
	runtimeState := &Runtime{mediaRecovery: recovery, Profiles: profiles, Events: events, devices: DiscoverDevices(demo), decoders: DiscoverDecoders(), remoteReceivers: remoteReceivers,
		demo: demo, webAddress: webAddress, dataDirectory: dataDirectory, transcriber: NewTranscriber(dataDirectory), learning: learning, localAI: localAI, rfClassifier: loadRFClassifier(dataDirectory), op25: &OP25Manager{}, mapperJobs: make(map[string]*mapperJobRuntime),
		radioReference: newRadioReferenceClient(), audioHub: NewAudioHub(), calibrations: calibrations,
		characterization: NewCharacterizationManager(dataDirectory), deviceSpectra: make(map[string]SpectrumSnapshot)}
	runtimeState.deepQueue = NewDeepAnalysisQueue(dataDirectory, localAI)
	if err := runtimeState.recoverQueuedLiveAnalysis(); err != nil {
		return nil, fmt.Errorf("live model queue recovery: %w", err)
	}
	localAI.deferEvidence = func(event TransmissionEvent) error { _, _, err := runtimeState.deepQueue.Enqueue(event); return err }
	runtimeState.op25.audioHub = runtimeState.audioHub
	runtimeState.fpv = newFPVReceiverState(dataDirectory)
	runtimeState.storagePolicy = loadStoragePolicy(dataDirectory)
	runtimeState.devices = append(runtimeState.devices, remoteDevices(remoteReceivers.List())...)
	runtimeState.attachCalibrations()
	runtimeState.installer = NewInstaller(dataDirectory, runtimeState.Refresh)
	runtimeState.mapper = NewMapperManager(dataDirectory, events)
	runtimeState.nativeMapperEnabled = nativeMapperEnabled()
	runtimeState.localDatabase = NewLocalDatabaseManager(dataDirectory, profiles)
	runtimeState.rangeSync, err = NewRangeSyncManager(dataDirectory, profiles)
	if err != nil {
		return nil, err
	}
	runtimeState.p25Transcription = newP25TranscriptionQueue(dataDirectory, events, runtimeState.transcribeP25File)
	runtimeState.p25Transcription.onComplete = func(eventID string) {
		event, ok := events.Get(eventID)
		if !ok {
			return
		}
		// Keep transcription throughput independent of model inference latency.
		// The durable worker uses the selected Automatic/Local/Deferred policy.
		localAI.mu.RLock()
		enabled := localAI.config.Enabled
		localAI.mu.RUnlock()
		if enabled {
			if _, _, err := runtimeState.deepQueue.Enqueue(event); err != nil {
				runtimeState.setRuntimeError("Queue model analysis: " + err.Error())
			}
		}

	}
	if err := runtimeState.recoverP25CallSpools(); err != nil {
		runtimeState.setRuntimeError("P25 checkpoint recovery: " + err.Error())
	}
	runtimeState.analogTranscription = newTranscriptionQueue(dataDirectory, "analog-transcription-queue.json", events, runtimeState.transcribeP25File, analogTranscriptionEligible, true)
	runtimeState.analogTranscription.onComplete = runtimeState.p25Transcription.onComplete
	go runtimeState.analogTranscription.run(context.Background())
	go runtimeState.p25Transcription.run(context.Background())
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			runtimeState.resumeStationAnalysis()
			runtimeState.ProcessDeepAnalysis(context.Background(), 1)
		}
	}()
	runtimeState.recoverNativeMapperPlans()
	return runtimeState, nil
}

func (r *Runtime) LocalAIStatus() LocalAIStatus {
	return r.withModelWorkStatus(r.localAI.Status())
}

func (r *Runtime) withModelWorkStatus(status LocalAIStatus) LocalAIStatus {
	status.LiveAnalysis = r.analysisWork.snapshot()
	status.RemoteQueue = r.deepQueue.summary()
	return status
}

func (r *Runtime) UpdateLocalAI(config LocalAIConfig) (LocalAIStatus, error) {
	status, err := r.localAI.Update(config)
	return r.withModelWorkStatus(status), err
}
func (r *Runtime) LocalAIBenchmark() LocalAIBenchmarkStatus { return r.localAI.BenchmarkStatus() }
func (r *Runtime) StartLocalAIBenchmark(models []string) (LocalAIBenchmarkStatus, error) {
	return r.localAI.StartBenchmark(models)
}
func (r *Runtime) LearningStatus() LearningLibraryStatus { return r.learning.Status() }
func (r *Runtime) ConfirmLearningSample(eventID, modulation, protocol, notes string, retainCaptures bool) (ConfirmedSignalSample, error) {
	event, ok := r.Events.Get(eventID)
	if !ok {
		return ConfirmedSignalSample{}, ErrNotFound
	}
	return r.learning.Confirm(event, modulation, protocol, notes, retainCaptures)
}
func (r *Runtime) LearningJSONL() []byte { return r.learning.ExportJSONL() }
func (r *Runtime) CorrectLearningSample(id, modulation, protocol, notes string) (ConfirmedSignalSample, error) {
	return r.learning.CorrectLabel(id, modulation, protocol, notes)
}
func (r *Runtime) TrainRFClassifier() (RFTrainingReport, error) {
	report, err := r.learning.TrainAndSave(r.dataDirectory)
	if err == nil {
		r.mu.Lock()
		r.rfClassifier = report.Model
		r.mu.Unlock()
	}
	return report, err
}
func (r *Runtime) RFClassifierStatus() RFTrainingReport {
	r.mu.RLock()
	model := r.rfClassifier
	r.mu.RUnlock()
	if model == nil {
		return RFTrainingReport{Note: "no trained RF classifier"}
	}
	return RFTrainingReport{Model: model, Classes: sortedClassifierClasses(model), Note: "trained from reviewed RF feature vectors"}
}
func (r *Runtime) DeepAnalysisQueue() []DeepAnalysisJob {
	if r.deepQueue == nil {
		return nil
	}
	return r.deepQueue.List()
}
func (r *Runtime) EnqueueDeepAnalysis(eventID string) (DeepAnalysisJob, bool, error) {
	event, ok := r.Events.Get(eventID)
	if !ok {
		return DeepAnalysisJob{}, false, ErrNotFound
	}
	return r.deepQueue.Enqueue(event)
}
func (r *Runtime) ProcessDeepAnalysis(ctx context.Context, limit int) []DeepAnalysisJob {
	if r.deepQueue == nil {
		return nil
	}
	if !r.deepWorkMu.TryLock() {
		return r.deepQueue.List()
	}
	defer r.deepWorkMu.Unlock()
	r.localAI.mu.RLock()
	config := r.localAI.config
	r.localAI.mu.RUnlock()
	r.reconcileOrphanedAnalysis()
	claimed := make(map[string]bool)
	admit := func(job DeepAnalysisJob) bool {
		if !claimed[job.Event.ID] {
			claimed[job.Event.ID] = r.analysisWork.claim(job.Event, "retry")
		}
		return claimed[job.Event.ID]
	}
	defer func() {
		for id, owned := range claimed {
			if owned {
				r.releaseAnalysis(id)
			}
		}
	}()
	jobs := r.deepQueue.process(ctx, config, limit, admit, func(job DeepAnalysisJob) *SignalIntelligence {
		current, ok := r.Events.Get(job.Event.ID)
		if ok && current.ModelSuggestionAt != nil && !current.ModelSuggestionAt.Before(job.CreatedAt) {
			return current.ModelSuggestion
		}
		return nil
	})
	for _, job := range jobs {
		if job.Status != "complete" || job.Result == nil || job.ResultApplied || !admit(job) {
			continue
		}
		current, ok := r.Events.Get(job.Event.ID)
		if !ok {
			continue
		}
		finishLive := job.CompletesLive && current.AnalysisStatus == waitingForModel
		if current.ModelSuggestionAt == nil || current.ModelSuggestionAt.Before(job.CreatedAt) || finishLive {
			applied, err := r.Events.updateModelSuggestion(job.Event.ID, *job.Result, job.UpdatedAt, finishLive)
			if err != nil {
				r.setRuntimeError("Deep-analysis result: " + err.Error())
				continue
			}
			if applied && r.mapper != nil {
				r.mapper.setModelSuggestion(job.Event.FrequencyHz, *job.Result, job.UpdatedAt, job.Event.MapperRecordKey)
			}
		}
		if err := r.deepQueue.markApplied(job.ID); err != nil {
			r.setRuntimeError("Deep-analysis acknowledgement: " + err.Error())
			continue
		}
		// Retry results and their acknowledgement are durable before cleanup.
		// Recovery after an interrupted cleanup retains the input.
		if job.CompletesLive && (finishLive || (current.AnalysisCompletedAt != nil && current.AnalysisCompletedAt.Equal(job.UpdatedAt))) {
			if err := r.finalizeDeferredEvidence(job.Event); err != nil {
				r.setRuntimeError("Deep-analysis retention: " + err.Error())
			}
		}
	}
	return r.deepQueue.List()
}

func (r *Runtime) recoverQueuedLiveAnalysis() error {
	for _, job := range r.deepQueue.List() {
		if !job.CompletesLive {
			continue
		}
		current, ok := r.Events.Get(job.Event.ID)
		if !ok {
			continue
		}
		if job.Status == "discarded" && current.AnalysisStatus == waitingForModel && !r.deepQueue.hasLiveJob(current.ID) {
			if err := r.Events.UpdateAnalysisStatus(current.ID, "pending", "Model retry was discarded; input preserved"); err != nil {
				return err
			}
		}
		if job.Status != "discarded" && !job.ResultApplied && current.AnalysisStatus == "pending" {
			if err := r.Events.UpdateAnalysisStatus(current.ID, waitingForModel, "Recovering saved model retry"); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *Runtime) DiscardDeepAnalysis(id string) error {
	for _, job := range r.deepQueue.List() {
		if job.ID != id || !job.CompletesLive {
			continue
		}
		if !r.analysisWork.claim(job.Event, "discard") {
			return errors.New("analysis is active; retry discarding after it finishes")
		}
		defer r.releaseAnalysis(job.Event.ID)
		if err := r.deepQueue.Discard(id); err != nil {
			return err
		}
		current, ok := r.Events.Get(job.Event.ID)
		if ok && current.AnalysisStatus == waitingForModel {
			return r.Events.UpdateAnalysisStatus(current.ID, "pending", "Model retry discarded; input preserved")
		}
		return nil
	}
	return r.deepQueue.Discard(id)
}

func (r *Runtime) RangeSyncStatus() RangeSyncStatus               { return r.rangeSync.Status() }
func (r *Runtime) CharacterizationStatus() CharacterizationStatus { return r.characterization.Status() }
func (r *Runtime) StartCharacterization(request CharacterizationRequest) (CharacterizationStatus, error) {
	r.workflowMu.Lock()
	defer r.workflowMu.Unlock()
	devices := r.Devices()
	selected := []SDRDevice{}
	for _, id := range request.DeviceIDs {
		for _, d := range devices {
			if d.ID == id {
				selected = append(selected, d)
				break
			}
		}
	}
	if len(selected) != len(request.DeviceIDs) {
		return r.characterization.Status(), errors.New("one or more selected receivers are unavailable")
	}
	release, err := r.reserveReceivers("Characterization", selected)
	if err != nil {
		return r.characterization.Status(), err
	}
	status, err := r.characterization.start(devices, request, r.calibrations, release)
	if err != nil {
		release()
		return status, err
	}
	return status, nil
}
func (r *Runtime) StopCharacterization() CharacterizationStatus {
	r.workflowMu.Lock()
	defer r.workflowMu.Unlock()
	if r.characterization == nil {
		return CharacterizationStatus{}
	}
	return r.characterization.Stop()
}
func (r *Runtime) ClearCharacterization() error         { return r.characterization.Clear() }
func (r *Runtime) CharacterizationCSV() ([]byte, error) { return r.characterization.CSV() }
func (r *Runtime) UpdateRangeSync(config RangeSyncConfig) (RangeSyncStatus, error) {
	return r.rangeSync.Update(config)
}
func (r *Runtime) SyncRangesNow() RangeSyncStatus { return r.rangeSync.SyncNow() }
func (r *Runtime) MapperStatus(includeRecords ...bool) MapperStatus {
	return r.mapper.Status(includeRecords...)
}
func (r *Runtime) MapperProgress() MapperProgress { return r.mapper.Progress() }
func (r *Runtime) MapperJobs() []MapperJob        { return r.mapper.Jobs() }
func (r *Runtime) MapperJob(id string) (MapperJob, bool) {
	return r.mapper.Job(id)
}
func (r *Runtime) LocalDatabaseStatus() LocalDatabaseStatus {
	return r.localDatabase.Status()
}
func (r *Runtime) SetLocalDatabaseFolder(folder string) (LocalDatabaseStatus, error) {
	return r.localDatabase.SetFolder(folder)
}
func (r *Runtime) ScanLocalDatabase() LocalDatabaseStatus { return r.localDatabase.Scan() }
func (r *Runtime) UpdateMapper(config MapperConfig) (MapperStatus, error) {
	return r.mapper.Update(config)
}
func (r *Runtime) SaveMapperJob(job MapperJob) (MapperJob, error) {
	r.workflowMu.Lock()
	defer r.workflowMu.Unlock()
	r.mu.RLock()
	_, running := r.mapperJobs[strings.TrimSpace(job.ID)]
	r.mu.RUnlock()
	if running {
		return MapperJob{}, errors.New("stop this Mapper job before editing it")
	}
	return r.mapper.SaveJob(job)
}

func (r *Runtime) DeleteMapperJob(id string) error {
	r.workflowMu.Lock()
	defer r.workflowMu.Unlock()
	r.mu.RLock()
	_, running := r.mapperJobs[id]
	r.mu.RUnlock()
	if running {
		return errors.New("stop this Mapper job before deleting it")
	}
	return r.mapper.DeleteJob(id)
}

func (r *Runtime) StartMapperJob(id string) (MapperStatus, error) {
	r.workflowMu.Lock()
	defer r.workflowMu.Unlock()
	return r.startMapperJobLocked(strings.TrimSpace(id))
}

func (r *Runtime) startMapperJobLocked(id string) (MapperStatus, error) {
	if err := r.mapper.recoveryError(); err != nil {
		return r.mapper.Status(), err
	}
	if r.characterization != nil && r.characterization.Status().Running {
		return r.mapper.Status(), errors.New("this receiver is being characterized; stop the calibration lab first")
	}
	job, ok := r.mapper.Job(strings.TrimSpace(id))
	if !ok {
		return r.mapper.Status(), ErrNotFound
	}
	r.mu.Lock()
	if r.shuttingDown {
		r.mu.Unlock()
		return r.mapper.Status(), errors.New("GP-SDR is shutting down")
	}
	if _, running := r.mapperJobs[job.ID]; running {
		r.mu.Unlock()
		return r.mapper.Status(), errors.New("this Mapper job is already running")
	}
	var device SDRDevice
	for _, candidate := range r.devices {
		if candidate.ID == job.Config.DeviceID && candidate.Connected && candidate.Available {
			device = candidate
			break
		}
	}
	if device.ID == "" {
		r.mu.Unlock()
		return r.mapper.Status(), errors.New("the assigned Mapper receiver is not connected or available")
	}
	if reason := mapperExclusionReason(device); reason != "" {
		r.mu.Unlock()
		return r.mapper.Status(), fmt.Errorf("%s is unavailable for Mapper: %s", device.Name, reason)
	}
	for otherID, running := range r.mapperJobs {
		if running.deviceID == device.ID {
			r.mu.Unlock()
			return r.mapper.Status(), fmt.Errorf("%s is already assigned to Mapper job %s", device.Name, otherID)
		}
	}
	if r.running && r.profileUsesDeviceLocked(device.ID) {
		r.mu.Unlock()
		return r.mapper.Status(), fmt.Errorf("%s is already in use by the Live or Tuner workspace", device.Name)
	}
	r.mu.Unlock()
	if r.nativeMapperEnabled {
		if owner := r.nativeMapperIntentOwner(device, job.ID); owner != "" {
			return r.mapper.Status(), fmt.Errorf("%s has saved native Mapper intent for job %s; stop that plan before starting another", device.Name, owner)
		}
	}
	handle := &mapperJobRuntime{
		deviceID: device.ID, deviceKey: receiverKey(device), session: NewID(), stop: make(chan struct{}), done: make(chan struct{}),
	}
	if len(job.Config.Ranges) != 0 {
		if !r.nativeMapperEnabled {
			return r.mapper.Status(), errors.New("native Mapper scheduler is disabled")
		}
		config, err := validateMapperScanConfig(job.Config)
		if err != nil {
			return r.mapper.Status(), err
		}
		job.Config = config
		handle.scheduler, err = newMapperBatchScheduler(job, device)
		if err != nil {
			return r.mapper.Status(), err
		}
	}
	release, err := r.receiverOwnership.acquire("Mapper "+job.ID, []SDRDevice{device})
	if err != nil {
		return r.mapper.Status(), err
	}
	if handle.scheduler != nil {
		intent := &mapperIntent{Revision: handle.session, State: mapperIntentRunning}
		if err := r.mapper.changeMapperIntent(job.ID, intent); err != nil {
			release()
			return r.mapper.Status(), err
		}
	}
	handle.release = releaseWithRTLShutdown([]SDRDevice{device}, release)
	r.mu.Lock()
	r.mapperJobs[job.ID] = handle
	r.mu.Unlock()
	go r.mapperJobLoop(job, device, handle)
	return r.mapper.Status(), nil
}

// StartMapperJobsAll creates one independent Mapper job for each receiver that
// is connected and available at start time.  Each job retains its own gain,
// sample-rate, and software-VFO state, while the combined results view merges
// their observations.  Receivers already occupied by Live, Tuner, or another
// Mapper job are skipped and reported rather than interrupting existing work.
func (r *Runtime) StartMapperJobsAll(template MapperJob) (MapperStatus, error) {
	if len(template.Config.Ranges) != 0 {
		return r.mapper.Status(), errors.New("a native Mapper plan uses one pinned receiver")
	}
	if r.characterization != nil && r.characterization.Status().Running {
		return r.mapper.Status(), errors.New("this receiver is being characterized; stop the calibration lab first")
	}
	r.mu.RLock()
	devices := make([]SDRDevice, 0, len(r.devices))
	for _, device := range r.devices {
		if device.Connected && device.Available && mapperExclusionReason(device) == "" {
			devices = append(devices, device)
		}
	}
	r.mu.RUnlock()
	if len(devices) == 0 {
		return r.mapper.Status(), errors.New("no connected receivers are available")
	}
	partitions := mapperJobPartitions(template.Config, devices)
	if len(partitions) == 0 {
		return r.mapper.Status(), errors.New("the requested Mapper range is outside the connected receivers’ tuning limits")
	}
	started := 0
	var lastErr error
	for _, partition := range partitions {
		config := template.Config
		config.UseAllReceivers = false
		config.DeviceID = partition.device.ID
		config.StartHz = partition.startHz
		config.EndHz = partition.endHz
		job := MapperJob{Name: strings.TrimSpace(template.Name), Config: config}
		saved, err := r.SaveMapperJob(job)
		if err != nil {
			lastErr = err
			continue
		}
		if strings.TrimSpace(saved.Name) == "" {
			saved.Name = "Mapper"
		}
		// Distinguish fan-out jobs in the job list while keeping user labels
		// readable and stable across runs.
		saved.Name = fmt.Sprintf("%s · %s · %.3f–%.3f MHz", saved.Name, partition.device.Name, partition.startHz/1e6, partition.endHz/1e6)
		if updated, saveErr := r.SaveMapperJob(saved); saveErr == nil {
			saved = updated
		} else {
			lastErr = saveErr
			continue
		}
		if _, err := r.StartMapperJob(saved.ID); err != nil {
			lastErr = err
			continue
		}
		started++
	}
	if started == 0 {
		if lastErr != nil {
			return r.mapper.Status(), lastErr
		}
		return r.mapper.Status(), errors.New("no connected receiver could be assigned")
	}
	if lastErr != nil {
		return r.mapper.Status(), fmt.Errorf("started on %d receivers; %v", started, lastErr)
	}
	return r.mapper.Status(), nil
}

type mapperJobPartition struct {
	device               SDRDevice
	startHz, endHz       float64
	startIndex, endIndex int // end is exclusive
}

// MapperAssignmentPreview is the operator-visible plan generated before a
// multi-receiver Mapper run. Targets count only discrete scan positions, so it
// matches the jobs that StartMapperJobsAll will create.
type MapperAssignmentPreview struct {
	DeviceID   string  `json:"deviceID"`
	DeviceName string  `json:"deviceName"`
	StartHz    float64 `json:"startHz"`
	EndHz      float64 `json:"endHz"`
	Targets    int     `json:"targets"`
}

func (r *Runtime) MapperJobPreview(config MapperConfig) []MapperAssignmentPreview {
	r.mu.RLock()
	devices := make([]SDRDevice, 0, len(r.devices))
	for _, device := range r.devices {
		if device.Connected && device.Available && mapperExclusionReason(device) == "" {
			devices = append(devices, device)
		}
	}
	r.mu.RUnlock()
	partitions := mapperJobPartitions(config, devices)
	preview := make([]MapperAssignmentPreview, 0, len(partitions))
	for _, partition := range partitions {
		targets := 0
		if config.StepHz > 0 && partition.endIndex > partition.startIndex {
			targets = partition.endIndex - partition.startIndex
		}
		preview = append(preview, MapperAssignmentPreview{DeviceID: partition.device.ID, DeviceName: partition.device.Name, StartHz: partition.startHz, EndHz: partition.endHz, Targets: targets})
	}
	return preview
}

// mapperJobPartitions divides the discrete requested scan targets among the
// receivers that can actually tune them. It never assigns the same target to
// two jobs and leaves unsupported parts of a request visibly unassigned.
func mapperJobPartitions(config MapperConfig, devices []SDRDevice) []mapperJobPartition {
	if config.Mode == "decipher" || config.StepHz <= 0 || config.EndHz < config.StartHz {
		partitions := make([]mapperJobPartition, 0, len(devices))
		for _, device := range devices {
			partitions = append(partitions, mapperJobPartition{device: device, startHz: config.StartHz, endHz: config.EndHz})
		}
		return partitions
	}
	targets := int(math.Floor((config.EndHz-config.StartHz)/config.StepHz+1e-9)) + 1
	if targets <= 0 {
		return nil
	}
	type eligibleDevice struct {
		device               SDRDevice
		first, end, assigned int
	}
	eligible := make([]eligibleDevice, 0, len(devices))
	boundaries := map[int]struct{}{0: {}, targets: {}}
	for _, device := range devices {
		minimum, maximum := config.StartHz, config.EndHz
		if device.FrequencyMinimumHz > 0 {
			minimum = math.Max(minimum, device.FrequencyMinimumHz)
		}
		if device.FrequencyMaximumHz > 0 {
			maximum = math.Min(maximum, device.FrequencyMaximumHz)
		}
		if maximum < minimum {
			continue
		}
		first := int(math.Ceil((minimum-config.StartHz)/config.StepHz - 1e-9))
		end := int(math.Floor((maximum-config.StartHz)/config.StepHz+1e-9)) + 1
		first = max(0, first)
		end = min(targets, end)
		if first >= end {
			continue
		}
		eligible = append(eligible, eligibleDevice{device: device, first: first, end: end})
		boundaries[first] = struct{}{}
		boundaries[end] = struct{}{}
	}
	if len(eligible) == 0 {
		return nil
	}
	sort.Slice(eligible, func(i, j int) bool { return eligible[i].device.ID < eligible[j].device.ID })
	points := make([]int, 0, len(boundaries))
	for point := range boundaries {
		points = append(points, point)
	}
	sort.Ints(points)
	partitions := make([]mapperJobPartition, 0, len(eligible))
	appendPartition := func(index, start, end int) {
		if start >= end {
			return
		}
		if n := len(partitions); n > 0 && partitions[n-1].device.ID == eligible[index].device.ID && partitions[n-1].endIndex == start {
			partitions[n-1].endIndex = end
			partitions[n-1].endHz = config.StartHz + float64(end-1)*config.StepHz
			return
		}
		partitions = append(partitions, mapperJobPartition{device: eligible[index].device, startIndex: start, endIndex: end, startHz: config.StartHz + float64(start)*config.StepHz, endHz: config.StartHz + float64(end-1)*config.StepHz})
	}
	for pointIndex := 0; pointIndex+1 < len(points); pointIndex++ {
		start, end := points[pointIndex], points[pointIndex+1]
		candidates := make([]int, 0, len(eligible))
		for index := range eligible {
			if eligible[index].first <= start && eligible[index].end >= end {
				candidates = append(candidates, index)
			}
		}
		if len(candidates) == 0 {
			continue
		}
		sort.SliceStable(candidates, func(i, j int) bool {
			left, right := eligible[candidates[i]], eligible[candidates[j]]
			return left.assigned < right.assigned || (left.assigned == right.assigned && left.device.ID < right.device.ID)
		})
		width, cursor := end-start, start
		for candidateIndex, index := range candidates {
			portion := width / len(candidates)
			if candidateIndex < width%len(candidates) {
				portion++
			}
			appendPartition(index, cursor, cursor+portion)
			eligible[index].assigned += portion
			cursor += portion
		}
	}
	return partitions
}

// Mapper shares the application-wide damaged-receiver exclusion policy.
func mapperExclusionReason(device SDRDevice) string {
	return receiverExclusionReason(device)
}

func (r *Runtime) StopMapperJob(id string) MapperStatus {
	r.workflowMu.Lock()
	defer r.workflowMu.Unlock()
	id = strings.TrimSpace(id)
	if id == "" {
		return r.mapper.Status()
	}
	if err := r.mapper.changeMapperIntent(id, &mapperIntent{State: mapperIntentStopped}); err != nil {
		r.setRuntimeError(err.Error())
		return r.mapper.Status()
	}
	var done <-chan struct{}
	r.mu.Lock()
	if running, ok := r.mapperJobs[id]; ok {
		done = running.done
		if !running.stopping {
			running.stopping = true
			r.mapper.MarkJobStopping(id)
			close(running.stop)
		}
	}
	r.mu.Unlock()
	if !waitReceiverDone(done) {
		r.setRuntimeError("Mapper receiver release is still pending")
	}
	return r.mapper.Status()
}

func (r *Runtime) StopAllMapperJobs() MapperStatus {
	r.workflowMu.Lock()
	defer r.workflowMu.Unlock()
	r.mu.RLock()
	shuttingDown := r.shuttingDown
	r.mu.RUnlock()
	if !shuttingDown {
		if err := r.mapper.changeMapperIntent("", &mapperIntent{State: mapperIntentStopped}); err != nil {
			r.setRuntimeError(err.Error())
			return r.mapper.Status()
		}
	}
	var pending []<-chan struct{}
	r.mu.Lock()
	for id, running := range r.mapperJobs {
		if running.done != nil {
			pending = append(pending, running.done)
		}
		if !running.stopping {
			running.stopping = true
			r.mapper.MarkJobStopping(id)
			close(running.stop)
		}
	}
	r.mu.Unlock()
	deadline := time.NewTimer(15 * time.Second)
	defer deadline.Stop()
	for _, done := range pending {
		select {
		case <-done:
		case <-deadline.C:
			r.setRuntimeError("Mapper receiver release is still pending")
			return r.mapper.Status()
		}
	}
	return r.mapper.Status()
}

func (r *Runtime) profileUsesDeviceLocked(deviceID string) bool {
	if !r.running || r.active == nil {
		return false
	}
	for _, item := range r.plan {
		if item.DeviceID != nil && *item.DeviceID == deviceID && item.State == "assigned" {
			return true
		}
	}
	return false
}
func (r *Runtime) UploadMapperNow() MapperStatus { return r.mapper.UploadNow() }
func (r *Runtime) UploadMapperFrequency(frequencyHz float64, recordKeys ...string) MapperStatus {
	return r.mapper.UploadFrequency(frequencyHz, recordKeys...)
}
func (r *Runtime) ClearMapperRecords() MapperStatus { return r.mapper.ClearRecords() }
func (r *Runtime) ConfirmMapperLearning(frequencyHz float64, modulation, protocol, notes string, recordKeys ...string) (ConfirmedSignalSample, error) {
	var record *MapperFrequencyRecord
	for _, candidate := range r.mapper.RecordSnapshot() {
		if math.Abs(candidate.FrequencyHz-frequencyHz) < 1 && (len(recordKeys) == 0 || recordKeys[0] == "" || candidate.ID == recordKeys[0]) {
			if record != nil {
				return ConfirmedSignalSample{}, errors.New("multiple locations share this frequency; select a specific observation")
			}
			copy := candidate
			record = &copy
		}
	}
	if record == nil {
		return ConfirmedSignalSample{}, ErrNotFound
	}
	protocolName, transcript := strings.TrimSpace(record.ProtocolName), strings.TrimSpace(record.LastTranscript)
	event := TransmissionEvent{ID: "mapper-" + record.ID, Location: record.Location, MapperRecordKey: record.ID, StartedAt: record.LastSeen, FrequencyHz: record.FrequencyHz, BandwidthHz: 12_500,
		SignalDBFS: record.StrongestDBFS, NoiseDBFS: record.NoiseDBFS, Modulation: record.Modulation, Confidence: record.Confidence, Callsigns: append([]string(nil), record.Callsigns...)}
	if protocolName != "" {
		event.ProtocolName = &protocolName
	}
	if transcript != "" {
		event.Transcript = &transcript
	}
	if record.AnalysisSummary != "" || len(record.AnalysisEvidence) > 0 || record.ModelSuggestion != nil {
		event.Analysis = &SignalIntelligence{Engine: record.AnalysisEngine, Modulation: record.Modulation, SignalFamily: protocolName, Confidence: record.Confidence, Evidence: append([]string(nil), record.AnalysisEvidence...)}
	}
	return r.learning.Confirm(event, modulation, protocol, notes, false)
}
func (r *Runtime) MapperCSV() ([]byte, int, error)      { return r.mapper.CSV() }
func (r *Runtime) MapperCHIRPCSV() ([]byte, int, error) { return r.mapper.CHIRPCSV() }
func (r *Runtime) SaveMapperCSV() (MapperExportResult, error) {
	return r.mapper.SaveCSV()
}
func (r *Runtime) SaveRadioReferenceCredentials(credentials RadioReferenceCredentialUpdate) (RadioReferenceStatus, error) {
	if err := saveRadioReferenceCredentials(credentials); err != nil {
		return RadioReferenceStatus{}, err
	}
	client := newRadioReferenceClient()
	r.mu.Lock()
	r.radioReference = client
	r.mu.Unlock()
	return client.Status(), nil
}
func (r *Runtime) ClearRadioReferenceCredentials() (RadioReferenceStatus, error) {
	if err := clearRadioReferenceCredentials(); err != nil {
		return RadioReferenceStatus{}, err
	}
	client := newRadioReferenceClient()
	r.mu.Lock()
	r.radioReference = client
	r.mu.Unlock()
	return client.Status(), nil
}
func (r *Runtime) RemoteReceivers() []RemoteReceiver { return r.remoteReceivers.List() }
func (r *Runtime) SaveRemoteReceiver(item RemoteReceiver) (RemoteReceiver, error) {
	saved, err := r.remoteReceivers.Save(item)
	if err == nil {
		r.Refresh()
	}
	return saved, err
}
func (r *Runtime) DeleteRemoteReceiver(id string) error {
	err := r.remoteReceivers.Delete(id)
	if err == nil {
		r.Refresh()
	}
	return err
}

func (r *Runtime) Refresh() {
	r.workflowMu.Lock()
	defer r.workflowMu.Unlock()
	r.mu.RLock()
	running := r.running
	devices := append([]SDRDevice(nil), r.devices...)
	r.mu.RUnlock()
	// Hardware enumeration tools open USB devices briefly. Keep the last known
	// inventory while receiving so a Hardware refresh cannot contend with the
	// active DSP or trunking engine.
	r.mu.RLock()
	mapperRunning := len(r.mapperJobs) > 0
	r.mu.RUnlock()
	characterizing := r.characterization != nil && r.characterization.Status().Running
	if !running && !mapperRunning && !characterizing && r.receiverOwnership.idle() {
		// An idle persistent RTL helper still owns its USB interface. Release it
		// before an explicit hardware refresh so rtl_test can enumerate devices.
		shutdownLocalRTLSessions()
		devices = DiscoverDevices(r.demo)
		devices = append(devices, remoteDevices(r.remoteReceivers.List())...)
	}
	decoders := DiscoverDecoders()
	transcriber := NewTranscriber(r.dataDirectory)
	radioReference := newRadioReferenceClient()
	r.mu.Lock()
	r.devices = devices
	r.decoders = decoders
	r.transcriber = transcriber
	r.radioReference = radioReference
	r.mu.Unlock()
	r.attachCalibrations()
}

func (r *Runtime) attachCalibrations() {
	preferences, preferenceErr := loadPlutoPreferences(r.dataDirectory)
	r.mu.Lock()
	defer r.mu.Unlock()
	for index := range r.devices {
		if r.devices[index].Kind == "PlutoSDR" {
			if preferenceErr != nil {
				r.devices[index].Connected = false
				r.devices[index].Note = ptr("Cannot read saved Pluto connection: " + preferenceErr.Error())
			} else {
				applyPlutoPreference(&r.devices[index], preferences[r.devices[index].ID])
			}
		}
		if calibration, ok := r.calibrations.Get(r.devices[index].ID); ok {
			copy := calibration
			r.devices[index].Calibration = &copy
		} else {
			r.devices[index].Calibration = nil
		}
	}
}
func (r *Runtime) Devices() []SDRDevice {
	r.mu.RLock()
	devices := append([]SDRDevice(nil), r.devices...)
	r.mu.RUnlock()
	for i := range devices {
		devices[i].Owner = r.receiverOwnership.owner(devices[i])
		if reason := receiverExclusionReason(devices[i]); reason != "" {
			devices[i].Available = false
			devices[i].ExclusionReason = reason
			devices[i].Note = ptr(reason)
		}
	}
	return devices
}
func (r *Runtime) Decoders() []DecoderDescriptor {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]DecoderDescriptor(nil), r.decoders...)
}
func (r *Runtime) Setup() SetupOverview {
	if r.installer == nil {
		return SetupOverview{Platform: "unknown", PackageManager: "manual"}
	}
	return r.installer.Overview()
}
func (r *Runtime) Install(componentID string) (InstallJob, error) {
	if r.installer == nil {
		return InstallJob{}, errors.New("component installer is unavailable")
	}
	return r.installer.Start(componentID)
}
func (r *Runtime) Mixer() []MixerChannel {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]MixerChannel{}, r.mixer...)
}
func (r *Runtime) Plan() []ReceiverPlanItem {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]ReceiverPlanItem{}, r.plan...)
}

func (r *Runtime) Status() RuntimeStatus {
	r.refreshStorageStatus()
	powerHat := readPiPowerHat()
	systemHealth := readSystemHealth(r.dataDirectory)
	r.mu.RLock()
	defer r.mu.RUnlock()
	status := RuntimeStatus{Running: r.running, Mode: "Idle", StartedAt: r.startedAt, ConnectedDeviceCount: 0,
		EventCount: r.Events.Count(), WebAddress: r.webAddress, SimulatorEnabled: r.demo, Version: Version,
		LastError: r.lastError, DroppedSamples: r.droppedSamples, SignalAnalysis: r.lastAnalysis, ReceiverTelemetry: r.receiverTelemetry,
		Storage: r.storage, HealthNotices: r.healthNoticesLocked(), PowerHat: powerHat, SystemHealth: systemHealth}
	status.Storage.Policy = r.storagePolicy
	for _, d := range r.devices {
		if d.Connected && d.Kind != "Simulator" {
			status.ConnectedDeviceCount++
		}
	}
	if r.running {
		status.Mode = "Survey"
		if r.demo {
			status.Mode = "Survey · Demo source"
		}
		if r.active != nil {
			status.BandWindow = r.active.Settings.BandWindow
			status.ActiveProfileID = &r.active.ID
			status.ActiveProfileName = &r.active.Name
			if len(enabledP25Systems(*r.active)) > 0 && !r.demo {
				status.Mode = "P25 trunk follow"
			} else if r.tuning {
				status.Mode = "Tuner · " + strings.ToUpper(firstChannelMode(*r.active))
			} else if hasReceiverRole(*r.active, "channelBank") {
				status.Mode = "Band monitor"
			}
		}
	}
	return status
}

func (r *Runtime) healthNoticesLocked() []HealthNotice {
	notices := make([]HealthNotice, 0, 5)
	if report := r.mediaRecovery; report.Recovered > 0 || report.Relinked > 0 || report.Requeued > 0 {
		notices = append(notices, HealthNotice{ID: "media-recovery", Level: "info", Message: fmt.Sprintf("Recording recovery: %d files restored to history, %d links repaired, %d interrupted analyses ready to retry.", report.Recovered, report.Relinked, report.Requeued)})
	}
	if report := r.mediaRecovery; report.Missing > 0 || report.Invalid > 0 {
		notices = append(notices, HealthNotice{ID: "media-missing", Level: "warning", Message: fmt.Sprintf("Recording audit: %d missing media references and %d unrecognized or incomplete files. Existing evidence was preserved; missing samples cannot be recreated.", report.Missing, report.Invalid)})
	}
	if r.droppedSamples > 0 {
		notices = append(notices, HealthNotice{ID: "dropped-samples", Level: "warning", Message: fmt.Sprintf("Receiver dropped %d sample blocks; lower the sample rate or use a direct USB connection.", r.droppedSamples)})
	}
	if telemetry := r.receiverTelemetry; telemetry != nil {
		if telemetry.InputWarning != "" {
			notices = append(notices, HealthNotice{ID: "iq-input", Level: "warning", Message: telemetry.InputWarning})
		} else if telemetry.Overloaded {
			notices = append(notices, HealthNotice{ID: "overload", Level: "warning", Message: fmt.Sprintf("Receiver input is overloaded (%.1f%% clipped). Reduce gain or disable the RF amplifier.", telemetry.ClippedPercent)})
		} else if r.running && telemetry.SampleRateHz > 0 && !telemetry.SignalDetected && telemetry.SignalDBFS-telemetry.NoiseDBFS < 2 {
			notices = append(notices, HealthNotice{ID: "noise-only", Level: "info", Message: "No signal is above the measured noise floor on the current channel."})
		}
	}
	if r.storage.RecordingBytes+r.storage.IQBytes >= 25*1024*1024*1024 {
		notices = append(notices, HealthNotice{ID: "capture-storage", Level: "warning", Message: "GP-SDR recordings and IQ captures use more than 25 GB. Review profile retention settings."})
	}
	return notices
}

func (r *Runtime) Start(profileID string) error {
	if r.characterization != nil && r.characterization.Status().Running {
		return errors.New("stop the receiver characterization before starting a scan")
	}
	profile, ok := r.Profiles.Get(profileID)
	if !ok {
		return ErrNotFound
	}
	return r.startProfile(profile, nil)
}

// StartOnDevice runs a saved profile on a specifically selected receiver
// without mutating or duplicating the profile. This is used by compact
// workspaces such as Band Monitor where receiver choice must be immediate.
func (r *Runtime) StartOnDevice(profileID, deviceID string, controls *BandReceiverSettings) error {
	profile, ok := r.Profiles.Get(profileID)
	if !ok {
		return ErrNotFound
	}
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return r.Start(profileID)
	}
	assignments := append([]DeviceAssignment(nil), profile.DeviceAssignments...)
	if len(assignments) == 0 {
		assignments = []DeviceAssignment{{ID: NewID(), Role: "channelBank"}}
	}
	if len(enabledP25Systems(profile)) > 0 {
		// A P25 trunk follower can use one receiver for control and voice traffic.
		// Selecting one radio must therefore create one receiver reservation, not
		// pin each logical profile role to the same physical device.
		assignments = []DeviceAssignment{{ID: NewID(), Role: "control", Target: ptr("P25 control")}}
	}
	for index := range assignments {
		selected := deviceID
		assignments[index].DeviceID = &selected
	}
	profile.DeviceAssignments = assignments
	if controls != nil {
		profile.Settings.SampleRateHz = controls.SampleRateHz
		profile.Settings.GainDB = controls.GainDB
		profile.Settings.LNAGainDB = ptr(controls.LNAGainDB)
		profile.Settings.VGAGainDB = ptr(controls.VGAGainDB)
		profile.Settings.AmpEnabled = ptr(controls.AmpEnabled)
		profile.Settings.AutoGain = controls.AutoGain
		profile.Settings.DCRemoval = ptr(controls.DCRemoval)
		profile.Settings.NoiseMarginDB = controls.SquelchDB
	}
	// Compact Band Monitor starts use this API. Keep its selected analog channel
	// audible even when it is below the profile's event-detection threshold;
	// this is deliberately runtime-only and never saved back to the profile.
	profile.Settings.MonitorOpen = true
	if len(enabledP25Systems(profile)) == 0 && hasReceiverRole(profile, "channelBank") {
		for _, device := range r.Devices() {
			if device.ID == deviceID {
				if err := receiverUsable(device); err != nil {
					return err
				}
				center := 0.0
				if controls != nil {
					center = controls.CenterFrequencyHz
				}
				window, channels, err := deriveBandWindow(profile.Channels, center, profile.Settings.SampleRateHz, device)
				if err != nil {
					return err
				}
				profile.Channels = channels
				profile.Ranges = nil
				profile.Settings.BandWindow = &window
				profile.Settings.SampleRateHz = window.AppliedRateHz
				break
			}
		}
	}

	return r.startProfile(profile, nil)
}

func bandMonitorWindow(channels []ChannelDefinition, center float64, rate int, device SDRDevice) []ChannelDefinition {
	_, selected, _ := deriveBandWindow(channels, center, rate, device)
	return selected
}

func firstChannelMode(profile ScanProfile) string {
	if len(profile.Channels) == 0 || strings.TrimSpace(profile.Channels[0].Mode) == "" {
		return "NFM"
	}
	return profile.Channels[0].Mode
}

func (r *Runtime) validateTunerRequest(request TunerRequest) (TunerRequest, error) {
	if r.characterization != nil && r.characterization.Status().Running {
		return request, errors.New("stop the receiver characterization before tuning")
	}
	request.Mode = strings.ToLower(strings.TrimSpace(request.Mode))
	if request.Mode == "fm" {
		request.Mode = "wfm"
	}
	validModes := map[string]bool{"auto": true, "am": true, "nfm": true, "wfm": true, "digital": true, "p25": true,
		"dmr": true, "nxdn": true, "nxdn48": true, "nxdn96": true, "d-star": true, "ysf": true, "m17": true,
		"ads-b": true, "rtl-433": true, "pocsag": true, "acars": true, "ais": true}
	if !validModes[request.Mode] {
		return request, errors.New("Choose a supported analog or decoder mode.")
	}
	request.Decoder = strings.ToLower(strings.TrimSpace(request.Decoder))
	if request.Decoder == "" {
		request.Decoder = decoderForMode(request.Mode)
	}
	if request.Decoder != "" && !r.decoderReady(request.Decoder) {
		return request, fmt.Errorf("%s decoder is not ready; open Decoders or Hardware to install it", strings.ToUpper(request.Mode))
	}
	if !isFinitePositive(request.FrequencyHz) {
		return request, errors.New("Enter a valid positive tuner frequency.")
	}
	if request.BandwidthHz <= 0 {
		if request.Mode == "wfm" {
			request.BandwidthHz = 180_000
		} else {
			request.BandwidthHz = 12_500
		}
	}
	request.DeviceID = strings.TrimSpace(request.DeviceID)
	deviceID := request.DeviceID
	if request.IQGain == 0 {
		request.IQGain = 1
	}
	if request.UseCalibration && deviceID != "" {
		if calibration, ok := r.calibrations.Get(deviceID); ok {
			request.PPMCorrection += calibration.PPMCorrection
			request.IQGain *= calibration.IQGain
			request.IQPhase += calibration.IQPhase
			request.IQSwap = request.IQSwap != calibration.IQSwap
			request.IQDCRemoval = request.IQDCRemoval || calibration.DCRemoval
			if request.LNAGainDB == 0 {
				request.LNAGainDB = calibration.LNAGainDB
			}
			if request.VGAGainDB == 0 {
				request.VGAGainDB = calibration.VGAGainDB
			}
			request.AmpEnabled = request.AmpEnabled || calibration.AmpEnabled
		}
	}
	if request.GainDB < 0 || request.GainDB > 62 {
		return request, errors.New("Tuner gain must be between 0 and 62 dB.")
	}
	if request.LNAGainDB < 0 || request.LNAGainDB > 40 || request.LNAGainDB%8 != 0 {
		return request, errors.New("HackRF LNA gain must be 0 to 40 dB in 8 dB steps.")
	}
	if request.VGAGainDB < 0 || request.VGAGainDB > 62 || request.VGAGainDB%2 != 0 {
		return request, errors.New("HackRF VGA gain must be 0 to 62 dB in 2 dB steps.")
	}
	if request.PPMCorrection < -200 || request.PPMCorrection > 200 {
		return request, errors.New("Frequency correction must be between -200 and 200 PPM.")
	}
	if request.IQGain < .5 || request.IQGain > 1.5 || request.IQPhase < -20 || request.IQPhase > 20 {
		return request, errors.New("IQ gain or phase correction is outside the supported range.")
	}
	if request.SquelchDB < 0 || request.SquelchDB > 60 {
		return request, errors.New("Squelch must be between 0 and 60 dB above the noise floor.")
	}
	if request.NoiseReduction != "" && request.NoiseReduction != "off" && request.NoiseReduction != "voice" && request.NoiseReduction != "strong" {
		return request, errors.New("Noise reduction must be Off, Voice, or Strong.")
	}
	return request, nil
}

func (r *Runtime) Tune(request TunerRequest) error {
	request, err := r.validateTunerRequest(request)
	if err != nil {
		return err
	}
	deviceID := request.DeviceID
	if request.LockCenter && request.MapperTakeoverRevision == "" {
		updated, err := r.trySoftwareTune(request)
		if err != nil {
			return err
		}
		if updated {
			return nil
		}
	}
	assignment := DeviceAssignment{ID: NewID(), Role: "tuner", Target: ptr("Quick Tune")}
	if deviceID != "" {
		assignment.DeviceID = &deviceID
	}
	profile := ScanProfile{SchemaVersion: 1, ID: "quick-tune", Name: "Quick Tune", Summary: "Direct receiver tuning",
		Channels: []ChannelDefinition{{ID: "quick-tune-channel", Name: "Tuned audio", FrequencyHz: request.FrequencyHz,
			BandwidthHz: request.BandwidthHz, Mode: request.Mode, Decoder: optionalString(request.Decoder), Enabled: true, Priority: 10}},
		Ranges: []ScanRange{}, DeviceAssignments: []DeviceAssignment{assignment}, P25Systems: []P25SystemConfig{},
		Settings: SurveySettings{NoiseMarginDB: 6}}
	return r.startProfile(profile, &request)
}

func isFinitePositive(value float64) bool {
	return value > 0 && !math.IsNaN(value) && !math.IsInf(value, 0)
}

func (r *Runtime) Spectrum(maxBins int) SpectrumSnapshot {
	r.mu.RLock()
	defer r.mu.RUnlock()
	snapshot := r.spectrum
	snapshot.BinsDBFS = append([]float64(nil), snapshot.BinsDBFS...)
	if maxBins >= 64 && maxBins < len(snapshot.BinsDBFS) {
		group := len(snapshot.BinsDBFS) / maxBins
		bins := make([]float64, maxBins)
		for index := range bins {
			total := 0.0
			for offset := 0; offset < group; offset++ {
				total += snapshot.BinsDBFS[index*group+offset]
			}
			bins[index] = total / float64(group)
		}
		snapshot.BinsDBFS = bins
	}
	return snapshot
}

func (r *Runtime) Spectra(maxBins int) []DeviceSpectrumSnapshot {
	r.mu.RLock()
	items := make([]DeviceSpectrumSnapshot, 0, len(r.deviceSpectra))
	for deviceID, source := range r.deviceSpectra {
		snapshot := source
		snapshot.BinsDBFS = downsampleSpectrum(snapshot.BinsDBFS, maxBins)
		items = append(items, DeviceSpectrumSnapshot{DeviceID: deviceID, SpectrumSnapshot: snapshot})
	}
	r.mu.RUnlock()
	sort.Slice(items, func(i, j int) bool { return items[i].DeviceID < items[j].DeviceID })
	return items
}

func downsampleSpectrum(source []float64, maxBins int) []float64 {
	bins := append([]float64(nil), source...)
	if maxBins < 64 || maxBins >= len(bins) {
		return bins
	}
	group := len(bins) / maxBins
	result := make([]float64, maxBins)
	for index := range result {
		for offset := 0; offset < group; offset++ {
			result[index] += bins[index*group+offset]
		}
		result[index] /= float64(group)
	}
	return result
}

func (r *Runtime) startProfile(profile ScanProfile, tuner *TunerRequest) error {
	r.workflowMu.Lock()
	defer r.workflowMu.Unlock()
	r.mu.RLock()
	closing := r.shuttingDown
	r.mu.RUnlock()
	if closing {
		return errors.New("GP-SDR is shutting down")
	}
	validModes := map[string]bool{"": true, "auto": true, "am": true, "nfm": true, "wfm": true, "fm": true, "digital": true, "p25": true, "dmr": true, "nxdn": true, "nxdn48": true, "nxdn96": true, "d-star": true, "ysf": true, "m17": true, "ads-b": true, "rtl-433": true, "pocsag": true, "acars": true, "ais": true}
	for _, ch := range profile.Channels {
		if ch.Enabled && (!validModes[strings.ToLower(strings.TrimSpace(ch.Mode))] || !isFinitePositive(ch.FrequencyHz)) {
			return fmt.Errorf("unsupported channel mode or frequency: %s", ch.Name)
		}
	}
	for _, scanRange := range profile.Ranges {
		if scanRange.Enabled && (!isFinitePositive(scanRange.StartHz) || !isFinitePositive(scanRange.EndHz) || !isFinitePositive(scanRange.StepHz) || scanRange.StartHz > scanRange.EndHz || !validModes[strings.ToLower(scanRange.PreferredMode)]) {
			return fmt.Errorf("unsupported scan range: %s", scanRange.Name)
		}
	}
	devices := r.Devices()
	plan := r.buildPlan(profile)
	for _, item := range plan {
		if item.State == "conflict" {
			return fmt.Errorf("receiver assignment conflict for %s: %s", firstNonEmpty(item.Role, item.AssignmentID), item.Note)
		}
	}
	var takeover mapperTakeover
	if tuner != nil && tuner.MapperTakeoverRevision != "" {
		var err error
		takeover, err = r.mapperTakeoverFor(*tuner)
		if err != nil {
			return err
		}
		if takeover.preview.Revision != tuner.MapperTakeoverRevision {
			return errMapperTakeoverConflict
		}
	}
	liveDevices := make([]SDRDevice, 0)
	useP25 := len(enabledP25Systems(profile)) > 0
	useWideband := false
	if !r.demo {
		seenDevices := make(map[string]bool)
		for _, item := range plan {
			if item.DeviceID == nil || item.State != "assigned" {
				continue
			}
			for index := range devices {
				if devices[index].ID == *item.DeviceID && devices[index].Connected && devices[index].Available && !seenDevices[devices[index].ID] {
					liveDevices = append(liveDevices, devices[index])
					seenDevices[devices[index].ID] = true
					break
				}
			}
		}
		if len(liveDevices) == 0 {
			return errors.New("No SDR is connected. Connect a receiver and press Refresh, or launch with --demo.")
		}
		r.mu.RLock()
		mapperOwners := make(map[string]string, len(r.mapperJobs))
		for jobID, runningJob := range r.mapperJobs {
			mapperOwners[runningJob.deviceID] = jobID
		}
		r.mu.RUnlock()
		for _, device := range liveDevices {
			if jobID := mapperOwners[device.ID]; jobID != "" && jobID != takeover.preview.JobID {
				return fmt.Errorf("%s is assigned to Mapper job %s; stop that job or choose another receiver", device.Name, jobID)
			}
		}
		if !useP25 && len(surveyTargets(profile)) == 0 {
			return errors.New("This profile has no AM, NFM, WFM, or automatic scan targets.")
		}
		if !useP25 && (hasReceiverRole(profile, "channelBank") || (len(profile.Ranges) == 0 && len(surveyTargets(profile)) == 1)) {
			_, _, useWideband = widebandSpec(profile, liveDevices[0])
		}
	}
	// Reject invalid requests before releasing the current session. Age retention
	// is a global storage-policy operation, never a side effect of profile Start.
	if !useP25 && len(surveyTargets(profile)) == 0 {
		return errors.New("This profile has no supported enabled scan targets in the selected window.")
	}
	if useP25 && !r.demo {
		if err := preflightP25(profile, plan, devices); err != nil {
			return err
		}
	}
	reservedDevices := assignedDevices(plan, r.Devices())
	if len(reservedDevices) == 0 {
		return errors.New("no eligible unreserved receiver is available for this profile")
	}
	ignore := ""
	r.mu.RLock()
	if r.running {
		ignore = "Live / Tuner / P25"
	}
	r.mu.RUnlock()
	if takeover.handle != nil {
		ignore = "Mapper " + takeover.preview.JobID
	}
	if err := r.receiverOwnership.check(reservedDevices, ignore); err != nil {
		return err
	}
	var manualDone <-chan struct{}
	if takeover.handle != nil {
		if err := r.pauseMapperForTakeover(takeover); err != nil {
			return err
		}
		var releasedAt time.Time
		defer func() { go r.resumeMapperAfterTakeover(takeover, manualDone, releasedAt) }()
		if !waitReceiverDone(takeover.handle.done) {
			return errMapperTakeoverConflict
		}
		releasedAt = r.mapperTime()
	}
	if !r.stopProfile() {
		return errors.New("previous receiver session has not confirmed release")
	}
	release, err := r.reserveReceivers("Live / Tuner / P25", reservedDevices)
	if err != nil {
		return err
	}
	if useP25 && !r.demo {
		if err := r.op25.Start(profile, plan, devices, r.dataDirectory); err != nil {
			release()
			return err
		}
	}
	now := time.Now()
	mixer := make([]MixerChannel, 0, len(profile.Channels)+64)
	for _, ch := range profile.Channels {
		mixer = append(mixer, MixerChannel{ID: ch.ID, Kind: "channel", Channel: ch, Volume: .8})
	}
	if useP25 {
		mixer = append(mixer, p25ProfileMixer(profile)...)
	}
	r.mu.Lock()
	r.running = true
	r.startedAt = &now
	r.active = &profile
	r.mixer = mixer
	r.plan = plan
	r.stop = make(chan struct{})
	r.lastError = nil
	r.lastAnalysis = nil
	r.receiverTelemetry = nil
	r.tuning = tuner != nil
	if tuner != nil {
		r.tunerUpdates = make(chan TunerRequest, 1)
		tunerCopy := *tuner
		r.tunerHardware = &tunerCopy
	} else {
		r.tunerUpdates = nil
		r.tunerHardware = nil
	}
	stop := r.stop
	var p25Done chan struct{}
	if useP25 && !r.demo {
		p25Done = make(chan struct{})
		r.p25MonitorDone = p25Done
	}
	var receiverDone chan struct{}
	if !useP25 || r.demo {
		receiverDone = make(chan struct{})
		r.receiverDone = receiverDone
		manualDone = receiverDone
	}
	tunerUpdates := r.tunerUpdates
	demo := r.demo
	r.mu.Unlock()
	if demo {
		go func() { defer close(receiverDone); defer release(); r.simulationLoop(stop) }()
	} else if useP25 {
		go func() { defer close(p25Done); defer release(); defer r.op25.Stop(); r.p25MonitorLoop(stop, profile) }()
	} else {
		go func() {
			defer func() {
				r.mu.Lock()
				if r.stop == stop {
					r.running = false
					r.tuning = false
					r.startedAt = nil
				}
				r.mu.Unlock()
				release()
				close(receiverDone)
			}()
			if tuner != nil {
				r.tunerLoop(stop, profile, liveDevices[0], *tuner, tunerUpdates)
				return
			}
			var workers sync.WaitGroup
			for index, device := range liveDevices {
				partition := partitionScanProfile(profile, index, len(liveDevices))
				workers.Add(1)
				go func(device SDRDevice, partition ScanProfile) {
					defer workers.Done()
					if _, _, wide := widebandSpec(partition, device); useWideband && wide {
						r.widebandBankLoop(stop, partition, device)
					} else {
						r.liveSurveyLoop(stop, partition, device)
					}
				}(device, partition)
			}
			workers.Wait()
		}()
	}
	return nil
}

func partitionScanProfile(profile ScanProfile, index, total int) ScanProfile {
	if total <= 1 {
		return profile
	}
	partition := profile
	partition.ID = fmt.Sprintf("%s-receiver-%d", profile.ID, index+1)
	partition.Channels = nil
	partition.Ranges = nil
	if len(profile.Channels) > 0 {
		channels := make([]ChannelDefinition, 0, len(profile.Channels))
		for _, channel := range profile.Channels {
			if channel.Enabled {
				channels = append(channels, channel)
			}
		}
		start := index * len(channels) / total
		end := (index + 1) * len(channels) / total
		partition.Channels = append([]ChannelDefinition(nil), channels[start:end]...)
	}
	for _, scanRange := range profile.Ranges {
		if !scanRange.Enabled {
			continue
		}
		if scanRange.StepHz <= 0 {
			continue
		}
		steps := int(math.Floor((scanRange.EndHz-scanRange.StartHz)/scanRange.StepHz)) + 1
		if steps <= 0 {
			continue
		}
		startStep := index * steps / total
		endStep := (index+1)*steps/total - 1
		if endStep < startStep {
			continue
		}
		piece := scanRange
		piece.ID = fmt.Sprintf("%s-part-%d", scanRange.ID, index+1)
		piece.StartHz = scanRange.StartHz + float64(startStep)*scanRange.StepHz
		piece.EndHz = scanRange.StartHz + float64(endStep)*scanRange.StepHz
		partition.Ranges = append(partition.Ranges, piece)
	}
	partition.DeviceAssignments = nil
	return partition
}

func (r *Runtime) setRuntimeError(message string) {
	message = strings.TrimSpace(message)
	if message == "" {
		return
	}
	r.mu.Lock()
	r.lastError = &message
	r.mu.Unlock()
}

func (r *Runtime) clearRuntimeError() {
	r.mu.Lock()
	r.lastError = nil
	r.mu.Unlock()
}

func (r *Runtime) updateMixerActivity(frequencyHz, level float64, active bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for index := range r.mixer {
		match := math.Abs(r.mixer[index].Channel.FrequencyHz-frequencyHz) < 1
		if match {
			r.mixer[index].Active = active
			r.mixer[index].Level = level
		}
	}
}

func hasReceiverRole(profile ScanProfile, role string) bool {
	for _, assignment := range profile.DeviceAssignments {
		if assignment.Role == role {
			return true
		}
	}
	return false
}
func (r *Runtime) Stop() {
	r.workflowMu.Lock()
	defer r.workflowMu.Unlock()
	r.stopProfile()
}
func (r *Runtime) stopProfile() bool {
	r.mu.Lock()
	done := r.p25MonitorDone
	receiverDone := r.receiverDone
	if r.stop != nil {
		close(r.stop)
		r.stop = nil
	}
	r.running = false
	r.tuning = false
	r.tunerUpdates = nil
	r.tunerHardware = nil
	r.lastAnalysis = nil
	r.receiverTelemetry = nil
	r.startedAt = nil
	for i := range r.mixer {
		r.mixer[i].Active = false
		r.mixer[i].Level = 0
	}
	r.mu.Unlock()
	if r.op25 != nil {
		r.op25.Stop()
	}
	if receiverDone != nil {
		select {
		case <-receiverDone:
		case <-time.After(15 * time.Second):
			r.setRuntimeError("Receiver recording finalization is still waiting on storage.")
			return false
		}
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			r.setRuntimeError("P25 recording finalization is still waiting on storage.")
			return false
		}
	}
	return true
}

func (r *Runtime) updateReceiverTelemetry(telemetry ReceiverTelemetry, analysis *SignalIntelligence) {
	r.mu.Lock()
	copy := telemetry
	r.receiverTelemetry = &copy
	if analysis != nil {
		analysisCopy := *analysis
		analysisCopy.Evidence = append([]string(nil), analysis.Evidence...)
		r.lastAnalysis = &analysisCopy
	}
	r.mu.Unlock()
}

func (r *Runtime) trySoftwareTune(request TunerRequest) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.running || !r.tuning || r.active == nil || r.active.ID != "quick-tune" || r.tunerUpdates == nil || r.tunerHardware == nil || r.spectrum.SampleRateHz <= 0 {
		return false, nil
	}
	if !sameTunerHardware(*r.tunerHardware, request) {
		return false, nil
	}
	center := r.spectrum.CenterFrequencyHz
	if request.HardwareCenterHz > 0 && math.Abs(request.HardwareCenterHz-center) > 1 {
		return false, errors.New("The requested hardware center no longer matches the active capture.")
	}
	usableHalfSpan := float64(r.spectrum.SampleRateHz) * .44
	if math.Abs(request.FrequencyHz-center)+request.BandwidthHz/2 > usableHalfSpan {
		return false, fmt.Errorf("%.6f MHz is outside the locked %.3f MHz usable passband.", request.FrequencyHz/1e6, usableHalfSpan*2/1e6)
	}
	request.HardwareCenterHz = center
	select {
	case r.tunerUpdates <- request:
	default:
		select {
		case <-r.tunerUpdates:
		default:
		}
		r.tunerUpdates <- request
	}
	if len(r.active.Channels) > 0 {
		r.active.Channels[0].FrequencyHz = request.FrequencyHz
		r.active.Channels[0].BandwidthHz = request.BandwidthHz
		r.active.Channels[0].Mode = request.Mode
		r.active.Channels[0].Decoder = optionalString(request.Decoder)
	}
	if len(r.mixer) > 0 {
		r.mixer[0].Channel.FrequencyHz = request.FrequencyHz
		r.mixer[0].Channel.BandwidthHz = request.BandwidthHz
		r.mixer[0].Channel.Mode = request.Mode
		r.mixer[0].Channel.Decoder = optionalString(request.Decoder)
	}
	return true, nil
}

func optionalString(value string) *string {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	return &value
}

func sameTunerHardware(active, next TunerRequest) bool {
	return active.DeviceID == next.DeviceID && active.SampleRateHz == next.SampleRateHz && active.GainDB == next.GainDB &&
		active.LNAGainDB == next.LNAGainDB && active.VGAGainDB == next.VGAGainDB && active.PPMCorrection == next.PPMCorrection &&
		active.AmpEnabled == next.AmpEnabled && active.AntennaPower == next.AntennaPower && active.AutoGain == next.AutoGain &&
		active.IQDCRemoval == next.IQDCRemoval && active.IQGain == next.IQGain && active.IQPhase == next.IQPhase && active.IQSwap == next.IQSwap
}

func (r *Runtime) P25Status() P25Status {
	if r.op25 == nil {
		return P25Status{State: "setup", Note: "OP25 manager is unavailable."}
	}
	return r.op25.Status()
}

func (r *Runtime) TranscriptionStatus() TranscriptionStatus {
	r.mu.RLock()
	transcriber := r.transcriber
	r.mu.RUnlock()
	if transcriber == nil {
		return TranscriptionStatus{State: "setup", Note: "Offline transcription is unavailable."}
	}
	return transcriber.Status()
}

func (r *Runtime) buildPlan(profile ScanProfile) []ReceiverPlanItem {
	connected := make([]SDRDevice, 0)
	for _, d := range r.Devices() {
		if d.Connected && d.Available {
			connected = append(connected, d)
		}
	}
	used := make(map[string]bool)
	items := make([]ReceiverPlanItem, 0, len(profile.DeviceAssignments))
	for _, assignment := range profile.DeviceAssignments {
		item := ReceiverPlanItem{AssignmentID: assignment.ID, Role: assignment.Role, Target: assignment.Target, DeviceID: assignment.DeviceID, State: "waiting", Note: "No compatible receiver is connected."}
		if assignment.DeviceID != nil {
			for _, d := range r.Devices() {
				if d.ID == *assignment.DeviceID && receiverExclusionReason(d) != "" {
					item.State = "conflict"
					item.Note = receiverExclusionReason(d)
				}
			}
			for _, d := range connected {
				if d.ID == *assignment.DeviceID {
					if used[receiverKey(d)] {
						item.State = "conflict"
						item.Note = "Pinned receiver is already assigned to another role."
						break
					}
					name := d.Name
					item.DeviceName = &name
					item.State = "assigned"
					item.Note = "Pinned by profile."
					used[receiverKey(d)] = true
					break
				}
			}
		} else {
			for _, d := range connected {
				if !used[receiverKey(d)] && (d.Owner == "" || d.Owner == "Live / Tuner / P25") {
					id, name := d.ID, d.Name
					item.DeviceID = &id
					item.DeviceName = &name
					item.State = "assigned"
					item.Note = "Assigned automatically."
					used[receiverKey(d)] = true
					break
				}
			}
		}
		items = append(items, item)
	}
	return items
}

func (r *Runtime) UpdateMixer(id string, muted, solo *bool, volume, pan *float64) (MixerChannel, error) {
	nativePlayback := r.op25 != nil && r.op25.taggedTalkgroupPlayback()
	r.mu.Lock()
	for i := range r.mixer {
		if r.mixer[i].ID == id {
			p25MuteUpdates := make(map[uint32]bool)
			if muted != nil {
				r.mixer[i].Muted = *muted
			}
			if solo != nil {
				r.mixer[i].Solo = *solo
				if r.mixer[i].TalkgroupID != nil {
					for index := range r.mixer {
						if r.mixer[index].TalkgroupID == nil {
							continue
						}
						if nativePlayback {
							if *solo {
								r.mixer[index].Solo = index == i
							}
							continue
						}
						r.mixer[index].Solo = *solo && index == i
						r.mixer[index].Muted = r.mixer[index].Encrypted || (*solo && index != i)
						p25MuteUpdates[*r.mixer[index].TalkgroupID] = r.mixer[index].Muted
					}
				}
			}
			if volume != nil {
				r.mixer[i].Volume = clamp(*volume, 0, 1)
			}
			if pan != nil {
				r.mixer[i].Pan = clamp(*pan, -1, 1)
			}
			updated := r.mixer[i]
			r.mu.Unlock()
			if updated.TalkgroupID != nil && muted != nil && r.op25 != nil && !nativePlayback {
				if err := r.op25.UpdateTalkgroup(*updated.TalkgroupID, map[string]any{"mute": *muted}); err != nil {
					return updated, err
				}
			}
			if r.op25 != nil {
				for talkgroupID, mute := range p25MuteUpdates {
					if err := r.op25.UpdateTalkgroup(talkgroupID, map[string]any{"mute": mute}); err != nil {
						return updated, err
					}
				}
			}
			return updated, nil
		}
	}
	r.mu.Unlock()
	return MixerChannel{}, ErrNotFound
}

func p25MixerID(talkgroupID uint32) string {
	return fmt.Sprintf("p25:%d", talkgroupID)
}

func p25ProfileMixer(profile ScanProfile) []MixerChannel {
	items := []MixerChannel{}
	for _, system := range enabledP25Systems(profile) {
		for _, tg := range system.Talkgroups {
			if tg.ID <= 0 {
				continue
			}
			id := uint32(tg.ID)
			name := firstNonEmpty(tg.Name, fmt.Sprintf("Talkgroup %d", id))
			key := p25ScopedMixerID(profile, system.ID, id)
			channel := ChannelDefinition{ID: key, Name: name, Mode: "p25", Enabled: tg.Enabled, Priority: 5, BandwidthHz: 12500}
			items = append(items, MixerChannel{ID: key, P25SystemKey: system.ID, Kind: "talkgroup", Channel: channel, SystemName: ptr(system.Name), TalkgroupID: ptr(id), Encrypted: tg.Encrypted, Muted: tg.Encrypted || !tg.Enabled, Volume: .8})
		}
	}
	return items
}

func (r *Runtime) p25MonitorLoop(stop <-chan struct{}, profile ScanProfile) {
	ticker := time.NewTicker(750 * time.Millisecond)
	defer ticker.Stop()
	previous := make(map[string]P25ActiveCall)
	var frames <-chan AudioFrame
	unsubscribe := func() {}
	r.op25.mu.Lock()
	nativeOP25 := r.op25.engine == "OP25"
	recordPCM := profile.Settings.P25ArchiveCalls && nativeOP25
	r.op25.mu.Unlock()
	recorder := newP25PCMRecorder(r, profile, stop)
	if recordPCM && r.audioHub != nil {
		frames, unsubscribe = r.audioHub.subscribeP25()
	}
	defer func() {
		unsubscribe()
		if frames != nil {
			for frame := range frames {
				recorder.accept(frame)
			}
		}
		if recordPCM {
			recorder.finishAll()
		} else {
			for _, call := range previous {
				r.finishP25Call(stop, profile, call, nil)
			}
		}
	}()
	for {
		select {
		case <-stop:
			return
		case frame, ok := <-frames:
			if !ok {
				frames = nil
				continue
			}
			recorder.accept(frame)
		case <-ticker.C:
			recorder.checkpoint()
			var status P25Status
			var calls []P25ActiveCall
			var callsErr error
			if nativeOP25 {
				status, calls = r.op25.op25Snapshot(true, readOP25Updates)
				if status.State == "transition" {
					continue
				}
			} else {
				status = r.P25Status()
			}
			if status.State == "error" {
				note := status.Note
				if note == "" {
					note = "OP25 exited unexpectedly."
				}
				go r.stopFailedP25Session(stop, note)
				return
			}
			talkgroups, talkgroupErr := r.op25.Talkgroups()
			if !nativeOP25 {
				calls, callsErr = r.op25.ActiveCalls()
			}
			if talkgroupErr != nil || callsErr != nil {
				continue
			}
			r.syncP25Mixer(profile, talkgroups, calls)
			if recordPCM {
				recorder.setCalls(calls)
				continue
			}
			current := make(map[string]P25ActiveCall)
			for _, call := range calls {
				current[p25CallKey(call)] = call
			}
			for key, call := range previous {
				if _, active := current[key]; !active {
					r.finishP25Call(stop, profile, call, nil)
				}
			}
			previous = current
		}
	}
}

// A delayed child exit must never stop the next user-selected profile.
func (r *Runtime) stopFailedP25Session(stop <-chan struct{}, note string) {
	r.workflowMu.Lock()
	defer r.workflowMu.Unlock()
	r.mu.RLock()
	current := stop != nil && r.stop == stop
	r.mu.RUnlock()
	if current {
		r.stopProfile()
		r.setRuntimeError("P25 decoder stopped: " + note)
	}
}

func (r *Runtime) attachP25Recording(stop <-chan struct{}, profile ScanProfile, call P25ActiveCall, eventID string) {
	root := filepath.Join(r.dataDirectory, "Runtime", "P25", profile.ID, "home", "SDRTrunk", "recordings")
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.NewTimer(8 * time.Second)
	defer deadline.Stop()
	for {
		if source := findP25Recording(root, call.Grant.GroupID, call.StartedAt); source != "" {
			path, err := archiveP25Recording(r.dataDirectory, source, call.Grant.GroupID, call.StartedAt)
			if err == nil {
				_ = r.Events.UpdateAudioPath(eventID, path)
				if profile.Settings.TranscribeVoice {
					if r.p25Transcription != nil {
						if err := r.p25Transcription.enqueue(eventID, false); err != nil {
							r.setRuntimeError("Queue P25 transcription: " + err.Error())
						}
					}
				}
			}
			return
		}
		select {
		case <-stop:
			return
		case <-deadline.C:
			return
		case <-ticker.C:
		}
	}
}

func p25CallKey(call P25ActiveCall) string {
	slot := -1
	if call.TDMASlot != nil {
		slot = *call.TDMASlot
	}
	return fmt.Sprintf("%s:%s:%d:%d:%d:%s:%d:%d", p25AttributionKey(call), call.Grant.System, call.Grant.GroupID, call.Grant.FrequencyHz, call.StreamIndex, call.DeviceSerial, slot, call.StartedAt.UnixNano())
}

func (r *Runtime) syncP25Mixer(profile ScanProfile, talkgroups []P25TalkgroupState, calls []P25ActiveCall) {
	type historyItem struct {
		count int
		last  time.Time
	}
	history := map[string]historyItem{}
	for _, event := range r.Events.Recent(2000) {
		if event.TalkgroupID == nil {
			continue
		}
		system, ok := p25SystemEntry(profile, stringValue(event.SystemName))
		if !ok {
			continue
		}
		if event.P25Identity != nil && event.P25Identity.ProfileSystemID != "" && event.P25Identity.ProfileSystemID != system.ID {
			continue
		}
		key := p25ScopedMixerID(profile, system.ID, *event.TalkgroupID)
		h := history[key]
		h.count++
		if event.StartedAt.After(h.last) {
			h.last = event.StartedAt
		}
		history[key] = h
	}
	streamCount := 0
	tagged := false
	if r.op25 != nil {
		r.op25.mu.Lock()
		streamCount = len(r.op25.audioSockets)
		tagged = r.op25.taggedTalkgroupAudio
		r.op25.mu.Unlock()
	}
	r.mu.Lock()
	byID := map[string]int{}
	for i := range r.mixer {
		byID[r.mixer[i].ID] = i
		if r.mixer[i].TalkgroupID != nil {
			r.mixer[i].Active = false
			r.mixer[i].Level = 0
		}
	}
	ensure := func(system P25SystemConfig, id uint32, name string, encrypted, muted bool) int {
		key := p25ScopedMixerID(profile, system.ID, id)
		index, ok := byID[key]
		if !ok {
			ch := ChannelDefinition{ID: key, Name: firstNonEmpty(name, fmt.Sprintf("Talkgroup %d", id)), Mode: "p25", Enabled: true, Priority: 5, BandwidthHz: 12500}
			r.mixer = append(r.mixer, MixerChannel{ID: key, Kind: "talkgroup", Channel: ch, P25SystemKey: system.ID, SystemName: ptr(system.Name), TalkgroupID: ptr(id), Encrypted: encrypted, Muted: muted || encrypted, Volume: .8, Discovered: true})
			index = len(r.mixer) - 1
			byID[key] = index
		}
		item := &r.mixer[index]
		h := history[key]
		item.EventCount = h.count
		if !h.last.IsZero() {
			item.LastHeardAt = ptr(h.last)
		}
		return index
	}
	for _, tg := range talkgroups {
		if tg.ID == 0 {
			continue
		}
		system, ok := p25SystemEntry(profile, tg.Group)
		if !ok {
			continue
		}
		ensure(system, tg.ID, tg.AlphaTag, tg.Lockout, tg.Mute)
	}
	for _, call := range calls {
		system, ok := p25SystemEntry(profile, call.Grant.System)
		if !ok || call.Grant.GroupID == 0 {
			continue
		}
		name := ""
		if call.Talkgroup != nil {
			name = call.Talkgroup.AlphaTag
		}
		i := ensure(system, call.Grant.GroupID, name, call.Grant.Encrypted, call.Grant.Encrypted)
		r.mixer[i].Active = call.Following
		r.mixer[i].Level = .72
		r.mixer[i].Encrypted = call.Grant.Encrypted
		r.mixer[i].Channel.FrequencyHz = float64(call.Grant.FrequencyHz)
		last := call.LastHeardAt
		if last.IsZero() {
			last = call.StartedAt
		}
		r.mixer[i].LastHeardAt = &last
	}
	if !tagged {
		for i := 0; i < streamCount; i++ {
			id := fmt.Sprintf("p25-stream-%d", i)
			if _, exists := byID[id]; !exists {
				ch := ChannelDefinition{ID: id, Name: fmt.Sprintf("OP25 receiver audio %d", i+1), Mode: "p25", Enabled: true, BandwidthHz: 12500}
				r.mixer = append(r.mixer, MixerChannel{ID: id, Kind: "channel", Channel: ch, Volume: .8})
			}
		}
	}
	feeds := []MixerChannel{}
	for _, item := range r.mixer {
		if item.TalkgroupID != nil {
			feeds = append(feeds, item)
		}
	}
	r.mu.Unlock()
	if r.op25 != nil {
		for _, item := range feeds {
			r.op25.EnsureAudio(*item.TalkgroupID, item.ID, r.audioHub)
		}
	}
}

func clamp(value, min, max float64) float64 {
	if value < min {
		return min
	}
	if value > max {
		return max
	}
	return value
}

func (r *Runtime) simulationLoop(stop <-chan struct{}) {
	ticker := time.NewTicker(2400 * time.Millisecond)
	defer ticker.Stop()
	r.mu.RLock()
	profile := ScanProfile{}
	if r.active != nil {
		profile = *r.active
	}
	r.mu.RUnlock()
	mapperTargets := surveyTargets(profile)
	mapperConfig := MapperConfig{}
	mapperIndex := 0
	var mapperSessionID uint64
	var mapperTargetEndsAt time.Time
	if profile.ID == "mapper-session" && r.mapper != nil && len(mapperTargets) > 0 {
		mapperConfig = r.mapper.Config()
		mapperSessionID = r.mapper.BeginSession(mapperConfig.Mode, len(mapperTargets))
		defer r.mapper.EndSession(mapperSessionID)
	}
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			if mapperSessionID != 0 {
				target := mapperTargets[mapperIndex]
				listenFor := time.Duration(0)
				if mapperConfig.Mode == "decipher" {
					listenFor = time.Duration(mapperConfig.DecipherListenSeconds) * time.Second
				}
				if mapperTargetEndsAt.IsZero() {
					r.mapper.BeginTarget(mapperSessionID, mapperIndex, len(mapperTargets), target.FrequencyHz, target.Label, listenFor)
					mapperTargetEndsAt = time.Now().Add(listenFor)
				}
				active := rand.Intn(4) == 0
				identity := r.identifyMapperFrequencyAt(target.FrequencyHz, observationLocation(mapperConfig))
				r.mapper.Observe(target.FrequencyHz, active, -40+rand.Float64()*12, -82+rand.Float64()*5, identity.Mode, identity.Protocol, identity.Name, "")
				if active {
					r.mapper.SetIdentificationEvidence(target.FrequencyHz, identity.Source, identity.Confidence, identity.Verified, identity.Reason, identity.DistanceMiles)
				}
				if listenFor == 0 || !time.Now().Before(mapperTargetEndsAt) {
					mapperIndex++
					mapperTargetEndsAt = time.Time{}
					if mapperIndex >= len(mapperTargets) {
						mapperIndex = 0
						r.mapper.CompletePass(mapperSessionID)
					}
				}
			}
			r.generateDemo()
		}
	}
}
func (r *Runtime) generateDemo() {
	r.mu.RLock()
	if !r.running || r.active == nil {
		r.mu.RUnlock()
		return
	}
	profile := *r.active
	r.mu.RUnlock()
	type choice struct {
		frequency       float64
		modulation      string
		protocol, label *string
	}
	choices := make([]choice, 0)
	for _, ch := range profile.Channels {
		mod := "NFM"
		switch ch.Mode {
		case "am":
			mod = "AM"
		case "wfm", "fm":
			mod = "WFM"
		case "digital", "p25", "dmr":
			mod = "Digital"
		}
		label := ch.Name
		choices = append(choices, choice{ch.FrequencyHz, mod, ch.Decoder, &label})
	}
	for _, scanRange := range profile.Ranges {
		for i := 1; i <= 3; i++ {
			mod := "NFM"
			var protocol *string
			if i == 3 {
				mod = "Digital"
				protocol = ptr("Unidentified digital")
			}
			label := scanRange.Name
			choices = append(choices, choice{scanRange.StartHz + (scanRange.EndHz-scanRange.StartHz)*float64(i)/4, mod, protocol, &label})
		}
	}
	if len(choices) == 0 {
		return
	}
	selected := choices[rand.Intn(len(choices))]
	signal := -48 + rand.Float64()*31
	event := TransmissionEvent{ID: NewID(), StartedAt: time.Now(), DurationSeconds: 1.5 + rand.Float64()*9.5, FrequencyHz: selected.frequency, BandwidthHz: 12500, SignalDBFS: signal, NoiseDBFS: -82 + rand.Float64()*14, Modulation: selected.modulation, ProtocolName: selected.protocol, Label: selected.label, DeviceID: "simulator-0", Confidence: .55 + rand.Float64()*.39, Simulated: true}
	if selected.modulation == "NFM" && rand.Intn(2) == 1 {
		event.Transcript = ptr("Demo transcript · awaiting live receiver audio")
	}
	_ = r.Events.Append(event)
	r.mu.Lock()
	for i := range r.mixer {
		active := r.mixer[i].Channel.FrequencyHz == event.FrequencyHz
		r.mixer[i].Active = active
		if active {
			r.mixer[i].Level = clamp((signal+60)/45, .08, 1)
		} else {
			r.mixer[i].Level = 0
		}
	}
	r.mu.Unlock()
}

var errInvalidRequest = errors.New("invalid request")

// ShutdownRecordings drains discovery writers before the process exits and
// persists the final scan counters/results even between periodic checkpoints.
func (r *Runtime) ShutdownRecordings() error {
	r.workflowMu.Lock()
	r.mu.Lock()
	r.shuttingDown = true
	var pending []<-chan struct{}
	for _, job := range r.mapperJobs {
		if job.done != nil {
			pending = append(pending, job.done)
		}
	}
	r.mu.Unlock()
	r.workflowMu.Unlock()
	r.StopSpectrumAnalyzer()
	r.StopFPV()
	r.StopCharacterization()
	r.StopDeferredAnalysis()
	if r.mapper != nil {
		r.StopAllMapperJobs()
	}
	r.Stop()
	deadline := time.NewTimer(20 * time.Second)
	defer deadline.Stop()
	for _, done := range pending {
		select {
		case <-done:
		case <-deadline.C:
			return errors.New("discovery recording finalization timed out; partial evidence preserved")
		}
	}
	if r.mapper != nil {
		r.mapper.persistRecords()
		r.mapper.persistJobs()
	}
	if !r.receiverOwnership.idle() {
		return errors.New("receiver release is still pending; do not cut power")
	}
	return nil
}
