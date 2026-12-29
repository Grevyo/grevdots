package main

import (
	"encoding/binary"
	"math"
	"math/rand"
	"path/filepath"
	"testing"
	"time"
)

// madeUpRoom is a microphone hearing the speaker through a made-up room:
// a direct path delay samples late, a few echoes, and a little speaker distortion.
type madeUpRoom struct{ path []float64 }

func newRoom(delay int, gain float64, r *rand.Rand) madeUpRoom {
	p := make([]float64, delay+500)
	p[delay] = gain
	for i := delay + 1; i < len(p); i++ {
		p[i] = gain * 0.25 * r.NormFloat64() * math.Exp(-float64(i-delay)/90)
	}
	return madeUpRoom{p}
}

func (m madeUpRoom) hear(ref []float64, bend float64) []float64 {
	out := make([]float64, len(ref))
	for i := range ref {
		for j, h := range m.path {
			if i < j {
				break
			}
			v := ref[i-j]
			out[i] += h * (v + bend*v*math.Abs(v)/2e6)
		}
	}
	return out
}

// music is chords over a beat; speechish is a voice-like buzz in syllables.
func music(n int, level float64, r *rand.Rand) []float64 {
	out := make([]float64, n)
	low := 0.0
	notes := []float64{110, 220, 277, 330, 440, 660, 1320}
	for i := range out {
		t := float64(i) / micRate
		bar := math.Floor(t * 2)
		for k, f := range notes {
			out[i] += math.Sin(2*math.Pi*f*math.Pow(2, math.Mod(bar*float64(k+3), 5)/12)*t) / float64(k+2)
		}
		low += 0.4 * (r.NormFloat64() - low)
		out[i] += low * (0.2 + 2*math.Exp(-math.Mod(t*2, 1)*12))
		out[i] *= level
	}
	return out
}

func speechish(n int, level float64) []float64 {
	out := make([]float64, n)
	for i := range out {
		t := float64(i) / micRate
		env := math.Max(0, math.Sin(2*math.Pi*3*t))
		for h := 1.0; h < 20; h++ {
			out[i] += level * env * math.Sin(2*math.Pi*140*h*t+h) / h
		}
	}
	return out
}

func sum(a, b []float64) []float64 {
	out := make([]float64, len(a))
	for i := range a {
		out[i] = a[i] + b[i]
	}
	return out
}

func loud(x []float64) float64 {
	var s float64
	for _, v := range x {
		s += v * v
	}
	return math.Sqrt(s / float64(len(x)))
}

// run cleans mic in periods, giving samples at micRate and the microphones' own scale.
func run(e *echoCanceller, mic, ref []float64) []float64 {
	var out []float64
	for i := 0; i+micPeriod <= len(mic); i += micPeriod {
		b := e.clean(mic[i:i+micPeriod], ref[i:i+micPeriod])
		for j := 0; j < len(b); j += 2 {
			out = append(out, float64(int16(binary.LittleEndian.Uint16(b[j:])))*256/micGain)
		}
	}
	return out
}

func TestFFT(t *testing.T) {
	f := newFFT(16)
	x := make([]complex128, 16)
	for i := range x {
		x[i] = complex(float64(i*i%7), 0)
	}
	was := append([]complex128(nil), x...)
	f.transform(x, false)
	var want complex128
	for i, v := range was {
		a := -2 * math.Pi * 3 * float64(i) / 16
		want += v * complex(math.Cos(a), math.Sin(a))
	}
	if d := x[3] - want; math.Hypot(real(d), imag(d)) > 1e-9 {
		t.Fatalf("bin 3 is %v, want %v", x[3], want)
	}
	f.transform(x, true)
	for i := range x {
		if math.Abs(real(x[i])-real(was[i])) > 1e-9 {
			t.Fatal("there and back isn't the same")
		}
	}
}

func TestMusicIsTakenOut(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	const n = 12 * micRate
	ref := music(n, 400000, r)
	for name, bend := range map[string]float64{"clean speaker": 0, "bent speaker": 0.3} {
		mic := newRoom(37, 0.3, r).hear(ref, bend)
		out := run(newEchoCanceller(37), mic, ref)
		drop := 20 * math.Log10(loud(mic[8*micRate:])/loud(out[8*micRate:]))
		t.Logf("%s: %.1f dB quieter", name, drop)
		if drop < 15 {
			t.Errorf("%s: only %.1f dB quieter", name, drop)
		}
	}
}

func TestSpeechOverMusicIsKept(t *testing.T) {
	r := rand.New(rand.NewSource(2))
	const n = 16 * micRate
	ref := music(n, 400000, r)
	echo := newRoom(37, 0.3, r).hear(ref, 0.1)
	voice := speechish(n, 12000)
	clear(voice[:8*micRate]) // it starts talking once the filter's settled
	out := run(newEchoCanceller(37), sum(echo, voice), ref)
	from := 9 * micRate
	wrong := make([]float64, n-from)
	for i := range wrong {
		wrong[i] = out[from+i] - voice[from+i]
	}
	before := 20 * math.Log10(loud(voice[from:])/loud(echo[from:]))
	after := 20 * math.Log10(loud(voice[from:])/loud(wrong))
	t.Logf("voice against everything else: %.1f dB, was %.1f dB", after, before)
	if after < before+12 {
		t.Errorf("only %.1f dB better", after-before)
	}
}

