package main

// The tablet's speaker: while Grev Home says so (/dots/me "speaker"), the
// tablet streams its sound to PUT /speaker on port 8472 and the Dot plays it.

import (
	"context"
	"encoding/binary"
	"io"
	"math"
	"net"
	"net/http"
	"os/exec"
	"strconv"
	"sync"
	"time"
)

const (
	tabletSpeakerPort = 8472
	tabletRate        = 48000               // the stream: raw 48 kHz 16-bit signed little-endian mono, no header
	tabletChunk       = tabletRate / 50 * 2 // 20 ms of it, in bytes
	tabletQueue       = 7                   // most chunks kept waiting (140 ms, within 150); the oldest go beyond that
	tabletStart       = 3                   // chunks (60 ms) gathered before playing, and again after running dry
	tabletQuiet       = 8                   // samples within ±8 count as silence
	tabletIdle        = 2 * time.Second     // that long silent (or with nothing arriving) and the speaker closes
	firewallCheck     = 30 * time.Second    // how often the firewall rule for the port is checked
	tabletHeader      = "X-GrevDot-Speaker" // carries the token
	homeNetwork       = "192.168.0.0/16"    // where the tablet may connect from
)

// SpeakerInfo is /dots/me's "speaker" while this Dot is the tablet's speaker.
type SpeakerInfo struct {
	Port  int    `json:"port"`
	Token string `json:"token"`
}

type connKey struct{}

var tablet struct {
	mu      sync.Mutex
	info    *SpeakerInfo
	token   string             // token of the stream playing now
	cancel  context.CancelFunc // ends the stream playing now
	stream  int                // which stream that is
	start   sync.Once
	working bool // listening on the port and the firewall lets the tablet in
}

// setTabletSpeaker takes /dots/me's "speaker" (nil when this Dot isn't the
// tablet's speaker). It starts the server the first time, and ends a stream
// whose token is no longer current.
func (d *Dot) setTabletSpeaker(info *SpeakerInfo) {
	tablet.start.Do(func() { go d.serveTabletSpeaker() })
	tablet.mu.Lock()
	defer tablet.mu.Unlock()
	tablet.info = info
	if tablet.cancel != nil && (info == nil || info.Token != tablet.token) {
		tablet.cancel()
		tablet.cancel = nil
	}
}

// tabletCan is what goes in the state's "can": ["speaker"] once it works.
func tabletCan() []string {
	tablet.mu.Lock()
	defer tablet.mu.Unlock()
	if tablet.working {
		return []string{"speaker"}
	}
	return nil
}

func (d *Dot) serveTabletSpeaker() {
	ln, err := net.Listen("tcp", ":"+strconv.Itoa(tabletSpeakerPort))
	if err != nil {
		logf("tablet speaker: %v", err)
		return
	}
	go d.keepFirewallOpen()
	srv := &http.Server{
		Handler: http.HandlerFunc(d.tabletStream),
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			return context.WithValue(ctx, connKey{}, c)
		},
		ReadHeaderTimeout: 10 * time.Second,
	}
	logf("tablet speaker: listening on port %d", tabletSpeakerPort)
	logf("tablet speaker: %v", srv.Serve(ln))
	tablet.mu.Lock()
	tablet.working = false
	tablet.mu.Unlock()
	d.pokeState()
}

// keepFirewallOpen lets the home network reach the port: the Dot's firewall
// drops incoming connections, and can reset its rules after boot.
func (d *Dot) keepFirewallOpen() {
	rule := []string{"INPUT", "-i", "wlan0", "-p", "tcp", "--dport", strconv.Itoa(tabletSpeakerPort), "-s", homeNetwork, "-j", "ACCEPT"}
	iptables := func(op string) error {
		return exec.Command("/system/bin/iptables", append([]string{op}, rule...)...).Run()
	}
	for {
		ok := iptables("-C") == nil
		if !ok {
			if err := iptables("-I"); err != nil {
				logf("tablet speaker: firewall: %v", err)
			} else {
				ok = iptables("-C") == nil
			}
		}
		tablet.mu.Lock()
		changed := tablet.working != ok
		tablet.working = ok
		tablet.mu.Unlock()
		if changed {
			logf("tablet speaker: ready %v", ok)
			d.pokeState()
		}
		time.Sleep(firewallCheck)
	}
}

