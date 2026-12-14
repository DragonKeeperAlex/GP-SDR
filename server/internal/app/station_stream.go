package app

import (
	"fmt"
	"io"
	"os/exec"
	"time"
)

// A single native job owns both pipes. Only reuse a helper with identical
// gain, correction, rate and filter settings. Retuning is request driven.
type stationStream struct {
	cmd  *exec.Cmd
	in   io.WriteCloser
	out  io.ReadCloser
	spec CaptureSpec
}

func (s *stationStream) close() {
	if s.cmd == nil {
		return
	}
	s.in.Close()
	cmd := s.cmd
	timer := time.AfterFunc(time.Second, func() { _ = cmd.Process.Kill() })
	s.cmd.Wait()
	timer.Stop()
	*s = stationStream{}
}

func (s *stationStream) capture(device SDRDevice, spec CaptureSpec, d time.Duration, stop <-chan struct{}) ([]byte, SampleFormat, error) {
	key := spec
	key.CenterFrequencyHz = 0
	if s.spec != key {
		s.close()
	}
	if s.cmd == nil {
		def, err := BuildCaptureCommand(device, spec)
		if err != nil {
			return nil, "", err
		}
		cmd := exec.Command(def.Executable, append(def.Arguments, "--windows", "1")...)
		in, err := cmd.StdinPipe()
		if err != nil {
			return nil, "", err
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			in.Close()
			return nil, "", err
		}
		if err = cmd.Start(); err != nil {
			in.Close()
			out.Close()
			return nil, "", err
		}
		*s = stationStream{cmd, in, out, key}
	}
	samples := int64(spec.SampleRateHz) * int64(d/time.Millisecond) / 1000
	data := make([]byte, samples*2)
	if _, err := fmt.Fprintln(s.in, spec.CenterFrequencyHz, samples); err != nil {
		s.close()
		return nil, "", err
	}
	done := make(chan error, 1)
	go func() { _, err := io.ReadFull(s.out, data); done <- err }()
	timer := time.NewTimer(20*time.Second + d)
	defer timer.Stop()
	select {
	case err := <-done:
		if err == nil {
			return data, ComplexSigned8, nil
		}
		s.close()
		return nil, "", fmt.Errorf("Pluto window failed (requires gpsdr-soapy 5): %w", err)
	case <-stop:
	case <-timer.C:
	}
	s.cmd.Process.Kill()
	<-done
	s.close()
	return nil, "", fmt.Errorf("Pluto window interrupted or timed out")
}
