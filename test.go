package main

// Hardware checks, run by hand over adb: grevdots -test ring|chime|echo|buttons|mic|speech

import (
	"encoding/binary"
	"fmt"
	"math"
	"sync"
	"time"
)

func runTest(d *Dot, what string) {
	switch what {
	case "ring":
		// Whole ring red, then green, then blue, so the colour order can be checked by eye.
		for _, c := range []struct {
			name string
			rgb  RGB
		}{{"red", RGB{255, 0, 0}}, {"green", RGB{0, 255, 0}}, {"blue", RGB{0, 0, 255}}} {
			fmt.Println("ring:", c.name)
			d.ring.mu.Lock()
			d.ring.settings = RingLook{Colour: c.rgb, Brightness: 0.4, Listening: true}
			d.ring.mu.Unlock()
			d.ring.Set(ModeListening)
			time.Sleep(3 * time.Second)
		}
		fmt.Println("ring: pairing code 2905")
		d.ring.settings.Colour = RGB{0x2f, 0xc7, 0xff}
		d.ring.ShowCode("2905")
		time.Sleep(9 * time.Second)
		d.ring.Set(ModeIdle)
		time.Sleep(200 * time.Millisecond)
	case "echo":
		testEcho(d)
	case "chime":
		d.playChime()
	case "buttons":
		fmt.Println("press each button (short, then held) within 40 s")
		ch := make(chan ButtonEvent, 8)
		watchButtons(ch, logf)
		end := time.After(40 * time.Second)
		for {
			select {
			case ev := <-ch:
				fmt.Printf("button %s hold=%v\n", ev.Button, ev.Hold)
			case <-end:
				return
			}
		}
	case "mic":
		go d.mic.Run(logf)
		sub := d.mic.Subscribe()
		end := time.After(6 * time.Second)
		var n int
		var peak float64
		for {
			select {
			case pcm := <-sub:
				if r := rms(pcm); r > peak {
					peak = r
				}
				if n++; n%30 == 0 {
					fmt.Printf("mic level (peak of last 0.5 s): %.0f\n", peak)
					peak = 0
				}
			case <-end:
				return
			}
		}
	case "speech":
		// Round trip through the speech server, without the speaker or mic:
		// Piper says a sentence, and the speech-to-text service hears it back.
		const text = "What is the weather like tomorrow?"
		start := time.Now()
		var pcm []byte
		rate := 0
		err := Synthesize(d.speechAddr(d.cfg.TTSPort), d.cfg.Voice, text, func(r int, p []byte) error {
			rate = r
			pcm = append(pcm, p...)
			return nil
		})
		if err != nil {
			fmt.Println("speech: text-to-speech:", err)
			return
		}
		fmt.Printf("speech: said %q: %.1f s of audio at %d Hz in %s\n",
			text, float64(len(pcm))/2/float64(rate), rate, time.Since(start).Round(time.Millisecond))
		start = time.Now()
		heard, err := Transcribe(d.speechAddr(d.cfg.STTPort), to16k(pcm, rate))
		if err != nil {
			fmt.Println("speech: speech-to-text:", err)
			return
		}
		fmt.Printf("speech: heard %q in %s\n", heard, time.Since(start).Round(time.Millisecond))
		w, err := wyDial(d.speechAddr(d.cfg.WakePort))
		if err != nil {
			fmt.Println("speech: wake word:", err)
			return
		}
		w.Close()
		fmt.Println("speech: wake word service answers")
	default:
		fmt.Println("unknown test:", what)
	}
}

// to16k converts 16-bit mono audio to 16 kHz by linear interpolation.
func to16k(pcm []byte, rate int) []byte {
	if rate == 16000 {
		return pcm
	}
	n := len(pcm) / 2
	out := make([]byte, 0, n*16000/rate*2+2)
	at := func(i int) float64 { return float64(int16(uint16(pcm[2*i]) | uint16(pcm[2*i+1])<<8)) }
	step := float64(rate) / 16000
	for pos := 0.0; int(pos)+1 < n; pos += step {
		i := int(pos)
		f := pos - float64(i)
		v := int16(at(i)*(1-f) + at(i+1)*f)
		out = append(out, byte(v), byte(uint16(v)>>8))
	}
	return out
}

// testEcho plays made-up music and shows how much of it is taken out of what
// the microphones hear, every two seconds: 14 s at the usual volume, then 6 s
// turned down as it is while listening.
func testEcho(d *Dot) {
	go d.mic.Run(logf)
	d.calibrateEcho()
	time.Sleep(time.Second)
	var mu sync.Mutex
	var raw, ref, clean float64
	d.mic.setTap(func(m, r []float64) {
		mu.Lock()
		defer mu.Unlock()
		for i := range m {
			raw += m[i] * micGain / 256 * m[i] * micGain / 256
			ref += r[i] / 256 * r[i] / 256
		}
	})
	heard := d.mic.Subscribe()
	go func() {
		for pcm := range heard {
			v := rms(pcm)
			mu.Lock()
			clean += v * v * float64(len(pcm)/2)
			mu.Unlock()
		}
	}()
	show := func(what string) {
		mu.Lock()
		defer mu.Unlock()
		level := func(v float64) float64 { return math.Sqrt(v / 2 / micRate) }
		fmt.Printf("%-9s speaker %6.0f  microphones %6.0f  cleaned %6.0f  %5.1f dB quieter\n", what, level(ref), level(raw), level(clean), echoDrop(raw, clean))
		raw, ref, clean = 0, 0, 0
	}
	time.Sleep(2 * time.Second)
	show("quiet")
	p := tabletPlayer{d: d, gain: 1}
	defer p.release()
	notes := []float64{165, 220, 277, 330, 440, 660, 1320, 2640}
	release := func() {}
	low, seed := 0.0, uint32(1)
	for n := 0; n < 20*tabletRate; {
		pcm := make([]byte, tabletChunk)
		for i := 0; i < len(pcm); i, n = i+2, n+1 {
			t := float64(n) / tabletRate
			var v float64
			for k, f := range notes {
				v += math.Sin(2*math.Pi*f*math.Pow(2, math.Mod(math.Floor(t*2)*float64(k+3), 5)/12)*t) / float64(k+2)
			}
			seed = seed*1664525 + 1013904223
			low += 0.5 * (float64(int32(seed))/math.MaxInt32 - low)
			v += 2 * low * math.Exp(-math.Mod(t*2, 1)*12)
			binary.LittleEndian.PutUint16(pcm[i:], uint16(int16(7000*v)))
		}
		p.play(pcm)
		if n%(2*tabletRate) == 0 {
			if n == 14*tabletRate {
				release = holdMusic()
			}
			show(fmt.Sprintf("%d s", n/tabletRate))
		}
	}
	release()
}