// tabletStream plays one PUT /speaker stream until it ends, a newer one
// replaces it, or Grev Home stops this Dot being the tablet's speaker.
func (d *Dot) tabletStream(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/speaker" || r.Method != http.MethodPut {
		http.NotFound(w, r)
		return
	}
	token := r.Header.Get(tabletHeader)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	conn, _ := r.Context().Value(connKey{}).(net.Conn)
	tablet.mu.Lock()
	if tablet.info == nil || token == "" || token != tablet.info.Token {
		tablet.mu.Unlock()
		// Answer at once and hang up, rather than reading the rest of the stream first.
		w.Header().Set("Connection", "close")
		http.Error(w, "not this Dot's speaker", http.StatusForbidden)
		http.NewResponseController(w).Flush()
		if conn != nil {
			conn.Close()
		}
		return
	}
	if tablet.cancel != nil {
		tablet.cancel() // a new connection replaces the old one
	}
	tablet.stream++
	id := tablet.stream
	tablet.token, tablet.cancel = token, cancel
	tablet.mu.Unlock()
	defer func() {
		tablet.mu.Lock()
		if tablet.stream == id {
			tablet.cancel = nil
		}
		tablet.mu.Unlock()
	}()
	if conn != nil {
		go func() { <-ctx.Done(); conn.Close() }() // ending it closes the connection
	}
	logf("tablet speaker: playing")
	defer logf("tablet speaker: stopped")

	// Read as it arrives; if playback falls behind, drop the oldest so the
	// sound stays in step with the video.
	q := newChunkQueue()
	go func() {
		defer q.finish()
		for {
			buf := make([]byte, tabletChunk)
			if _, err := io.ReadFull(r.Body, buf); err != nil {
				return
			}
			q.push(buf)
		}
	}()
	p := tabletPlayer{d: d, gain: 1}
	defer p.release()
	defer musicStopped()
	silence := make([]byte, tabletChunk)
	idle := time.NewTimer(tabletIdle)
	defer idle.Stop()
	gathering := true // waiting for tabletStart chunks before playing
	var quiet time.Duration
	for {
		n, done := q.state()
		if n > 0 && (!gathering || n >= tabletStart || done) {
			gathering = false
			chunk := q.pop()
			if silent(chunk) {
				quiet += time.Second * tabletChunk / 2 / tabletRate
			} else {
				quiet = 0
			}
			if quiet >= tabletIdle {
				musicStopped()
				p.release() // the amplifier goes off; Begin opens it again without a pop
				continue
			}
			p.play(chunk)
			continue
		}
		if done {
			return
		}
		if !gathering { // ran dry: 20 ms of silence rather than an underrun, then gather again
			if p.open {
				p.play(silence)
			}
			gathering = true
		}
		if !idle.Stop() {
			select {
			case <-idle.C:
			default:
			}
		}
		idle.Reset(tabletIdle)
		select {
		case <-ctx.Done():
			return
		case <-q.more:
		case <-idle.C:
			musicStopped()
			p.release() // nothing has arrived for tabletIdle
		}
	}
}

// silent reports whether every sample of a chunk is within ±tabletQuiet.
func silent(chunk []byte) bool {
	for i := 0; i+1 < len(chunk); i += 2 {
		if v := int16(binary.LittleEndian.Uint16(chunk[i:])); v > tabletQuiet || v < -tabletQuiet {
			return false
		}
	}
	return true
}

