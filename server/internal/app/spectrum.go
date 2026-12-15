package app

import (
	"errors"
	"gpsdr.local/gpsdr/internal/metalfft"
	"math"
	"math/cmplx"
	"os"
	"runtime"
	"sync"
	"time"
)

const detectorFFTSize = 4096

var detectorFFT = newDetectorFFT()

type ChannelSpectrumLevel struct {
	SignalDB float64
	NoiseDB  float64
	PeakDB   float64
}

func MeasureChannelSpectrum(data []byte, format SampleFormat, sampleRate int, centerFrequency float64, channels []ChannelDefinition) (map[string]ChannelSpectrumLevel, error) {
	return measureChannelSpectrum(data, format, sampleRate, centerFrequency, channels, detectorFFT.transform)
}

func measureChannelSpectrum(data []byte, format SampleFormat, sampleRate int, centerFrequency float64, channels []ChannelDefinition, transform func([]complex128)) (map[string]ChannelSpectrumLevel, error) {
	return spectrumPlan(data, format, sampleRate, centerFrequency, channels, &detectorFFT, transform, 1)
}

// Split complete FFT hops, including the last off-grid window. Private
// peak arrays avoid contention and max reduction preserves serial results.
var wideDetector = newFFTPlan(16384)

func stationSpectrum(data []byte, format SampleFormat, sampleRate int, center float64, channels []ChannelDefinition) (map[string]ChannelSpectrumLevel, error) {
	plan := &detectorFFT
	if sampleRate >= 16_000_000 && len(data) >= 32768 {
		plan = &wideDetector
		if format == ComplexSigned8 && os.Getenv("GPSDR_METAL") == "1" {
			if peaks := metalfft.Peaks(data); peaks != nil {
				return stationLevels(peaks, sampleRate, center, channels), nil
			}
		}
	}
	workers := max(1, runtime.GOMAXPROCS(0)/2)
	return spectrumPlan(data, format, sampleRate, center, channels, plan, plan.transform, workers)
}

func spectrumPlan(data []byte, format SampleFormat, sampleRate int, centerFrequency float64, channels []ChannelDefinition, plan *detectorFFTPlan, transform func([]complex128), workers int) (map[string]ChannelSpectrumLevel, error) {
	fftSize := len(plan.hann)
	sampleCount := len(data) / 2
	if sampleRate <= 0 || sampleCount < fftSize {
		return nil, errors.New("capture is too short for spectrum analysis")
	}
	// Cover the entire buffer with 50%-overlapping Hann windows, including
	// the final partial hop. Peak-hold both signal and noise bins so bursts
	// are not diluted by long quiet portions of a capture.
	hop := fftSize / 2
	frames := 1 + (sampleCount-fftSize+hop-1)/hop
	workers = min(workers, max(1, frames/4))
	peaks := make([][]float64, workers)
	var wg sync.WaitGroup
	process := func(worker int) {
		defer wg.Done()
		accumulated := make([]float64, fftSize)
		peaks[worker] = accumulated
		buffer := make([]complex128, fftSize)
		for frame := worker; frame < frames; frame += workers {
			startSample := min(frame*hop, sampleCount-fftSize)
			for index := 0; index < fftSize; index++ {
				i, q := iqSample(data[(startSample+index)*2], data[(startSample+index)*2+1], format)
				buffer[index] = complex(i*plan.hann[index], q*plan.hann[index])
			}
			transform(buffer)
			for index, value := range buffer {
				power := (real(value)*real(value) + imag(value)*imag(value)) / float64(fftSize*fftSize)
				if power > accumulated[index] {
					accumulated[index] = power
				}
			}

		}
	}
	wg.Add(workers)
	for i := 1; i < workers; i++ {
		go process(i)
	}
	process(0)
	wg.Wait()
	accumulated := peaks[0]
	for _, other := range peaks[1:] {
		for i, v := range other {
			accumulated[i] = max(accumulated[i], v)
		}
	}
	if plan == &wideDetector {
		return stationLevels(accumulated, sampleRate, centerFrequency, channels), nil
	}
	return spectrumLevels(accumulated, sampleRate, centerFrequency, channels), nil
}
func spectrumLevels(accumulated []float64, sampleRate int, centerFrequency float64, channels []ChannelDefinition) map[string]ChannelSpectrumLevel {
	fftSize := len(accumulated)
	binWidth := float64(sampleRate) / float64(fftSize)
	levels := make(map[string]ChannelSpectrumLevel, len(channels))
	for _, channel := range channels {
		offset := channel.FrequencyHz - centerFrequency
		if math.Abs(offset) >= float64(sampleRate)/2 {
			continue
		}
		centerBin := int(math.Round(offset/binWidth)) % fftSize
		if centerBin < 0 {
			centerBin += fftSize
		}
		halfWidth := int(math.Ceil(channel.BandwidthHz / (2 * binWidth)))
		if halfWidth < 2 {
			halfWidth = 2
		}
		signalPower, peakPower, signalBins := 0.0, 0.0, 0
		for delta := -halfWidth; delta <= halfWidth; delta++ {
			power := accumulated[wrappedBin(centerBin+delta, fftSize)]
			signalPower += power
			if power > peakPower {
				peakPower = power
			}
			signalBins++
		}
		noisePower, noiseBins := 0.0, 0
		for _, direction := range []int{-1, 1} {
			for distance := halfWidth * 2; distance <= halfWidth*4; distance++ {
				noisePower += accumulated[wrappedBin(centerBin+direction*distance, fftSize)]
				noiseBins++
			}
		}
		signalPower /= float64(signalBins)
		noisePower /= float64(maxInt(noiseBins, 1))
		levels[channel.ID] = ChannelSpectrumLevel{SignalDB: 10 * math.Log10(math.Max(signalPower, 1e-15)),
			NoiseDB: 10 * math.Log10(math.Max(noisePower, 1e-15)), PeakDB: 10 * math.Log10(math.Max(peakPower, 1e-15))}
	}
	return levels
}

