package main

// The Dot's own time service needs Amazon's services, which grev.rc stops, so
// its clock stays at the time saved at the last shutdown. Grev Home's replies
// carry the time in their Date header; set the clock from that when it is off.

import (
	"net/http"
	"sync"
	"syscall"
	"time"
)

// clockSlack is how far off the clock may be before it is set (Date has whole seconds).
const clockSlack = 3 * time.Second

var clockMu sync.Mutex

func syncClock(h http.Header, sent, got time.Time) {
	v := h.Get("Date")
	if v == "" {
		return
	}
	at, err := http.ParseTime(v)
	if err != nil {
		return
	}
	// The server read its clock somewhere between sending and receiving; use the middle.
	local := sent.Add(got.Sub(sent) / 2)
	off := at.Add(500 * time.Millisecond).Sub(local) // Date is truncated to the second
	if off > -clockSlack && off < clockSlack {
		return
	}
	clockMu.Lock()
	defer clockMu.Unlock()
	now := time.Now().Add(off)
	tv := syscall.NsecToTimeval(now.UnixNano())
	if err := syscall.Settimeofday(&tv); err != nil {
		logf("clock: %v", err)
		return
	}
	logf("clock set from Grev Home (was %s off)", off.Round(time.Second))
}
