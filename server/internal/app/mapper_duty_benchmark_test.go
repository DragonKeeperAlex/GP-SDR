package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func mapperDutyFixture(t testing.TB, count, rate, carriers int, duration time.Duration) (SDRDevice, surveyTargetBatch, SampleFormat, []byte) {
	t.Helper()
	device := group3Device("offline-duty-fixture")
	format := ComplexSigned8
	center := 850_000_000.0
	if rate == 16_000_000 {
		device.Kind = "PlutoSDR"
		format = ComplexUnsigned8
		center = 450_000_000
	}
	batch := surveyTargetBatch{SampleRate: rate}
	for index := range count {
		batch.Targets = append(batch.Targets, surveyTarget{
			FrequencyHz: center + float64(index-count/2)*25_000,
			BandwidthHz: 12_500, Mode: "auto", Label: "Offline duty fixture", Dwell: duration,
		})
	}
	spec, ok := mapperBatchCaptureSpec(device, batch)
	if !ok {
		t.Fatal("fixture targets do not fit")
	}
	type tone struct{ i, q, stepI, stepQ float64 }
	tones := make([]tone, carriers)
	for index := range tones {
		target := batch.Targets[(2*index+1)*count/(2*carriers)+1]
		phase := 2 * math.Pi * (target.FrequencyHz - float64(spec.CenterFrequencyHz)) / float64(rate)
		sine, cosine := math.Sincos(phase)
		tones[index] = tone{9, 0, cosine, sine}
	}
	data := make([]byte, int(int64(rate)*int64(duration)/int64(time.Second))*2)
	seed := uint32(374914287)
	for sample := range len(data) / 2 {
		seed = seed*1664525 + 1013904223
		i := float64(int(seed>>24)%17 - 8)
		q := float64(int(seed>>16&255)%17 - 8)
		for index := range tones {
			signal := &tones[index]
			i += signal.i
			q += signal.q
			signal.i, signal.q = signal.i*signal.stepI-signal.q*signal.stepQ, signal.i*signal.stepQ+signal.q*signal.stepI
		}
		if format == ComplexUnsigned8 {
			i, q = i+128, q+128
		}
		data[2*sample], data[2*sample+1] = byte(int(math.Round(i))), byte(int(math.Round(q)))
	}
	return device, batch, format, data
}

func newMapperDutyRuntime(t testing.TB, format SampleFormat, fixture []byte) *Runtime {
	t.Helper()
	root := t.TempDir()
	events, err := NewEventStore(filepath.Join(root, "Data"))
	if err != nil {
		t.Fatal(err)
	}
	profiles, err := NewProfileStore(filepath.Join(root, "Profiles"))
	if err != nil {
		t.Fatal(err)
	}
	r := &Runtime{Events: events, Profiles: profiles, mapper: NewMapperManager(root, events),
		dataDirectory: root, deviceSpectra: make(map[string]SpectrumSnapshot)}
	r.mapperCapture = func(SDRDevice, CaptureSpec, time.Duration, <-chan struct{}) ([]byte, SampleFormat, error) {
		return bytes.Clone(fixture), format, nil
	}
	return r
}

func BenchmarkMapperDuty(b *testing.B) {
	for _, scenario := range []struct{ count, rate, carriers int }{
		{256, 8_000_000, 6}, {384, 16_000_000, 12},
	} {
		b.Run(fmt.Sprintf("%dch_%dMSps", scenario.count, scenario.rate/1_000_000), func(b *testing.B) {
			const dwell = 5 * time.Second
			device, batch, format, fixture := mapperDutyFixture(b, scenario.count, scenario.rate, scenario.carriers, dwell)
			r := newMapperDutyRuntime(b, format, fixture)
			config := MapperConfig{Mode: "adaptive", Sensitivity: "balanced", AnalysisPolicy: "manual"}
			profile := mapperSurveyProfile(MapperJob{ID: "duty-fixture", Config: config})
			run := &mapperRunContext{JobID: "duty-fixture", Config: config, ReceiverSession: "duty-fixture"}
			runtime.GC()
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if !r.processSurveyBatch(nil, profile, device, batch, run) {
					b.Fatal(run.Failure)
				}
				if run.Capture.Coverage.Outcome != "evaluated" || len(run.Capture.Coverage.Channels) != scenario.count {
					b.Fatalf("incomplete evaluation: %s, %d channels", run.Capture.Coverage.Outcome, len(run.Capture.Coverage.Channels))
				}
			}
			b.StopTimer()
			evidence := r.Events.Recent(scenario.carriers*b.N + 1)
			if len(evidence) != scenario.carriers*b.N {
				b.Fatalf("got %d hits, expected %d", len(evidence), scenario.carriers*b.N)
			}
			digest := sha256.New()
			for _, event := range evidence[:scenario.carriers] {
				for _, path := range []*string{event.AudioPath, event.IQPath} {
					if path == nil {
						b.Fatal("hit lost its recording")
					}
					data, err := os.ReadFile(*path)
					if err != nil {
						b.Fatal(err)
					}
					digest.Write(data)
				}
				payload, err := json.Marshal([]any{event.FrequencyHz, event.Modulation, event.CTCSSHz, event.Analysis, event.CaptureTiming})
				if err != nil {
					b.Fatal(err)
				}
				digest.Write(payload)
			}
			b.Logf("sample_seconds=%.1f checks=%d hits=%d timing=%s continuity=%s evidence=%x",
				run.Capture.SampleSeconds, scenario.count, len(evidence)/b.N, run.Capture.Coverage.Timing, run.Capture.Coverage.Continuity, digest.Sum(nil))
		})
	}
}

