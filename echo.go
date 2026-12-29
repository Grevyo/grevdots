package main

// Hearing over music: the Dot's own sound is taken out of what its microphones
// hear. Channels 7 and 8 of the capture are what the speaker is playing (the
// reference); an adaptive filter learns how that reaches the microphones and
// subtracts it.

import (
	"math"
	"math/cmplx"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	echoBlock  = 128 // samples (8 ms); half a microphone period, so cleaning adds no delay
	echoFFT    = 2 * echoBlock
	echoParts  = 8   // blocks of echo the filter covers (64 ms)
	echoMargin = 96  // samples the reference is kept ahead of the echo: the chime's notes repeat, so the delay found can be late
	echoMaxLag = 800 // longest speaker-to-microphone delay looked for (50 ms)

	echoStep     = 0.4  // how fast the filter learns
	echoFloor    = 0.01 // of the average loudness, so silent frequencies don't blow up
	echoSmooth   = 0.2  // how much each block counts towards the loudness being compared
	echoBetter   = 0.7  // the learning filter replaces the one in use when what it leaves is below this
	echoWorse    = 2.0  // and starts again from the one in use when it leaves this much more
	echoHarm     = 1.5  // the one in use is thrown away if it leaves this much more than doing nothing
	echoReport   = 30 * time.Second
	chimeSure    = 0.8 // how well the chime must match to trust the delay
	chimeTail    = 150 * time.Millisecond
	chimeMinimum = 1e6 // mean square of the reference below which the chime was too quiet to use
)

// echoRef is the speaker loopback's channels.
var echoRef = []int{7, 8}

// fft is a fixed-size complex transform.
type fft struct {
	n   int
	rev []int
	tw  []complex128
}

func newFFT(n int) *fft {
	f := &fft{n: n, rev: make([]int, n), tw: make([]complex128, n/2)}
	for i := 1; i < n; i++ {
		f.rev[i] = f.rev[i>>1] >> 1
		if i&1 == 1 {
			f.rev[i] |= n >> 1
		}
	}
	for i := range f.tw {
		f.tw[i] = cmplx.Rect(1, -2*math.Pi*float64(i)/float64(n))
	}
	return f
}

func (f *fft) transform(x []complex128, inverse bool) {
	for i, j := range f.rev {
		if i < j {
			x[i], x[j] = x[j], x[i]
		}
	}
	for size := 2; size <= f.n; size *= 2 {
		half, step := size/2, f.n/size
		for start := 0; start < f.n; start += size {
			for k := 0; k < half; k++ {
				w := f.tw[k*step]
				if inverse {
					w = complex(real(w), -imag(w))
				}
				a, b := x[start+k], x[start+k+half]*w
				x[start+k], x[start+k+half] = a+b, a-b
			}
		}
	}
	if inverse {
		s := complex(1/float64(f.n), 0)
		for i := range x {
			x[i] *= s
		}
	}
}

type echoFilter [echoParts][]complex128

func newEchoFilter() (f echoFilter) {
	for i := range f {
		f[i] = make([]complex128, echoFFT)
	}
	return
}

func (f *echoFilter) copyFrom(from *echoFilter) {
	for i := range f {
		copy(f[i], from[i])
	}
}

func (f *echoFilter) clear() {
	for i := range f {
		clear(f[i])
	}
}

// echoCanceller is a partitioned-block frequency-domain filter with two copies:
// learn follows the echo all the time, and use (which makes the sound the rest
// of the Dot hears) only takes over what learn found when it's clearly better.
// Someone talking pulls learn off course but not use.
type echoCanceller struct {
	fft        *fft
	ref        echoFilter // the reference's recent blocks, transformed; newest at head
	use, learn echoFilter
	head, tidy int
	last       []float64 // the previous block of reference
	power      []float64
	spec       []complex128

	useErr, learnErr, micPower float64 // smoothed

	delay   int
	delayed []float64 // reference held back to line up with the echo

	before, after float64 // since the last report
	reported      time.Duration
}

func newEchoCanceller(delay int) *echoCanceller {
	e := &echoCanceller{fft: newFFT(echoFFT), ref: newEchoFilter(), use: newEchoFilter(), learn: newEchoFilter(),
		last: make([]float64, echoBlock), power: make([]float64, echoFFT), spec: make([]complex128, echoFFT)}
	e.setDelay(delay)
	return e
}

