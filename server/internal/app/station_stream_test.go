package app

import (
	"bytes"
	"testing"
)

func TestStationDiagnosticTail(t *testing.T) {
	var d stationDiagnostic
	var full []byte
	for _, size := range []int{1, 300, 1800, 10000, 17, 2048, 0, 2000} {
		chunk := bytes.Repeat([]byte{byte(size)}, size)
		full = append(full, chunk...)
		n, err := d.Write(chunk)
		if err != nil || n != size || !bytes.Equal(d, full[max(0, len(full)-2048):]) {
			t.Fatal(size, n, err)
		}
	}
}
