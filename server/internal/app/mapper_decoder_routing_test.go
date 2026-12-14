package app

import (
	"math"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"
)

func TestMapperDecoderRoutingThroughCaptureAndAnalysis(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("decoder fixture uses a Unix shell")
	}
	helpers := t.TempDir()
	t.Setenv("GPSDR_HELPERS", helpers)
	tool := "#!/bin/sh\nif [ \"$1\" = -fs ]; then echo '2026-08-24 DMR Voice Slot 2 CC: 7 TGT: 1949001 SRC: 50'; fi\nprintf '%s\\n' \"$1\" > \"$GPSDR_DECODER_TEST_LOG\"\n" +
		"echo 'Decoding AUTO P25, YSF, DSTAR, X2-TDMA, and DMR'\n"
	if err := os.WriteFile(filepath.Join(helpers, "dsd-fme"), []byte(tool), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(helpers, "acarsdec"), []byte(tool), 0o700); err != nil {
		t.Fatal(err)
	}

	const rate = 250_000
	phase := 0.0
	digital := syntheticIQ(rate, .2, func(n int) (float64, float64) {
		deviation := 2400.0
		if n/250%2 == 0 {
			deviation = -deviation
		}
		phase += 2 * math.Pi * deviation / rate
		return .7 * math.Cos(phase), .7 * math.Sin(phase)
	})
	analog := syntheticIQ(rate, .2, func(n int) (float64, float64) {
		return .5 + .4*math.Sin(2*math.Pi*1000*float64(n)/rate), 0
	})
	unknown := digital[:128]
	for _, test := range []struct {
		name, mode, analysisPolicy, capturePolicy, target, preference, wantRequest, wantFlag string
		iq                                                                                   []byte
		frequency                                                                            int64
		backlog, reference                                                                   bool
	}{
		{"live adaptive waveform", "adaptive", "live", "channel", "", "", "dsd-fme", "-fa", digital, 851_012_500, false, false},
		{"live adaptive explicit wins", "adaptive", "live", "channel", "dmr", "p25", "p25", "-ft", digital, 851_012_500, false, false},
		{"deferred Identify target", "decipher", "manual", "channel", "p25", "", "p25", "-ft", analog, 851_012_500, false, false},
		{"deferred channel waveform", "adaptive", "manual", "channel", "", "", "dsd-fme", "-fa", digital, 851_012_500, false, false},
		{"deferred archive waveform", "adaptive", "manual", "archive", "", "", "", "-fa", digital, 851_012_500, false, false},
		{"deferred archive analog", "adaptive", "manual", "archive", "", "", "", "", analog, 851_012_500, false, false},
		{"adaptive overflow recovers selected subtype", "adaptive", "live", "channel", "dmr", "", "dmr", "-fs", digital, 851_012_500, true, false},
		{"qualified exact beats provisional exact", "decipher", "manual", "archive", "", "", "p25 phase 1", "-f1", analog, 851_012_500, false, true},
		{"deferred exact ACARS beats generic waveform", "adaptive", "manual", "archive", "", "", "acarsdec", "--output", digital, 130_025_000, false, false},
		{"deferred unknown", "adaptive", "manual", "channel", "", "", "", "", unknown, 851_012_500, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := recordingTestRuntime(t)
			r.Profiles = &ProfileStore{}
			frequency := float64(test.frequency)
			spec := CaptureSpec{CenterFrequencyHz: test.frequency, SampleRateHz: rate}

			r.decoders = []DecoderDescriptor{{ID: "dsd-fme", State: "ready"}, {ID: "acarsdec", State: "ready"}}
			logFile := filepath.Join(r.dataDirectory, "decoder-args.txt")
			t.Setenv("GPSDR_DECODER_TEST_LOG", logFile)
			job := MapperJob{ID: "routing-test", Config: MapperConfig{
				Mode: test.mode, AnalysisPolicy: test.analysisPolicy, CapturePolicy: test.capturePolicy, PreferredDecoder: test.preference,
			}}
			if test.reference {
				job.Config.IncludeLocation = true
				job.Config.Latitude, job.Config.Longitude = ptr(37.8), ptr(-122.4)
				p25 := ChannelDefinition{Name: "Local control", FrequencyHz: frequency, Mode: "P25 Phase 1"}
				r.Profiles.profiles = map[string]ScanProfile{
					"earlier": {ID: "earlier", Name: "A provisional match", Channels: []ChannelDefinition{{Name: "Provisional", FrequencyHz: frequency, Decoder: ptr("dmr")}}},
					"rr-test": {ID: "rr-test", Name: "Verified", Summary: "RadioReference import", Channels: []ChannelDefinition{p25},
						ReferenceArea: &ProfileReferenceArea{Provider: "RadioReference", Latitude: 37.8, Longitude: -122.4}},
				}
			}
			if test.backlog {
				for i := 0; i < maxLiveAnalysis; i++ {
					if !r.analysisWork.claim(TransmissionEvent{ID: NewID()}, "live") {
						t.Fatal("unable to fill live-analysis slots")
					}
				}
			}
			run := &mapperRunContext{JobID: job.ID, Config: job.Config}
			if test.capturePolicy == "archive" {
				run.Capture = CaptureInterval{ID: NewID(), ReceivedAt: time.Now(), SampleSeconds: .2, SampleBytes: len(test.iq)}
				if err := writeCaptureInterval(r.dataDirectory, &run.Capture, spec, ComplexSigned8, test.iq, true, 1<<30); err != nil {
					t.Fatal(err)
				}
			}
			target := surveyTarget{FrequencyHz: frequency, BandwidthHz: 12_500, Mode: "auto", Decoder: optionalString(test.target)}
			level := ChannelSpectrumLevel{SignalDB: -35, NoiseDB: -75}
			stop := make(chan struct{})
			defer close(stop)
			if !r.processSurveyTargetCapture(stop, mapperSurveyProfile(job), SDRDevice{ID: "fixture"}, target, run, spec, test.iq, ComplexSigned8, "", &level, true) {
				t.Fatal("capture failed")
			}
			events := r.Events.Recent(2)
			if len(events) != 1 {
				t.Fatalf("expected one event, got %d", len(events))
			}
			event := events[0]
			if event.RequestedDecoder != test.wantRequest {
				t.Fatalf("saved decoder request %q, want %q (waveform %s)", event.RequestedDecoder, test.wantRequest, event.Analysis.Modulation)
			}
			if test.reference && (!run.Identification.Verified || stringValue(event.ProtocolName) != "P25" || stringValue(event.Label) != "Local control") {
				t.Fatalf("qualified reference was replaced by candidate: %+v, %+v", run.Identification, event)
			}
			if test.backlog {
				if event.AnalysisStatus != "pending" || r.analysisWork.snapshot().Overflow != 1 {
					t.Fatalf("capture did not enter the live overflow backlog: %+v", event)
				}
				recoveredStore, err := NewEventStore(filepath.Join(r.dataDirectory, "Data"))
				if err != nil {
					t.Fatal(err)
				}
				recovered := &Runtime{Events: recoveredStore, dataDirectory: r.dataDirectory, decoders: r.decoders}
				pending := recovered.pendingStoredAnalysis(job.ID)
				if len(pending) != 1 || pending[0].ID != event.ID {
					t.Fatalf("missing recovered pending event: %+v", pending)
				}
				recovered.runDeferredAnalysis(groupDeferredEvents(pending), stop, 1, job.ID)
				r = recovered
			} else if test.analysisPolicy == "live" {
				deadline := time.Now().Add(3 * time.Second)
				for len(r.analysisWork.snapshot().Active) > 0 && time.Now().Before(deadline) {
					time.Sleep(5 * time.Millisecond)
				}
				if len(r.analysisWork.snapshot().Active) > 0 {
					t.Fatal("timed out waiting for live decoder")
				}
			} else if err := r.analyzeStoredEvent(event, stop); err != nil {
				t.Fatal(err)
			}
			log, err := os.ReadFile(logFile)
			if test.wantFlag == "" {
				if !os.IsNotExist(err) {
					t.Fatalf("unexpected decoder invocation: %q, %v", log, err)
				}
			} else if err != nil || strings.TrimSpace(string(log)) != test.wantFlag {
				t.Fatalf("decoder flag %q, want %q: %v", log, test.wantFlag, err)
			}
			updated, _ := r.Events.Get(event.ID)
			if test.backlog {
				if updated.AnalysisStatus != "complete" || len(updated.DecoderMessages) != 1 || updated.DecoderMessages[0].Talkgroup != 1949001 {
					t.Fatalf("recovered decoder results were not persisted: %+v", updated)
				}
			} else if len(updated.DecoderMessages) != 0 {
				t.Fatalf("decoder banner was accepted as a frame: %+v", updated.DecoderMessages)
			}
			if test.wantFlag == "--output" && !strings.Contains(filepath.Base(stringValue(updated.AudioPath)), "-am-") {
				t.Fatalf("ACARS derivative was not demodulated as AM: %s", stringValue(updated.AudioPath))
			}
			if test.capturePolicy == "archive" && test.wantFlag == "-fa" && updated.RequestedDecoder != "dsd-fme" {
				t.Fatalf("archive waveform route was not saved: %+v", updated)
			}
		})
	}
}
