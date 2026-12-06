package main

// Voice ID on the speech server: who's talking, as 256 numbers (an embedding).
// It keeps nothing; Grev Home keeps each person's voiceprints.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const voiceIDPort = 10500

// voiceIDWait is the longest a question waits for Voice ID before going without it.
const voiceIDWait = 3 * time.Second

// Embed sends 16 kHz 16-bit mono audio to Voice ID and returns its embedding.
func Embed(ctx context.Context, host string, pcm []byte) ([]float32, error) {
	url := "http://" + net.JoinHostPort(host, strconv.Itoa(voiceIDPort)) + "/embed?rate=" + strconv.Itoa(micRate)
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(pcm))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return nil, fmt.Errorf("%s %s", resp.Status, bytes.TrimSpace(msg))
	}
	var r struct {
		Embedding []float32 `json:"embedding"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return nil, err
	}
	if len(r.Embedding) != 256 {
		return nil, fmt.Errorf("%d numbers, not 256", len(r.Embedding))
	}
	return r.Embedding, nil
}

// startEmbed starts Voice ID on a question's audio. The returned function gives
// the embedding, or nil if Voice ID failed or took longer than voiceIDWait from
// the start; it never waits past that.
func (d *Dot) startEmbed(pcm []byte) func() []float32 {
	ctx, cancel := context.WithTimeout(context.Background(), voiceIDWait)
	done := make(chan []float32, 1)
	go func() {
		defer cancel()
		v, err := Embed(ctx, d.cfg.SpeechHost, pcm)
		if err != nil {
			logf("voice ID: %v", err)
		}
		done <- v
	}()
	return func() []float32 {
		select {
		case v := <-done:
			return v
		case <-ctx.Done():
			return nil
		}
	}
}

// ---- learning someone's voice (the learn-voice command) --------------------

// learnSentences are read out one at a time for the person to repeat.
var learnSentences = []string{
	"The quick brown fox jumps over the lazy dog.",
	"What's the weather going to be like tomorrow?",
	"Please put milk on the shopping list.",
	"Turn the music down a little.",
	"I'll be home at about six o'clock.",
}

// learnRecording is how much of each repeated sentence is recorded.
const learnRecording = 4 * time.Second

var learning = make(chan struct{}, 1) // one learn-voice at a time

// learnVoice says each sentence, records the person repeating it, and sends
// its voiceprint to Grev Home. Any failure ends it with an apology.
func (d *Dot) learnVoice(member, name string) {
	select {
	case learning <- struct{}{}:
		defer func() { <-learning }()
	default:
		return
	}
	if member == "" || d.cfg.SpeechHost == "" || d.isMuted() {
		d.say("Sorry, that didn't work")
		return
	}
	if name = strings.TrimSpace(name); name != "" {
		d.say("Hi " + name + ", say each of these after me.")
	} else {
		d.say("Hi, say each of these after me.")
	}
	for _, s := range learnSentences {
		d.say(s)
		audio := d.recordFor(learnRecording)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		v, err := Embed(ctx, d.cfg.SpeechHost, audio)
		if err == nil {
			err = d.gh.LearnVoice(ctx, member, v)
		}
		cancel()
		if err != nil {
			logf("learn voice: %v", err)
			d.say("Sorry, that didn't work")
			return
		}
	}
	d.say("Got it.")
}

// recordFor records a fixed length of audio straight after the Dot has spoken,
// leaving out the first echoSkip (its own echo).
func (d *Dot) recordFor(length time.Duration) []byte {
	d.setBusy(true)
	defer d.setBusy(false)
	d.ring.Set(ModeListening)
	defer d.ring.Set(ModeIdle)
	mic := d.mic.Subscribe()
	defer d.mic.Unsubscribe(mic)
	var audio []byte
	var skipped time.Duration
	for pcm := range mic {
		if skipped < echoSkip {
			skipped += pcmDur(pcm)
			continue
		}
		audio = append(audio, pcm...)
		if pcmDur(audio) >= length {
			break
		}
	}
	return audio
}
