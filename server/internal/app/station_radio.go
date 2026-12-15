package app

import (
	"errors"
	"fmt"
	"io"
	"time"
)

func stationAudioMode(strategy string) bool { return strategy == "radio" || strategy == "monitor" }

// One job owns this stream. Keep the hardware open between consecutive
// audio frames, but release it before changing frequency, rate or gain.
type stationRadio struct {
	stream     *IQStream
	spec       CaptureSpec
	demods     map[float64]*streamingDemodulator
	hold       signalHold
	lastSignal time.Time
	next       map[int]int
	excluded   map[float64]bool
}

func (a *stationRadio) close() {
	if a.stream != nil {
		_ = a.stream.Close()
		a.stream = nil
	}
	a.demods = nil
}

func (a *stationRadio) capture(device SDRDevice, spec CaptureSpec, d time.Duration, stop <-chan struct{}) ([]byte, SampleFormat, error) {
	if a.spec != spec {
		a.close()
	}
	if a.stream == nil {
		stream, err := StartIQStream(device, spec)
		if err != nil {
			return nil, "", err
		}
		a.stream = stream
		a.spec = spec
	}
	data := make([]byte, 2*(int64(spec.SampleRateHz)*int64(d/time.Millisecond)/1000))
	done := make(chan error, 1)
	reader := a.stream.Reader
	go func() { _, err := io.ReadFull(reader, data); done <- err }()
	timer := time.NewTimer(20*time.Second + d)
	defer timer.Stop()
	select {
	case err := <-done:
		if err == nil {
			return data, a.stream.Format, nil
		}
		a.close()
		return nil, "", fmt.Errorf("radio stream: %w", err)
	case <-stop:
	case <-timer.C:
	}
	a.close()
	<-done
	return nil, "", errors.New("radio stream interrupted or timed out")
}

// Squelch tail bridges short pauses. A timed-out carrier must actually
// clear before it can win again, even when the list fits in one capture.
func (a *stationRadio) selectChannels(index int, channels []mapperChannelCoverage, now time.Time, c MapperConfig) []float64 {
	if a.next == nil {
		a.next = map[int]int{}
		a.excluded = map[float64]bool{}
	}
	var open []float64
	for _, ch := range channels {
		if !ch.Active {
			delete(a.excluded, ch.FrequencyHz)
		} else if c.ScanStrategy == "monitor" {
			open = append(open, ch.FrequencyHz)
		}
	}
	if c.ScanStrategy == "monitor" {
		return open
	}
	if f := a.hold.frequency; f != 0 {
		if !now.Before(a.hold.until) {
			for _, ch := range channels {
				if ch.FrequencyHz == f && ch.Active {
					a.excluded[f] = true
				}
			}
		} else {
			for _, ch := range channels {
				if ch.FrequencyHz == f && ch.Active {
					a.lastSignal = now
					return []float64{f}
				}
			}
			if now.Sub(a.lastSignal) < 350*time.Millisecond {
				return nil
			}
		}
		a.hold = signalHold{}
		return nil
	}
	for i := range channels {
		j := (a.next[index] + i) % len(channels)
		ch := channels[j]
		if ch.Active && !a.excluded[ch.FrequencyHz] {
			a.next[index] = (j + 1) % len(channels)
			a.lastSignal = now
			a.hold = signalHold{index: index, frequency: ch.FrequencyHz, until: now.Add(time.Duration(c.MaxHoldSeconds) * time.Second)}
			return []float64{ch.FrequencyHz}
		}
	}
	return nil
}

func (a *stationRadio) publish(hub *AudioHub, run *mapperRunContext, data []byte, format SampleFormat, spec CaptureSpec, now time.Time) error {
	picks := a.selectChannels(run.RadioIndex, run.Capture.Coverage.Channels, now, run.Config)
	next := make(map[float64]*streamingDemodulator, len(picks))
	for _, freq := range picks {
		demod := a.demods[freq]
		if demod == nil {
			demod = &streamingDemodulator{}
		}
		audio, err := demod.Demodulate(data, format, spec.SampleRateHz, freq-float64(spec.CenterFrequencyHz), "nfm")
		if err != nil {
			return err
		}
		next[freq] = demod
		if hub != nil {
			hub.Publish(AudioFrame{ChannelID: fmt.Sprintf("station:%s:%.0f", run.JobID, freq), SampleRate: audio.AudioRateHz, Samples: audio.Audio})
		}
	}
	a.demods = next
	return nil
}
