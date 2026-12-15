package app

import (
	"math/rand"
	"testing"
)

func TestP25SyncAmplitudeAndNoise(t *testing.T) {
	const pattern uint64 = 0x5575f5ff77ff
	for _, amplitude := range []int16{20, 200, 2000} {
		pcm := make([]int16, 480)
		rng := rand.New(rand.NewSource(42))
		for i := range pcm {
			pcm[i] = int16(rng.Intn(7) - 3)
		}
		for i := 0; i < 24; i++ {
			sign := int16(1)
			if pattern>>(46-2*i)&2 != 0 {
				sign = -1
			}
			for j := 0; j < 10; j++ {
				pcm[100+i*10+j] += sign * amplitude
			}
		}
		if !p25Sync(pcm, 48000) {
			t.Errorf("missed sync at amplitude %d", amplitude)
		}
	}
}

func TestP25SyncNegativeControls(t *testing.T) {
	rng := rand.New(rand.NewSource(9))
	for trial := 0; trial < 20; trial++ {
		pcm := make([]int16, 2400)
		for i := range pcm {
			pcm[i] = int16(rng.Intn(4001) - 2000)
		}
		if p25Sync(pcm, 48000) {
			t.Fatal("random noise matched sync")
		}
	}
	if p25Sync(make([]int16, 2400), 48000) {
		t.Fatal("silence matched sync")
	}
}
