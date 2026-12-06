package main

// The tablet's speaker: while Grev Home says so (/dots/me "speaker"), the
// tablet streams its sound to PUT /speaker on port 8472 and the Dot plays it.

import (
	"context"
	"io"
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
	tabletQueue       = 3                   // chunks waiting to play (60 ms; with the speaker's own ~85 ms, about 150 ms)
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
	queue := make(chan []byte, tabletQueue)
	go func() {
		defer close(queue)
		for {
			buf := make([]byte, tabletChunk)
			if _, err := io.ReadFull(r.Body, buf); err != nil {
				return
			}
			for {
				select {
				case queue <- buf:
				default:
					select {
					case <-queue:
					default:
					}
					continue
				}
				break
			}
		}
	}()
	p := tabletPlayer{d: d}
	defer p.release()
	for {
		select {
		case <-ctx.Done():
			return
		case chunk, ok := <-queue:
			if !ok {
				return
			}
			p.play(chunk)
		}
	}
}

// tabletPlayer plays the stream through the Dot's speaker, sharing it with say
// and the chime: it only writes while it can take speakMu and the Dot isn't
// listening or speaking; otherwise the chunk is dropped (ducked).
type tabletPlayer struct {
	d    *Dot
	open bool // the speaker was opened for the stream
}

func (p *tabletPlayer) play(chunk []byte) {
	if !speakMu.TryLock() {
		p.open = false // say or the chime has the speaker; they close it when done
		return
	}
	defer speakMu.Unlock()
	if p.d.isBusy() {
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
		if err := p.d.spk.Write(chunk); err == nil {
			return
		}
		p.open = false // stopped (stop, a long press) or closed by say: open again
	}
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
