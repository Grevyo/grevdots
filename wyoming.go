package main

// Wyoming protocol client (https://github.com/rhasspy/wyoming): each event is
// a JSON header line, then optional JSON data, then an optional binary payload.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"time"
)

type wyEvent struct {
	Type    string
	Data    map[string]any
	Payload []byte
}

type wyConn struct {
	c net.Conn
	r *bufio.Reader
}

func wyDial(addr string) (*wyConn, error) {
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return nil, err
	}
	return &wyConn{c: c, r: bufio.NewReaderSize(c, 64*1024)}, nil
}

func (w *wyConn) Close() error { return w.c.Close() }

func (w *wyConn) Send(typ string, data map[string]any, payload []byte) error {
	var dataBytes []byte
	if data != nil {
		var err error
		if dataBytes, err = json.Marshal(data); err != nil {
			return err
		}
	}
	hdr := map[string]any{"type": typ, "version": "1.5.0"}
	if len(dataBytes) > 0 {
		hdr["data_length"] = len(dataBytes)
	}
	if len(payload) > 0 {
		hdr["payload_length"] = len(payload)
	}
	h, _ := json.Marshal(hdr)
	buf := make([]byte, 0, len(h)+1+len(dataBytes)+len(payload))
	buf = append(append(append(append(buf, h...), '\n'), dataBytes...), payload...)
	w.c.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_, err := w.c.Write(buf)
	return err
}

// Recv reads one event. A zero timeout waits forever.
func (w *wyConn) Recv(timeout time.Duration) (*wyEvent, error) {
	if timeout > 0 {
		w.c.SetReadDeadline(time.Now().Add(timeout))
	} else {
		w.c.SetReadDeadline(time.Time{})
	}
	line, err := w.r.ReadBytes('\n')
	if err != nil {
		return nil, err
	}
	var hdr struct {
		Type          string         `json:"type"`
		Data          map[string]any `json:"data"`
		DataLength    int            `json:"data_length"`
		PayloadLength int            `json:"payload_length"`
	}
	if err := json.Unmarshal(line, &hdr); err != nil {
		return nil, fmt.Errorf("wyoming header: %w", err)
	}
	ev := &wyEvent{Type: hdr.Type, Data: hdr.Data}
	if hdr.DataLength > 0 {
		b := make([]byte, hdr.DataLength)
		if _, err := io.ReadFull(w.r, b); err != nil {
			return nil, err
		}
		extra := map[string]any{}
		if err := json.Unmarshal(b, &extra); err == nil {
			if ev.Data == nil {
				ev.Data = extra
			} else {
				for k, v := range extra {
					ev.Data[k] = v
				}
			}
		}
	}
	if hdr.PayloadLength > 0 {
		ev.Payload = make([]byte, hdr.PayloadLength)
		if _, err := io.ReadFull(w.r, ev.Payload); err != nil {
			return nil, err
		}
	}
	return ev, nil
}

func audioFormat(rate int) map[string]any {
	return map[string]any{"rate": rate, "width": 2, "channels": 1}
}

func audioChunk(rate int, pcm []byte) (map[string]any, []byte) {
	d := audioFormat(rate)
	d["timestamp"] = nil
	return d, pcm
}

// Transcribe sends 16 kHz mono 16-bit audio and returns the text.
func Transcribe(addr string, pcm []byte) (string, error) {
	w, err := wyDial(addr)
	if err != nil {
		return "", err
	}
	defer w.Close()
	if err := w.Send("transcribe", map[string]any{"language": "en"}, nil); err != nil {
		return "", err
	}
	if err := w.Send("audio-start", audioFormat(16000), nil); err != nil {
		return "", err
	}
	const chunk = 16000 * 2 / 10 // 100 ms
	for i := 0; i < len(pcm); i += chunk {
		end := min(i+chunk, len(pcm))
		d, p := audioChunk(16000, pcm[i:end])
		if err := w.Send("audio-chunk", d, p); err != nil {
			return "", err
		}
	}
	if err := w.Send("audio-stop", nil, nil); err != nil {
		return "", err
	}
	for {
		ev, err := w.Recv(60 * time.Second)
		if err != nil {
			return "", err
		}
		if ev.Type == "transcript" {
			s, _ := ev.Data["text"].(string)
			return s, nil
		}
	}
}

// Synthesize asks Piper for speech and calls onAudio with the sample rate
// and each chunk of 16-bit mono audio as it arrives.
func Synthesize(addr, voice, text string, onAudio func(rate int, pcm []byte) error) error {
	w, err := wyDial(addr)
	if err != nil {
		return err
	}
	defer w.Close()
	data := map[string]any{"text": text}
	if voice != "" {
		data["voice"] = map[string]any{"name": voice}
	}
	if err := w.Send("synthesize", data, nil); err != nil {
		return err
	}
	rate := 22050
	for {
		ev, err := w.Recv(60 * time.Second)
		if err != nil {
			return err
		}
		switch ev.Type {
		case "audio-start", "audio-chunk":
			if r, ok := ev.Data["rate"].(float64); ok {
				rate = int(r)
			}
			if len(ev.Payload) > 0 {
				if err := onAudio(rate, ev.Payload); err != nil {
					return err
				}
			}
		case "audio-stop":
			return nil
		case "error":
			return fmt.Errorf("piper: %v", ev.Data["text"])
		}
	}
}
