// GrevDots: turns a rooted Echo Dot (2nd gen) into a voice speaker for Grev Home.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"math"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	_ "time/tzdata" // the Dot has no usable zoneinfo for Go
)

type Dot struct {
	cfg  *Config
	gh   *GrevHome
	ring *Ring
	mic  *Mic
	spk  *Speaker

	mu       sync.Mutex
	settings Settings
	revision int64
	muted    bool
	volume   int // user volume 0-10 (before quiet hours)
	busy     bool
	wake     chan struct{}
	stateNow chan struct{}
}

var logger = log.New(os.Stderr, "", log.LstdFlags)

func logf(format string, a ...any) { logger.Printf(format, a...) }

func main() {
	cfgFlag := flag.String("config", configPath, "settings file")
	grevHome := flag.String("grev-home", "", "set the Grev Home address (tablet IP) and save it")
	speech := flag.String("speech", "", "set the speech server address and save it")
	test := flag.String("test", "", "hardware check: ring|chime|buttons|mic|speech")
	flag.Parse()
	configPath = *cfgFlag

	cfg := loadConfig()
	if *grevHome != "" || *speech != "" {
		if *grevHome != "" {
			cfg.GrevHome = *grevHome
		}
		if *speech != "" {
			cfg.SpeechHost = *speech
		}
		if err := cfg.save(); err != nil {
			logger.Fatal(err)
		}
		fmt.Println("saved")
		return
	}

	stopBootAnimation()
	setupMixer(logf)
	d := &Dot{cfg: cfg, ring: NewRing(), mic: NewMic(), spk: NewSpeaker(), settings: DefaultSettings(),
		volume: 5, wake: make(chan struct{}, 1), stateNow: make(chan struct{}, 1), revision: -1}
	if *test != "" {
		runTest(d, *test)
		return
	}
	logf("GrevDots %s starting", dotVersion)
	d.gh = NewGrevHome(cfg.GrevHome, cfg.Key)
	d.applySettings()
	go d.mic.Run(logf)
	buttons := make(chan ButtonEvent, 8)
	watchButtons(buttons, logf)
	go d.buttonLoop(buttons)
	go d.voiceLoop()
	go d.wakeLoop()
	d.run() // finding Grev Home, pairing, settings; never returns
}

// ---- Grev Home: find it, pair, keep settings live -------------------------

func myAddress() string {
	ifc, err := net.InterfaceByName("wlan0")
	if err != nil {
		return ""
	}
	addrs, _ := ifc.Addrs()
	for _, a := range addrs {
		if ip, ok := a.(*net.IPNet); ok && ip.IP.To4() != nil {
			return ip.IP.String()
		}
	}
	return ""
}

func (d *Dot) run() {
	ctx := context.Background()
	go d.stateLoop()
	for {
		if !d.ensureGrevHome(ctx) {
			time.Sleep(10 * time.Second)
			continue
		}
		if d.cfg.Key == "" {
			d.pair(ctx)
			continue
		}
		err := d.settingsLoop(ctx)
		if errors.Is(err, ErrRemoved) {
			logf("removed from Grev Home: pairing again")
			d.cfg.Key, d.cfg.Dot = "", ""
			d.cfg.save()
			d.gh.SetKey("")
			continue
		}
		logf("Grev Home: %v", err)
		d.ring.Set(ModeError)
		time.Sleep(5 * time.Second)
		if !Reachable(ctx, d.cfg.GrevHome) {
			d.cfg.GrevHome = "" // look for it again (the tablet may have a new address)
		}
	}
}

func (d *Dot) ensureGrevHome(ctx context.Context) bool {
	if d.cfg.GrevHome != "" {
		return true
	}
	d.ring.Set(ModeStartup)
	me := myAddress()
	if me == "" {
		return false
	}
	logf("looking for Grev Home on the network")
	if host := FindGrevHome(ctx, me); host != "" {
		logf("found Grev Home at %s", host)
		d.cfg.GrevHome = host
		d.cfg.save()
		d.gh.SetHost(host)
		return true
	}
	return false
}