func BuildSpectrumSnapshot(spec CaptureSpec, data []byte, format SampleFormat) (SpectrumSnapshot, error) {
	const fftSize = 8192
	const outputBins = 4096
	if spec.SampleRateHz <= 0 || len(data)/2 < fftSize {
		return SpectrumSnapshot{}, errors.New("capture is too short for waterfall analysis")
	}
	values := make([]complex128, fftSize)
	for index := range values {
		i, q := iqSample(data[index*2], data[index*2+1], format)
		window := .5 - .5*math.Cos(2*math.Pi*float64(index)/float64(fftSize-1))
		values[index] = complex(i*window, q*window)
	}
	fftInPlace(values)
	bins := make([]float64, outputBins)
	group := fftSize / outputBins
	for output := range bins {
		power := 0.0
		for offset := 0; offset < group; offset++ {
			shifted := (output*group + offset + fftSize/2) % fftSize
			magnitude := cmplx.Abs(values[shifted])
			power += magnitude * magnitude / float64(fftSize*fftSize)
		}
		bins[output] = 10 * math.Log10(math.Max(power/float64(group), 1e-15))
	}
	halfSpan := float64(spec.SampleRateHz) / 2
	return SpectrumSnapshot{CenterFrequencyHz: float64(spec.CenterFrequencyHz), StartFrequencyHz: float64(spec.CenterFrequencyHz) - halfSpan,
		EndFrequencyHz: float64(spec.CenterFrequencyHz) + halfSpan, SampleRateHz: spec.SampleRateHz, BinsDBFS: bins, CapturedAt: time.Now()}, nil
}

type DeviceSpectrumSnapshot struct {
	DeviceID string `json:"deviceID"`
	SpectrumSnapshot
}

func (r *Runtime) updateSpectrum(deviceID string, spec CaptureSpec, data []byte, format SampleFormat) {
	snapshot, err := BuildSpectrumSnapshot(spec, data, format)
	if err != nil {
		return
	}
	r.mu.Lock()
	r.spectrum = snapshot
	if r.deviceSpectra == nil {
		r.deviceSpectra = make(map[string]SpectrumSnapshot)
	}
	if deviceID != "" {
		r.deviceSpectra[deviceID] = snapshot
	}
	r.mu.Unlock()
}

func wrappedBin(index, size int) int {
	index %= size
	if index < 0 {
		index += size
	}
	return index
}

func fftInPlace(values []complex128) {
	size := len(values)
	for i, j := 1, 0; i < size; i++ {
		bit := size >> 1
		for ; j&bit != 0; bit >>= 1 {
			j ^= bit
		}
		j ^= bit
		if i < j {
			values[i], values[j] = values[j], values[i]
		}
	}
	for length := 2; length <= size; length <<= 1 {
		angle := -2 * math.Pi / float64(length)
		step := complex(math.Cos(angle), math.Sin(angle))
		for start := 0; start < size; start += length {
			rotation := complex(1.0, 0)
			for offset := 0; offset < length/2; offset++ {
				even := values[start+offset]
				odd := values[start+offset+length/2] * rotation
				values[start+offset] = even + odd
				values[start+offset+length/2] = even - odd
				rotation *= step
			}
		}
	}
}

// Both the Hann window and the FFT's bit swaps and rotation recurrence
// are invariant across overlapping frames. Preserve the baseline recurrence
// and butterfly order to keep numerical differences to rounding error.
type detectorFFTPlan struct {
	hann      []float64
	swaps     [][2]int
	rotations [][]complex128
}

func newDetectorFFT() detectorFFTPlan {
	return newFFTPlan(detectorFFTSize)
}
func newFFTPlan(size int) detectorFFTPlan {
	plan := detectorFFTPlan{hann: make([]float64, size)}
	for i := range plan.hann {
		plan.hann[i] = .5 - .5*math.Cos(2*math.Pi*float64(i)/float64(size-1))
	}
	for i, j := 1, 0; i < size; i++ {
		bit := size >> 1
		for ; j&bit != 0; bit >>= 1 {
			j ^= bit
		}
		j ^= bit
		if i < j {
			plan.swaps = append(plan.swaps, [2]int{i, j})
		}
	}
	for length := 2; length <= size; length <<= 1 {
		angle := -2 * math.Pi / float64(length)
		step := complex(math.Cos(angle), math.Sin(angle))
		rotation := complex(1.0, 0)
		row := make([]complex128, length/2)
		for i := range row {
			row[i] = rotation
			rotation *= step
		}
		plan.rotations = append(plan.rotations, row)
	}
	return plan
}

func (plan *detectorFFTPlan) transform(values []complex128) {
	for _, swap := range plan.swaps {
		i, j := swap[0], swap[1]
		values[i], values[j] = values[j], values[i]
	}
	for _, rotations := range plan.rotations {
		half := len(rotations)
		for start := 0; start < len(values); start += half * 2 {
			for offset, rotation := range rotations {
				even := values[start+offset]
				odd := values[start+offset+half] * rotation
				values[start+offset] = even + odd
				values[start+offset+half] = even - odd
			}
		}
	}
}
