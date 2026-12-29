package main

// Mic capture (7-mic array, 16 kHz) and speaker playback.

import (
	"encoding/binary"
	"math"
	"os/exec"
	"sync"
	"time"
)

const (
	micDevice     = "/dev/snd/pcmC0D24c"
	speakerDevice = "/dev/snd/pcmC0D23p"
	micChannels   = 9 // 0-6 mics, 7-8 the speaker loopback
	micRate       = 16000
	micPeriod     = 256 // frames, 16 ms
)

// Mics mixed into the mono stream. Channel 4 reads far quieter than the
// others on this unit, so it is left out.
var micMix = []int{0, 1, 2, 3, 5, 6}

// micGain lifts the quiet array to a sensible level for 16-bit audio.
const micGain = 8

// Mic reads the array and hands out 16 kHz 16-bit mono chunks.
type Mic struct {
	mu   sync.Mutex
	subs map[chan []byte]struct{}
	tap  func(mic, ref []float64) // hears the microphones and the speaker before anything's taken out
}

func NewMic() *Mic { return &Mic{subs: map[chan []byte]struct{}{}} }

func (m *Mic) Subscribe() chan []byte {
	ch := make(chan []byte, 64)
	m.mu.Lock()
	m.subs[ch] = struct{}{}
	m.mu.Unlock()
	return ch
}

func (m *Mic) Unsubscribe(ch chan []byte) {
	m.mu.Lock()
	delete(m.subs, ch)
	m.mu.Unlock()
}

// setTap sets the tap; false if there is one already.
func (m *Mic) setTap(tap func(mic, ref []float64)) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tap != nil {
		return false
	}
	m.tap = tap
	return true
}

func (m *Mic) endTap() { m.mu.Lock(); m.tap = nil; m.mu.Unlock() }

// Run captures forever, reopening the device if it fails.
func (m *Mic) Run(logf func(string, ...any)) {
	for {
		pcm, err := OpenPCM(micDevice, true, pcmFormatS24_3LE, 3, micChannels, micRate, micPeriod, 8)
		if err != nil {
			logf("mic: %v", err)
			time.Sleep(3 * time.Second)
			continue
		}
		buf := make([]byte, micPeriod*pcm.FrameBytes)
		echo := newEchoCanceller(0)
		for {
			n, err := pcm.Read(buf)
			if err != nil {
				logf("mic read: %v", err)
				break
			}
			mic, ref := micAndRef(buf[:n*pcm.FrameBytes])
			m.mu.Lock()
			tap := m.tap
			m.mu.Unlock()
			if tap != nil {
				tap(mic, ref)
			}
			var out []byte
			if lag := int(echoLag.Load()); lag < 0 || n%echoBlock != 0 {
				out = micPCM(mic)
			} else {
				if lag != echo.delay {
					echo.setDelay(lag)
				}
				out = echo.clean(mic, ref)
			}
			m.mu.Lock()
			for ch := range m.subs {
				select {
				case ch <- out:
				default: // a slow listener drops audio rather than stalling capture
				}
			}
			m.mu.Unlock()
		}
		pcm.Close()
		time.Sleep(time.Second)
	}
}

func s24(b []byte) int32 { return int32(b[0]) | int32(b[1])<<8 | int32(int8(b[2]))<<16 }

// micPCM turns 24-bit-sized samples into S16LE, lifted by micGain.
func micPCM(x []float64) []byte {
	out := make([]byte, 0, len(x)*2)
	for _, v := range x {
		v = math.Max(math.MinInt16, math.Min(math.MaxInt16, v*micGain/256))
		out = binary.LittleEndian.AppendUint16(out, uint16(int16(v)))
	}
	return out
}

// rms of 16-bit mono audio.
func rms(pcm []byte) float64 {
	n := len(pcm) / 2
	if n == 0 {
		return 0
	}
	var sum float64
	for i := 0; i < n; i++ {
		v := float64(int16(binary.LittleEndian.Uint16(pcm[i*2:])))
		sum += v * v
	}
	return math.Sqrt(sum / float64(n))
}