func (e *echoCanceller) setDelay(delay int) {
	e.delay = delay
	e.delayed = make([]float64, max(delay-echoMargin, 0))
	e.ref.clear()
	e.use.clear()
	e.learn.clear()
	clear(e.last)
	e.useErr, e.learnErr, e.micPower = 0, 0, 0
}

// left is what's left of mic once filter's idea of the echo is taken out.
func (e *echoCanceller) left(filter *echoFilter, mic, out []float64) (power float64) {
	clear(e.spec)
	for p := range filter {
		x := e.ref[(e.head+p)%echoParts]
		for k, w := range filter[p] {
			e.spec[k] += w * x[k]
		}
	}
	e.fft.transform(e.spec, true)
	for i := range out {
		out[i] = mic[i] - real(e.spec[echoBlock+i])
		power += out[i] * out[i]
	}
	return power
}

// block cleans echoBlock samples, given the reference already lined up.
func (e *echoCanceller) block(mic, ref []float64) []float64 {
	e.head = (e.head + echoParts - 1) % echoParts
	x := e.ref[e.head]
	for i := range echoBlock {
		x[i], x[echoBlock+i] = complex(e.last[i], 0), complex(ref[i], 0)
	}
	copy(e.last, ref)
	e.fft.transform(x, false)

	var mean float64
	for k := range e.power {
		e.power[k] = 0
		for p := range e.ref {
			re, im := real(e.ref[p][k]), imag(e.ref[p][k])
			e.power[k] += re*re + im*im
		}
		mean += e.power[k] / echoFFT
	}
	if mean < 1 { // nothing playing: what the microphones hear is already clean
		return append([]float64(nil), mic...)
	}

	out, wrong := make([]float64, echoBlock), make([]float64, echoBlock)
	useNow := e.left(&e.use, mic, out)
	learnNow := e.left(&e.learn, mic, wrong)
	var micNow float64
	for _, v := range mic {
		micNow += v * v
	}

	// learn from what was left
	for i := range echoBlock {
		e.spec[i], e.spec[echoBlock+i] = 0, complex(wrong[i], 0)
	}
	e.fft.transform(e.spec, false)
	for p := range e.learn {
		x := e.ref[(e.head+p)%echoParts]
		for k := range e.learn[p] {
			step := complex(echoStep/(e.power[k]+1+echoFloor*mean), 0)
			e.learn[p][k] += step * complex(real(x[k]), -imag(x[k])) * e.spec[k]
		}
	}
	// a block of filter must only reach a block back; one is tidied each time
	tidy := e.learn[e.tidy]
	e.fft.transform(tidy, true)
	clear(tidy[echoBlock:])
	e.fft.transform(tidy, false)
	e.tidy = (e.tidy + 1) % echoParts

	smooth := func(old *float64, now float64) { *old += echoSmooth * (now - *old) }
	smooth(&e.useErr, useNow)
	smooth(&e.learnErr, learnNow)
	smooth(&e.micPower, micNow)
	switch {
	case e.learnErr < echoBetter*e.useErr:
		e.use.copyFrom(&e.learn)
		e.useErr = e.learnErr
	case e.learnErr > echoWorse*e.useErr:
		e.learn.copyFrom(&e.use)
		e.learnErr = e.useErr
	}
	if e.useErr > echoHarm*e.micPower { // the Dot was moved, say: worse than leaving the sound alone
		e.use.clear()
		e.learn.clear()
		e.useErr, e.learnErr = e.micPower, e.micPower
	}
	if useNow > echoHarm*micNow { // and never hand on a block that's worse
		copy(out, mic)
		useNow = micNow
	}
	e.measure(micNow, useNow)
	return out
}

// measure logs how much quieter the Dot's own sound has been made, every
// echoReport of it.
func (e *echoCanceller) measure(before, after float64) {
	e.before += before
	e.after += after
	e.reported += time.Second * echoBlock / micRate
	if e.reported >= echoReport {
		logf("echo: %.1f dB quieter over the last %v of sound", echoDrop(e.before, e.after), echoReport)
		e.before, e.after, e.reported = 0, 0, 0
	}
}

func echoDrop(before, after float64) float64 { return 10 * math.Log10((before+1)/(after+1)) }

// micAndRef takes the microphones and the reference from interleaved S24_3LE frames.
func micAndRef(in []byte) (mic, ref []float64) {
	const frame = micChannels * 3
	n := len(in) / frame
	mic, ref = make([]float64, n), make([]float64, n)
	mean := func(at int, channels []int) float64 {
		var sum int64
		for _, c := range channels {
			sum += int64(s24(in[at+c*3:]))
		}
		return float64(sum) / float64(len(channels))
	}
	for i := range n {
		mic[i], ref[i] = mean(i*frame, micMix), mean(i*frame, echoRef)
	}
	return mic, ref
}

