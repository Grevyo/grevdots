package main

// Minimal ALSA PCM access through raw kernel ioctls. The Dot has no ALSA
// library, and its stock tools can't open the mic array's S24_3LE format.

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

const (
	pcmFormatS16LE   = 2
	pcmFormatS24_3LE = 32
	pcmAccessRWInter = 3
)

// Interval indexes inside snd_pcm_hw_params.
const (
	ivSampleBits = iota
	ivFrameBits
	ivChannels
	ivRate
	ivPeriodTime
	ivPeriodSize
	ivPeriodBytes
	ivPeriods
	ivBufferTime
	ivBufferSize
	ivBufferBytes
	ivTickTime
)

type sndMask struct{ bits [8]uint32 }
type sndInterval struct{ min, max, flags uint32 }

// Layout of struct snd_pcm_hw_params on 32-bit ARM (604 bytes).
type hwParams struct {
	flags     uint32
	masks     [3]sndMask
	mres      [5]sndMask
	intervals [12]sndInterval
	ires      [9]sndInterval
	rmask     uint32
	cmask     uint32
	info      uint32
	msbits    uint32
	rateNum   uint32
	rateDen   uint32
	fifoSize  uint32
	reserved  [64]byte
}

// struct snd_xferi on 32-bit ARM.
type xferi struct {
	result int32
	buf    uintptr
	frames uint32
}

func ioc(dir, nr, size uintptr) uintptr { return dir<<30 | size<<16 | 'A'<<8 | nr }

var (
	ioctlHWParams = ioc(3, 0x11, unsafe.Sizeof(hwParams{}))
	ioctlPrepare  = ioc(0, 0x40, 0)
	ioctlStart    = ioc(0, 0x42, 0)
	ioctlDrop     = ioc(0, 0x43, 0)
	ioctlDrain    = ioc(0, 0x44, 0)
	ioctlWriteI   = ioc(1, 0x50, unsafe.Sizeof(xferi{}))
	ioctlReadI    = ioc(2, 0x51, unsafe.Sizeof(xferi{}))
)

// PCM is an open ALSA playback or capture stream.
type PCM struct {
	f          *os.File
	Channels   int
	Rate       int
	FrameBytes int
	Period     int
	capture    bool
}

func ioctl(fd uintptr, req uintptr, arg unsafe.Pointer) error {
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, fd, req, uintptr(arg))
	if e != 0 {
		return e
	}
	return nil
}

// OpenPCM opens a PCM device node with an exact format.
func OpenPCM(path string, capture bool, format, sampleBytes, channels, rate, period, periods int) (*PCM, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	var p hwParams
	for i := range p.masks {
		for j := range p.masks[i].bits {
			p.masks[i].bits[j] = ^uint32(0)
		}
	}
	for i := range p.intervals {
		p.intervals[i] = sndInterval{0, ^uint32(0), 0}
	}
	setMask := func(i int, bit uint) {
		p.masks[i] = sndMask{}
		p.masks[i].bits[bit>>5] = 1 << (bit & 31)
	}
	setInt := func(i int, v int) { p.intervals[i] = sndInterval{uint32(v), uint32(v), 4} }
	setMask(0, pcmAccessRWInter)
	setMask(1, uint(format))
	setMask(2, 0)
	setInt(ivSampleBits, sampleBytes*8)
	setInt(ivFrameBits, sampleBytes*8*channels)
	setInt(ivChannels, channels)
	setInt(ivRate, rate)
	setInt(ivPeriodSize, period)
	setInt(ivPeriods, periods)
	p.rmask = ^uint32(0)
	if err := ioctl(f.Fd(), ioctlHWParams, unsafe.Pointer(&p)); err != nil {
		f.Close()
		return nil, fmt.Errorf("%s hw_params: %w", path, err)
	}
	if err := ioctl(f.Fd(), ioctlPrepare, nil); err != nil {
		f.Close()
		return nil, fmt.Errorf("%s prepare: %w", path, err)
	}
	pcm := &PCM{f: f, Channels: channels, Rate: rate, FrameBytes: sampleBytes * channels, Period: period, capture: capture}
	if capture {
		if err := ioctl(f.Fd(), ioctlStart, nil); err != nil {
			f.Close()
			return nil, fmt.Errorf("%s start: %w", path, err)
		}
	}
	return pcm, nil
}

// Read reads whole frames into buf, recovering from overruns.
func (p *PCM) Read(buf []byte) (int, error) {
	for {
		x := xferi{buf: uintptr(unsafe.Pointer(&buf[0])), frames: uint32(len(buf) / p.FrameBytes)}
		err := ioctl(p.f.Fd(), ioctlReadI, unsafe.Pointer(&x))
		if err == syscall.EPIPE {
			ioctl(p.f.Fd(), ioctlPrepare, nil)
			ioctl(p.f.Fd(), ioctlStart, nil)
			continue
		}
		if err != nil {
			return 0, err
		}
		return int(x.result), nil
	}
}

// Write writes whole frames, recovering from underruns.
func (p *PCM) Write(buf []byte) error {
	for len(buf) >= p.FrameBytes {
		x := xferi{buf: uintptr(unsafe.Pointer(&buf[0])), frames: uint32(len(buf) / p.FrameBytes)}
		err := ioctl(p.f.Fd(), ioctlWriteI, unsafe.Pointer(&x))
		if err == syscall.EPIPE {
			ioctl(p.f.Fd(), ioctlPrepare, nil)
			continue
		}
		if err != nil {
			return err
		}
		buf = buf[int(x.result)*p.FrameBytes:]
	}
	return nil
}

// Drain waits for queued playback to finish.
func (p *PCM) Drain() { ioctl(p.f.Fd(), ioctlDrain, nil) }

// Stop drops queued audio immediately.
func (p *PCM) Stop() { ioctl(p.f.Fd(), ioctlDrop, nil) }

func (p *PCM) Close() error {
	if p.capture {
		p.Stop()
	}
	return p.f.Close()
}