// Speaker plays 16-bit mono audio at any rate the hardware takes.
type Speaker struct {
	mu       sync.Mutex
	pcm      *PCM
	rate     int // rate of the sound being played
	gain     float64
	target   float64 // the gain moves towards this over gainRamp
	gainStep float64 // per output sample
	stopped  bool
	pos      float64 // resampler position, carried between chunks
	prev     int16   // last input sample of the previous chunk
	hp       biquad  // high-pass state, carried between chunks
	limit    float64 // limiter's gain, 1 when not limiting
}

// The speaker only opens at some rates (Piper's 22050 Hz fails), so
// everything is converted to 48 kHz.
const speakerRate = 48000

// Sound shaping, applied to everything the speaker plays.
const (
	highPassHz     = 150                   // the little speaker can't play below this; it only distorts
	gainRamp       = 30 * time.Millisecond // a volume change glides over this, so it doesn't click
	limitCeiling   = 29204.0               // -1 dBFS (32767 × 10^(-1/20)): nothing goes louder
	limitAttack    = 1 * time.Millisecond
	limitRelease   = 100 * time.Millisecond
	sampleDuration = time.Second / speakerRate
)

// Per-sample smoothing for the limiter's attack and release.
var (
	limitAttackCoef  = math.Exp(-1 / float64(limitAttack/sampleDuration))
	limitReleaseCoef = math.Exp(-1 / float64(limitRelease/sampleDuration))
)

// biquad is a second-order filter (transposed direct form II).
type biquad struct {
	z1, z2 float64
}

// highPass is a 2nd-order Butterworth high-pass at highPassHz for 48 kHz.
var highPass = func() (c struct{ b0, b1, b2, a1, a2 float64 }) {
	w := 2 * math.Pi * highPassHz / speakerRate
	cosw, alpha := math.Cos(w), math.Sin(w)/math.Sqrt2 // alpha = sin(w)/(2Q), Butterworth Q = 1/√2
	a0 := 1 + alpha
	c.b0 = (1 + cosw) / 2 / a0
	c.b1 = -(1 + cosw) / a0
	c.b2 = (1 + cosw) / 2 / a0
	c.a1 = -2 * cosw / a0
	c.a2 = (1 - alpha) / a0
	return
}()

func (f *biquad) highPass(x float64) float64 {
	y := highPass.b0*x + f.z1
	f.z1 = highPass.b1*x - highPass.a1*y + f.z2
	f.z2 = highPass.b2*x - highPass.a2*y
	return y
}

func NewSpeaker() *Speaker { g := volumeGain(5); return &Speaker{gain: g, target: g, limit: 1} }

// volumeGain maps Grev Home's 0-10 volume onto a loudness curve.
func volumeGain(v int) float64 {
	if v <= 0 {
		return 0
	}
	if v > 10 {
		v = 10
	}
	f := float64(v) / 10
	return f * f
}

// SetVolume changes the volume, gliding to it over gainRamp.
func (s *Speaker) SetVolume(v int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.target = volumeGain(v)
	s.gainStep = math.Abs(s.target-s.gain) / float64(gainRamp/sampleDuration)
}

// Playing reports whether the speaker is open (speech, the chime or the tablet's sound).
func (s *Speaker) Playing() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.pcm != nil }

// Begin opens the speaker for a new sound at the given rate.
func (s *Speaker) Begin(rate int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = false
	s.rate, s.pos, s.prev = rate, -1, 0
	s.hp, s.limit = biquad{}, 1
	if s.pcm != nil {
		return nil
	}
	pcm, err := OpenPCM(speakerDevice, false, pcmFormatS16LE, 2, 2, speakerRate, 1024, 4)
	if err != nil {
		return err
	}
	s.pcm = pcm
	// Start the DAC on silence, then switch the amplifier on, so it doesn't pop.
	pcm.Write(make([]byte, speakerRate/25*4)) // 40 ms
	setAmp(true)
	return nil
}

// setAmp switches the speaker amplifier. It stays off when nothing is
// playing: left on, it hisses and ticks.
func setAmp(on bool) {
	v := "Off"
	if on {
		v = "On"
	}
	exec.Command("/system/bin/tinymix", "Ext_Speaker_Amp_Switch", v).Run()
}

