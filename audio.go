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
		for {
			n, err := pcm.Read(buf)
			if err != nil {
				logf("mic read: %v", err)
				break
			}
			out := mixMono(buf[:n*pcm.FrameBytes])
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

// mixMono averages the chosen mics of interleaved S24_3LE frames into S16LE.
func mixMono(in []byte) []byte {
	frame := micChannels * 3
	n := len(in) / frame
	out := make([]byte, n*2)
	for i := 0; i < n; i++ {
		var sum int64
		for _, c := range micMix {
			sum += int64(s24(in[i*frame+c*3:]))
		}
		v := sum / int64(len(micMix)) >> 8 * micGain
		if v > math.MaxInt16 {
			v = math.MaxInt16
		} else if v < math.MinInt16 {
			v = math.MinInt16
		}
		binary.LittleEndian.PutUint16(out[i*2:], uint16(int16(v)))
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
	mu      sync.Mutex
	pcm     *PCM
	rate    int // rate of the sound being played
	gain    float64
	stopped bool
	pos     float64 // resampler position, carried between chunks
	prev    int16   // last input sample of the previous chunk
}

// The speaker only opens at some rates (Piper's 22050 Hz fails), so
// everything is converted to 48 kHz.
const speakerRate = 48000

func NewSpeaker() *Speaker { return &Speaker{gain: volumeGain(5)} }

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

func (s *Speaker) SetVolume(v int) { s.mu.Lock(); s.gain = volumeGain(v); s.mu.Unlock() }

// Begin opens the speaker for a new sound at the given rate.
func (s *Speaker) Begin(rate int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = false
	s.rate, s.pos, s.prev = rate, -1, 0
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
	st := s.resample(mono)
	if len(st) == 0 {
		return nil
	}
	return pcm.Write(st)
}

// resample converts mono audio at s.rate to 48 kHz stereo with the volume
// applied, by linear interpolation. Position carries over between chunks:
// pos -1 is the last sample of the previous chunk.
func (s *Speaker) resample(mono []byte) []byte {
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
	out := make([]byte, 0, int(float64(n)/step+2)*4)
	pos := s.pos
	for ; pos < float64(n-1); pos += step {
		i := int(math.Floor(pos))
		f := pos - float64(i)
		v := (in(i)*(1-f) + in(i+1)*f) * s.gain
		v = math.Max(math.MinInt16, math.Min(math.MaxInt16, v))
		out = binary.LittleEndian.AppendUint16(out, uint16(int16(v)))
		out = binary.LittleEndian.AppendUint16(out, uint16(int16(v)))
	}
	s.pos, s.prev = pos-float64(n), int16(in(n-1))
	return out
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
	notes := []struct{ f, d float64 }{{880, 0.12}, {1318.5, 0.22}}
	var out []byte
	for _, n := range notes {
		samples := int(n.d * rate)
		for i := 0; i < samples; i++ {
			t := float64(i) / rate
			env := math.Min(1, math.Min(t*200, (n.d-t)*30))
			v := int16(9000 * env * math.Sin(2*math.Pi*n.f*t))
			out = binary.LittleEndian.AppendUint16(out, uint16(v))
		}
	}
	return out
}