func (d *Dot) pair(ctx context.Context) {
	p, err := d.gh.StartPairing(ctx)
	if err != nil {
		logf("pairing: %v", err)
		d.ring.Set(ModeError)
		time.Sleep(10 * time.Second)
		return
	}
	logf("pairing code %s (shown on the ring; it lasts 10 minutes)", p.Code)
	d.ring.ShowCode(p.Code)
	spoken := strings.Join(strings.Split(p.Code, ""), ", ")
	sayAt := time.Time{}
	for {
		if time.Since(sayAt) > 60*time.Second {
			d.say("To add me, open GrevDots in Grev Home and enter the code " + spoken)
			sayAt = time.Now()
		}
		time.Sleep(2500 * time.Millisecond)
		added, id, key, err := d.gh.CheckPairing(ctx, p.Pairing)
		if errors.Is(err, ErrExpired) {
			return // ask for a new code
		}
		if err != nil {
			logf("pairing check: %v", err)
			continue
		}
		if added {
			d.cfg.Dot, d.cfg.Key = id, key
			if err := d.cfg.save(); err != nil {
				logf("saving key: %v", err)
			}
			d.gh.SetKey(key)
			d.ring.Set(ModeIdle)
			logf("added to Grev Home as %s", id)
			d.say("Done. I'm connected to Grev Home.")
			return
		}
	}
}

func (d *Dot) settingsLoop(ctx context.Context) error {
	for {
		d.mu.Lock()
		rev := d.revision
		d.mu.Unlock()
		me, err := d.gh.Me(ctx, rev)
		if err != nil {
			return err
		}
		d.mu.Lock()
		changed := me.Revision != d.revision
		d.revision = me.Revision
		if changed {
			d.settings = me.Settings
			d.volume = me.Settings.Sound.Volume
		}
		d.mu.Unlock()
		if changed {
			logf("settings revision %d: ring colour %s, brightness %d, night light %v %s, volume %d, wake word %s",
				me.Revision, me.Settings.Ring.Colour, me.Settings.Ring.Brightness, me.Settings.Ring.NightLight,
				me.Settings.Ring.NightColour, me.Settings.Sound.Volume, me.Settings.Voice.WakeWord)
			d.applySettings()
			if d.currentMode() == ModeError || d.currentMode() == ModeStartup {
				d.ring.Set(ModeIdle)
			}
			d.pokeState()
		}
		d.setTabletSpeaker(me.Speaker)
		for _, c := range me.Commands {
			d.command(c)
		}
	}
}

func (d *Dot) currentMode() RingMode { d.ring.mu.Lock(); defer d.ring.mu.Unlock(); return d.ring.mode }

func (d *Dot) command(c Command) {
	switch c.Kind {
	case "flash":
		d.ring.Flash()
	case "chime":
		go d.playChime()
	case "say":
		go d.say(c.Text)
	case "learn-voice":
		go d.learnVoice(c.Member, c.Text)
	}
}

// ---- quiet hours and settings -------------------------------------------

func parseHM(s string) (int, bool) {
	h, m, ok := strings.Cut(s, ":")
	if !ok {
		return 0, false
	}
	hh, e1 := strconv.Atoi(h)
	mm, e2 := strconv.Atoi(m)
	if e1 != nil || e2 != nil {
		return 0, false
	}
	return hh*60 + mm, true
}

// inQuietHours handles ranges that pass midnight (21:00-07:00).
func inQuietHours(s Sound, now time.Time) bool {
	if !s.QuietHours {
		return false
	}
	from, ok1 := parseHM(s.QuietFrom)
	to, ok2 := parseHM(s.QuietTo)
	if !ok1 || !ok2 || from == to {
		return false
	}
	m := now.Hour()*60 + now.Minute()
	if from < to {
		return m >= from && m < to
	}
	return m >= from || m < to
}

func (d *Dot) localNow() time.Time {
	if loc, err := time.LoadLocation(d.cfg.Timezone); err == nil {
		return time.Now().In(loc)
	}
	return time.Now()
}

// effectiveVolume caps the volume during quiet hours.
func (d *Dot) effectiveVolume() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	v := d.volume
	if inQuietHours(d.settings.Sound, d.localNow()) && v > d.settings.Sound.QuietVolume {
		v = d.settings.Sound.QuietVolume
	}
	return v
}

func (d *Dot) applySettings() {
	d.mu.Lock()
	s := d.settings
	quiet := inQuietHours(s.Sound, d.localNow())
	d.mu.Unlock()
	b := float64(s.Ring.Brightness) / 100
	if quiet {
		b *= 0.3
	}
	d.ring.Look(RingLook{
		Colour: parseColour(s.Ring.Colour, RGB{0x2f, 0xc7, 0xff}), Brightness: b,
		Listening: s.Ring.Listening, Thinking: s.Ring.Thinking,
		NightLight: s.Ring.NightLight, NightColour: parseColour(s.Ring.NightColour, RGB{0xff, 0x9a, 0x3c}),
	})
	d.spk.SetVolume(d.effectiveVolume())
}

// ---- state reports ------------------------------------------------------

func (d *Dot) pokeState() {
	select {
	case d.stateNow <- struct{}{}:
	default:
	}
}