// Write plays mono 16-bit samples (duplicated to both channels).
func (s *Speaker) Write(mono []byte) error {
	s.mu.Lock()
	pcm, stopped := s.pcm, s.stopped
	s.mu.Unlock()
	if pcm == nil || stopped {
		return errStopped
	}
	// A crash with the amplifier on leaves the speaker screeching.
	defer func() {
		if r := recover(); r != nil {
			setAmp(false)
			panic(r)
		}
	}()
	st := s.shape(s.resample(mono))
	if len(st) == 0 {
		return nil
	}
	return pcm.Write(st)
}

// resample converts mono audio at s.rate to 48 kHz by linear interpolation,
// as floats. Position carries over between chunks: pos -1 is the last sample
// of the previous chunk.
func (s *Speaker) resample(mono []byte) []float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(mono) / 2
	if n == 0 || s.rate <= 0 {
		return nil
	}
	step := float64(s.rate) / speakerRate
	in := func(i int) float64 {
		if i < 0 {
			return float64(s.prev)
		}
		if i >= n {
			i = n - 1
		}
		return float64(int16(binary.LittleEndian.Uint16(mono[i*2:])))
	}
	out := make([]float64, 0, int(float64(n)/step+2))
	pos := s.pos
	for ; pos < float64(n-1); pos += step {
		i := int(math.Floor(pos))
		f := pos - float64(i)
		out = append(out, in(i)*(1-f)+in(i+1)*f)
	}
	s.pos, s.prev = pos-float64(n), int16(in(n-1))
	return out
}

// shape takes 48 kHz float samples through the high-pass, the volume (gliding
// to its target) and the peak limiter, then makes 16-bit stereo once at the end.
func (s *Speaker) shape(x []float64) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]byte, 0, len(x)*4)
	for _, v := range x {
		v = s.hp.highPass(v)
		if s.gain < s.target {
			s.gain = math.Min(s.target, s.gain+s.gainStep)
		} else if s.gain > s.target {
			s.gain = math.Max(s.target, s.gain-s.gainStep)
		}
		v *= s.gain
		v = s.limitPeak(v)
		w := int16(math.Round(v))
		out = binary.LittleEndian.AppendUint16(out, uint16(w))
		out = binary.LittleEndian.AppendUint16(out, uint16(w))
	}
	return out
}

// limitPeak keeps a sample within limitCeiling: the gain comes down over
// about limitAttack when a peak would go past it, and recovers over
// limitRelease. Anything still past the ceiling during the attack is held at it.
func (s *Speaker) limitPeak(v float64) float64 {
	want := 1.0
	if a := math.Abs(v); a > limitCeiling {
		want = limitCeiling / a
	}
	if want < s.limit {
		s.limit = limitAttackCoef*s.limit + (1-limitAttackCoef)*want
	} else {
		s.limit = limitReleaseCoef*s.limit + (1-limitReleaseCoef)*want
	}
	return math.Max(-limitCeiling, math.Min(limitCeiling, v*s.limit))
}

// End waits for the sound to finish, then releases the device.
func (s *Speaker) End() {
	s.mu.Lock()
	pcm := s.pcm
	s.pcm = nil
	s.mu.Unlock()
	if pcm != nil {
		pcm.Write(make([]byte, speakerRate/25*4)) // 40 ms of silence to end on
		pcm.Drain()
		setAmp(false)
		pcm.Close()
	}
}

// Stop cuts off whatever is playing.
func (s *Speaker) Stop() {
	s.mu.Lock()
	s.stopped = true
	pcm := s.pcm
	s.pcm = nil
	s.mu.Unlock()
	if pcm != nil {
		setAmp(false)
		pcm.Stop()
		pcm.Close()
	}
}

type stoppedErr struct{}

func (stoppedErr) Error() string { return "stopped" }

var errStopped = stoppedErr{}

// tone makes a short two-note chime at 48 kHz.
func chime() []byte {
	const rate = 48000
	notes := []struct{ f, d float64 }{{660, 0.12}, {880, 0.22}}
	var out []byte
	for _, n := range notes {
		samples := int(n.d * rate)
		for i := 0; i < samples; i++ {
			t := float64(i) / rate
			env := math.Min(1, math.Min(t*200, (n.d-t)*30))
			v := int16(3000 * env * math.Sin(2*math.Pi*n.f*t))
			out = binary.LittleEndian.AppendUint16(out, uint16(v))
		}
	}
	return out
}
