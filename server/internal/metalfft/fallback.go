//go:build !darwin || !cgo || !metal

package metalfft

func Peaks([]byte) []float64 { return nil }