func (d *Dot) stateLoop() {
	t := time.NewTicker(30 * time.Second)
	lastQuiet := false
	for {
		select {
		case <-t.C:
		case <-d.stateNow:
		}
		// quiet hours start and end on the clock, not on a settings change
		d.mu.Lock()
		q := inQuietHours(d.settings.Sound, d.localNow())
		d.mu.Unlock()
		if q != lastQuiet {
			lastQuiet = q
			d.applySettings()
		}
		if d.cfg.Key == "" {
			continue
		}
		d.mu.Lock()
		st := State{Volume: d.volume, Muted: d.muted, Version: dotVersion, Address: myAddress(), Model: dotModel, Can: tabletCan()}
		d.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := d.gh.ReportState(ctx, st); err != nil && !errors.Is(err, ErrRemoved) {
			logf("state: %v", err)
		}
		cancel()
	}
}

// ---- buttons ------------------------------------------------------------

func (d *Dot) buttonLoop(in <-chan ButtonEvent) {
	for ev := range in {
		logf("button %s hold=%v", ev.Button, ev.Hold)
		if d.cfg.Key == "" {
			d.ownJob(ev) // not added yet: buttons do their normal job
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		r, err := d.gh.Press(ctx, ev.Button, ev.Hold)
		cancel()
		if err != nil {
			logf("press: %v", err)
			d.ownJob(ev)
			continue
		}
		d.handleReply(r, ev)
	}
}

// ownJob is a button's normal job: volume, mic mute, or listen.
func (d *Dot) ownJob(ev ButtonEvent) {
	switch ev.Button {
	case btnUp, btnDown:
		d.mu.Lock()
		if ev.Button == btnUp && d.volume < 10 {
			d.volume++
		} else if ev.Button == btnDown && d.volume > 0 {
			d.volume--
		}
		d.mu.Unlock()
		d.spk.SetVolume(d.effectiveVolume())
		if !d.spk.Playing() { // while something plays, hearing it change is enough
			go d.playChime()
		}
		d.pokeState()
	case btnMute:
		if ev.Hold {
			return
		}
		d.mu.Lock()
		d.muted = !d.muted
		m := d.muted
		d.mu.Unlock()
		if m {
			d.ring.Set(ModeMuted)
		} else {
			d.ring.Set(ModeIdle)
		}
		d.pokeState()
	case btnAction:
		if ev.Hold {
			d.spk.Stop()
		} else {
			d.triggerListen()
		}
	}
}

func (d *Dot) handleReply(r *Reply, ev ButtonEvent) {
	if r.Stop {
		d.spk.Stop()
	}
	if r.Own {
		d.ownJob(ev)
	}
	if r.Say != nil && *r.Say != "" && d.speakAnswers() {
		d.say(*r.Say)
	}
	if r.Listen {
		followUp.Store(true) // record straight after speaking: no wake word, no chime
		d.triggerListen()
	}
}

func (d *Dot) speakAnswers() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.settings.Voice.SpeakAnswers
}

func (d *Dot) triggerListen() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// ---- speaking -----------------------------------------------------------

func (d *Dot) speechAddr(port int) string {
	return net.JoinHostPort(d.cfg.SpeechHost, strconv.Itoa(port))
}

func (d *Dot) setBusy(b bool) { d.mu.Lock(); d.busy = b; d.mu.Unlock() }
func (d *Dot) isBusy() bool   { d.mu.Lock(); defer d.mu.Unlock(); return d.busy }

var speakMu sync.Mutex

// say speaks text with Piper on the speech server.
func (d *Dot) say(text string) {
	if strings.TrimSpace(text) == "" || d.cfg.SpeechHost == "" {
		return
	}
	speakMu.Lock()
	defer speakMu.Unlock()
	d.setBusy(true)
	defer d.setBusy(false)
	prev := d.currentMode()
	d.ring.Set(ModeSpeaking)
	defer func() {
		if d.currentMode() == ModeSpeaking {
			d.ring.Set(prev)
		}
	}()
	d.spk.SetVolume(d.effectiveVolume())
	started := false
	err := Synthesize(d.speechAddr(d.cfg.TTSPort), d.cfg.Voice, text, func(rate int, pcm []byte) error {
		if !started {
			if err := d.spk.Begin(rate); err != nil {
				return err
			}
			started = true
		}
		return d.spk.Write(pcm)
	})
	if started {
		if err == nil {
			d.spk.End()
		} else {
			d.spk.Stop()
		}
	}
	if err != nil && err != errStopped {
		logf("say: %v", err)
	}
}

