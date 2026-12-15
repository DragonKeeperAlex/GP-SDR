package app

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

type mapperRecordCache struct {
	checks, hits                   int
	revision                       uint64
	frequency, recent, legacy      []MapperFrequencyRecord
	verified, analyzed, candidates int
	types                          []string
}

func mapperRecordAnalyzed(record MapperFrequencyRecord) bool {
	return strings.TrimSpace(record.AnalysisSummary) != "" || record.ModelSuggestion != nil
}

func cloneMapperRecord(r MapperFrequencyRecord) MapperFrequencyRecord {
	r.Callsigns = append([]string(nil), r.Callsigns...)
	r.AnalysisEvidence = append([]string(nil), r.AnalysisEvidence...)
	r.JobIDs = append([]string(nil), r.JobIDs...)
	r.DeviceIDs = append([]string(nil), r.DeviceIDs...)
	if r.Location != nil {
		v := *r.Location
		r.Location = &v
	}
	if r.ReferenceDistanceMiles != nil {
		v := *r.ReferenceDistanceMiles
		r.ReferenceDistanceMiles = &v
	}
	return r
}
func (m *MapperManager) recordCacheLocked() *mapperRecordCache {
	if m.recordCache != nil && m.recordCache.revision == m.recordsRevision {
		return m.recordCache
	}
	c := &mapperRecordCache{revision: m.recordsRevision}
	types := map[string]bool{}
	for key, r := range m.records {
		r = cloneMapperRecord(r)
		r.ID = key
		if r.ScopeVersion == 0 {
			r.ScopeVersion = 1
		}
		c.frequency = append(c.frequency, r)
		c.checks += r.Checks
		c.hits += r.Hits
		if mapperRecordFullyIdentified(r) {
			c.verified++
		}
		if mapperRecordAnalyzed(r) {
			c.analyzed++
		}
		if r.Name != "" || r.ProtocolName != "" || r.CandidateDecoder != "" {
			c.candidates++
		}
		if t := firstNonEmpty(r.ProtocolName, r.Modulation); t != "" {
			types[t] = true
		}
	}
	sort.Slice(c.frequency, func(i, j int) bool {
		a, b := c.frequency[i], c.frequency[j]
		if a.FrequencyHz == b.FrequencyHz {
			return a.ID < b.ID
		}
		return a.FrequencyHz < b.FrequencyHz
	})
	c.recent = append([]MapperFrequencyRecord(nil), c.frequency...)
	sort.Slice(c.recent, func(i, j int) bool {
		a, b := c.recent[i], c.recent[j]
		if a.LastSeen.Equal(b.LastSeen) {
			return a.ID < b.ID
		}
		return a.LastSeen.After(b.LastSeen)
	})
	c.legacy = append([]MapperFrequencyRecord(nil), c.recent...)
	sort.SliceStable(c.legacy, func(i, j int) bool {
		a, b := c.legacy[i], c.legacy[j]
		av, bv := mapperRecordFullyIdentified(a), mapperRecordFullyIdentified(b)
		if av != bv {
			return av
		}
		if (a.Hits > 0) != (b.Hits > 0) {
			return a.Hits > 0
		}
		return mapperRecordAnalyzed(a) && !mapperRecordAnalyzed(b)
	})
	c.legacy = c.legacy[:min(5000, len(c.legacy))]
	for t := range types {
		c.types = append(c.types, t)
	}
	sort.Strings(c.types)
	m.recordCache = c
	return c
}
func (m *MapperManager) RecordSnapshot() []MapperFrequencyRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]MapperFrequencyRecord(nil), m.recordCacheLocked().frequency...)
}

type MapperRecordQuery struct {
	All                                        bool
	Search, State, JobID, DeviceID, Type, Sort string
	Repeated                                   bool
	Offset, Limit                              int
	Revision                                   uint64
}
type MapperRecordPage struct {
	Records    []MapperFrequencyRecord `json:"records"`
	Total      int                     `json:"total"`
	Matched    int                     `json:"matched"`
	Offset     int                     `json:"offset"`
	NextOffset *int                    `json:"nextOffset,omitempty"`
	Revision   uint64                  `json:"revision"`
	Types      []string                `json:"types"`
}

