package main

import (
	"bytes"
	"encoding/binary"
	"math"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// samples of a sine (or DC with hz 0) at 48 kHz.
func tone(hz, amp float64, n int) []float64 {
	x := make([]float64, n)
	for i := range x {
		if hz == 0 {
			x[i] = amp
		} else {
			x[i] = amp * math.Sin(2*math.Pi*hz*float64(i)/speakerRate)
		}
	}
	return x
}

func peak(x []float64) float64 {
	var p float64
	for _, v := range x {
		p = math.Max(p, math.Abs(v))
	}
	return p
}

func stereoLeft(b []byte) []float64 {
	var x []float64
	for i := 0; i+3 < len(b); i += 4 {
		x = append(x, float64(int16(binary.LittleEndian.Uint16(b[i:]))))
	}
	return x
}

// The high-pass removes DC and lets 1 kHz through.
func TestHighPass(t *testing.T) {
	var f biquad
	dc := tone(0, 10000, speakerRate) // 1 s
	for i := range dc {
		dc[i] = f.highPass(dc[i])
	}
	if p := peak(dc[len(dc)-speakerRate/10:]); p > 1 {
		t.Errorf("DC: %.3f left after 1 s, want under 1", p)
	}

	f = biquad{}
	k := tone(1000, 10000, speakerRate/2)
	for i := range k {
		k[i] = f.highPass(k[i])
	}
	if r := peak(k[len(k)-speakerRate/10:]) / 10000; r < 0.98 || r > 1.01 {
		t.Errorf("1 kHz: passed at %.3f of its level, want about 1", r)
	}

	// The same through the whole chain at full volume.
	s := &Speaker{gain: 1, target: 1, limit: 1}
	out := stereoLeft(s.shape(tone(0, 10000, speakerRate)))
	if p := peak(out[len(out)-speakerRate/10:]); p > 1 {
		t.Errorf("DC through the speaker: %.0f left", p)
	}
}

// The limiter never lets anything past -1 dBFS, however loud or sudden.
func TestLimiterCeiling(t *testing.T) {
	s := &Speaker{gain: 1, target: 1, limit: 1}
	in := append(tone(0, 0, 4800), tone(1000, 32767, speakerRate)...) // silence, then a full-scale tone at once
	for i := 0; i < 4800; i++ {
		v := 32767.0
		if i%48 >= 24 {
			v = -32768
		}
		in = append(in, v) // a full-scale square wave
	}
	out := stereoLeft(s.shape(in))
	if p := peak(out); p > limitCeiling {
		t.Errorf("peak %.0f, past the ceiling %.0f", p, limitCeiling)
	}
	var l Speaker
	l.limit = 1
	for _, v := range []float64{1e6, -1e6, 40000, 29205, -32768, 100} {
		if got := l.limitPeak(v); math.Abs(got) > limitCeiling {
			t.Errorf("limitPeak(%.0f) = %.0f, past the ceiling", v, got)
		}
	}
	// A quiet sound after the loud one comes back to its own level (release).
	quiet := stereoLeft(s.shape(tone(1000, 3000, speakerRate)))
	if r := peak(quiet[len(quiet)-speakerRate/10:]) / 3000; r < 0.95 {
		t.Errorf("quiet sound after a loud one at %.2f of its level", r)
	}
}

// A volume change glides over about 30 ms instead of jumping.
func TestVolumeRamp(t *testing.T) {
	s := NewSpeaker()
	s.SetVolume(10)
	n := int(gainRamp / sampleDuration)
	s.shape(make([]float64, n/2))
	if s.gain <= volumeGain(5) || s.gain >= volumeGain(10) {
		t.Errorf("half way through the ramp the gain is %.3f, want between %.3f and %.3f", s.gain, volumeGain(5), volumeGain(10))
	}
	s.shape(make([]float64, n))
	if s.gain != volumeGain(10) {
		t.Errorf("after the ramp the gain is %.3f, want %.3f", s.gain, volumeGain(10))
	}
}

// lockedBuffer is a log the chime's goroutine can write while the test reads it.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuffer) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

func testDot() *Dot {
	return &Dot{cfg: &Config{Timezone: "UTC"}, spk: NewSpeaker(), settings: DefaultSettings(), volume: 5,
		stateNow: make(chan struct{}, 1)}
}

// A volume press while the speaker is open changes only the volume: no chime,
// and the speaker is neither closed nor reopened.
func TestVolumePressWhilePlaying(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "pcm")
	if err != nil {
		t.Fatal(err)
	}
	d := testDot()
	open := &PCM{f: f, Channels: 2, Rate: speakerRate, FrameBytes: 4}
	d.spk.pcm = open // as if the tablet's sound (or speech) were playing

	var log lockedBuffer
	logger.SetOutput(&log)
	defer logger.SetOutput(os.Stderr)

	d.ownJob(ButtonEvent{Button: btnUp})
	time.Sleep(100 * time.Millisecond) // a chime would have run by now
	if !d.spk.Playing() || d.spk.pcm != open {
		t.Errorf("the speaker was closed or reopened")
	}
	if !speakMu.TryLock() {
		t.Errorf("speakMu is held")
	} else {
		speakMu.Unlock()
	}
	if strings.Contains(log.String(), "chime") {
		t.Errorf("the chime ran: %s", log.String())
	}
	if d.volume != 6 || d.spk.target != volumeGain(6) {
		t.Errorf("volume %d, gain target %.2f; want 6, %.2f", d.volume, d.spk.target, volumeGain(6))
	}

	// With nothing playing, the press does chime. (Here the speaker can't open,
	// so the chime's attempt shows in the log.)
	d.spk.mu.Lock()
	d.spk.pcm = nil
	d.spk.mu.Unlock()
	d.ownJob(ButtonEvent{Button: btnDown})
	time.Sleep(100 * time.Millisecond)
	if !strings.Contains(log.String(), "chime") {
		t.Errorf("with nothing playing, the press didn't try to chime")
	}
}