func (d *Dot) chimeOn() bool { d.mu.Lock(); defer d.mu.Unlock(); return d.settings.Sound.Chime }

func (d *Dot) playChime() {
	speakMu.Lock()
	defer speakMu.Unlock()
	d.spk.SetVolume(d.effectiveVolume())
	if err := d.spk.Begin(48000); err != nil {
		logf("chime: %v", err)
		return
	}
	d.spk.Write(chime())
	d.spk.End()
}

// ---- listening ----------------------------------------------------------

func (d *Dot) isMuted() bool { d.mu.Lock(); defer d.mu.Unlock(); return d.muted }

func (d *Dot) wakeWord() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.settings.Voice.WakeWord
}

// wakeLoop streams the mic to openWakeWord on the server while the Dot is
// idle, unmuted and paired, and wakes the voice loop on a detection.
func (d *Dot) wakeLoop() {
	for {
		if d.cfg.SpeechHost == "" || d.cfg.Key == "" || d.isMuted() {
			time.Sleep(time.Second)
			continue
		}
		if err := d.streamWake(); err != nil {
			logf("wake word: %v", err)
			time.Sleep(3 * time.Second)
		}
	}
}

func (d *Dot) streamWake() error {
	word := d.wakeWord()
	w, err := wyDial(d.speechAddr(d.cfg.WakePort))
	if err != nil {
		return err
	}
	defer w.Close()
	if err := w.Send("detect", map[string]any{"names": []string{word}}, nil); err != nil {
		return err
	}
	if err := w.Send("audio-start", audioFormat(micRate), nil); err != nil {
		return err
	}
	detected := make(chan string, 1)
	readErr := make(chan error, 1)
	go func() {
		for {
			ev, err := w.Recv(0)
			if err != nil {
				readErr <- err
				return
			}
			if ev.Type == "detection" {
				name, _ := ev.Data["name"].(string)
				select {
				case detected <- name:
				default:
				}
			}
		}
	}()
	mic := d.mic.Subscribe()
	defer d.mic.Unsubscribe(mic)
	var pending []byte
	const chunk = 1280 * 2 // 80 ms, what openWakeWord works in
	for {
		select {
		case name := <-detected:
			logf("wake word %q", name)
			d.triggerListen()
			// reconnect afterwards so the detector starts fresh
			return nil
		case err := <-readErr:
			return err
		case pcm := <-mic:
			if d.wakeWord() != word || d.isMuted() || d.cfg.Key == "" {
				return nil
			}
			if d.isBusy() {
				pending = pending[:0] // don't let the Dot wake itself while talking
				continue
			}
			pending = append(pending, pcm...)
			for len(pending) >= chunk {
				dd, p := audioChunk(micRate, pending[:chunk])
				if err := w.Send("audio-chunk", dd, p); err != nil {
					return err
				}
				pending = pending[chunk:]
			}
		}
	}
}

// followUp is set when Grev Home's answer asked to listen again (listen: true).
var followUp atomic.Bool

func (d *Dot) voiceLoop() {
	go d.watchRoom()
	for range d.wake {
		follow := followUp.Swap(false)
		if d.isMuted() {
			continue
		}
		d.listenAndAsk(follow)
	}
}

// When to stop recording (every recording, after the wake word or listen: true).
const (
	echoSkip      = 150 * time.Millisecond  // listen: true only: thrown away after the Dot stops speaking
	noiseWindow   = 200 * time.Millisecond  // room noise: the 200 ms before listening (see roomNoise)
	roomHistory   = 2 * time.Second         // how much idle mic level is kept to choose that from
	endQuiet      = 1500 * time.Millisecond // continuous quiet after speech that ends it
	noSpeechLimit = 5 * time.Second         // nobody started speaking: give up, send nothing
	minRecording  = 1500 * time.Millisecond // never stop before this
	maxRecording  = 15 * time.Second        // always stop here
)

// Loudness compared with the room's noise level (a ratio, not a fixed level).
const speechRatio = 3.0 // speech is clearly louder than the room; anything below is quiet

func pcmDur(b []byte) time.Duration { return time.Duration(len(b)/2) * time.Second / micRate }

type roomLevel struct {
	level float64
	dur   time.Duration
}

// room holds the mic's level over the last roomHistory of idle time: while the
// Dot is speaking or listening (busy) nothing is added, so its newest entries
// are from just before it became busy.
var room struct {
	mu     sync.Mutex
	levels []roomLevel
}

