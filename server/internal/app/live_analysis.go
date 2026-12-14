package app

import (
	"errors"
	"sort"
	"sync"
	"time"
)

const (
	maxLiveAnalysis = 4
	waitingForModel = "waiting_model"
)

type LiveAnalysisEntry struct {
	EventID     string    `json:"eventID"`
	FrequencyHz float64   `json:"frequencyHz"`
	Stage       string    `json:"stage"`
	Target      string    `json:"target,omitempty"`
	StartedAt   time.Time `json:"startedAt"`
}

type LiveAnalysisOutcome struct {
	LiveAnalysisEntry
	At   time.Time `json:"at"`
	Note string    `json:"note,omitempty"`
}

// Counts describe direct adaptive work from this server process. Retry and
// stored batch completions are reported by their own workers.
type LiveAnalysisStatus struct {
	Active         []LiveAnalysisEntry  `json:"active"`
	ModelSuccess   uint64               `json:"modelSuccess"`
	Failed         uint64               `json:"failed"`
	Canceled       uint64               `json:"canceled"`
	Deferred       uint64               `json:"deferred"`
	Overflow       uint64               `json:"overflow"`
	LatestSuccess  *LiveAnalysisOutcome `json:"latestSuccess,omitempty"`
	LatestFailure  *LiveAnalysisOutcome `json:"latestFailure,omitempty"`
	LatestDeferred *LiveAnalysisOutcome `json:"latestDeferred,omitempty"`
}

type analysisWork struct {
	mu     sync.Mutex
	owners map[string]string
	live   map[string]LiveAnalysisEntry
	stale  map[string]struct{}
	status LiveAnalysisStatus
}

func (w *analysisWork) claim(event TransmissionEvent, owner string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.owners[event.ID] != "" {
		return false
	}
	if owner == "live" {
		if len(w.live) >= maxLiveAnalysis {
			w.status.Overflow++
			return false
		}
		if w.live == nil {
			w.live = make(map[string]LiveAnalysisEntry)
		}
		w.live[event.ID] = LiveAnalysisEntry{EventID: event.ID, FrequencyHz: event.FrequencyHz, Stage: "starting", StartedAt: time.Now().UTC()}
	}
	if w.owners == nil {
		w.owners = make(map[string]string)
	}
	w.owners[event.ID] = owner
	return true
}

func (r *Runtime) pendingStoredAnalysis(jobID string) []TransmissionEvent {
	pending := r.Events.PendingAnalysis(0, jobID)
	w := &r.analysisWork
	w.mu.Lock()
	defer w.mu.Unlock()
	available := pending[:0]
	for _, event := range pending {
		if w.owners[event.ID] == "" {
			available = append(available, event)
		}
	}
	return available
}

func (w *analysisWork) stage(id, stage, target string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if current, ok := w.live[id]; ok {
		current.Stage, current.Target = stage, target
		w.live[id] = current
	}
}

func (w *analysisWork) finishLive(id, outcome, note string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	entry, ok := w.live[id]
	if !ok {
		return
	}
	delete(w.live, id)
	result := &LiveAnalysisOutcome{LiveAnalysisEntry: entry, At: time.Now().UTC(), Note: truncateText(note, 240)}
	switch outcome {
	case "success":
		w.status.ModelSuccess++
		w.status.LatestSuccess = result
	case "failed":
		w.status.Failed++
		w.status.LatestFailure = result
	case "canceled":
		w.status.Canceled++
	case "deferred":
		w.status.Deferred++
		w.status.LatestDeferred = result
	}
}

func (w *analysisWork) snapshot() LiveAnalysisStatus {
	w.mu.Lock()
	defer w.mu.Unlock()
	status := w.status
	status.Active = make([]LiveAnalysisEntry, 0, len(w.live))
	for _, entry := range w.live {
		status.Active = append(status.Active, entry)
	}
	sort.Slice(status.Active, func(i, j int) bool { return status.Active[i].StartedAt.Before(status.Active[j].StartedAt) })
	return status
}

// The owner is held until the final status commit. A storage error can leave
// a durable running row behind. Remember only such IDs and reconcile them
// without scanning the entire event journal on every poll.
func (r *Runtime) releaseAnalysis(id string) {
	current, exists := r.Events.Get(id)
	w := &r.analysisWork
	w.mu.Lock()
	defer w.mu.Unlock()
	if exists && current.AnalysisStatus == "running" {
		if w.stale == nil {
			w.stale = make(map[string]struct{})
		}
		w.stale[id] = struct{}{}
	} else {
		delete(w.stale, id)
	}
	delete(w.owners, id)
}

func (r *Runtime) reconcileOrphanedAnalysis() {
	w := &r.analysisWork
	w.mu.Lock()
	ids := make([]string, 0, len(w.stale))
	for id := range w.stale {
		ids = append(ids, id)
	}
	w.mu.Unlock()
	for _, id := range ids {
		if !w.claim(TransmissionEvent{ID: id}, "recovery") {
			continue
		}
		current, ok := r.Events.Get(id)
		if ok && current.AnalysisStatus == "running" {
			state := "pending"
			if r.deepQueue.hasLiveJob(id) {
				state = waitingForModel
			}
			if err := r.Events.UpdateAnalysisStatus(id, state, "Interrupted; input preserved"); err != nil && !errors.Is(err, ErrNotFound) {
				r.setRuntimeError("Analysis recovery: " + err.Error())
			}
		}
		r.releaseAnalysis(id)
	}
}

// When all live slots were occupied, saved channel evidence is still pending.
// Drain one station list at a time through the existing single-owner worker.
// Only select jobs that explicitly requested automatic live analysis.
func (r *Runtime) resumeStationAnalysis() {
	if !r.nativeMapperEnabled {
		return
	}
	r.analysisMu.Lock()
	busy := r.analysisRunning
	r.analysisMu.Unlock()
	if busy {
		return
	}
	jobs := make(map[string]bool)
	for _, job := range r.mapper.Jobs() {
		if len(job.Config.Ranges) > 0 && job.Config.AnalysisPolicy == "live" {
			jobs[job.ID] = true
		}
	}
	if len(jobs) == 0 {
		return
	}
	pending := r.pendingStoredAnalysis("")
	for i := len(pending) - 1; i >= 0; i-- {
		event := pending[i]
		if jobs[event.MapperJobID] && event.AnalysisPolicy == "live" {
			_, _ = r.StartDeferredAnalysis(event.MapperJobID, 1)
			return
		}
	}
}
