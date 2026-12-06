package main

// Hardware checks, run by hand over adb: grevdots -test ring|chime|buttons|mic

import (
	"fmt"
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
	default:
		fmt.Println("unknown test:", what)
	}
}
