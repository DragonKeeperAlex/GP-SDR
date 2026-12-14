package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

func stationJT9() (string, error) {
	if path, err := findTool("jt9"); err == nil {
		return filepath.Abs(path)
	}
	const bundled = "/Applications/wsjtx.app/Contents/MacOS/jt9"
	if info, err := os.Stat(bundled); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
		return bundled, nil
	}
	return "", errors.New("FT8 requires the WSJT-X jt9 decoder on the station")
}

var ft8Line = regexp.MustCompile("^[0-9]{6}\\s+-?[0-9]+\\s+-?[0-9]+\\.[0-9]+\\s+[0-9]+\\s+~\\s+(.+)$")

func parseFT8(output string, stamp string) []DecoderMessage {
	var result []DecoderMessage
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		match := ft8Line.FindStringSubmatch(line)
		if match == nil || !strings.HasPrefix(line, stamp) || strings.HasSuffix(line, "?") {
			continue
		}
		result = append(result, DecoderMessage{DecoderID: "ft8", Protocol: "FT8", Summary: match[1], RawText: line, Confidence: .99})
	}
	return result
}

// At 8 MS/s the 500 kHz offset is exactly one rotation every 16 samples.
// Reduce to 32 kHz before sideband filtering. Each block contains an integral
// number of rotations, so the oscillator phase is continuous across reads.
func mixFT8(block []byte, out []complex128) []complex128 {
	var mixer [16]complex128
	for i := range mixer {
		sine, cosine := math.Sincos(-2 * math.Pi * float64(i) / 16)
		mixer[i] = complex(cosine, sine)
	}
	for start := 0; start+500 <= len(block); start += 500 {
		var sum complex128
		for i := start; i < start+500; i += 2 {
			sum += complex(float64(int8(block[i])), float64(int8(block[i+1]))) * mixer[(i/2)&15]
		}
		out = append(out, sum/250)
	}
	return out
}

func ft8USB(samples []complex128) []int16 {
	const size = 4096
	var frame [size]complex128
	audio := make([]float64, len(samples))
	var energy float64
	for start := 0; start < len(samples); start += size {
		clear(frame[:])
		n := copy(frame[:], samples[start:])
		fftInPlace(frame[:])
		// Keep positive offsets from 78 Hz through 3.6 kHz. Conjugate before
		// the second transform for an inverse FFT with a real-valued output.
		for bin, v := range frame {
			if bin < 10 || bin > 460 {
				frame[bin] = 0
			} else {
				frame[bin] = complex(real(v), -imag(v))
			}
		}
		fftInPlace(frame[:])
		for i := 0; i < n; i++ {
			value := real(frame[i]) / size
			audio[start+i] = value
			energy += value * value
		}
	}
	gain := 5000 / math.Sqrt(math.Max(energy/float64(len(audio)), 1e-12))
	pcm := make([]int16, len(audio))
	for i, v := range audio {
		pcm[i] = int16(clamp(v*gain, -32767, 32767))
	}
	return resamplePCM(pcm, 32000, 12000)
}

// Read bounded blocks and keep only the decimated channel. Timestamp the
// first block on receipt so helper startup time does not shift the slot.
func receiveFT8(ctx context.Context, device SDRDevice, spec CaptureSpec, slot time.Time) ([]int16, ChannelSpectrumLevel, error) {
	stream, err := StartIQStream(device, spec)
	if err != nil {
		return nil, ChannelSpectrumLevel{}, err
	}
	defer stream.Close()
	cancelRead := context.AfterFunc(ctx, func() { _ = stream.Close() })
	defer cancelRead()
	if stream.Format != ComplexSigned8 {
		return nil, ChannelSpectrumLevel{}, errors.New("FT8 requires signed 8-bit IQ")
	}
	block := make([]byte, 1_600_000)
	samples := make([]complex128, 0, 17*32000)
	var level ChannelSpectrumLevel
	var first time.Time
	for i := 0; i < 170; i++ {
		if _, err := io.ReadFull(stream.Reader, block); err != nil {
			return nil, level, err
		}
		if i == 0 {
			first = time.Now().Add(-100 * time.Millisecond)
		}
		if i == 80 {
			target := surveyTarget{FrequencyHz: float64(spec.CenterFrequencyHz) + 501500, BandwidthHz: 3000}
			measured, ok, err := measureSurveyTarget(block, stream.Format, spec.SampleRateHz, float64(spec.CenterFrequencyHz), target)
			if err != nil {
				return nil, level, err
			}
			if !ok {
				return nil, level, errors.New("FT8 channel level unavailable")
			}
			level = measured
		}
		samples = mixFT8(block, samples)
	}
	offset := int(math.Round(slot.Sub(first).Seconds() * 32000))
	if offset < 0 || offset+15*32000 > len(samples) {
		return nil, level, errors.New("missed FT8 timing window during receiver startup")
	}
	return ft8USB(samples[offset : offset+15*32000]), level, nil
}

