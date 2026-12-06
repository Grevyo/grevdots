package main

// Light ring states, drawn by one goroutine at about 30 frames a second.

import (
	"math"
	"sync"
	"time"
)

type RingMode int

const (
	ModeIdle RingMode = iota
	ModeListening
	ModeThinking
	ModeSpeaking
	ModeFlash   // "find it": spin white for a few seconds
	ModeMuted   // mic off: steady red
	ModeCode    // show a pairing code digit by digit
	ModeError   // can't reach something: slow amber blink
	ModeStartup // waiting for Grev Home or the network
)

var (
	red   = RGB{255, 0, 0}
	amber = RGB{255, 120, 0}
	white = RGB{255, 255, 255}
)

type Ring struct {
	mu         sync.Mutex
	mode       RingMode
	since      time.Time
	code       string
	settings   RingLook
	flashSince time.Time
	flashTill  time.Time
}

// RingLook is what the ring needs from Grev Home's settings, after quiet hours.
type RingLook struct {
	Colour      RGB
	Brightness  float64 // 0..1
	Listening   bool
	Thinking    bool
	NightLight  bool
	NightColour RGB
}

func NewRing() *Ring {
	r := &Ring{since: time.Now(), settings: RingLook{Colour: RGB{0x2f, 0xc7, 0xff}, Brightness: 0.7, Listening: true, Thinking: true}}
	go r.run()
	return r
}

func (r *Ring) Set(m RingMode) {
	r.mu.Lock()
	if r.mode != m {
		r.mode, r.since = m, time.Now()
	}
	r.mu.Unlock()
}

func (r *Ring) ShowCode(code string) {
	r.mu.Lock()
	r.code, r.mode, r.since = code, ModeCode, time.Now()
	r.mu.Unlock()
}

func (r *Ring) Flash() {
	r.mu.Lock()
	r.flashSince = time.Now()
	r.flashTill = r.flashSince.Add(6 * time.Second)
	r.mu.Unlock()
}

func (r *Ring) Look(l RingLook) { r.mu.Lock(); r.settings = l; r.mu.Unlock() }

func (r *Ring) run() {
	t := time.NewTicker(33 * time.Millisecond)
	var last Frame
	first := true
	for range t.C {
		f := r.frame(time.Now())
		if first || f != last {
			writeFrame(f)
			last, first = f, false
		}
	}
}

func spin(c RGB, t float64, speed float64, tail int) (f Frame) {
	head := int(t*speed) % ledCount
	for k := 0; k < tail; k++ {
		f[(head-k+ledCount)%ledCount] = c.scale(1 - float64(k)/float64(tail))
	}
	return
}

func (r *Ring) frame(now time.Time) Frame {
	r.mu.Lock()
	mode, since, s, code, flash, flashSince := r.mode, r.since, r.settings, r.code, now.Before(r.flashTill), r.flashSince
	r.mu.Unlock()
	t := now.Sub(since).Seconds()
	c := s.Colour.scale(s.Brightness)
	if flash {
		return spin(white.scale(math.Max(s.Brightness, 0.4)), now.Sub(flashSince).Seconds(), 24, 4)
	}
	switch mode {
	case ModeListening:
		if !s.Listening {
			break
		}
		return solid(c)
	case ModeThinking:
		if !s.Thinking {
			break
		}
		return spin(c, t, 14, 5)
	case ModeSpeaking:
		if !s.Listening {
			break
		}
		return solid(c.scale(0.5 + 0.2*math.Sin(t*6)))
	case ModeMuted:
		return solid(red.scale(math.Max(s.Brightness, 0.3)))
	case ModeError:
		if int(t*1.2)%2 == 0 {
			return solid(amber.scale(0.4))
		}
		return Frame{}
	case ModeStartup:
		return spin(amber.scale(0.5), t, 8, 3)
	case ModeCode:
		return codeFrame(code, t, c)
	}
	if s.NightLight {
		return solid(s.NightColour.scale(math.Max(s.Brightness*0.6, 0.25)))
	}
	return Frame{}
}

// codeFrame shows each digit as that many lit LEDs (0 = all LEDs dim) for
// 1.6 s with a short gap, then a pause before the code repeats.
func codeFrame(code string, t float64, c RGB) (f Frame) {
	if code == "" {
		return
	}
	const slot, gap, pause = 1.6, 0.4, 2.0
	cycle := float64(len(code))*slot + pause
	pos := math.Mod(t, cycle)
	i := int(pos / slot)
	if i >= len(code) || math.Mod(pos, slot) > slot-gap {
		return
	}
	d := int(code[i] - '0')
	if d == 0 {
		return solid(c.scale(0.25))
	}
	for k := 0; k < d && k < ledCount; k++ {
		f[k] = c
	}
	return
}
