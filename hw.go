package main

// Light ring (IS31FL3236, 12 RGB LEDs) and button input for the Echo Dot 2nd gen.

import (
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"strings"
	"time"
)

const (
	ledDir   = "/sys/bus/i2c/devices/0-003f"
	ledCount = 12
)

// RGB is one LED colour.
type RGB struct{ R, G, B uint8 }

func parseColour(s string, fallback RGB) RGB {
	s = strings.TrimPrefix(strings.TrimSpace(s), "#")
	var r, g, b uint8
	if len(s) == 6 {
		if _, err := fmt.Sscanf(s, "%02x%02x%02x", &r, &g, &b); err == nil {
			return RGB{r, g, b}
		}
	}
	return fallback
}

func (c RGB) scale(f float64) RGB {
	if f < 0 {
		f = 0
	}
	if f > 1 {
		f = 1
	}
	return RGB{uint8(float64(c.R) * f), uint8(float64(c.G) * f), uint8(float64(c.B) * f)}
}

// Frame is one picture on the ring, LED 0 first.
type Frame [ledCount]RGB

func solid(c RGB) (f Frame) {
	for i := range f {
		f[i] = c
	}
	return
}

// The driver takes 36 channel bytes as hex: LED 0's red, green, blue, then
// LED 1's, and so on (checked by eye on the device, one channel at a time;
// equal values look white, so no colour balance is needed).
//
// LED brightness is linear in the value written, but colours from a screen
// are gamma-encoded, so mixed colours come out washed towards white. Each
// channel goes through a gamma 2.2 curve first, as a screen would do.
var gamma = func() (t [256]uint8) {
	for i := range t {
		t[i] = uint8(math.Round(255 * math.Pow(float64(i)/255, 2.2)))
	}
	return
}()

func writeFrame(f Frame) error {
	var sb strings.Builder
	for _, c := range f {
		fmt.Fprintf(&sb, "%02x%02x%02x", gamma[c.R], gamma[c.G], gamma[c.B])
	}
	return os.WriteFile(ledDir+"/frame", []byte(sb.String()), 0)
}

func stopBootAnimation() {
	os.WriteFile(ledDir+"/boot_animation", []byte("0"), 0)
}

// Button names used by Grev Home.
const (
	btnAction = "action"
	btnUp     = "up"
	btnDown   = "down"
	btnMute   = "mute"
)

// Linux key codes seen on the Dot's two input devices.
var keyNames = map[uint16]string{
	113: btnMute,   // KEY_MUTE
	114: btnDown,   // KEY_VOLUMEDOWN
	115: btnUp,     // KEY_VOLUMEUP
	138: btnAction, // KEY_HELP
}

// ButtonEvent is a finished press: Hold is true if held past holdTime.
type ButtonEvent struct {
	Button string
	Hold   bool
}

const holdTime = 800 * time.Millisecond

// watchButtons reads both key devices and sends presses and holds.
// A hold is reported as soon as holdTime passes, not on release.
func watchButtons(out chan<- ButtonEvent, logf func(string, ...any)) {
	// Volume down is wired to both input devices, so one press arrives twice.
	raw := make(chan ButtonEvent, 8)
	go func() {
		last := map[ButtonEvent]time.Time{}
		for ev := range raw {
			if time.Since(last[ev]) < 300*time.Millisecond {
				continue
			}
			last[ev] = time.Now()
			out <- ev
		}
	}()
	for _, dev := range []string{"/dev/input/event1", "/dev/input/event2"} {
		go func(dev string) {
			for {
				readKeys(dev, raw, logf)
				time.Sleep(2 * time.Second)
			}
		}(dev)
	}
}

func readKeys(dev string, out chan<- ButtonEvent, logf func(string, ...any)) {
	f, err := os.Open(dev)
	if err != nil {
		logf("buttons: %v", err)
		return
	}
	defer f.Close()
	timers := map[string]*time.Timer{}
	buf := make([]byte, 16) // struct input_event on 32-bit ARM
	for {
		if _, err := f.Read(buf); err != nil {
			logf("buttons %s: %v", dev, err)
			return
		}
		typ := binary.LittleEndian.Uint16(buf[8:])
		code := binary.LittleEndian.Uint16(buf[10:])
		val := int32(binary.LittleEndian.Uint32(buf[12:]))
		if typ != 1 { // EV_KEY
			continue
		}
		name, ok := keyNames[code]
		if !ok {
			logf("buttons: unknown key %d on %s", code, dev)
			continue
		}
		switch val {
		case 1:
			n := name
			timers[name] = time.AfterFunc(holdTime, func() {
				out <- ButtonEvent{n, true}
			})
		case 0:
			if t := timers[name]; t != nil && t.Stop() {
				out <- ButtonEvent{name, false}
			}
			delete(timers, name)
		}
	}
}
