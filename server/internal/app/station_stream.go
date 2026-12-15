package app

import (
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"
	"unicode"
)

// Keep only the latest helper diagnostics. A healthy stream can run for
// days, and an error at shutdown is usually more useful than startup text.
// Read only after cmd.Wait has joined the stderr copier.
type stationDiagnostic []byte

func (d *stationDiagnostic) Write(p []byte) (int, error) {
	const limit = 2048
	n := len(p)
	if n >= limit {
		*d = append((*d)[:0], p[n-limit:]...)
	} else {
		if excess := len(*d) + n - limit; excess > 0 {
			*d = (*d)[:copy(*d, (*d)[excess:])]
		}
		*d = append(*d, p...)
	}
	return n, nil
}
func (s *stationStream) failed(err error) error {
	tail, _ := s.cmd.Stderr.(*stationDiagnostic)
	s.close()
	if tail != nil {
		detail := strings.TrimSpace(strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return ' '
			}
			return r
		}, string(*tail)))
		if detail != "" {
			return fmt.Errorf("Pluto window failed: %w (%s)", err, detail)
		}
	}
	return fmt.Errorf("Pluto window failed (requires gpsdr-soapy 5): %w", err)
}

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
		cmd.Stderr = new(stationDiagnostic)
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
		return nil, "", s.failed(err)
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
		return nil, "", s.failed(err)
	case <-stop:
	case <-timer.C:
	}
	s.cmd.Process.Kill()
	<-done
	s.close()
	return nil, "", fmt.Errorf("Pluto window interrupted or timed out")
}
