package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	goruntime "runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

type DeferredAnalysisCurrent struct {
	FrequencyHz float64 `json:"frequencyHz"`
	Location    string  `json:"location"`
	File        int     `json:"file"`
	Files       int     `json:"files"`
	Stage       string  `json:"stage"`
	EventID     string  `json:"eventID"`
}

type DeferredAnalysisLogEntry struct {
	At          time.Time `json:"at"`
	Level       string    `json:"level"`
	FrequencyHz float64   `json:"frequencyHz,omitempty"`
	Stage       string    `json:"stage,omitempty"`
	Message     string    `json:"message"`
}

type DeferredAnalysisStatus struct {
	LiveAnalysis       LiveAnalysisStatus         `json:"liveAnalysis"`
	Failures           []TransmissionEvent        `json:"failures"`
	Transcription      []P25TranscriptionJob      `json:"transcription"`
	TranscriptionError string                     `json:"transcriptionError,omitempty"`
	Running            bool                       `json:"running"`
	Pending            int                        `json:"pending"`
	Completed          int                        `json:"completed"`
	Failed             int                        `json:"failed"`
	StartedAt          *time.Time                 `json:"startedAt,omitempty"`
	LastError          string                     `json:"lastError,omitempty"`
	Total              int                        `json:"total"`
	Groups             int                        `json:"groups"`
	GroupsDone         int                        `json:"groupsDone"`
	Current            *DeferredAnalysisCurrent   `json:"current,omitempty"`
	Active             []DeferredAnalysisCurrent  `json:"active"`
	Concurrency        int                        `json:"concurrency"`
	ElapsedSeconds     float64                    `json:"elapsedSeconds"`
	ETASeconds         *float64                   `json:"etaSeconds,omitempty"`
	Log                []DeferredAnalysisLogEntry `json:"log"`
}

func (r *Runtime) DeferredAnalysisStatus() DeferredAnalysisStatus {
	pending := len(r.pendingStoredAnalysis(""))
	failures := r.Events.failedAnalysis(100)
	var transcription []P25TranscriptionJob
	var queueError string
	if r.analogTranscription != nil {
		transcription = r.analogTranscription.snapshot()
		r.analogTranscription.mu.Lock()
		queueError = r.analogTranscription.persistenceError
		if r.analogTranscription.loadError != nil {
			queueError = r.analogTranscription.loadError.Error()
		}
		r.analogTranscription.mu.Unlock()
	}
	r.analysisMu.RLock()
	defer r.analysisMu.RUnlock()
	active := make([]DeferredAnalysisCurrent, 0, len(r.analysisActive))
	for _, current := range r.analysisActive {
		active = append(active, current)
	}
	sort.Slice(active, func(i, j int) bool { return active[i].FrequencyHz < active[j].FrequencyHz })
	status := DeferredAnalysisStatus{LiveAnalysis: r.analysisWork.snapshot(), Failures: failures, Transcription: transcription, TranscriptionError: queueError, Running: r.analysisRunning, Pending: pending, Completed: r.analysisCompleted,
		Failed: r.analysisFailed, StartedAt: r.analysisStartedAt, LastError: r.analysisLastError, Total: r.analysisTotal,
		Groups: r.analysisGroups, GroupsDone: r.analysisGroupsDone, Current: r.analysisCurrent, Active: active, Concurrency: r.analysisConcurrency,
		Log: append([]DeferredAnalysisLogEntry(nil), r.analysisLog...)}
	if r.analysisStartedAt != nil {
		end := time.Now()
		if r.analysisFinishedAt != nil {
			end = *r.analysisFinishedAt
		}
		status.ElapsedSeconds = end.Sub(*r.analysisStartedAt).Seconds()
	}
	done := r.analysisCompleted + r.analysisFailed
	if r.analysisRunning && done > 0 && r.analysisTotal > done {
		eta := status.ElapsedSeconds / float64(done) * float64(r.analysisTotal-done)
		status.ETASeconds = &eta
	}
	return status
}

