package main

import (
	"testing"
)

// The resampler must never read past a chunk, at any rate or chunk size.
func TestResampleChunks(t *testing.T) {
	for _, rate := range []int{8000, 16000, 22050, 24000, 44100, 48000} {
		for _, size := range []int{1, 2, 3, 100, 1024, 4410} {
			s := &Speaker{rate: rate, gain: 1, pos: -1}
			var out int
			chunk := make([]byte, size*2)
			for i := range chunk {
				chunk[i] = byte(i)
			}
			for k := 0; k < 50; k++ {
				out += len(s.resample(chunk))
			}
			want := float64(size*50) * 48000 / float64(rate)
			if d := float64(out) - want; d > 2 || d < -2 {
				t.Errorf("rate %d size %d: %d frames, want about %.0f", rate, size, out, want)
			}
		}
	}
}

// A 48 kHz sound passes through unchanged.
func TestResampleSameRate(t *testing.T) {
	s := &Speaker{rate: 48000, gain: 1, pos: -1}
	in := []byte{1, 0, 2, 0, 3, 0, 4, 0}
	var got []float64
	for k := 0; k < 2; k++ {
		got = append(got, s.resample(in)...)
	}
	want := []float64{0, 1, 2, 3, 4, 1, 2, 3}
	if len(got) != len(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v want %v", got, want)
		}
	}
}