// chunkQueue holds the stream's chunks between the network and the speaker.
type chunkQueue struct {
	mu     sync.Mutex
	chunks [][]byte
	done   bool          // the stream has ended
	more   chan struct{} // told when a chunk arrives or the stream ends
}

func newChunkQueue() *chunkQueue { return &chunkQueue{more: make(chan struct{}, 1)} }

// push adds a chunk, dropping the oldest beyond tabletQueue.
func (q *chunkQueue) push(b []byte) {
	q.mu.Lock()
	q.chunks = append(q.chunks, b)
	if len(q.chunks) > tabletQueue {
		q.chunks = q.chunks[len(q.chunks)-tabletQueue:]
	}
	q.mu.Unlock()
	q.tell()
}

func (q *chunkQueue) finish() { q.mu.Lock(); q.done = true; q.mu.Unlock(); q.tell() }

func (q *chunkQueue) tell() {
	select {
	case q.more <- struct{}{}:
	default:
	}
}

func (q *chunkQueue) state() (n int, done bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.chunks), q.done
}

func (q *chunkQueue) pop() []byte {
	q.mu.Lock()
	defer q.mu.Unlock()
	b := q.chunks[0]
	q.chunks = q.chunks[1:]
	return b
}

// tabletPlayer plays the stream through the Dot's speaker, sharing it with say
// and the chime: it only writes while it can take speakMu, quietly while the
// Dot listens to a request (see duck.go); otherwise the chunk is dropped.
type tabletPlayer struct {
	d    *Dot
	open bool    // the speaker was opened for the stream
	gain float64 // 1, or on its way to or at duckLevel
}

func (p *tabletPlayer) play(chunk []byte) {
	if !speakMu.TryLock() {
		p.open = false // say or the chime has the speaker; they close it when done
		return
	}
	defer speakMu.Unlock()
	if p.d.isBusy() && !musicDucked() {
		if p.open {
			p.d.spk.End() // go quiet (amplifier off) until the Dot is done
			p.open = false
		}
		return
	}
	for try := 0; try < 2; try++ {
		if !p.open {
			p.d.spk.SetVolume(p.d.effectiveVolume())
			if err := p.d.spk.Begin(tabletRate); err != nil {
				logf("tablet speaker: %v", err)
				return
			}
			p.open = true
		}
		musicOn.Store(true)
		if err := p.write(chunk); err == nil {
			return
		}
		p.open = false // stopped (stop, a long press) or closed by say: open again
	}
}

// write plays a chunk a little at a time, so the music goes down as soon as
// the Dot is woken.
func (p *tabletPlayer) write(chunk []byte) error {
	const piece = tabletChunk / 4 // 5 ms
	for len(chunk) > 0 {
		n := min(piece, len(chunk))
		to := 1.0
		if musicDucked() {
			to = duckLevel
		}
		if err := p.d.spk.Write(p.scale(chunk[:n], to)); err != nil {
			return err
		}
		chunk = chunk[n:]
	}
	return nil
}

// scale gives pcm at the gain, gliding to a new one.
func (p *tabletPlayer) scale(pcm []byte, to float64) []byte {
	if p.gain == to && to == 1 {
		return pcm
	}
	const step = float64(time.Second) / float64(duckRamp) / tabletRate
	out := make([]byte, 0, len(pcm))
	for i := 0; i+1 < len(pcm); i += 2 {
		if p.gain < to {
			p.gain = min(to, p.gain+step)
		} else {
			p.gain = max(to, p.gain-step)
		}
		v := float64(int16(binary.LittleEndian.Uint16(pcm[i:]))) * p.gain
		out = binary.LittleEndian.AppendUint16(out, uint16(int16(math.Round(v))))
	}
	return out
}

func (p *tabletPlayer) release() {
	if !p.open {
		return
	}
	speakMu.Lock() // holding it, nothing else is using the speaker
	defer speakMu.Unlock()
	p.d.spk.End()
	p.open = false
}
