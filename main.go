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
	wake     chan woken
	stateNow chan struct{}
}

var logger = log.New(os.Stderr, "", log.LstdFlags)

func logf(format string, a ...any) { logger.Printf(format, a...) }

func main() {
	cfgFlag := flag.String("config", configPath, "settings file")
	grevHome := flag.String("grev-home", "", "set the Grev Home address (tablet IP) and save it")
	speech := flag.String("speech", "", "set the speech server address and save it")
	test := flag.String("test", "", "hardware check: ring|chime|echo|buttons|mic|speech")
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
		volume: 5, wake: make(chan woken, 1), stateNow: make(chan struct{}, 1), revision: -1}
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
	go d.calibrateEcho()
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
		release := func() {}
		if ev.Button == btnAction {
			release = holdMusic()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		r, err := d.gh.Press(ctx, ev.Button, ev.Hold)
		cancel()
		if err != nil {
			logf("press: %v", err)
			d.ownJob(ev)
			release()
			continue
		}
		d.handleReply(r, ev)
		if r.Stop {
			duckFor(duckStop)
		}
		release()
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
			d.triggerListen(woken{name: "button"})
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
		d.triggerListen(woken{})
	}
}

func (d *Dot) speakAnswers() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.settings.Voice.SpeakAnswers
}

// woken is what made the Dot listen: a wake word and how sure the wake service
// was of it (0 to 1), "button", or nothing when Grev Home asked it to.
type woken struct {
	name  string
	score float64
}