// clean turns one microphone period (a whole number of blocks) into mono sound
// with the Dot's own taken out, at the same level as mixMono.
func (e *echoCanceller) clean(mic, ref []float64) []byte {
	line := append(e.delayed, ref...)
	lined := line[:len(ref)]
	out := make([]float64, 0, len(mic))
	for i := 0; i+echoBlock <= len(mic); i += echoBlock {
		out = append(out, e.block(mic[i:i+echoBlock], lined[i:i+echoBlock])...)
	}
	e.delayed = append([]float64(nil), line[len(ref):]...)
	return micPCM(out)
}

// ---- the speaker-to-microphone delay ---------------------------------------

// match is how alike the echo in mic and the reference are (0 to 1) with mic
// lag samples later, over the first n samples of the reference.
func match(mic, ref []float64, lag, n int) float64 {
	if n <= 0 || n > len(ref) || lag+n > len(mic) {
		return 0
	}
	var mm, rr, mr, m1, r1 float64
	for i := range n {
		m, r := mic[lag+i], ref[i]
		mr += m * r
		mm += m * m
		rr += r * r
		m1 += m
		r1 += r
	}
	c := float64(n)
	mr, mm, rr = mr-m1*r1/c, mm-m1*m1/c, rr-r1*r1/c
	return math.Abs(mr) / math.Sqrt(mm*rr+1)
}

// echoDelay finds the delay between the reference and its echo.
func echoDelay(mic, ref []float64) (delay int, sure float64) {
	n := min(len(ref), len(mic)) - echoMaxLag
	if n <= 0 {
		return 0, 0
	}
	var power float64
	for _, v := range ref[:n] {
		power += v * v
	}
	if power/float64(n) < chimeMinimum {
		return 0, 0
	}
	for lag := range echoMaxLag {
		if c := match(mic, ref, lag, n); c > sure {
			delay, sure = lag, c
		}
	}
	return delay, sure
}

func echoDelayPath() string { return filepath.Join(filepath.Dir(configPath), "echo-delay") }

func loadEchoDelay() (int, bool) {
	b, err := os.ReadFile(echoDelayPath())
	if err != nil {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	return n, err == nil && n >= 0 && n < echoMaxLag
}

// echoLag is the delay in use, or -1 until it's known: until then nothing is
// taken out of what the microphones hear.
var echoLag atomic.Int32

func init() { echoLag.Store(-1) }

// calibrateEcho uses the delay found last time, or plays the chime to find it.
func (d *Dot) calibrateEcho() {
	if n, ok := loadEchoDelay(); ok {
		echoLag.Store(int32(n))
		logf("echo: speaker-to-mic delay %d samples (stored)", n)
		return
	}
	time.Sleep(3 * time.Second) // let the microphones start
	d.playChime()
}

// watchChime measures the delay from a chime about to be played. Call what it
// gives once the chime has finished.
func (d *Dot) watchChime() (finished func()) {
	if d.mic == nil {
		return func() {}
	}
	var mu sync.Mutex
	var mic, ref []float64
	if !d.mic.setTap(func(m, r []float64) {
		mu.Lock()
		defer mu.Unlock()
		mic, ref = append(mic, m...), append(ref, r...)
	}) {
		return func() {} // another chime is being measured
	}
	return func() {
		go func() {
			time.Sleep(chimeTail)
			d.mic.endTap()
			mu.Lock()
			defer mu.Unlock()
			chimeHeard(mic, ref)
		}()
	}
}

func chimeHeard(mic, ref []float64) {
	was := int(echoLag.Load())
	delay, sure := echoDelay(mic, ref)
	if sure < chimeSure {
		if was < 0 {
			logf("echo: chime too unclear to measure the delay (%.2f)", sure)
		}
		return // too quiet, or someone talking: the next chime will do
	}
	if was >= 0 && match(mic, ref, was, min(len(mic), len(ref))-echoMaxLag) >= chimeSure {
		return
	}
	echoLag.Store(int32(delay))
	logf("echo: speaker-to-mic delay %d samples (%.1f ms), match %.2f; stored", delay, float64(delay)*1000/micRate, sure)
	if err := os.WriteFile(echoDelayPath(), []byte(strconv.Itoa(delay)+"\n"), 0o600); err != nil {
		logf("echo: %v", err)
	}
}
