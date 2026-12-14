package app

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMapperJobDiskFailurePreservesState(t *testing.T) {
	root := t.TempDir()
	m := &MapperManager{jobsPath: filepath.Join(root, "jobs.json"), jobs: map[string]MapperJob{}}
	job, err := m.SaveJob(MapperJob{Name: "Original", Config: MapperConfig{Mode: "discovery", DeviceID: "test", StartHz: 98e6, EndHz: 99e6, StepHz: 100e3, DwellMilliseconds: 200}})
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(m.jobsPath)
	if err != nil {
		t.Fatal(err)
	}
	// An ordinary file as the parent creates a deterministic write failure,
	// even when tests run with elevated filesystem privileges.
	blocker := filepath.Join(root, "not-a-directory")
	if err := os.WriteFile(blocker, []byte("blocked"), 0600); err != nil {
		t.Fatal(err)
	}
	m.jobsPath = filepath.Join(blocker, "jobs.json")
	edit := job
	edit.Name = "Changed"
	if _, err := m.SaveJob(edit); err == nil {
		t.Fatal("failed save reported success")
	}
	if got, _ := m.Job(job.ID); got.Name != "Original" {
		t.Fatal("failed save changed job")
	}
	if err := m.DeleteJob(job.ID); err == nil {
		t.Fatal("failed delete reported success")
	}
	if _, ok := m.Job(job.ID); !ok {
		t.Fatal("failed delete removed job")
	}
	if _, err := m.SaveJob(MapperJob{Config: job.Config}); err == nil {
		t.Fatal("failed create reported success")
	}
	if len(m.Jobs()) != 1 {
		t.Fatal("failed create left phantom job")
	}
	after, err := os.ReadFile(filepath.Join(root, "jobs.json"))
	if err != nil || string(before) != string(after) {
		t.Fatal("previous disk snapshot changed")
	}
}