func (d *Dot) triggerListen(by woken) {
	duckFor(duckBridge) // straight away, so the start of the request isn't lost in the music
	select {
	case d.wake <- by:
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
	defer d.watchChime()() // also measures the speaker-to-mic delay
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

// sureness is how sure the wake service must be for a sensitivity of 1 (only
// when it's certain) to 10 (very easily): the score, and for how many 80 ms
// frames in a row. A cough or a bang rarely lasts two.
func sureness(sensitivity int) (threshold float64, frames int) {
	s := min(max(sensitivity, 1), 10)
	threshold = 0.5 + 0.1*float64(5-s)
	if s > 5 {
		threshold = 0.5 - 0.05*float64(s-5)
	}
	switch {
	case s <= 2:
		frames = 3
	case s <= 7:
		frames = 2
	default:
		frames = 1
	}
	return threshold, frames
}

func (d *Dot) sensitivity() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.settings.Voice.Sensitivity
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
	word, sens := d.wakeWord(), d.sensitivity()
	threshold, frames := sureness(sens)
	w, err := wyDial(d.speechAddr(d.cfg.WakePort))
	if err != nil {
		return err
	}
	defer w.Close()
	if err := w.Send("detect", map[string]any{"names": []string{word}, "threshold": threshold, "frames": frames}, nil); err != nil {
		return err
	}
	if err := w.Send("audio-start", audioFormat(micRate), nil); err != nil {
		return err
	}
	detected := make(chan woken, 1)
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
				score, _ := ev.Data["score"].(float64)
				select {
				case detected <- woken{name, score}:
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
		case by := <-detected:
			logf("wake word %q (%.2f)", by.name, by.score)
			d.triggerListen(by)
			// reconnect afterwards so the detector starts fresh
			return nil
		case err := <-readErr:
			return err
		case pcm := <-mic:
			if d.wakeWord() != word || d.sensitivity() != sens || d.isMuted() || d.cfg.Key == "" {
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
	for by := range d.wake {
		follow := followUp.Swap(false)
		if d.isMuted() {
			continue
		}
		d.listenAndAsk(follow, by)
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
const (
	speechRatio = 3.0                     // speech is clearly louder than the room; anything below is quiet
	voiceRatio  = 0.3                     // and once someone has spoken, anything this far below their voice is too
	voiceSmooth = 200 * time.Millisecond  // their voice's loudness is over this long, so a click or bang isn't it
	voiceHalf   = 4 * time.Second         // and it's forgotten by half in this long, for someone who gets quieter
	stopAlone   = 1500 * time.Millisecond // speech no longer than this when the stop word is heard was only the stop word
)

type verdict int

const (
	keepOn  verdict = iota
	done            // they've finished: use it
	nothing         // nobody spoke
)

// recording decides when to stop, from how loud each piece of sound is.
type recording struct {
	floor          float64 // the room's noise level
	music          bool    // the tablet's music is playing here
	recent         []roomLevel
	smooth, voice  float64 // loudness now, and of the person speaking
	started        bool
	elapsed, quiet time.Duration
	startedAt      time.Duration
}

func newRecording(noise float64) *recording {
	return &recording{floor: math.Max(noise, 1)} // a completely silent room would make any sound speech
}

func (r *recording) add(level float64, d time.Duration) verdict {
	if !r.started && level > r.floor*speechRatio {
		r.started, r.startedAt = true, r.elapsed
	}
	if r.music {
		r.settle(level, d)
	}
	r.elapsed += d
	r.smooth += (level - r.smooth) * math.Min(1, float64(d)/float64(voiceSmooth))
	r.voice = math.Max(r.voice*math.Pow(0.5, float64(d)/float64(voiceHalf)), r.smooth)
	switch {
	case !r.started:
	case level > math.Max(r.floor*speechRatio, r.voice*voiceRatio):
		r.quiet = 0
	default:
		r.quiet += d // music or a fan that's quieter than the person can't hold it open
	}
	switch {
	case r.elapsed >= maxRecording && r.started:
		return done
	case r.elapsed >= maxRecording:
		return nothing
	case r.elapsed < minRecording:
	case r.started && r.quiet >= endQuiet:
		return done
	case !r.started && r.elapsed >= noSpeechLimit:
		return nothing
	}
	return keepOn
}

// settle brings the floor down to the quietest noiseWindow heard so far: it was
// measured with the music at its usual loudness, and it's turned down now.
func (r *recording) settle(level float64, d time.Duration) {
	r.recent = append(r.recent, roomLevel{level, d})
	var sum float64
	var t time.Duration
	for i := len(r.recent) - 1; i >= 0; i-- {
		sum += r.recent[i].level * float64(r.recent[i].dur)
		t += r.recent[i].dur
		if t >= noiseWindow {
			r.recent = r.recent[i:]
			r.floor = math.Max(1, math.Min(r.floor, sum/float64(t)))
			return
		}
	}
}

// stopped is the stop word being heard: what was said before it is still wanted.
func (r *recording) stopped() verdict {
	if !r.started || r.elapsed-r.startedAt <= stopAlone {
		return nothing
	}
	return done
}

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

// stopWatch sends what's being recorded to the wake service as well, which
// listens for the stop word.
type stopWatch struct {
	pcm   chan []byte
	heard chan struct{}
}

// watchStop starts one, or gives one that never hears anything when no stop
// word is set. Recording never waits for it, or needs it to be working.
func (d *Dot) watchStop() *stopWatch {
	s := &stopWatch{pcm: make(chan []byte, 1024), heard: make(chan struct{}, 1)} // 1024: all of the longest recording
	d.mu.Lock()
	word, wake := d.settings.Voice.StopWord, d.settings.Voice.WakeWord
	d.mu.Unlock()
	if word == "" || word == wake || d.cfg.SpeechHost == "" {
		return s
	}
	go func() {
		if err := s.run(d.speechAddr(d.cfg.WakePort), word); err != nil {
			logf("stop word: %v", err)
		}
	}()
	return s
}

func (s *stopWatch) run(addr, word string) error {
	w, err := wyDial(addr)
	if err != nil {
		return err
	}
	defer w.Close() // ends the reader below
	if err := w.Send("detect", map[string]any{"names": []string{word}, "threshold": 0.5, "frames": 1}, nil); err != nil {
		return err
	}
	if err := w.Send("audio-start", audioFormat(micRate), nil); err != nil {
		return err
	}
	go func() {
		for {
			ev, err := w.Recv(0)
			if err != nil {
				return
			}
			// a wake service that doesn't know the word listens for another: not ours
			if name, _ := ev.Data["name"].(string); ev.Type == "detection" && name == word {
				select {
				case s.heard <- struct{}{}:
				default:
				}
			}
		}
	}()
	const chunk = 1280 * 2 // 80 ms
	var pending []byte
	for pcm := range s.pcm {
		pending = append(pending, pcm...)
		for len(pending) >= chunk {
			dd, p := audioChunk(micRate, pending[:chunk])
			if err := w.Send("audio-chunk", dd, p); err != nil {
				return err
			}
			pending = pending[chunk:]
		}
	}
	return nil
}

func (s *stopWatch) add(pcm []byte) {
	select {
	case s.pcm <- pcm:
	default:
	}
}

// record captures speech, counting from its first chunk, until recording says
// it's finished or the stop word is heard; nil if there's nothing to use. noise
// is the room's level measured before listening (roomNoise). With follow, the first echoSkip is thrown away (the Dot's own
// echo); the microphone itself stays open throughout.
func (d *Dot) record(follow bool, noise float64) []byte {
	mic := d.mic.Subscribe()
	defer d.mic.Unsubscribe(mic)
	stop := d.watchStop()
	defer close(stop.pcm)
	var audio []byte
	var skipped time.Duration
	r := newRecording(noise)
	r.music = musicOn.Load()
	for {
		v := keepOn
		select {
		case <-stop.heard:
			v = r.stopped()
			logf("told to stop listening")
		case pcm := <-mic:
			if follow && skipped < echoSkip {
				skipped += pcmDur(pcm)
				continue
			}
			audio = append(audio, pcm...)
			stop.add(pcm)
			v = r.add(rms(pcm), pcmDur(pcm))
		}
		switch v {
		case done:
			return audio
		case nothing:
			return nil
		}
	}
}

// heardNothing tells Grev Home the wake word went off and nobody spoke, so a
// Dot that keeps waking by itself shows. The button or a follow-up isn't that.
func (d *Dot) heardNothing(by woken) {
	if by.name == "" || by.name == "button" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := d.gh.Ask(ctx, "", nil, by); err != nil {
			logf("ask: %v", err)
		}
	}()
}

func (d *Dot) listenAndAsk(follow bool, by woken) {
	defer holdMusic()()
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
		d.heardNothing(by)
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
		if err == nil {
			d.heardNothing(by)
		}
		return
	}
	logf("heard %d characters", len(text)) // what's said stays out of the log
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	r, err := d.gh.Ask(ctx, text, voice(), by)
	cancel()
	d.ring.Set(ModeIdle)
	if err != nil {
		logf("ask: %v", err)
		d.say("Sorry, I couldn't reach Grev Home.")
		return
	}
	d.handleReply(r, ButtonEvent{})
	if r.Stop || asksToStop(text) {
		duckFor(duckStop)
	}
}

// asksToStop is whether what was said asks for something to stop, so the music
// isn't turned back up just before the tablet stops it.
func asksToStop(text string) bool {
	for _, w := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return r < 'a' || r > 'z' }) {
		if w == "stop" || w == "pause" {
			return true
		}
	}
	return false
}
