package main

import (
	"bufio"
	"net"
	"os"
	"testing"
	"time"
)

type part struct {
	level float64
	dur   time.Duration
}

// listen plays loudness to a recording and says how long it took to stop.
func listen(noise float64, parts ...part) (time.Duration, verdict) {
	r := newRecording(noise)
	const step = 16 * time.Millisecond
	for _, p := range parts {
		for t := time.Duration(0); t < p.dur; t += step {
			if v := r.add(p.level, step); v != keepOn {
				return r.elapsed, v
			}
		}
	}
	return r.elapsed, keepOn
}

func TestWhenItStopsRecording(t *testing.T) {
	const s = time.Second
	for _, c := range []struct {
		name  string
		noise float64
		parts []part
		want  verdict
		least time.Duration
		most  time.Duration
	}{
		{"a quiet room", 50, []part{{50, s / 2}, {2000, 2 * s}, {50, 20 * s}}, done, 4 * s, 4200 * time.Millisecond},
		{"music starts up while they talk", 50, []part{{2000, 2 * s}, {400, 20 * s}}, done, 3500 * time.Millisecond, 4 * s},
		{"a pause for thought", 50, []part{{2000, s}, {50, s}, {2000, s}, {50, 20 * s}}, done, 4500 * time.Millisecond, 4700 * time.Millisecond},
		{"they get quieter", 50, []part{{3000, s}, {1100, 3 * s}, {50, 20 * s}}, done, 5500 * time.Millisecond, 5700 * time.Millisecond},
		{"a bang, then a quieter voice", 50, []part{{20000, 32 * time.Millisecond}, {50, s / 2}, {1500, 3 * s}, {50, 20 * s}}, done, 5 * s, 5300 * time.Millisecond},
		{"nobody speaks", 50, []part{{60, 20 * s}}, nothing, 5 * s, 5100 * time.Millisecond},
		{"it never goes quiet", 50, []part{{2000, 20 * s}}, done, 15 * s, 15100 * time.Millisecond},
	} {
		took, v := listen(c.noise, c.parts...)
		if v != c.want || took < c.least || took > c.most {
			t.Errorf("%s: %v after %v", c.name, v, took)
		}
	}
}

func TestStopWordKeepsWhatWasSaidBeforeIt(t *testing.T) {
	const s = time.Second
	for _, c := range []struct {
		name string
		talk time.Duration
		want verdict
	}{{"only the stop word", s, nothing}, {"a request first", 3 * s, done}} {
		r := newRecording(50)
		for t := time.Duration(0); t < c.talk; t += 16 * time.Millisecond {
			r.add(2000, 16*time.Millisecond)
		}
		if v := r.stopped(); v != c.want {
			t.Errorf("%s: %v", c.name, v)
		}
	}
	if newRecording(50).stopped() != nothing {
		t.Error("nothing said at all")
	}
}

func TestSureness(t *testing.T) {
	last := 1.0
	for s := 1; s <= 10; s++ {
		th, frames := sureness(s)
		if th >= last || th < 0.2 || frames < 1 {
			t.Errorf("sensitivity %d: %.2f, %d frames", s, th, frames)
		}
		last = th
	}
	if th, frames := sureness(5); th != 0.5 || frames != 2 {
		t.Errorf("the usual: %.2f, %d frames", th, frames)
	}
}

// The stop word is listened for in what's recorded, and only that word counts.
func TestStopWatch(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		w := &wyConn{c: c, r: bufio.NewReader(c)}
		defer w.Close()
		chunks := 0
		for {
			ev, err := w.Recv(0)
			if err != nil {
				return
			}
			if ev.Type == "audio-chunk" {
				chunks++
			}
			switch {
			case chunks == 1 && ev.Type == "audio-chunk":
				w.Send("detection", map[string]any{"name": "okay_nabu"}, nil)
			case chunks == 10:
				w.Send("detection", map[string]any{"name": "hey_mycroft"}, nil)
			}
		}
	}()
	s := &stopWatch{pcm: make(chan []byte, 1024), heard: make(chan struct{}, 1)}
	ended := make(chan error, 1)
	go func() { ended <- s.run(l.Addr().String(), "hey_mycroft") }()
	for i := 0; i < 20; i++ { // 4 chunks
		s.add(make([]byte, 512))
	}
	select {
	case <-s.heard:
		t.Fatal("another word stopped it")
	case <-time.After(200 * time.Millisecond):
	}
	for i := 0; i < 40; i++ {
		s.add(make([]byte, 512))
	}
	select {
	case <-s.heard:
	case <-time.After(2 * time.Second):
		t.Fatal("the stop word wasn't heard")
	}
	close(s.pcm)
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Fatal("it never ended")
	}
}

// With WAKE=host:port and PCM=file (16 kHz mono, "... hey mycroft"), against a real wake service.
func TestStopWatchForReal(t *testing.T) {
	if os.Getenv("WAKE") == "" {
		t.Skip("needs WAKE and PCM")
	}
	pcm, err := os.ReadFile(os.Getenv("PCM"))
	if err != nil {
		t.Fatal(err)
	}
	s := &stopWatch{pcm: make(chan []byte, 1024), heard: make(chan struct{}, 1)}
	go s.run(os.Getenv("WAKE"), "hey_mycroft")
	defer close(s.pcm)
	pcm = append(append(make([]byte, 48000), pcm...), make([]byte, 64000)...)
	for i := 0; i+512 <= len(pcm); i += 512 {
		s.add(pcm[i : i+512])
		time.Sleep(16 * time.Millisecond)
		select {
		case <-s.heard:
			t.Logf("heard after %v of %v", pcmDur(pcm[:i]), pcmDur(pcm))
			return
		default:
		}
	}
	t.Fatal("not heard")
}
