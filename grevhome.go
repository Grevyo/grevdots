package main

// Client for Grev Home's GrevDots API (port 8471, /dots only).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const grevHomePort = 8471

// ErrRemoved means Grev Home no longer knows this Dot's key (HTTP 401).
var ErrRemoved = errors.New("removed from Grev Home")

// ErrExpired means the pairing code is unknown or expired (HTTP 404).
var ErrExpired = errors.New("pairing expired")

type RingSettings struct {
	Colour      string `json:"colour"`
	Brightness  int    `json:"brightness"`
	Listening   bool   `json:"listening"`
	Thinking    bool   `json:"thinking"`
	Timers      bool   `json:"timers"`
	Alerts      bool   `json:"alerts"`
	NightLight  bool   `json:"nightLight"`
	NightColour string `json:"nightColour"`
}

type Sound struct {
	Volume      int    `json:"volume"`
	Chime       bool   `json:"chime"`
	QuietHours  bool   `json:"quietHours"`
	QuietFrom   string `json:"quietFrom"`
	QuietTo     string `json:"quietTo"`
	QuietVolume int    `json:"quietVolume"`
}

type Voice struct {
	WakeWord     string `json:"wakeWord"`
	Sensitivity  int    `json:"sensitivity"`
	MemberID     string `json:"memberId"`
	SpeakAnswers bool   `json:"speakAnswers"`
	StopWord     string `json:"stopWord"` // said while it listens: stop at once ("" for none)
}

type Settings struct {
	Name  string       `json:"name"`
	Room  string       `json:"room"`
	Ring  RingSettings `json:"ring"`
	Sound Sound        `json:"sound"`
	Voice Voice        `json:"voice"`
}

// DefaultSettings match Grev Home's defaults, used until the first fetch.
func DefaultSettings() Settings {
	return Settings{
		Name:  "Dot",
		Ring:  RingSettings{Colour: "#2FC7FF", Brightness: 70, Listening: true, Thinking: true, Timers: true, Alerts: true, NightColour: "#FF9A3C"},
		Sound: Sound{Volume: 5, Chime: true, QuietFrom: "21:00", QuietTo: "07:00", QuietVolume: 2},
		Voice: Voice{WakeWord: "alexa", Sensitivity: 5, SpeakAnswers: true},
	}
}

type Command struct {
	Kind   string `json:"kind"`
	Text   string `json:"text"`
	Member string `json:"member"` // learn-voice: whose voice
}

type Me struct {
	ID       string    `json:"id"`
	Revision int64     `json:"revision"`
	Settings Settings  `json:"settings"`
	Commands []Command `json:"commands"`

	Speaker *SpeakerInfo `json:"speaker"` // while this Dot is the tablet's speaker, else null
}

// Reply is what /me/press and /me/ask return.
type Reply struct {
	Say    *string `json:"say"`
	Listen bool    `json:"listen"`
	Stop   bool    `json:"stop"`
	Own    bool    `json:"own"`
}

type State struct {
	Volume  int    `json:"volume"`
	Muted   bool   `json:"muted"`
	Version string `json:"version"`
	Address string `json:"address"`
	Model   string `json:"model"`

	Can []string `json:"can,omitempty"` // ["speaker"] once the tablet can use it
}

type GrevHome struct {
	mu   sync.Mutex
	base string // http://host:8471
	key  string
	hc   *http.Client
}

func NewGrevHome(host, key string) *GrevHome {
	g := &GrevHome{key: key, hc: &http.Client{Timeout: 60 * time.Second}}
	g.SetHost(host)
	return g
}

func (g *GrevHome) SetHost(host string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if host == "" {
		g.base = ""
		return
	}
	g.base = "http://" + net.JoinHostPort(host, strconv.Itoa(grevHomePort))
}

func (g *GrevHome) SetKey(key string) { g.mu.Lock(); g.key = key; g.mu.Unlock() }