// StartDeferredAnalysis consumes captures without opening a receiver. This is
// intentionally useful after a mobile/field collection run when the computer
// is back on AC power. The queue is bounded by normal EventStore and IQ caps.
func (r *Runtime) StartDeferredAnalysis(jobID string, concurrency int) (DeferredAnalysisStatus, error) {
	if concurrency < 0 || concurrency > 16 {
		return r.DeferredAnalysisStatus(), errors.New("parallel frequency groups must be Auto or between 1 and 16")
	}
	r.reconcileOrphanedAnalysis()
	r.analysisMu.Lock()
	r.mu.RLock()
	shuttingDown := r.shuttingDown
	r.mu.RUnlock()
	if shuttingDown {
		r.analysisMu.Unlock()
		return r.DeferredAnalysisStatus(), errors.New("GP-SDR is shutting down")
	}
	if r.analysisRunning {
		r.analysisMu.Unlock()
		return r.DeferredAnalysisStatus(), errors.New("deferred analysis is already running")
	}
	events := r.pendingStoredAnalysis(strings.TrimSpace(jobID))
	if len(events) == 0 {
		r.analysisMu.Unlock()
		return r.DeferredAnalysisStatus(), nil
	}
	stop := make(chan struct{})
	now := time.Now().UTC()
	r.analysisRunning, r.analysisStop, r.analysisStartedAt, r.analysisFinishedAt = true, stop, &now, nil
	groups := groupDeferredEvents(events)
	if concurrency == 0 {
		concurrency = maxInt(2, minInt(8, goruntime.NumCPU()/2))
	}
	if concurrency < 1 || concurrency > 16 {
		r.analysisMu.Unlock()
		return r.DeferredAnalysisStatus(), errors.New("parallel frequency groups must be Auto or between 1 and 16")
	}
	if concurrency > len(groups) {
		concurrency = len(groups)
	}
	r.analysisCompleted, r.analysisFailed, r.analysisLastError = 0, 0, ""
	r.analysisTotal, r.analysisGroups, r.analysisGroupsDone = len(events), len(groups), 0
	r.analysisCurrent, r.analysisActive, r.analysisLog, r.analysisConcurrency = nil, make(map[string]DeferredAnalysisCurrent), nil, concurrency
	r.appendAnalysisLogLocked("info", 0, "queue", fmt.Sprintf("Queued %d files in %d frequency/location groups · %d parallel", len(events), len(groups), concurrency))
	r.analysisMu.Unlock()
	go r.runDeferredAnalysis(groups, stop, concurrency, strings.TrimSpace(jobID))
	return r.DeferredAnalysisStatus(), nil
}

func (r *Runtime) StopDeferredAnalysis() DeferredAnalysisStatus {
	r.analysisMu.Lock()
	if r.analysisRunning && r.analysisStop != nil {
		close(r.analysisStop)
		r.analysisStop = nil
	}
	r.analysisMu.Unlock()
	return r.DeferredAnalysisStatus()
}

func (r *Runtime) runDeferredAnalysis(groups [][]TransmissionEvent, stop <-chan struct{}, concurrency int, jobID string) {
	defer func() {
		r.analysisMu.Lock()
		now := time.Now().UTC()
		r.analysisRunning, r.analysisStop, r.analysisFinishedAt = false, nil, &now
		r.analysisCurrent = nil
		r.analysisActive = nil
		r.analysisMu.Unlock()
	}()
	// Keep accepting captures produced by a running Mapper job. Previously this
	// worker consumed only the startup snapshot, so a long collection could
	// finish analysis and immediately reveal another very large queue.
	idleSince := time.Time{}
	for {
		if len(groups) == 0 {
			r.mu.RLock()
			mapperRunning := len(r.mapperJobs) > 0
			r.mu.RUnlock()
			if !mapperRunning {
				return
			}
			if idleSince.IsZero() {
				idleSince = time.Now()
				r.analysisMu.Lock()
				r.appendAnalysisLogLocked("info", 0, "queue", "Caught up; watching 30 seconds for new captures")
				r.analysisMu.Unlock()
			}
			if time.Since(idleSince) >= 30*time.Second {
				return
			}
			select {
			case <-stop:
				return
			case <-time.After(2 * time.Second):
			}
			groups = groupDeferredEvents(r.pendingStoredAnalysis(jobID))
			if len(groups) > 0 {
				r.registerDeferredGroups(groups)
			}
			continue
		}
		idleSince = time.Time{}
		r.runDeferredWave(groups, stop, concurrency)
		select {
		case <-stop:
			return
		default:
		}
		groups = groupDeferredEvents(r.pendingStoredAnalysis(jobID))
		if len(groups) > 0 {
			r.registerDeferredGroups(groups)
		}
	}
}

func (r *Runtime) registerDeferredGroups(groups [][]TransmissionEvent) {
	files := 0
	for _, group := range groups {
		files += len(group)
	}
	r.analysisMu.Lock()
	r.analysisTotal += files
	r.analysisGroups += len(groups)
	r.appendAnalysisLogLocked("info", 0, "queue", fmt.Sprintf("Added %d new files in %d groups from live collection", files, len(groups)))
	r.analysisMu.Unlock()
}

