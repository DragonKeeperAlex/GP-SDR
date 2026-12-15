//go:build darwin && cgo && metal

package metalfft

/*
#cgo LDFLAGS: -framework Foundation -framework Metal
#include <stdlib.h>
int setupFFT(const char *);
int runFFT(int, const void *, unsigned, float *);
*/
import "C"
import (
	_ "embed"
	"log"
	"math"
	"sync"
	"unsafe"
)

//go:embed fft.metal
var source string
var once sync.Once
var available = make(chan int, 2)

func Peaks(data []byte) []float64 {
	if len(data) < 32768 || len(data) > 8<<20 || len(data)%2 != 0 {
		return nil
	}
	once.Do(func() {
		s := C.CString(source)
		defer C.free(unsafe.Pointer(s))
		for i, n := 0, int(C.setupFFT(s)); i < n; i++ {
			available <- i
		}
	})
	select {
	case i := <-available:
		raw := make([]float32, 16384)
		if C.runFFT(C.int(i), unsafe.Pointer(&data[0]), C.uint(len(data)/2), (*C.float)(unsafe.Pointer(&raw[0]))) == 0 {
			log.Printf("Metal FFT device %d failed, falling back to CPU", i)
			return nil
		}
		out := make([]float64, len(raw))
		for j, v := range raw {
			if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) || v < 0 {
				return nil
			}
			out[j] = float64(v)
		}
		available <- i
		return out
	default:
		return nil
	}
}