// A short quiet capture emphasizes local journal overhead while executing the
// real survey and capture checkpoint. Full-size mixed replay is above.
func BenchmarkMapperQuietDuty(b *testing.B) {
	for _, scenario := range []struct{ count, rate int }{{256, 8_000_000}, {384, 16_000_000}} {
		b.Run(fmt.Sprintf("%dch", scenario.count), func(b *testing.B) {
			device, batch, format, fixture := mapperDutyFixture(b, scenario.count, scenario.rate, 0, 30*time.Millisecond)
			r := newMapperDutyRuntime(b, format, fixture)
			config := MapperConfig{Mode: "discovery", Sensitivity: "balanced"}
			profile := mapperSurveyProfile(MapperJob{ID: "quiet-duty", Config: config})
			run := &mapperRunContext{JobID: "quiet-duty", Config: config, ReceiverSession: "quiet-duty"}
			b.ResetTimer()
			for range b.N {
				if !r.processSurveyBatch(nil, profile, device, batch, run) || run.Capture.Coverage.Outcome != "evaluated" ||
					len(run.Capture.Coverage.Channels) != scenario.count {
					b.Fatalf("incomplete quiet evaluation: %s, %v", run.Capture.Coverage.Outcome, run.Failure)
				}
			}
			b.StopTimer()
			if len(r.Events.Recent(1)) != 0 {
				b.Fatal("quiet fixture unexpectedly produced an event")
			}
		})
	}
}

func TestMapperQuietDutyPreservesCommittedPrefixAtAdmissionLimit(t *testing.T) {
	device, batch, format, fixture := mapperDutyFixture(t, 24, 8_000_000, 0, 30*time.Millisecond)
	config := MapperConfig{Mode: "discovery", Sensitivity: "balanced"}
	profile := mapperSurveyProfile(MapperJob{ID: "quiet-duty", Config: config})
	full := newMapperDutyRuntime(t, format, fixture)
	reference := &mapperRunContext{JobID: "quiet-duty", Config: config, NativeSchedule: true}
	if !full.processSurveyBatch(nil, profile, device, batch, reference) ||
		len(reference.Capture.Coverage.Channels) != len(batch.Targets) || len(full.Events.Recent(1)) != 0 {
		t.Fatalf("fixture did not produce a complete quiet capture: %v", reference.Failure)
	}
	data, err := os.ReadFile(full.mapper.observationsPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(data, []byte("\n"))
	r := newMapperDutyRuntime(t, format, fixture)
	r.mapper.observationLimitBytes = int64(len(lines[0]) + len(lines[1]) + 32)
	run := &mapperRunContext{JobID: "quiet-duty", Config: config, NativeSchedule: true}
	keepRunning := r.processSurveyBatch(nil, profile, device, batch, run)
	recovery := r.mapper.Status(false).RecoveryErrors[r.mapper.observationsPath]
	if keepRunning || run.Failure == nil || !strings.Contains(recovery, "admission limit") {
		t.Fatalf("capture should stop at the observation limit: %v", run.Failure)
	}
	captures, _, err := readMapperCaptureTail(r.dataDirectory)
	if err != nil || len(captures) != 1 || captures[0].Coverage.Outcome != "partly_evaluated" ||
		len(captures[0].Coverage.Channels) != 2 || captures[0].Coverage.Continuity != "unknown" {
		t.Fatalf("coverage should contain only the committed prefix: %+v, %v", captures, err)
	}
	for index, channel := range captures[0].Coverage.Channels {
		if channel.FrequencyHz != batch.Targets[index].FrequencyHz || channel.BandwidthHz != batch.Targets[index].BandwidthHz || channel.Active {
			t.Fatalf("incorrect coverage at %d: %+v", index, channel)
		}
	}
	reloaded := NewMapperManager(r.dataDirectory, r.Events)
	if records := reloaded.RecordSnapshot(); len(records) != 2 || reloaded.recoveryError() != nil {
		t.Fatalf("committed quiet checks did not replay: %d, %v", len(records), reloaded.recoveryError())
	}
}

func TestCompactIQEvidenceParallelMatchesSingleWorker(t *testing.T) {
	device, batch, format, fixture := mapperDutyFixture(t, 24, 16_000_000, 3, 125*time.Millisecond)
	spec, ok := mapperBatchCaptureSpec(device, batch)
	if !ok {
		t.Fatal("fixture does not fit")
	}
	target := batch.Targets[4]
	previous := runtime.GOMAXPROCS(1)
	t.Cleanup(func() { runtime.GOMAXPROCS(previous) })
	want, wantSpec, wantFormat := compactIQEvidence(fixture, format, spec, target.FrequencyHz, target.BandwidthHz)
	runtime.GOMAXPROCS(2)
	got, gotSpec, gotFormat := compactIQEvidence(fixture, format, spec, target.FrequencyHz, target.BandwidthHz)
	if !bytes.Equal(got, want) || gotSpec.SampleRateHz != wantSpec.SampleRateHz ||
		gotSpec.CenterFrequencyHz != wantSpec.CenterFrequencyHz || gotFormat != wantFormat {
		t.Fatal("parallel compaction changed IQ bytes or metadata")
	}
}
