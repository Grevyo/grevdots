package main

// The tablet's music is turned down, not off, while the Dot listens and thinks,
// so asking for something doesn't stop it.

import (
	"sync"
	"sync/atomic"
	"time"
)

const (
	duckLevel  = 0.2                  // of its usual loudness
	duckRamp   = 5 * time.Millisecond // the change glides over this, so it doesn't click
	duckBridge = time.Second          // from being woken until listening starts
	duckStop   = 10 * time.Second     // after "stop" or "pause": the tablet may take a moment to stop the music
)

var duck struct {
	mu    sync.Mutex
	holds int       // listening, or a button waiting for its answer
	until time.Time // and until then as well
}

// musicOn is whether the tablet's music is coming out of the speaker.
var musicOn atomic.Bool

func duckFor(t time.Duration) {
	duck.mu.Lock()
	defer duck.mu.Unlock()
	if u := time.Now().Add(t); u.After(duck.until) {
		duck.until = u
	}
}

// holdMusic turns the music down until what it gives is called.
func holdMusic() (release func()) {
	duck.mu.Lock()
	duck.holds++
	duck.mu.Unlock()
	return sync.OnceFunc(func() {
		duck.mu.Lock()
		duck.holds--
		duck.mu.Unlock()
	})
}

func musicDucked() bool {
	duck.mu.Lock()
	defer duck.mu.Unlock()
	return duck.holds > 0 || time.Now().Before(duck.until)
}

// musicStopped is the music going quiet by itself: what plays next isn't what
// was asked to stop.
func musicStopped() {
	musicOn.Store(false)
	duck.mu.Lock()
	defer duck.mu.Unlock()
	duck.until = time.Time{}
}