func (r *Runtime) ft8Window(stop <-chan struct{}, device SDRDevice, batch surveyTargetBatch, run *mapperRunContext) error {
	decoder, err := stationJT9()
	if err != nil {
		return err
	}
	target := batch.Targets[0]
	dial := target.FrequencyHz
	slot := time.Now().UTC().Add(1500 * time.Millisecond).Truncate(15 * time.Second).Add(15 * time.Second)
	select {
	case <-stop:
		return nil
	case <-time.After(time.Until(slot.Add(-1300 * time.Millisecond))):
	}
	spec := CaptureSpec{CenterFrequencyHz: int64(dial) - 500000, SampleRateHz: 8000000, IndependentGains: true, LNAGainDB: 24, VGAGainDB: 18}
	if device.Calibration != nil {
		spec.PPMCorrection = device.Calibration.PPMCorrection
	}
	ctx, cancel := context.WithTimeout(context.Background(), 55*time.Second)
	defer cancel()
	go func() {
		select {
		case <-stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	started := time.Now()
	rxCtx, finish := context.WithTimeout(ctx, 21*time.Second)
	audio, level, err := receiveFT8(rxCtx, device, spec, slot)
	finish()
	if surveyStopped(stop) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("FT8 capture: %w", err)
	}
	run.Capture = newMapperCapture(run, device, spec, batch, started, time.Now())
	run.Capture.setMapperSamples(ComplexSigned8, 17*2*spec.SampleRateHz, spec.SampleRateHz)
	work, err := os.MkdirTemp("", "gpsdr-ft8-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	file := filepath.Join(work, slot.Format("060102_150405")+".wav")
	if err := WriteMonoWAV(file, audio, 12000); err != nil {
		return err
	}
	command := exec.CommandContext(ctx, decoder, "-8", "-p", "15", "-a", work, "-t", work, file)
	command.Dir = work
	output, err := command.Output()
	if surveyStopped(stop) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("FT8 decoder: %w", err)
	}
	frames := parseFT8(string(output), slot.Format("150405"))
	active := len(frames) > 0
	key := mapperScopeKey(dial, run.Config)
	if active {
		id := NewID()
		path := filepath.Join(r.dataDirectory, "Recordings", slot.Format("2006-01-02"), id+"-ft8.wav")
		if err := WriteMonoWAV(path, audio, 12000); err != nil {
			return err
		}
		event := TransmissionEvent{ID: id, StartedAt: slot, DurationSeconds: 15, FrequencyHz: dial, BandwidthHz: 3000, DeviceID: device.ID,
			MapperJobID: run.JobID, MapperRecordKey: key, CaptureID: run.Capture.ID, Modulation: "USB", ProtocolName: ptr("FT8"),
			SignalDBFS: level.SignalDB, NoiseDBFS: level.NoiseDB, AudioPath: &path, DecoderMessages: frames, AnalysisStatus: "complete", Confidence: .99}
		if err := r.Events.Append(event); err != nil {
			return err
		}
	}
	target.BandwidthHz = 3000
	if !r.observeSurveyChannel(run, device, target, active, level, "USB", "", "") {
		return errors.New("FT8 observation could not be saved")
	}
	if active {
		r.mapper.SetDecodedMessages(dial, "ft8", frames, key)
	}
	run.Capture.Coverage.Outcome = "evaluated"
	return r.commitMapperCoverage(run, spec, time.Since(started))
}
