package main

// Local settings and the saved pairing, in /data/local/grev/grevdots.json.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

const (
	dotModel   = "Echo Dot (2nd gen)"
	dotVersion = "0.1"
)

var configPath = "/data/local/grev/grevdots.json"

type Config struct {
	GrevHome   string `json:"grevHome"`   // tablet address; found on the network if empty
	SpeechHost string `json:"speechHost"` // server running the Wyoming speech services
	WakePort   int    `json:"wakePort"`
	STTPort    int    `json:"sttPort"`
	TTSPort    int    `json:"ttsPort"`
	Voice      string `json:"voice"`    // Piper voice name
	Timezone   string `json:"timezone"` // IANA name, for quiet hours
	Dot        string `json:"dot"`      // id from Grev Home
	Key        string `json:"key"`      // given once when added; never logged
}

var cfgMu sync.Mutex

func loadConfig() *Config {
	c := &Config{WakePort: 10400, STTPort: 10300, TTSPort: 10200, Timezone: "Europe/London"}
	if b, err := os.ReadFile(configPath); err == nil {
		json.Unmarshal(b, c)
	}
	return c
}

func (c *Config) save() error {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	os.MkdirAll(filepath.Dir(configPath), 0o700)
	tmp := configPath + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, configPath)
}