func TestDelayALittleOut(t *testing.T) {
	r := rand.New(rand.NewSource(6))
	const n = 10 * micRate
	ref := music(n, 400000, r)
	mic := newRoom(137, 0.3, r).hear(ref, 0)
	for _, delay := range []int{100, 137, 180} {
		out := run(newEchoCanceller(delay), mic, ref)
		if drop := 20 * math.Log10(loud(mic[8*micRate:])/loud(out[8*micRate:])); drop < 20 {
			t.Errorf("thinking it's %d rather than 137: only %.1f dB quieter", delay, drop)
		}
	}
}

func TestQuietRoomIsUntouched(t *testing.T) {
	voice := speechish(2*micRate, 12000)
	out := run(newEchoCanceller(37), voice, make([]float64, len(voice)))
	for i := range out {
		if math.Abs(out[i]-voice[i]) > 32 { // 16-bit rounding
			t.Fatalf("sample %d changed: %v, was %v", i, out[i], voice[i])
		}
	}
}

func TestDotMovedMidSong(t *testing.T) {
	r := rand.New(rand.NewSource(3))
	const n = 20 * micRate
	ref := music(n, 400000, r)
	a, b := newRoom(37, 0.3, r).hear(ref, 0), newRoom(60, -0.2, r).hear(ref, 0)
	mic := append(append([]float64(nil), a[:n/2]...), b[n/2:]...)
	out := run(newEchoCanceller(37), mic, ref)
	for s := 0; s < 20; s++ {
		m, o := loud(mic[s*micRate:(s+1)*micRate]), loud(out[s*micRate:(s+1)*micRate])
		if o > 1.1*m {
			t.Errorf("second %d is louder than leaving it alone (%.0f, was %.0f)", s, o, m)
		}
	}
	if drop := 20 * math.Log10(loud(mic[17*micRate:])/loud(out[17*micRate:])); drop < 15 {
		t.Errorf("only %.1f dB after being moved", drop)
	}
}

func TestDelayFromChime(t *testing.T) {
	configPath = filepath.Join(t.TempDir(), "grevdots.json")
	defer echoLag.Store(-1)
	r := rand.New(rand.NewSource(4))
	b := chime()
	ref := make([]float64, 5*micRate/4)
	for i := 0; i*6+1 < len(b); i++ { // every third sample: 48 kHz to 16 kHz
		ref[micRate/5+i] = float64(int16(binary.LittleEndian.Uint16(b[i*6:]))) * 256
	}
	mic := newRoom(37, 0.3, r).hear(ref, 0)
	for i := range mic {
		mic[i] += 40000 + 300*r.NormFloat64() // microphones that don't sit at zero
	}
	chimeHeard(mic, ref)
	got, ok := loadEchoDelay()
	if !ok || got < 37-echoMargin/2 || got > 37+echoMargin/2 || int(echoLag.Load()) != got {
		t.Fatalf("delay %d (stored %v), want about 37", got, ok)
	}
	noise := make([]float64, len(ref))
	for i := range noise {
		noise[i] = 50000 * r.NormFloat64()
	}
	chimeHeard(noise, ref)
	if n, _ := loadEchoDelay(); n != got {
		t.Error("noise changed the delay")
	}
}

func TestMusicGoesDownAndBack(t *testing.T) {
	duck.until = time.Time{}
	p := tabletPlayer{gain: 1}
	pcm := make([]byte, tabletChunk)
	for i := 0; i < len(pcm); i += 2 {
		binary.LittleEndian.PutUint16(pcm[i:], 10000)
	}
	last := func(b []byte) int16 { return int16(binary.LittleEndian.Uint16(b[len(b)-2:])) }
	if last(p.scale(pcm, 1)) != 10000 {
		t.Error("changed while not ducked")
	}
	if v := last(p.scale(pcm, duckLevel)); v != 2000 {
		t.Errorf("ducked to %d, want 2000", v)
	}
	if v := last(p.scale(pcm, 1)); v != 10000 {
		t.Errorf("came back to %d", v)
	}
	first, second := holdMusic(), holdMusic()
	first()
	first() // twice is once
	if !musicDucked() {
		t.Error("back up while the other still listens")
	}
	second()
	if musicDucked() {
		t.Error("still down")
	}
	duckFor(time.Minute)
	if !musicDucked() {
		t.Error("back up before the tablet stopped it")
	}
	musicStopped()
	if musicDucked() {
		t.Error("the next song would start quiet")
	}
	if !asksToStop("Stop the music, please") || !asksToStop("pause") || asksToStop("find the next bus stops") {
		t.Error("asksToStop")
	}
}

func TestFloorComesDownWithTheMusic(t *testing.T) {
	const d = 16 * time.Millisecond
	talk := func(music bool) verdict {
		r := newRecording(400) // what the music left at its usual loudness
		r.music = music
		for i := 0; i < 40; i++ {
			r.add(80, d) // turned down
		}
		for i := 0; i < 60; i++ {
			r.add(700, d)
		}
		for i := 0; i < 400; i++ {
			if v := r.add(80, d); v != keepOn {
				return v
			}
		}
		return keepOn
	}
	if talk(true) != done {
		t.Error("someone talking over music wasn't heard")
	}
	if talk(false) != nothing {
		t.Error("the floor moved without music")
	}
}

func BenchmarkClean(b *testing.B) {
	r := rand.New(rand.NewSource(5))
	ref := music(micRate, 400000, r)
	mic := newRoom(37, 0.3, r).hear(ref, 0)
	e := newEchoCanceller(37)
	b.ResetTimer()
	for i := 0; i < b.N; i++ { // one is a second of sound
		run(e, mic, ref)
	}
}
