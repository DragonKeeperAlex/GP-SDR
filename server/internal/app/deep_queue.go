package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type DeepAnalysisJob struct {
	CompletesLive bool                `json:"completesLive,omitempty"`
	ResultApplied bool                `json:"resultApplied,omitempty"`
	ID            string              `json:"id"`
	Event         TransmissionEvent   `json:"event"`
	Fingerprint   string              `json:"fingerprint"`
	Status        string              `json:"status"`
	Attempts      int                 `json:"attempts"`
	NextAttemptAt *time.Time          `json:"nextAttemptAt,omitempty"`
	LastError     string              `json:"lastError,omitempty"`
	CreatedAt     time.Time           `json:"createdAt"`
	UpdatedAt     time.Time           `json:"updatedAt"`
	Result        *SignalIntelligence `json:"result,omitempty"`
}

type DeepAnalysisQueue struct {
	processMu sync.Mutex
	loadError error
	mu        sync.Mutex
	path      string
	jobs      []DeepAnalysisJob
	analyzer  *LocalAIAnalyzer
}

func NewDeepAnalysisQueue(dataDirectory string, analyzer *LocalAIAnalyzer) *DeepAnalysisQueue {
	if analyzer != nil {
		// Home-server stalls must not occupy the Pi first-pass semaphore.
		analyzer = &LocalAIAnalyzer{client: analyzer.client, semaphore: analyzer.semaphore, remoteSemaphore: analyzer.remoteSemaphore, learning: analyzer.learning, profiles: analyzer.profiles}
	}
	q := &DeepAnalysisQueue{path: filepath.Join(dataDirectory, "Data", "deep-analysis-queue.json"), analyzer: analyzer}
	if data, err := os.ReadFile(q.path); err == nil {
		q.loadError = json.Unmarshal(data, &q.jobs)
	} else if !errors.Is(err, os.ErrNotExist) {
		q.loadError = err
	}
	if q.loadError != nil {
		q.jobs = nil
	}
	if q.loadError == nil {
		for i := range q.jobs {
			if q.jobs[i].Status == "running" {
				q.jobs[i].Status = "retry"
				q.jobs[i].LastError = "Interrupted; queued after restart"
				q.jobs[i].NextAttemptAt = nil
			}
		}
	}
	return q
}

func (q *DeepAnalysisQueue) Enqueue(event TransmissionEvent) (DeepAnalysisJob, bool, error) {
	return q.enqueue(event, false)
}

func (q *DeepAnalysisQueue) enqueue(event TransmissionEvent, completesLive bool) (DeepAnalysisJob, bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.loadError != nil {
		return DeepAnalysisJob{}, false, q.loadError
	}
	fingerprint := event.ID
	for index, job := range q.jobs {
		if job.Fingerprint != fingerprint || job.Status == "discarded" {
			continue
		}
		if completesLive && !job.CompletesLive {
			q.jobs[index].CompletesLive = true
			if err := q.saveLocked(); err != nil {
				q.jobs[index] = job
				return DeepAnalysisJob{}, false, err
			}
		}
		return q.jobs[index], false, nil
	}
	previous := append([]DeepAnalysisJob(nil), q.jobs...)
	if len(q.jobs) >= 1000 {
		if !q.processMu.TryLock() {
			return DeepAnalysisJob{}, false, errors.New("deep-analysis queue is full and processing; try again later")
		}
		retained := make([]DeepAnalysisJob, 0, len(q.jobs))
		for _, job := range q.jobs {
			if (job.Status != "complete" || !job.ResultApplied) && job.Status != "discarded" {
				retained = append(retained, job)
			}
		}
		q.jobs = retained
		q.processMu.Unlock()
		if len(q.jobs) >= 1000 {
			q.jobs = previous
			return DeepAnalysisJob{}, false, errors.New("deep-analysis queue is full; resolve or discard failed jobs")
		}
	}

	now := time.Now().UTC()
	job := DeepAnalysisJob{ID: NewID(), Event: event, CompletesLive: completesLive, Fingerprint: fingerprint, Status: "pending", CreatedAt: now, UpdatedAt: now}
	q.jobs = append(q.jobs, job)
	if err := q.saveLocked(); err != nil {
		q.jobs = previous
		return DeepAnalysisJob{}, false, err
	}
	return job, true, nil
}

func (q *DeepAnalysisQueue) List() []DeepAnalysisJob {
	q.mu.Lock()
	defer q.mu.Unlock()
	// Keep the API contract array-shaped when no jobs have been queued.  A
	// JSON null response forces every UI client to special-case an otherwise
	// ordinary empty collection.
	return append([]DeepAnalysisJob{}, q.jobs...)
}