func (r *Runtime) runDeferredWave(groups [][]TransmissionEvent, stop <-chan struct{}, concurrency int) {
	work := make(chan []TransmissionEvent)
	var workers sync.WaitGroup
	for worker := 0; worker < concurrency; worker++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for events := range work {
				select {
				case <-stop:
					return
				default:
					r.processDeferredGroup(events, stop)
				}
			}
		}()
	}
	for _, events := range groups {
		select {
		case <-stop:
			close(work)
			workers.Wait()
			return
		case work <- events:
		}
	}
	close(work)
	workers.Wait()
}

func (r *Runtime) analysisFailure(event TransmissionEvent, err error) {
	r.analysisMu.Lock()
	r.analysisFailed++
	r.analysisLastError = err.Error()
	r.appendAnalysisLogLocked("error", event.FrequencyHz, "file", err.Error())
	r.analysisMu.Unlock()
}

func (r *Runtime) analysisTransition(event TransmissionEvent, state, message string) bool {
	if err := r.Events.UpdateAnalysisStatus(event.ID, state, message); err != nil {
		r.analysisFailure(event, fmt.Errorf("storage commit failed; input preserved: %w", err))
		r.StopDeferredAnalysis()
		return false
	}
	return true
}

func (r *Runtime) processDeferredGroup(events []TransmissionEvent, stop <-chan struct{}) {
	if len(events) == 0 {
		return
	}
	successful := []TransmissionEvent{}
	defer func() {
		for _, event := range successful {
			if current, ok := r.Events.Get(event.ID); ok && current.AnalysisStatus == "running" {
				r.analysisTransition(event, "pending", "Interrupted; input preserved")
			}
			r.clearAnalysisCurrent(event.ID)
			r.releaseAnalysis(event.ID)
		}
	}()
	for index, event := range events {
		select {
		case <-stop:
			return
		default:
		}
		if !r.analysisWork.claim(event, "stored") {
			continue
		}
		current, exists := r.Events.Get(event.ID)
		if !exists || current.AnalysisStatus != "pending" || r.deepQueue.hasLiveJob(event.ID) {
			r.releaseAnalysis(event.ID)
			continue
		}
		r.setAnalysisCurrent(event, deferredLocationLabel(event), index+1, len(events), "loading")
		if !r.analysisTransition(event, "running", "") {
			r.clearAnalysisCurrent(event.ID)
			r.releaseAnalysis(event.ID)
			return
		}
		err := r.analyzeStoredEvent(current, stop)
		if err == nil {
			successful = append(successful, event)
			r.clearAnalysisCurrent(event.ID)
			continue
		}
		state := "error"
		var deferred deferredModelError
		if errors.As(err, &deferred) && r.deepQueue.hasLiveJob(event.ID) {
			state = waitingForModel
		}
		if errors.Is(err, context.Canceled) {
			state, err = "pending", errors.New("Interrupted; input preserved")
		}
		committed := r.analysisTransition(event, state, err.Error())
		r.clearAnalysisCurrent(event.ID)
		r.releaseAnalysis(event.ID)
		if !committed || state == "pending" {
			return
		}
		if state != waitingForModel {
			r.analysisFailure(event, err)
		}
	}
	// Live overflow has already requested an individual result per event.
	// Repeating a group request can turn a saved result into a guard error.
	var stored []TransmissionEvent
	for _, event := range successful {
		if event.AnalysisPolicy != "live" {
			stored = append(stored, event)
		}
	}
	combineErr := r.combineDeferredGroup(stored, stop)
	if errors.Is(combineErr, context.Canceled) {
		return
	}
	for _, event := range successful {
		select {
		case <-stop:
			return
		default:
		}
		if combineErr != nil {
			if !r.analysisTransition(event, "error", combineErr.Error()) {
				return
			}
			r.clearAnalysisCurrent(event.ID)
			r.analysisFailure(event, combineErr)
			continue
		}
		// Every result and completion must be durable before any input cleanup.
		if !r.analysisTransition(event, "complete", "") {
			return
		}
		r.setAnalysisCurrent(event, deferredLocationLabel(event), 0, 0, "retention cleanup")
		err := r.finalizeDeferredEvidence(event)
		r.clearAnalysisCurrent(event.ID)
		if err != nil {
			if !r.analysisTransition(event, "error", "Retention: "+err.Error()) {
				return
			}
			r.analysisFailure(event, err)
			continue
		}
		r.analysisMu.Lock()
		r.analysisCompleted++
		r.appendAnalysisLogLocked("success", event.FrequencyHz, "complete", "Results committed; retention finished")
		r.analysisMu.Unlock()
	}
	r.analysisMu.Lock()
	r.analysisGroupsDone++
	r.analysisMu.Unlock()
}

