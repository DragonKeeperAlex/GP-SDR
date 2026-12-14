package app

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const maximumProfileNameCharacters = 160

var (
	ErrNotFound = errors.New("requested item was not found")
	ErrBuiltIn  = errors.New("built-in profiles cannot be replaced; duplicate the profile first")
)

type ProfileStore struct {
	mu       sync.RWMutex
	dir      string
	profiles map[string]ScanProfile
}

func NewProfileStore(dir string) (*ProfileStore, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	store := &ProfileStore{dir: dir, profiles: make(map[string]ScanProfile)}
	for _, profile := range builtInProfiles() {
		store.profiles[profile.ID] = profile
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		var profile ScanProfile
		if json.Unmarshal(data, &profile) == nil && validateProfile(profile) == nil {
			store.profiles[profile.ID] = normalizeProfile(profile)
		}
	}
	return store, nil
}

func (s *ProfileStore) All() []ScanProfile {
	s.mu.RLock()
	defer s.mu.RUnlock()
	items := make([]ScanProfile, 0, len(s.profiles))
	for _, profile := range s.profiles {
		items = append(items, profile)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].BuiltIn != items[j].BuiltIn {
			return items[i].BuiltIn
		}
		return strings.ToLower(items[i].Name) < strings.ToLower(items[j].Name)
	})
	return items
}

func (s *ProfileStore) Get(id string) (ScanProfile, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	profile, ok := s.profiles[id]
	return profile, ok
}