// The chime is softer: peak 3000, 660 Hz then 880 Hz, same lengths.
func TestChime(t *testing.T) {
	c := chime()
	var x []float64
	for i := 0; i+1 < len(c); i += 2 {
		x = append(x, float64(int16(binary.LittleEndian.Uint16(c[i:]))))
	}
	if p := peak(x); p > 3000 || p < 2900 {
		t.Errorf("chime peak %.0f, want 3000", p)
	}
	if want := int(0.12*48000) + int(0.22*48000); len(x) != want {
		t.Errorf("chime is %d samples, want %d", len(x), want)
	}
	crossings := func(y []float64) float64 {
		n := 0
		for i := 1; i < len(y); i++ {
			if (y[i-1] < 0) != (y[i] < 0) {
				n++
			}
		}
		return float64(n) / 2 / (float64(len(y)) / 48000)
	}
	first, second := x[:int(0.12*48000)], x[int(0.12*48000):]
	if hz := crossings(first); math.Abs(hz-660) > 15 {
		t.Errorf("first note about %.0f Hz, want 660", hz)
	}
	if hz := crossings(second); math.Abs(hz-880) > 15 {
		t.Errorf("second note about %.0f Hz, want 880", hz)
	}
}

// A chunk is silence only if every sample is within ±8.
func TestSilent(t *testing.T) {
	c := make([]byte, tabletChunk)
	if !silent(c) {
		t.Error("zeros aren't silent")
	}
	minus8 := int16(-8)
	binary.LittleEndian.PutUint16(c[100:], uint16(minus8))
	if !silent(c) {
		t.Error("-8 isn't silent")
	}
	binary.LittleEndian.PutUint16(c[200:], uint16(int16(9)))
	if silent(c) {
		t.Error("9 counts as silent")
	}
}

// The queue keeps at most tabletQueue chunks, dropping the oldest beyond that.
func TestChunkQueue(t *testing.T) {
	q := newChunkQueue()
	for i := 0; i < tabletQueue+3; i++ {
		q.push([]byte{byte(i)})
	}
	if n, _ := q.state(); n != tabletQueue {
		t.Fatalf("%d chunks kept, want %d", n, tabletQueue)
	}
	if b := q.pop(); b[0] != 3 {
		t.Errorf("oldest kept is %d, want 3", b[0])
	}
	if time.Duration(tabletQueue)*20*time.Millisecond > 150*time.Millisecond {
		t.Errorf("queue holds more than 150 ms")
	}
}