// watchRoom keeps room up to date from the microphone. Right after the Dot
// stops being busy it skips echoSkip, so its own echo isn't taken as the room.
func (d *Dot) watchRoom() {
	mic := d.mic.Subscribe()
	defer d.mic.Unsubscribe(mic)
	wasBusy := false
	var skip time.Duration
	for pcm := range mic {
		busy := d.isBusy()
		if busy {
			wasBusy = true
			continue
		}
		if wasBusy {
			wasBusy = false
			skip = echoSkip
		}
		if skip > 0 {
			skip -= pcmDur(pcm)
			continue
		}
		room.mu.Lock()
		room.levels = append(room.levels, roomLevel{rms(pcm), pcmDur(pcm)})
		var total time.Duration
		for _, l := range room.levels {
			total += l.dur
		}
		for len(room.levels) > 0 && total-room.levels[0].dur >= roomHistory {
			total -= room.levels[0].dur
			room.levels = room.levels[1:]
		}
		room.mu.Unlock()
	}
}

// roomNoise is the room's noise level before listening: for listen: true the
// noiseWindow just before the Dot started speaking; after the wake word the
// quietest noiseWindow of the history, since the newest part is the wake word
// itself. 0 if nothing has been heard yet.
func roomNoise(follow bool) float64 {
	room.mu.Lock()
	defer room.mu.Unlock()
	ls := room.levels
	mean := func(w []roomLevel) float64 {
		var sum float64
		var t time.Duration
		for _, l := range w {
			sum += l.level * float64(l.dur)
			t += l.dur
		}
		if t == 0 {
			return 0
		}
		return sum / float64(t)
	}
	window := func(end int) ([]roomLevel, bool) { // the noiseWindow ending at ls[end-1]; false if shorter
		var t time.Duration
		start := end
		for start > 0 && t < noiseWindow {
			start--
			t += ls[start].dur
		}
		return ls[start:end], t >= noiseWindow
	}
	newest, _ := window(len(ls))
	best := mean(newest)
	if follow {
		return best
	}
	for end := len(ls) - 1; end > 0; end-- {
		w, full := window(end)
		if !full {
			break
		}
		best = math.Min(best, mean(w))
	}
	return best
}

// record captures speech, counting from its first chunk. noise is the room's
// level measured before listening (roomNoise); speech is louder than
// speechRatio times that, and anything below is quiet. After speech has
// started it stops on endQuiet of continuous quiet; with no speech it gives
// up after noSpeechLimit. Never shorter than minRecording, never longer than
// maxRecording. With follow, the first echoSkip is thrown away (the Dot's own
// echo); the microphone itself stays open throughout.
func (d *Dot) record(follow bool, noise float64) []byte {
	mic := d.mic.Subscribe()
	defer d.mic.Unsubscribe(mic)
	dur := pcmDur
	var audio []byte
	var skipped time.Duration
	started := false
	quiet := time.Duration(0)
	floor := math.Max(noise, 1) // a completely silent room would make any sound speech
	for pcm := range mic {
		if follow && skipped < echoSkip {
			skipped += dur(pcm)
			continue
		}
		audio = append(audio, pcm...)
		level := rms(pcm)
		elapsed := dur(audio)
		switch {
		case level > floor*speechRatio:
			started = true
			quiet = 0
		case started:
			quiet += dur(pcm) // anything below clear speech counts as quiet (a fan or TV can't hold it open)
		}
		switch {
		case elapsed >= maxRecording:
			if !started {
				return nil
			}
			return audio
		case elapsed < minRecording:
		case started && quiet >= endQuiet:
			return audio
		case !started && elapsed >= noSpeechLimit:
			return nil
		}
	}
	return audio
}

func (d *Dot) listenAndAsk(follow bool) {
	noise := roomNoise(follow)
	d.setBusy(true)
	if !follow && d.chimeOn() {
		d.playChime()
	}
	d.ring.Set(ModeListening)
	audio := d.record(follow, noise)
	d.setBusy(false)
	if len(audio) == 0 {
		d.ring.Set(ModeIdle)
		return
	}
	d.ring.Set(ModeThinking)
	voice := d.startEmbed(audio) // Voice ID alongside Whisper, on the same recording
	text, err := Transcribe(d.speechAddr(d.cfg.STTPort), audio)
	text = strings.TrimSpace(text)
	if err != nil || text == "" {
		if err != nil {
			logf("speech to text: %v", err)
		}
		d.ring.Set(ModeIdle)
		return
	}
	logf("heard %d characters", len(text)) // what's said stays out of the log
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	r, err := d.gh.Ask(ctx, text, voice())
	cancel()
	d.ring.Set(ModeIdle)
	if err != nil {
		logf("ask: %v", err)
		d.say("Sorry, I couldn't reach Grev Home.")
		return
	}
	d.handleReply(r, ButtonEvent{})
}
