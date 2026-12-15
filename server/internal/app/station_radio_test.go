package app

import (
	"fmt"
	"io"
	"slices"
	"testing"
	"time"
)

func TestStationRadioSquelchAndResume(t *testing.T) {
	var a stationRadio
	cfg := MapperConfig{ScanStrategy: "radio", MaxHoldSeconds: 2}
	check := func(ms int, one, two bool, want ...float64) {
		t.Helper()
		got := a.selectChannels(0, []mapperChannelCoverage{{FrequencyHz: 1, Active: one}, {FrequencyHz: 2, Active: two}}, time.UnixMilli(int64(ms)), cfg)
		if !slices.Equal(got, want) {
			t.Fatalf("at %d ms got %v, want %v", ms, got, want)
		}
	}
	check(0, false, false)
	check(100, true, true, 1)
	check(200, false, true)
	check(300, true, true, 1)
	check(700, false, true)
	check(800, true, true, 2)
	check(2800, true, true)
	check(2900, false, true)
	check(3000, false, false)
	check(3100, false, true, 2)
	cfg.ScanStrategy = "monitor"
	check(3150, true, true, 1, 2)
	check(3200, false, true, 2)
}

func TestStationRadioPlans(t *testing.T) {
	device := group3Device("fixture")
	device.Kind = "PlutoSDR"
	device.FrequencyMinimumHz = 70e6
	device.FrequencyMaximumHz = 6e9
	job := nativeFixtureJob(device.ID)
	job.Config.ConcurrentChannels = 0
	job.Config.ScanStrategy = "radio"
	job.Config.Ranges = []MapperPlanRange{{144e6, 148e6, 12500}, {420e6, 450e6, 12500}}
	cfg, err := validateMapperScanConfig(job.Config)
	if err != nil {
		t.Fatal(err)
	}
	job.Config = cfg
	plan, err := newMapperBatchScheduler(job, device)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.ranges[0].batches) != 1 || len(plan.ranges[1].batches) < 2 || plan.totalTargets != 2722 {
		t.Fatalf("wrong window plan: %d frequencies, %d windows", plan.totalTargets, plan.totalBatches)
	}
	job.Config.ScanStrategy = "monitor"
	if _, err = validateMapperScanConfig(job.Config); err == nil {
		t.Fatal("monitor accepted a sweep")
	}
	job.Config.Ranges = []MapperPlanRange{{146e6, 146e6, 12500}, {440e6, 440e6, 12500}}
	if _, err = newMapperBatchScheduler(job, device); err == nil {
		t.Fatal("monitor accepted a retune")
	}
	job.Config.Ranges[1] = MapperPlanRange{146.52e6, 146.52e6, 12500}
	if _, err = newMapperBatchScheduler(job, device); err != nil {
		t.Fatal(err)
	}
	job.Config.DwellMilliseconds = 5000
	if _, err = validateMapperScanConfig(job.Config); err == nil {
		t.Fatal("accepted five second audio frames")
	}
}

func TestStationRadioPublishesFromSameCapture(t *testing.T) {
	device, batch, format, data := mapperDutyFixture(t, 16, 8_000_000, 2, 100*time.Millisecond)
	for _, mode := range []string{"radio", "monitor"} {
		t.Run(mode, func(t *testing.T) {
			r := newMapperDutyRuntime(t, format, data)
			r.audioHub = NewAudioHub()
			frames, cancel := r.audioHub.Subscribe()
			defer cancel()
			cfg := MapperConfig{ScanStrategy: mode, Mode: "discovery", MaxHoldSeconds: 15, Sensitivity: "conservative"}
			job := MapperJob{ID: "test-job", Config: cfg}
			run := &mapperRunContext{JobID: job.ID, Config: cfg, NativeSchedule: true, ReceiverSession: "offline", Radio: &stationRadio{}}
			if !r.processSurveyBatch(nil, mapperSurveyProfile(job), device, batch, run) {
				t.Fatal(run.Failure)
			}
			if len(run.Capture.Coverage.Channels) != 16 {
				t.Fatal("lost activity checks")
			}
			want := []int{5}
			if mode == "monitor" {
				want = append(want, 13)
			}
			for _, i := range want {
				select {
				case frame := <-frames:
					if frame.ChannelID != fmt.Sprintf("station:test-job:%.0f", batch.Targets[i].FrequencyHz) || len(frame.Samples) == 0 || frame.SampleRate <= 0 {
						t.Fatal(frame.ChannelID, len(frame.Samples))
					}
				default:
					t.Fatal("missing audio", i)
				}
			}
			if len(frames) != 0 || len(r.Events.Recent(10)) != 0 {
				t.Fatal("unexpected duplicate frame or recording")
			}
		})
	}
}

func TestStationRadioInterruptBlockedRead(t *testing.T) {
	rd, wr := io.Pipe()
	defer wr.Close()
	spec := CaptureSpec{SampleRateHz: 8000000}
	a := stationRadio{stream: &IQStream{Reader: rd}, spec: spec}
	stop := make(chan struct{})
	close(stop)
	_, _, err := a.capture(SDRDevice{}, spec, 100*time.Millisecond, stop)
	if err == nil || a.stream != nil {
		t.Fatal("receiver not released")
	}
}