func (s *ProfileStore) ReplaceSyncedProfiles(profiles []ScanProfile) error {
	for _, profile := range profiles {
		if !strings.HasPrefix(profile.ID, "sheet-") || !profile.BuiltIn {
			return errors.New("synced range profiles need a sheet ID and built-in flag")
		}
		if err := validateProfile(profile); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range s.profiles {
		if strings.HasPrefix(id, "sheet-") {
			delete(s.profiles, id)
		}
	}
	for _, profile := range profiles {
		s.profiles[profile.ID] = normalizeProfile(profile)
	}
	return nil
}

func (s *ProfileStore) Save(profile ScanProfile) (ScanProfile, error) {
	profile.ImportReport = nil
	var repairErr error
	profile, repairErr = repairImportedIdentifiers(profile, false)
	if repairErr != nil {
		return ScanProfile{}, repairErr
	}
	if err := validateProfile(profile); err != nil {
		return ScanProfile{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.profiles[profile.ID]; ok && existing.BuiltIn {
		return ScanProfile{}, ErrBuiltIn
	}
	if !safeInternalID(profile.ID) {
		if _, legacy := s.profiles[profile.ID]; !legacy {
			return ScanProfile{}, errors.New("new profile IDs must use letters, digits, dots, underscores or hyphens")
		}
	}
	profile = normalizeProfile(profile)
	profile.BuiltIn = false
	if err := s.persist(profile); err != nil {
		return ScanProfile{}, err
	}
	s.profiles[profile.ID] = profile
	return profile, nil
}

func (s *ProfileStore) Import(data []byte) (ScanProfile, error) {
	if len(data) > 1_000_000 {
		return ScanProfile{}, errors.New("profile is larger than 1 MB")
	}
	var profile ScanProfile
	if err := json.Unmarshal(data, &profile); err != nil {
		return ScanProfile{}, errors.New("not a valid GP-SDR profile")
	}
	if profile.ID != "" {
		if err := validateProfileID(profile.ID); err != nil {
			return ScanProfile{}, err
		}
	}
	var repairErr error
	profile, repairErr = repairImportedIdentifiers(profile, true)
	if repairErr != nil {
		return ScanProfile{}, repairErr
	}
	if err := validateProfile(profile); err != nil {
		return ScanProfile{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.profiles[profile.ID]; exists || profile.BuiltIn {
		profile.ID = NewID()
	}
	profile = normalizeProfile(profile)
	profile.BuiltIn = false
	if err := s.persist(profile); err != nil {
		return ScanProfile{}, err
	}
	s.profiles[profile.ID] = profile
	return profile, nil
}

func (s *ProfileStore) Duplicate(id string) (ScanProfile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	profile, ok := s.profiles[id]
	if !ok {
		return ScanProfile{}, ErrNotFound
	}
	name := []rune(profile.Name)
	if len(name) > maximumProfileNameCharacters-5 {
		name = name[:maximumProfileNameCharacters-5]
	}
	profile.ID, profile.Name, profile.BuiltIn = NewID(), string(name)+" Copy", false
	if err := s.persist(profile); err != nil {
		return ScanProfile{}, err
	}
	s.profiles[profile.ID] = profile
	return profile, nil
}

func (s *ProfileStore) Export(id string) ([]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	profile, ok := s.profiles[id]
	if !ok {
		return nil, ErrNotFound
	}
	return json.MarshalIndent(profile, "", "  ")
}

func (s *ProfileStore) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	profile, ok := s.profiles[id]
	if !ok {
		return ErrNotFound
	}
	if profile.BuiltIn {
		return ErrBuiltIn
	}
	if err := os.Remove(filepath.Join(s.dir, id+".json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	delete(s.profiles, id)
	return nil
}

func (s *ProfileStore) persist(profile ScanProfile) error {
	profile.ImportReport = nil
	if err := validateProfileID(profile.ID); err != nil {
		return err
	}
	data, err := json.MarshalIndent(profile, "", "  ")
	if err != nil {
		return err
	}
	temporary := filepath.Join(s.dir, profile.ID+".tmp")
	if err := os.WriteFile(temporary, data, 0o644); err != nil {
		return err
	}
	return os.Rename(temporary, filepath.Join(s.dir, profile.ID+".json"))
}

func validateProfile(profile ScanProfile) error {
	if profile.ID != "" {
		if err := validateProfileID(profile.ID); err != nil {
			return err
		}
	}
	if profile.SchemaVersion != 1 {
		return fmt.Errorf("unsupported profile version %d", profile.SchemaVersion)
	}
	if strings.TrimSpace(profile.Name) == "" || utf8.RuneCountInString(profile.Name) > maximumProfileNameCharacters {
		return fmt.Errorf("profile name is required and must be %d characters or fewer", maximumProfileNameCharacters)
	}
	if len(profile.Ranges) > 100 || len(profile.Channels) > 5000 || len(profile.P25Systems) > 20 {
		return errors.New("profile contains too many ranges or channels")
	}
	if rate := profile.Settings.P25SampleRateHz; rate != 0 {
		_, rtlRate := rtlSDRSampleRateName(rate)
		if !rtlRate && !isHackRFSampleRate(rate) {
			return fmt.Errorf("unsupported P25 capture rate %d", rate)
		}
	}
	if len(profile.Settings.P25Receivers) > 32 {
		return errors.New("too many P25 receiver settings")
	}
	for id, settings := range profile.Settings.P25Receivers {
		if strings.TrimSpace(id) == "" {
			return errors.New("P25 receiver identity is required")
		}
		if err := validateP25ReceiverSettings(settings); err != nil {
			return fmt.Errorf("P25 receiver %s: %w", id, err)
		}
	}
	if area := profile.ReferenceArea; area != nil {
		if !strings.EqualFold(strings.TrimSpace(area.Provider), "RadioReference") || area.Latitude < -90 || area.Latitude > 90 || area.Longitude < -180 || area.Longitude > 180 || area.RadiusMiles < 1 || area.RadiusMiles > 100 {
			return errors.New("profile reference area is invalid")
		}
	}
	for _, item := range profile.Ranges {
		if item.StartHz < 0 || item.EndHz <= item.StartHz || item.StepHz <= 0 || item.DwellMilliseconds < 20 {
			return fmt.Errorf("invalid values in range %q", item.Name)
		}
	}
	for _, item := range profile.Channels {
		if item.FrequencyHz <= 0 || item.BandwidthHz <= 0 {
			return fmt.Errorf("invalid values in channel %q", item.Name)
		}
	}
	for _, system := range profile.P25Systems {
		if strings.TrimSpace(system.Name) == "" || len(system.ControlChannelsHz) == 0 || len(system.ControlChannelsHz) > 32 {
			return fmt.Errorf("P25 system %q needs a name and at least one control channel", system.Name)
		}
		if len(system.Talkgroups) > 20_000 {
			return fmt.Errorf("P25 system %q has too many talkgroups", system.Name)
		}
		seenTalkgroups := make(map[int]bool, len(system.Talkgroups))
		for _, talkgroup := range system.Talkgroups {
			if talkgroup.ID < 1 || talkgroup.ID > 65535 {
				return fmt.Errorf("P25 system %q has an invalid talkgroup ID %d", system.Name, talkgroup.ID)
			}
			if seenTalkgroups[talkgroup.ID] {
				return fmt.Errorf("P25 system %q contains duplicate talkgroup ID %d", system.Name, talkgroup.ID)
			}
			seenTalkgroups[talkgroup.ID] = true
		}
		for _, frequency := range system.ControlChannelsHz {
			if frequency <= 0 {
				return fmt.Errorf("P25 system %q has an invalid control channel", system.Name)
			}
		}
	}
	return nil
}

func validateProfileID(id string) error {
	if id == "" || id == "." || id == ".." || len(id) > 200 || strings.ContainsAny(id, "/\\\x00") || filepath.IsAbs(id) {
		return errors.New("profile ID must be a safe filename, not a path")
	}
	return nil
}

type EventStore struct {
	mu          sync.RWMutex
	path        string
	events      []TransmissionEvent
	signals     map[string]SignalSummary
	searchIndex map[string]map[string]struct{}
	positions   map[string]int
	eventTokens map[string][]string
}

func NewEventStore(dir string) (*EventStore, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	store := &EventStore{path: filepath.Join(dir, "events.jsonl"), signals: make(map[string]SignalSummary), searchIndex: make(map[string]map[string]struct{})}
	if err := repairTornEventTail(store.path); err != nil {
		return nil, err
	}
	file, err := os.Open(store.path)
	if errors.Is(err, os.ErrNotExist) {
		if err = os.WriteFile(store.path, nil, 0o644); err != nil {
			return nil, err
		}
		store.positions = make(map[string]int)
		return store, nil
	}
	if err != nil {
		return nil, err
	}
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 2*1024*1024)
	removedLegacyEvents := 0
	for scanner.Scan() {
		var event TransmissionEvent
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			file.Close()
			return nil, fmt.Errorf("invalid event history row (original preserved): %w", err)
		} else {
			if isLegacyMapperFalsePositive(event) {
				removedLegacyEvents++
				continue
			}
			store.events = append(store.events, event)
			store.aggregate(event)
		}
	}
	scanErr := scanner.Err()
	closeErr := file.Close()
	if scanErr != nil {
		return nil, scanErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	store.rebuildSearchIndexLocked()
	if removedLegacyEvents > 0 {
		if err := writeEventFile(store.path, store.events); err != nil {
			return nil, err
		}
	}
	if err := store.loadUpdates(); err != nil {
		return nil, err
	}
	store.positions = make(map[string]int, len(store.events))
	store.signals = make(map[string]SignalSummary)
	for index, event := range store.events {
		if event.Analysis != nil && isModelSuggestion(*event.Analysis) {
			if event.ModelSuggestion == nil {
				event.ModelSuggestion = event.Analysis
			}
			event.Analysis = nil
			store.events[index] = event
		}
		store.positions[event.ID] = index
		store.aggregate(event)
	}
	store.rebuildSearchIndexLocked()
	return store, nil
}

func isLegacyMapperFalsePositive(event TransmissionEvent) bool {
	return event.NoiseDBFS == 0 && event.DurationSeconds == .2 && event.Label != nil && *event.Label == "Mapper discovery" && event.Confidence == .72
}

func writeEventFile(path string, events []TransmissionEvent) error {
	temporary := path + ".tmp"
	file, err := os.OpenFile(temporary, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(file)
	for _, event := range events {
		if err := encoder.Encode(event); err != nil {
			_ = file.Close()
			_ = os.Remove(temporary)
			return err
		}
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(temporary)
		return err
	}
	return os.Rename(temporary, path)
}

func (s *EventStore) Append(event TransmissionEvent) error {
	messages, err := s.persistDecoderArtifacts(event.ID, event.DecoderMessages)
	if err != nil {
		return err
	}
	event.DecoderMessages = messages
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	file, err := os.OpenFile(s.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(append(data, '\n'))
	if writeErr == nil {
		writeErr = file.Sync()
	}
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	if s.positions == nil {
		s.positions = make(map[string]int)
	}
	s.positions[event.ID] = len(s.events)
	s.events = append(s.events, event)
	s.indexEventLocked(event)
	s.aggregate(event)
	return nil
}

func (s *EventStore) latestMapperClip(hz float64, record, job string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := len(s.events) - 1; i >= 0; i-- {
		e := &s.events[i]
		if e.MapperJobID == "" || e.FrequencyHz != hz || e.AudioPath == nil || *e.AudioPath == "" {
			continue
		}
		if (record == "" || e.MapperRecordKey == record) && (job == "" || e.MapperJobID == job) {
			return e.ID
		}
	}
	return ""
}

func (s *EventStore) Recent(limit int) []TransmissionEvent {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if limit < 1 {
		limit = 1
	}
	if limit > 2000 {
		limit = 2000
	}
	if limit > len(s.events) {
		limit = len(s.events)
	}
	items := make([]TransmissionEvent, limit)
	for i := 0; i < limit; i++ {
		items[i] = s.events[len(s.events)-1-i]
	}
	return items
}

// Search uses an in-memory token index so transcript, callsign, label, system,
// protocol and frequency searches remain responsive as the journal grows.
func (s *EventStore) Search(query string, limit int) []TransmissionEvent {
	terms := searchTokens(query)
	if len(terms) == 0 {
		return s.Recent(limit)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if limit < 1 {
		limit = 1
	}
	if limit > 2000 {
		limit = 2000
	}
	var matches map[string]struct{}
	for _, term := range terms {
		termMatches := make(map[string]struct{})
		for token, ids := range s.searchIndex {
			if token != term && !strings.HasPrefix(token, term) {
				continue
			}
			for id := range ids {
				termMatches[id] = struct{}{}
			}
		}
		if matches == nil {
			matches = termMatches
			continue
		}
		for id := range matches {
			if _, ok := termMatches[id]; !ok {
				delete(matches, id)
			}
		}
	}
	result := make([]TransmissionEvent, 0, minInt(limit, len(matches)))
	for index := len(s.events) - 1; index >= 0 && len(result) < limit; index-- {
		if _, ok := matches[s.events[index].ID]; ok {
			result = append(result, s.events[index])
		}
	}
	return result
}

func (s *EventStore) Get(id string) (TransmissionEvent, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if index, ok := s.positions[id]; ok {
		return s.events[index], true
	}
	if s.positions == nil {
		for index := len(s.events) - 1; index >= 0; index-- {
			if s.events[index].ID == id {
				return s.events[index], true
			}
		}
	}
	return TransmissionEvent{}, false
}

func (s *EventStore) UpdateTranscript(id, transcript string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	found := false
	updatedIndex := -1
	var updated TransmissionEvent
	for _, index := range s.eventIndicesLocked(id) {
		event := s.events[index]
		if event.ID == id {
			event.Transcript = ptr(transcript)
			callsigns := ExtractCallsigns(transcript)
			event.Callsigns = mergeUniqueStrings(event.Callsigns, callsigns)
			if event.Analysis != nil {
				copy := *event.Analysis
				event.Analysis = &copy
				event.Analysis.Callsigns = mergeUniqueStrings(event.Analysis.Callsigns, callsigns)
			}
			updated = event
			updatedIndex = index
			found = true
			break
		}
	}
	if !found {
		return ErrNotFound
	}
	return s.commitEventLocked(updatedIndex, updated)
}

func (s *EventStore) UpdateAnalysis(id string, analysis SignalIntelligence) error {
	return s.updateAnalysis(id, analysis, "", "")
}

func (s *EventStore) updateAnalysis(id string, analysis SignalIntelligence, audioPath, requestedDecoder string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, index := range s.eventIndicesLocked(id) {
		event := s.events[index]
		if event.ID != id {
			continue
		}
		// A language model may summarize evidence but cannot overrule a real
		// decoder. Keep decoder-proven protocol and confidence authoritative.
		if len(event.DecoderMessages) > 0 {
			analysis.Modulation = event.Modulation
			analysis.SignalFamily = stringValue(event.ProtocolName)
			analysis.Confidence = maxFloat(analysis.Confidence, event.Confidence)
		} else if strings.Contains(strings.ToLower(stringValue(event.ProtocolName)), "candidate") &&
			analysis.Modulation != "" && analysis.Modulation != "UNKNOWN" {
			// A decoder selection is a hypothesis, not an identity. Once the
			// measured waveform disagrees and no decoder frame exists, keep the
			// event detail aligned with the combined Mapper result instead of
			// retaining a stale "digital voice candidate" banner.
			event.Modulation = analysis.Modulation
			event.ProtocolName = nil
			event.Label = ptr("Unclassified " + strings.ToLower(analysis.Modulation) + " signal")
		}
		if audioPath != "" {
			event.AudioPath = ptr(audioPath)
			event.RequestedDecoder = requestedDecoder
		}
		event.Analysis = &analysis
		event.Callsigns = mergeUniqueStrings(event.Callsigns, analysis.Callsigns)
		return s.commitEventLocked(index, event)
	}
	return ErrNotFound
}

func isModelSuggestion(analysis SignalIntelligence) bool {
	return strings.HasPrefix(analysis.Engine, "GP-SDR home model · ") ||
		strings.HasPrefix(analysis.Engine, "GP-SDR local model · ")
}

// Finishing live work and publishing its suggestion use one journal record.
func (s *EventStore) updateModelSuggestion(id string, suggestion SignalIntelligence, at time.Time, complete bool) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, index := range s.eventIndicesLocked(id) {
		event := s.events[index]
		if event.ID != id {
			continue
		}
		if event.ModelSuggestionAt != nil && (event.ModelSuggestionAt.After(at) ||
			(event.ModelSuggestionAt.Equal(at) && reflect.DeepEqual(event.ModelSuggestion, &suggestion))) {
			return false, nil
		}
		event.ModelSuggestion, event.ModelSuggestionAt = &suggestion, &at
		if complete {
			event.AnalysisStatus, event.AnalysisError, event.AnalysisCompletedAt = "complete", "", &at
		}
		return true, s.commitEventLocked(index, event)
	}
	return false, ErrNotFound
}

func (s *EventStore) UpdateDecoderMessages(id string, messages []DecoderMessage) error {
	if len(messages) == 0 {
		return nil
	}
	persisted, err := s.persistDecoderArtifacts(id, messages)
	if err != nil {
		return err
	}
	messages = persisted
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, index := range s.eventIndicesLocked(id) {
		event := s.events[index]
		if event.ID != id {
			continue
		}
		event.DecoderMessages = append([]DecoderMessage(nil), messages...)
		event.ProtocolName = ptr(messages[0].Protocol)
		event.Confidence = maxFloat(event.Confidence, messages[0].Confidence)
		for _, message := range messages {
			event.Callsigns = mergeUniqueStrings(event.Callsigns, message.Callsigns)
		}
		return s.commitEventLocked(index, event)
	}
	return ErrNotFound
}

func (s *EventStore) UpdateAudioPath(id, path string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, index := range s.eventIndicesLocked(id) {
		event := s.events[index]
		if event.ID == id {
			event.AudioPath = ptr(path)
			return s.commitEventLocked(index, event)
		}
	}
	return ErrNotFound
}

func (s *EventStore) UpdateIQPath(id, path string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, index := range s.eventIndicesLocked(id) {
		event := s.events[index]
		if event.ID == id {
			if strings.TrimSpace(path) == "" {
				event.IQPath = nil
			} else {
				event.IQPath = ptr(path)
			}
			return s.commitEventLocked(index, event)
		}
	}
	return ErrNotFound
}

func (s *EventStore) UpdateAnalysisStatus(id, status, message string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, index := range s.eventIndicesLocked(id) {
		event := s.events[index]
		if event.ID != id {
			continue
		}
		event.AnalysisStatus = status
		event.AnalysisError = strings.TrimSpace(message)
		if status == "complete" || status == "error" {
			now := time.Now().UTC()
			event.AnalysisCompletedAt = &now
		} else {
			event.AnalysisCompletedAt = nil
		}
		return s.commitEventLocked(index, event)
	}
	return ErrNotFound
}

func (s *EventStore) PendingAnalysis(limit int, jobID string) []TransmissionEvent {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if limit < 1 {
		limit = len(s.events)
	}
	items := make([]TransmissionEvent, 0, minInt(limit, len(s.events)))
	for index := len(s.events) - 1; index >= 0 && len(items) < limit; index-- {
		event := s.events[index]
		if event.AnalysisStatus != "pending" || (jobID != "" && event.MapperJobID != jobID) {
			continue
		}
		items = append(items, event)
	}
	return items
}

func (s *EventStore) Signals(limit int) []SignalSummary {
	s.mu.RLock()
	defer s.mu.RUnlock()
	items := make([]SignalSummary, 0, len(s.signals))
	for _, item := range s.signals {
		items = append(items, item)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].LastSeen.After(items[j].LastSeen) })
	if limit < 1 {
		limit = 1
	}
	if limit < len(items) {
		items = items[:limit]
	}
	return items
}

func (s *EventStore) Count() int { s.mu.RLock(); defer s.mu.RUnlock(); return len(s.events) }

func (s *EventStore) rebuildSearchIndexLocked() {
	s.searchIndex = make(map[string]map[string]struct{})
	s.eventTokens = make(map[string][]string)
	for _, event := range s.events {
		s.indexEventLocked(event)
	}
}

func (s *EventStore) indexEventLocked(event TransmissionEvent) {
	if s.eventTokens == nil {
		s.eventTokens = make(map[string][]string)
	}
	for _, token := range s.eventTokens[event.ID] {
		delete(s.searchIndex[token], event.ID)
		if len(s.searchIndex[token]) == 0 {
			delete(s.searchIndex, token)
		}
	}
	s.eventTokens[event.ID] = nil
	parts := []string{event.ID, fmt.Sprintf("%.0f %.6f", event.FrequencyHz, event.FrequencyHz/1e6), event.Modulation,
		stringValue(event.ProtocolName), stringValue(event.Label), event.DeviceID, stringValue(event.SystemName), stringValue(event.Transcript), strings.Join(event.Callsigns, " ")}
	for _, message := range event.DecoderMessages {
		parts = append(parts, message.DecoderID, message.Protocol, message.Summary, message.RawText, strings.Join(message.Callsigns, " "))
	}
	for _, token := range searchTokens(strings.Join(parts, " ")) {
		ids := s.searchIndex[token]
		if ids == nil {
			ids = make(map[string]struct{})
			s.searchIndex[token] = ids
		}
		ids[event.ID] = struct{}{}
		s.eventTokens[event.ID] = append(s.eventTokens[event.ID], token)
	}
}

func searchTokens(value string) []string {
	fields := strings.FieldsFunc(strings.ToLower(value), func(r rune) bool {
		return !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9')
	})
	seen := make(map[string]bool, len(fields))
	result := make([]string, 0, len(fields))
	for _, field := range fields {
		if field == "" || seen[field] {
			continue
		}
		seen[field] = true
		result = append(result, field)
	}
	return result
}

func (s *EventStore) aggregate(event TransmissionEvent) {
	key := fmt.Sprintf("%.0f", event.FrequencyHz)
	summary, ok := s.signals[key]
	if !ok {
		s.signals[key] = SignalSummary{ID: key, FrequencyHz: event.FrequencyHz, FirstSeen: event.StartedAt, LastSeen: event.StartedAt, EventCount: 1, StrongestDBFS: event.SignalDBFS, Modulation: event.Modulation, ProtocolName: event.ProtocolName, Label: event.Label, Confidence: event.Confidence, Location: event.Location, CTCSSHz: event.CTCSSHz}
		return
	}
	if event.StartedAt.Before(summary.FirstSeen) {
		summary.FirstSeen = event.StartedAt
	}
	if event.StartedAt.After(summary.LastSeen) {
		summary.LastSeen = event.StartedAt
	}
	summary.EventCount++
	if event.SignalDBFS > summary.StrongestDBFS {
		summary.StrongestDBFS = event.SignalDBFS
	}
	if event.Confidence >= summary.Confidence {
		summary.Modulation = event.Modulation
		summary.ProtocolName = event.ProtocolName
		if event.Label != nil {
			summary.Label = event.Label
		}
		summary.Confidence = event.Confidence
	}
	if event.Location != nil {
		summary.Location = event.Location
	}
	if event.CTCSSHz != nil {
		summary.CTCSSHz = event.CTCSSHz
	}
	s.signals[key] = summary
}

func safeInternalID(id string) bool {
	if id == "" || id == "." || id == ".." || len(id) > 200 {
		return false
	}
	for _, ch := range id {
		if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_' || ch == '.') {
			return false
		}
	}
	return true
}

// Imports never acquire an existing profile identity. Nested identifiers are
// internal, while device IDs and numeric talkgroup IDs belong to other domains.
func repairImportedIdentifiers(profile ScanProfile, newProfile bool) (ScanProfile, error) {
	if newProfile || profile.ID == "" {
		profile.ID = NewID()
	}
	// Copy slices so normalization cannot mutate a running profile snapshot.
	profile.Ranges = append([]ScanRange(nil), profile.Ranges...)
	profile.Channels = append([]ChannelDefinition(nil), profile.Channels...)
	profile.DeviceAssignments = append([]DeviceAssignment(nil), profile.DeviceAssignments...)
	profile.P25Systems = append([]P25SystemConfig(nil), profile.P25Systems...)
	repair := func(ids []*string) error {
		seen := map[string]bool{}
		for _, id := range ids {
			if *id != "" && seen[*id] {
				return errors.New("duplicate internal IDs are ambiguous; give each memory, range, assignment or system its own ID")
			}
			seen[*id] = true
			if !safeInternalID(*id) {
				*id = NewID()
			}
		}
		return nil
	}
	var ids []*string
	for i := range profile.Ranges {
		ids = append(ids, &profile.Ranges[i].ID)
	}
	if err := repair(ids); err != nil {
		return profile, err
	}
	ids = nil
	for i := range profile.Channels {
		ids = append(ids, &profile.Channels[i].ID)
	}
	if err := repair(ids); err != nil {
		return profile, err
	}
	ids = nil
	for i := range profile.DeviceAssignments {
		ids = append(ids, &profile.DeviceAssignments[i].ID)
	}
	if err := repair(ids); err != nil {
		return profile, err
	}
	oldSystems := make([]string, len(profile.P25Systems))
	ids = nil
	for i := range profile.P25Systems {
		oldSystems[i] = profile.P25Systems[i].ID
		ids = append(ids, &profile.P25Systems[i].ID)
	}
	if err := repair(ids); err != nil {
		return profile, err
	}
	for i := range profile.DeviceAssignments {
		assignment := &profile.DeviceAssignments[i]
		if assignment.Target == nil {
			continue
		}
		for j, old := range oldSystems {
			if old != "" && *assignment.Target == old {
				target := profile.P25Systems[j].ID
				assignment.Target = &target
				break
			}
		}
	}
	return profile, nil
}