func (m *MapperManager) QueryRecords(q MapperRecordQuery) (MapperRecordPage, error) {
	m.mu.Lock()
	c := m.recordCacheLocked()
	m.mu.Unlock()
	page := MapperRecordPage{Total: len(c.frequency), Revision: c.revision, Types: c.types, Records: []MapperFrequencyRecord{}}
	if q.Revision != 0 && q.Revision != c.revision {
		return page, fmt.Errorf("results changed; restart paging from the first page")
	}
	if q.Limit <= 0 {
		q.Limit = 100
	}
	if q.Limit > 500 {
		q.Limit = 500
	}
	if q.Offset < 0 {
		q.Offset = 0
	}
	page.Offset = q.Offset
	source := c.recent
	if q.Sort == "frequency" || q.Sort == "frequency-desc" {
		source = c.frequency
	}
	if strings.TrimSpace(q.Search) == "" && q.State == "" && q.JobID == "" && q.DeviceID == "" && q.Type == "" && !q.Repeated && (q.Sort == "" || q.Sort == "recent" || q.Sort == "frequency" || q.Sort == "frequency-desc") {
		page.Matched = len(source)
		start := min(q.Offset, len(source))
		end := min(start+q.Limit, len(source))
		if q.All {
			start = 0
			end = len(source)
		}
		if q.Sort == "frequency-desc" {
			for i := start; i < end; i++ {
				page.Records = append(page.Records, source[len(source)-1-i])
			}
		} else {
			page.Records = source[start:end]
		}
		if end < len(source) {
			page.NextOffset = &end
		}
		return page, nil
	}
	contains := func(a []string, s string) bool {
		for _, v := range a {
			if v == s {
				return true
			}
		}
		return false
	}
	needle := strings.ToLower(strings.TrimSpace(q.Search))
	now := time.Now()
	matched := []MapperFrequencyRecord{}
	for _, r := range source {
		if q.JobID != "" && !mapperAnyJob(r.JobIDs, q.JobID) || q.DeviceID != "" && !contains(r.DeviceIDs, q.DeviceID) || q.Type != "" && firstNonEmpty(r.ProtocolName, r.Modulation) != q.Type || q.Repeated && r.Hits <= 1 {
			continue
		}
		if needle != "" {
			hay := strings.ToLower(fmt.Sprintf("%.0f %.6f %s %s %s %s %s %s %s %s %s %v", r.FrequencyHz, r.FrequencyHz/1e6, r.Name+" "+r.SignalHint, r.ProtocolName, r.Modulation, r.IdentificationSource, r.VerificationReason, r.CandidateDecoder, r.DetectionEvidence, r.AnalysisSummary, r.LastTranscript, r.Callsigns))
			if !strings.Contains(hay, needle) {
				continue
			}
		}

		identified := r.Name != "" || r.ProtocolName != "" || r.IdentificationSource != ""
		if (q.State == "hits" || q.State == "heard-unknown") && r.Hits == 0 {
			continue
		}
		switch q.State {
		case "verified":
			if !mapperRecordFullyIdentified(r) {
				continue
			}
		case "identified":
			if !identified {
				continue
			}
		case "unidentified", "heard-unknown":
			if identified {
				continue
			}
		case "decoded":
			if r.DetectionStatus != "confirmed" || !r.IdentificationVerified {
				continue
			}
		case "transcribed":
			if r.LastTranscript == "" {
				continue
			}
		case "callsign":
			if len(r.Callsigns) == 0 {
				continue
			}
		case "recent":
			if r.LastSeen.IsZero() || now.Sub(r.LastSeen) > time.Hour {
				continue
			}
		case "frequent":
			if r.Hits < 10 {
				continue
			}
		case "repeat":
			if r.Hits <= 1 {
				continue
			}
		case "oneoff":
			if r.Hits != 1 {
				continue
			}
		}
		matched = append(matched, r)
	}
	if q.Sort != "" && q.Sort != "recent" && q.Sort != "frequency" {
		sort.SliceStable(matched, func(i, j int) bool {
			a, b := matched[i], matched[j]
			switch q.Sort {
			case "frequency-desc":
				return a.FrequencyHz > b.FrequencyHz
			case "hits":
				return a.Hits > b.Hits
			case "checks":
				return a.Checks > b.Checks
			case "occupancy":
				return a.Occupancy > b.Occupancy
			case "strongest":
				return a.StrongestDBFS > b.StrongestDBFS
			case "snr":
				return a.StrongestDBFS-a.NoiseDBFS > b.StrongestDBFS-b.NoiseDBFS
			case "confidence":
				return a.Confidence > b.Confidence
			case "receivers":
				return len(a.DeviceIDs) > len(b.DeviceIDs)
			case "first-seen":
				return a.FirstSeen.Before(b.FirstSeen)
			case "identity":
				return strings.ToLower(firstNonEmpty(a.Name, a.ProtocolName, a.Modulation)) < strings.ToLower(firstNonEmpty(b.Name, b.ProtocolName, b.Modulation))
			}
			return false
		})
	}
	page.Matched = len(matched)
	start := min(q.Offset, len(matched))
	end := min(start+q.Limit, len(matched))
	if q.All {
		start = 0
		end = len(matched)
	}
	page.Records = matched[start:end]
	if end < len(matched) {
		page.NextOffset = &end
	}
	return page, nil
}

func mapperAnyJob(ids []string, query string) bool {
	for _, q := range strings.Split(query, ",") {
		for _, id := range ids {
			if id == q {
				return true
			}
		}
	}
	return false
}