func groupDeferredEvents(events []TransmissionEvent) [][]TransmissionEvent {
	groups := map[string][]TransmissionEvent{}
	for _, event := range events {
		key := fmt.Sprintf("%.0f|%s|%s", event.FrequencyHz, deferredLocationKey(event), event.MapperRecordKey)
		groups[key] = append(groups[key], event)
	}
	keys := make([]string, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	result := make([][]TransmissionEvent, 0, len(keys))
	for _, key := range keys {
		sort.Slice(groups[key], func(i, j int) bool { return groups[key][i].StartedAt.Before(groups[key][j].StartedAt) })
		result = append(result, groups[key])
	}
	return result
}

func deferredLocationKey(event TransmissionEvent) string {
	if event.Location == nil {
		return "unknown"
	}
	// Legacy captures retain their receive-area grouping. New MapperRecordKey values separate exact configured scope.
	return fmt.Sprintf("%.1f,%.1f", event.Location.Latitude, event.Location.Longitude)
}
func deferredLocationLabel(event TransmissionEvent) string {
	if event.Location == nil {
		return "location not recorded"
	}
	if strings.TrimSpace(event.Location.Label) != "" {
		return event.Location.Label
	}
	return deferredLocationKey(event)
}
func (r *Runtime) appendAnalysisLogLocked(level string, frequency float64, stage, message string) {
	r.analysisLog = append(r.analysisLog, DeferredAnalysisLogEntry{At: time.Now().UTC(), Level: level, FrequencyHz: frequency, Stage: stage, Message: message})
	if len(r.analysisLog) > 300 {
		r.analysisLog = append([]DeferredAnalysisLogEntry(nil), r.analysisLog[len(r.analysisLog)-300:]...)
	}
}
func (r *Runtime) setAnalysisCurrent(event TransmissionEvent, location string, file, files int, stage string) {
	r.analysisMu.Lock()
	defer r.analysisMu.Unlock()
	if r.analysisActive == nil {
		r.analysisActive = make(map[string]DeferredAnalysisCurrent)
	}
	if file == 0 {
		if previous, ok := r.analysisActive[event.ID]; ok {
			file, files = previous.File, previous.Files
		}
	}
	current := DeferredAnalysisCurrent{FrequencyHz: event.FrequencyHz, Location: location, File: file, Files: files, Stage: stage, EventID: event.ID}
	r.analysisActive[event.ID] = current
	r.analysisCurrent = &current
}
func (r *Runtime) clearAnalysisCurrent(eventID string) {
	r.analysisMu.Lock()
	delete(r.analysisActive, eventID)
	if r.analysisCurrent != nil && r.analysisCurrent.EventID == eventID {
		r.analysisCurrent = nil
		for _, current := range r.analysisActive {
			r.analysisCurrent = &current
			break
		}
	}
	r.analysisMu.Unlock()
}

func (r *Runtime) combineDeferredGroup(events []TransmissionEvent, stop <-chan struct{}) error {
	if r.localAI == nil || len(events) == 0 {
		return nil
	}
	r.localAI.mu.RLock()
	enabled := r.localAI.config.Enabled
	r.localAI.mu.RUnlock()
	if !enabled {
		return nil
	}
	combined := events[len(events)-1]
	combined.DecoderMessages = nil
	combined.Callsigns = nil
	combined.Transcript = nil
	transcripts := []string{}
	for _, original := range events {
		if current, ok := r.Events.Get(original.ID); ok {
			combined.DecoderMessages = append(combined.DecoderMessages, current.DecoderMessages...)
			combined.Callsigns = mergeUniqueStrings(combined.Callsigns, current.Callsigns)
			if current.Transcript != nil && strings.TrimSpace(*current.Transcript) != "" {
				transcripts = append(transcripts, strings.TrimSpace(*current.Transcript))
			}
			if current.Analysis != nil && (combined.Analysis == nil || current.Analysis.Confidence > combined.Analysis.Confidence) {
				copy := *current.Analysis
				combined.Analysis = &copy
			}
		}
	}
	if len(transcripts) > 0 {
		text := strings.Join(transcripts, "\n--- next recording ---\n")
		combined.Transcript = &text
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	r.setAnalysisCurrent(combined, deferredLocationLabel(combined), len(events), len(events), "combining evidence")
	defer r.clearAnalysisCurrent(combined.ID)
	analysis, err := r.localAI.Analyze(ctx, combined)
	if err != nil {
		return fmt.Errorf("combine group evidence: %w", err)
	}
	at := time.Now().UTC()
	for _, event := range events {
		if _, err := r.Events.updateModelSuggestion(event.ID, analysis, at, false); err != nil {
			return err
		}
	}
	if r.mapper != nil {
		r.mapper.setModelSuggestion(combined.FrequencyHz, analysis, at, combined.MapperRecordKey)
	}
	return nil
}

func (r *Runtime) analyzeStoredEvent(event TransmissionEvent, stop <-chan struct{}) error {
	// Each decoder, transcriber, and local-model call owns a bounded timeout.
	// Do not start a shared deadline while work is waiting behind their
	// semaphores: a parallel run otherwise fails healthy queued work at 90 s.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	if event.AudioPath == nil && event.IQPath != nil {
		path, analysis, err := deriveStoredAudio(r.dataDirectory, event)
		if err != nil {
			return err
		}
		event.AudioPath = ptr(path)
		event.Analysis = &analysis
		if event.isMapperEvent() {
			event.RequestedDecoder = mapperDecoderRequest(event.FrequencyHz, event.RequestedDecoder, &analysis)
		}
		if err := r.Events.updateAnalysis(event.ID, analysis, path, event.RequestedDecoder); err != nil {
			return err
		}
	}
	var audio []int16
	audioRate := 0
	if event.IQPath != nil && !fileExists(*event.IQPath) {
		return fmt.Errorf("IQ recording is missing: %s", *event.IQPath)
	}
	if event.AudioPath != nil && !fileExists(*event.AudioPath) {
		return fmt.Errorf("audio recording is missing: %s", *event.AudioPath)
	}
	if event.AudioPath == nil && event.IQPath == nil {
		return errors.New("no saved audio or IQ is available for analysis")
	}
	if event.AudioPath != nil {
		r.setAnalysisCurrent(event, deferredLocationLabel(event), 0, 0, "reading audio")
		decoded, rate, err := readPCM16WAV(*event.AudioPath)
		if err != nil {
			return fmt.Errorf("read saved audio: %w", err)
		}
		audio, audioRate = decoded, rate
	}
	spec := CaptureSpec{CenterFrequencyHz: int64(event.FrequencyHz), SampleRateHz: 250_000}
	if event.IQPath != nil {
		if encoded, err := os.ReadFile(iqMetadataPath(*event.IQPath)); err == nil {
			var metadata IQCaptureMetadata
			if json.Unmarshal(encoded, &metadata) == nil {
				spec.CenterFrequencyHz, spec.SampleRateHz = metadata.CenterFrequencyHz, metadata.SampleRateHz
			}
		}
	}
	requestedDecoder := event.RequestedDecoder
	if event.isMapperEvent() {
		requestedDecoder = mapperDecoderRequest(event.FrequencyHz, requestedDecoder, event.Analysis)
	}
	if candidate, ok := decoderCandidate(event.FrequencyHz, requestedDecoder); ok && r.decoderReady(candidate.DecoderID) {
		r.setAnalysisCurrent(event, deferredLocationLabel(event), 0, 0, "decoder · "+candidate.DecoderID)
		messages, err := runCandidateDecoder(ctx, candidate.DecoderID, audio, audioRate, stringValue(event.IQPath), event.FrequencyHz, spec)
		if err != nil {
			return fmt.Errorf("decoder %s: %w", candidate.DecoderID, err)
		}
		if len(messages) > 0 {
			if err := r.Events.UpdateDecoderMessages(event.ID, messages); err != nil {
				return err
			}
			if r.mapper != nil {
				r.mapper.SetDecodedMessages(event.FrequencyHz, candidate.DecoderID, messages, event.MapperRecordKey)
			}
		} else if r.mapper != nil {
			// A decoder that ran successfully but emitted no valid frames is useful
			// negative evidence. Keep the requested decoder visible without treating
			// its broad RF-band nomination as a protocol identification.
			r.mapper.SetDecoderEvidence(event.FrequencyHz, candidate.DecoderID, "candidate", candidate.DecoderID+" completed with no valid frames", true, event.MapperRecordKey)
		}
	}
	if event.AudioPath != nil && ctx.Err() == nil && r.transcriber != nil {
		status := r.transcriber.Status()
		if status.State == "error" {
			return fmt.Errorf("transcription: %s", status.Note)
		}
		if status.State == "ready" {
			r.setAnalysisCurrent(event, deferredLocationLabel(event), 0, 0, "transcription")
			transcript, err := r.transcriber.Transcribe(ctx, *event.AudioPath)
			if err != nil {
				return fmt.Errorf("transcription: %w", err)
			}
			if strings.TrimSpace(transcript) != "" {
				if err := r.Events.UpdateTranscript(event.ID, transcript); err != nil {
					return err
				}
				if r.mapper != nil {
					r.mapper.SetTranscript(event.FrequencyHz, transcript, event.MapperRecordKey)
				}
			}
		} else {
			r.analysisMu.Lock()
			r.appendAnalysisLogLocked("warning", event.FrequencyHz, "transcription", "Skipped: offline transcription is not configured")
			r.analysisMu.Unlock()
		}
	}
	if ctx.Err() == nil && r.localAI != nil {
		r.localAI.mu.RLock()
		enabled := r.localAI.config.Enabled
		r.localAI.mu.RUnlock()
		if enabled {
			r.setAnalysisCurrent(event, deferredLocationLabel(event), 0, 0, "model analysis")
			if current, ok := r.Events.Get(event.ID); ok {
				analysis, err := r.localAI.Analyze(ctx, current)
				if err != nil {
					r.localAI.mu.RLock()
					remoteEnabled := r.localAI.config.RemoteEnabled
					r.localAI.mu.RUnlock()
					if ctx.Err() == nil && remoteEnabled && r.deepQueue != nil {
						if _, _, queueErr := r.deepQueue.enqueue(current, current.AnalysisPolicy == "live"); queueErr == nil {
							go r.ProcessDeepAnalysis(context.Background(), 1)
						}
					}
					return fmt.Errorf("model analysis: %w", err)
				}
				at := time.Now().UTC()
				if _, err := r.Events.updateModelSuggestion(event.ID, analysis, at, false); err != nil {
					return err
				}
				if r.mapper != nil {
					r.mapper.setModelSuggestion(event.FrequencyHz, analysis, at, event.MapperRecordKey)
				}
			}
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

func (r *Runtime) finalizeDeferredEvidence(event TransmissionEvent) error {
	current, ok := r.Events.Get(event.ID)
	if ok && current.IQPath != nil {
		original := *current.IQPath
		_, _, err := finalizeIQEvidence(original, current, func(path string) error { return r.Events.UpdateIQPath(event.ID, path) })
		if err != nil {
			// A failed move preserves its source; restore the pointer when possible.
			if fileExists(original) {
				err = errors.Join(err, r.Events.UpdateIQPath(event.ID, original))
			}
		}
		return err
	}
	return nil
}

func (s *EventStore) failedAnalysis(limit int) []TransmissionEvent {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []TransmissionEvent{}
	for i := len(s.events) - 1; i >= 0 && len(out) < limit; i-- {
		if s.events[i].AnalysisStatus == "error" {
			out = append(out, s.events[i])
		}
	}
	return out
}

func (r *Runtime) RetryStoredAnalysis(ids []string) error {
	r.analysisMu.Lock()
	defer r.analysisMu.Unlock()
	if r.analysisRunning {
		return errors.New("stop analysis before retrying failed files")
	}
	if len(ids) == 0 || len(ids) > 100 {
		return errors.New("select between 1 and 100 failed files")
	}
	selected := make(map[string]bool, len(ids))
	defer func() {
		for id := range selected {
			r.releaseAnalysis(id)
		}
	}()
	for _, id := range ids {
		if selected[id] {
			continue
		}
		if !r.analysisWork.claim(TransmissionEvent{ID: id}, "requeue") {
			return fmt.Errorf("%s is already being analyzed", id)
		}
		selected[id] = true
		event, ok := r.Events.Get(id)
		if !ok || (event.AnalysisStatus != "error" && event.AnalysisStatus != "pending") || r.deepQueue.hasLiveJob(id) {
			return fmt.Errorf("%s is not available for stored analysis", id)
		}
	}
	for id := range selected {
		if err := r.Events.UpdateAnalysisStatus(id, "pending", ""); err != nil {
			return err
		}
	}
	return nil
}