func (g *GrevHome) do(ctx context.Context, method, path string, body, out any) error {
	g.mu.Lock()
	base, key := g.base, g.key
	g.mu.Unlock()
	if base == "" {
		return errors.New("Grev Home address not known yet")
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("X-GrevDot-Key", key)
	}
	sent := time.Now()
	resp, err := g.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if !strings.Contains(path, "wait=") { // a long wait would skew the round trip
		syncClock(resp.Header, sent, time.Now())
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return ErrRemoved
	case resp.StatusCode == http.StatusNotFound && path == "/dots/pair/check":
		return ErrExpired
	case resp.StatusCode/100 != 2:
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("%s %s: %s %s", method, path, resp.Status, bytes.TrimSpace(msg))
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

type Pairing struct {
	Pairing string `json:"pairing"`
	Code    string `json:"code"`
	Expires string `json:"expires"`
}

func (g *GrevHome) StartPairing(ctx context.Context) (*Pairing, error) {
	var p Pairing
	err := g.do(ctx, "POST", "/dots/pair", map[string]string{"model": dotModel, "version": dotVersion}, &p)
	return &p, err
}

// CheckPairing returns the Dot id and key once someone has added the Dot.
func (g *GrevHome) CheckPairing(ctx context.Context, pairing string) (added bool, dot, key string, err error) {
	var r struct {
		Added bool   `json:"added"`
		Dot   string `json:"dot"`
		Key   string `json:"key"`
	}
	err = g.do(ctx, "POST", "/dots/pair/check", map[string]string{"pairing": pairing}, &r)
	return r.Added, r.Dot, r.Key, err
}

// Me fetches settings. With revision >= 0 it waits up to 25 s for a change.
func (g *GrevHome) Me(ctx context.Context, revision int64) (*Me, error) {
	path := "/dots/me"
	if revision >= 0 {
		path += "?revision=" + strconv.FormatInt(revision, 10) + "&wait=25"
	}
	var m Me
	if err := g.do(ctx, "GET", path, nil, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

func (g *GrevHome) ReportState(ctx context.Context, s State) error {
	return g.do(ctx, "POST", "/dots/me/state", s, nil)
}

func (g *GrevHome) Press(ctx context.Context, button string, hold bool) (*Reply, error) {
	var r Reply
	err := g.do(ctx, "POST", "/dots/me/press", map[string]any{"button": button, "hold": hold}, &r)
	return &r, err
}

// Ask sends what was heard; voice is its Voice ID embedding, left out when nil.
//
// wake is what woke it and score how sure that was, for what Grev Home shows it
// heard. Woken with nothing said, text is empty.
func (g *GrevHome) Ask(ctx context.Context, text string, voice []float32, by woken) (*Reply, error) {
	var r Reply
	err := g.do(ctx, "POST", "/dots/me/ask", struct {
		Text  string    `json:"text"`
		Voice []float32 `json:"voice,omitempty"`
		Wake  string    `json:"wake,omitempty"`
		Score float64   `json:"score,omitempty"`
	}{text, voice, by.name, by.score}, &r)
	return &r, err
}

// LearnVoice sends one voiceprint of member while learning their voice.
func (g *GrevHome) LearnVoice(ctx context.Context, member string, voice []float32) error {
	return g.do(ctx, "POST", "/dots/me/voice", map[string]any{"member": member, "voice": voice}, nil)
}

// Reachable reports whether host answers on the GrevDots port like Grev Home:
// /dots/me without a key returns 401 from Grev Home's Dots port.
func Reachable(ctx context.Context, host string) bool {
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	url := "http://" + net.JoinHostPort(host, strconv.Itoa(grevHomePort)) + "/dots/me"
	req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusUnauthorized
}

// FindGrevHome checks every address on the Dot's /24 network for Grev Home.
func FindGrevHome(ctx context.Context, myAddr string) string {
	ip := net.ParseIP(myAddr).To4()
	if ip == nil {
		return ""
	}
	found := make(chan string, 1)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	sem := make(chan struct{}, 32)
	for i := 1; i < 255; i++ {
		host := net.IPv4(ip[0], ip[1], ip[2], byte(i)).String()
		if host == myAddr {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			if Reachable(ctx, host) {
				select {
				case found <- host:
				default:
				}
				cancel()
			}
		}()
	}
	go func() { wg.Wait(); close(found) }()
	return <-found
}