func (q *DeepAnalysisQueue) hasLiveJob(eventID string) bool {
	if q == nil {
		return false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, job := range q.jobs {
		if job.Event.ID == eventID && job.CompletesLive && job.Status != "discarded" && !job.ResultApplied {
			return true
		}
	}
	return false
}

func (q *DeepAnalysisQueue) Process(ctx context.Context, config LocalAIConfig, limit int) []DeepAnalysisJob {
	return q.process(ctx, config, limit, func(DeepAnalysisJob) bool { return true }, func(DeepAnalysisJob) *SignalIntelligence { return nil })
}

func (q *DeepAnalysisQueue) process(ctx context.Context, config LocalAIConfig, limit int, admit func(DeepAnalysisJob) bool, existing func(DeepAnalysisJob) *SignalIntelligence) []DeepAnalysisJob {
	if config.ComputeMode == "off" || (!config.Enabled && !config.RemoteEnabled) || q.analyzer == nil {
		return q.List()
	}
	if config.ComputeMode == "" && validateLocalAIEndpoint(config.RemoteEndpoint) != nil {
		return nil
	}
	if q.loadError != nil || !q.processMu.TryLock() {
		return q.List()
	}
	defer q.processMu.Unlock()
	if limit <= 0 || limit > 8 {
		limit = 1
	}
	q.mu.Lock()
	total := len(q.jobs)
	q.mu.Unlock()
	attempted := 0
	for index := 0; index < total && attempted < limit && ctx.Err() == nil; index++ {
		q.mu.Lock()
		job := q.jobs[index]
		due := (job.Status == "pending" || job.Status == "retry") &&
			(job.NextAttemptAt == nil || !time.Now().Before(*job.NextAttemptAt))
		if !due || !admit(job) {
			q.mu.Unlock()
			continue
		}
		q.jobs[index].Status = "running"
		q.jobs[index].Attempts++
		if err := q.saveLocked(); err != nil {
			q.jobs[index] = job
			q.mu.Unlock()
			return q.List()
		}
		q.mu.Unlock()
		attempted++
		var result SignalIntelligence
		var err error
		if job.Result != nil {
			result = *job.Result
		} else if applied := existing(job); applied != nil {
			result = *applied
		} else {
			result, err = q.analyzer.analyzePreferred(ctx, job.Event, normalizeLocalAIConfig(config))
		}
		q.mu.Lock()
		if q.jobs[index].Status == "discarded" {
			q.mu.Unlock()
			continue
		}
		q.jobs[index].NextAttemptAt = nil
		if err != nil {
			q.jobs[index].Status = "retry"
			q.jobs[index].LastError = truncateText(err.Error(), 1000)
			next := time.Now().Add(time.Duration(min(q.jobs[index].Attempts, 10)) * 30 * time.Second)
			q.jobs[index].NextAttemptAt = &next
		} else {
			q.jobs[index].Status = "complete"
			q.jobs[index].Result = &result
			q.jobs[index].LastError = ""
		}
		q.jobs[index].UpdatedAt = time.Now().UTC()
		if err := q.saveLocked(); err != nil {
			q.jobs[index].Status = "retry"
			q.jobs[index].LastError = "Could not persist deep analysis: " + err.Error()
			q.mu.Unlock()
			return q.List()
		}
		q.mu.Unlock()
	}
	return q.List()
}

func (q *DeepAnalysisQueue) Discard(id string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i := range q.jobs {
		if q.jobs[i].ID == id {
			previous := q.jobs[i]
			q.jobs[i].Status = "discarded"
			q.jobs[i].UpdatedAt = time.Now().UTC()
			if err := q.saveLocked(); err != nil {
				q.jobs[i] = previous
				return err
			}
			return nil
		}
	}
	return errors.New("deep-analysis job not found")
}

func (q *DeepAnalysisQueue) saveLocked() error {
	data, err := json.MarshalIndent(q.jobs, "", "  ")
	if err != nil {
		return err
	}
	return writeBytesAtomic(q.path, append(data, '\n'))
}

func (q *DeepAnalysisQueue) markApplied(id string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i := range q.jobs {
		if q.jobs[i].ID == id {
			previous := q.jobs[i]
			q.jobs[i].ResultApplied = true
			if err := q.saveLocked(); err != nil {
				q.jobs[i] = previous
				return err
			}
			return nil
		}
	}
	return errors.New("deep-analysis job not found")
}

type DeepAnalysisQueueSummary struct {
	Pending   int    `json:"pending"`
	Running   int    `json:"running"`
	Retry     int    `json:"retry"`
	Complete  int    `json:"complete"`
	Applied   int    `json:"applied"`
	LastError string `json:"lastError,omitempty"`
}

func (q *DeepAnalysisQueue) summary() *DeepAnalysisQueueSummary {
	if q == nil {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	result := &DeepAnalysisQueueSummary{}
	if q.loadError != nil {
		result.LastError = q.loadError.Error()
	}
	var last time.Time
	for _, job := range q.jobs {
		switch job.Status {
		case "pending":
			result.Pending++
		case "running":
			result.Running++
		case "retry":
			result.Retry++
			if job.UpdatedAt.After(last) {
				last = job.UpdatedAt
				result.LastError = job.LastError
			}
		case "complete":
			result.Complete++
			if job.ResultApplied {
				result.Applied++
			}
		}
	}
	return result
}