func TestMapperBackgroundPersistenceErrorVisible(t *testing.T) {
	root := t.TempDir()
	blocker := filepath.Join(root, "blocked")
	if err := os.WriteFile(blocker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	m := &MapperManager{recordsPath: filepath.Join(blocker, "results.json"), jobsPath: filepath.Join(blocker, "jobs.json"), jobs: map[string]MapperJob{}, records: map[string]MapperFrequencyRecord{}}
	m.persistRecords()
	if m.Status().LastError == "" {
		t.Fatal("results write failure hidden")
	}
	m.lastError = ""
	m.persistJobs()
	if m.Status().LastError == "" {
		t.Fatal("job state write failure hidden")
	}
}

func TestMapperConfirmedIdentitySurvivesObservationsAndReload(t *testing.T) {
	dir := t.TempDir()
	const frequency = 433_920_000
	const protocol = "LaCrosse-TX141Bv3"
	config := MapperConfig{Mode: "discovery", SystemID: "test"}
	key := mapperScopeKey(frequency, config)
	manager := NewMapperManager(dir, nil)
	manager.ObserveJob("first-job", "first-receiver", config, frequency, true, -45, -80, "DIGITAL", "Sensor candidate", "Sensor candidate", "")
	distance := 2.5
	manager.SetDecodedMessages(frequency, "rtl-433", []DecoderMessage{{Protocol: protocol, Summary: "valid sensor frame", Confidence: .95}}, key)
	manager.persistRecords()

	// These later observations reach the journal after the confirmed snapshot.
	manager.ObserveJob("later-job", "later-receiver", config, frequency, true, -30, -67, "NFM", "Sensor candidate", "Other station", "later transcript")
	manager.ObserveJob("later-job", "later-receiver", config, frequency, false, -70, -68, "", "", "", "")
	manager.SetIdentificationEvidence(frequency, "RadioReference import · Other", .99, true, "nearby reference match", &distance, key)
	manager.SetIdentificationEvidence(frequency, "Built-in band plan", 1, false, "", nil, key)
	manager.SetDecoderEvidence(frequency, "dsd-fme", "candidate", "no frames", false, key)
	manager.SetSignalIntelligence(frequency, SignalIntelligence{Engine: "test waveform", Modulation: "NFM", Confidence: .99, Summary: "later waveform evidence"}, key)

	check := func(t *testing.T, mapper *MapperManager) MapperFrequencyRecord {
		t.Helper()
		page, err := mapper.QueryRecords(MapperRecordQuery{State: "verified", Type: protocol, Search: "later transcript", JobID: "later-job", DeviceID: "later-receiver"})
		if err != nil || page.Matched != 1 || len(page.Records) != 1 {
			t.Fatalf("confirmed identity missing from Verified: %+v, %v", page, err)
		}
		record := page.Records[0]
		if record.ID != key || record.Name != protocol || record.ProtocolName != protocol || record.Modulation != "DIGITAL" ||
			record.VerificationReason != "Valid "+protocol+" decoder output" ||
			record.ReferenceDistanceMiles != nil || record.IdentificationSource != "Decoder · rtl-433" ||
			record.CandidateDecoder != "rtl-433" || record.DetectionStatus != "confirmed" ||
			!record.DecoderReady || record.DetectionEvidence != "valid sensor frame" {
			t.Fatalf("confirmed identity changed: %+v", record)
		}
		if record.Checks != 3 || record.Hits != 2 || record.DiscoveryChecks != 3 || record.DiscoveryHits != 2 ||
			record.Occupancy != 2.0/3 || record.LastSeen.Before(record.FirstSeen) ||
			record.LastCheckedAt.Before(record.LastSeen) || record.LastObservationSequence != 3 ||
			record.NoiseDBFS != -67 || record.StrongestDBFS != -30 {
			t.Fatalf("new observation measurements were missed: %+v", record)
		}
		return record
	}
	if got := check(t, manager); got.AnalysisSummary != "later waveform evidence" || got.Confidence != .95 {
		t.Fatalf("expected fresh waveform evidence with retained identity confidence: %+v", got)
	}
	replayed := NewMapperManager(dir, nil)
	check(t, replayed)
	replayed.persistRecords()
	check(t, NewMapperManager(dir, nil))
}

func TestMapperDecoderHistoryRestoresLegacyRecordAfterJournalReplay(t *testing.T) {
	dir := t.TempDir()
	const frequency = 433_920_000
	key := mapperEvidenceKey(frequency)
	manager := NewMapperManager(dir, nil)
	manager.Observe(frequency, true, -45, -80, "DIGITAL", "Sensor candidate", "Sensor candidate", "")
	manager.persistRecords()
	manager.Observe(frequency, true, -30, -67, "NFM", "Sensor candidate", "ISM sensor activity", "")
	frame := DecoderMessage{DecoderID: "rtl-433", Protocol: "Sensor model", Summary: "valid sensor frame", Confidence: .96}
	events := &EventStore{events: []TransmissionEvent{
		{FrequencyHz: frequency, MapperRecordKey: key, DecoderMessages: []DecoderMessage{frame}},
	}}
	recovered := NewMapperManager(dir, events)
	page, err := recovered.QueryRecords(MapperRecordQuery{State: "verified", Type: frame.Protocol})
	if err != nil || len(page.Records) != 1 {
		t.Fatalf("historical confirmed identity missing after replay: %+v, %v", page, err)
	}
	if got := page.Records[0]; got.Name != frame.Protocol || got.CandidateDecoder != frame.DecoderID ||
		got.DetectionEvidence != frame.Summary || got.Hits != 2 {
		t.Fatalf("historical frame evidence did not restore the identity: %+v", got)
	}
	recovered.SetDecodedMessages(frequency, frame.DecoderID, []DecoderMessage{{DecoderID: frame.DecoderID, Protocol: "Updated model", Summary: "another valid frame", Confidence: .97}}, key)
	page, err = recovered.QueryRecords(MapperRecordQuery{State: "verified", Type: "Updated model"})
	if err != nil || len(page.Records) != 1 || page.Records[0].Name != "Updated model" || page.Records[0].DetectionEvidence != "another valid frame" {
		t.Fatalf("a newer valid frame did not update identity: %+v, %v", page, err)
	}
}
