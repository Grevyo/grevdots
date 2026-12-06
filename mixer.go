package main

// Amazon's mixer service used to set up the codecs at boot; it is switched off
// now, so GrevDots does the same setup: DAC on (the amplifier stays off until a sound plays), the four
// mic ADCs' gain at 40 and their differential inputs routed.
// Values were read from the Dot while Amazon's mixer was running.

import (
	"os/exec"
	"strings"
)

var mixerSetup = []struct {
	name   string
	values []string
}{
	{"Ext_Speaker_Amp_Switch", []string{"Off"}}, // switched on only while playing (setAmp)
	{"HP DAC Playback Switch", []string{"1", "1"}},
	{"DRC Control", []string{"Disabled"}},
	{"DAC Soft Stepping", []string{"disabled"}},
	{"Right Channel Only", []string{"On"}},
	{"ADC_A MICPGA Volume Ctrl", []string{"40", "40"}},
	{"ADC_A DIF1_L Input Gain", []string{"0"}},
	{"ADC_A DIF1_R Input Gain", []string{"0"}},
	{"ADC_B MICPGA Volume Ctrl", []string{"40", "40"}},
	{"ADC_B DIF1_L Input Gain", []string{"0"}},
	{"ADC_B DIF1_R Input Gain", []string{"0"}},
	{"ADC_C MICPGA Volume Ctrl", []string{"40", "40"}},
	{"ADC_C DIF1_L Input Gain", []string{"0"}},
	{"ADC_C DIF1_R Input Gain", []string{"0"}},
	{"ADC_D MICPGA Volume Ctrl", []string{"40", "40"}},
	{"ADC_D DIF1_L Input Gain", []string{"0"}},
	{"ADC_D DIF1_R Input Gain", []string{"0"}},
	{"ADC_D Right Ip Select ADC_D DIF1_R switch", []string{"1"}},
	{"ADC_D Left Ip Select ADC_D DIF1_L switch", []string{"1"}},
	{"ADC_C Right Ip Select ADC_C DIF1_R switch", []string{"1"}},
	{"ADC_C Left Ip Select ADC_C DIF1_L switch", []string{"1"}},
	{"ADC_B Right Ip Select ADC_B DIF1_R switch", []string{"1"}},
	{"ADC_B Left Ip Select ADC_B DIF1_L switch", []string{"1"}},
	{"ADC_A Right Ip Select ADC_A DIF1_R switch", []string{"1"}},
	{"ADC_A Left Ip Select ADC_A DIF1_L switch", []string{"1"}},
	{"HPR Output Mixer R_DAC Switch", []string{"1"}},
	{"HPL Output Mixer L_DAC Switch", []string{"1"}},
}

func setupMixer(logf func(string, ...any)) {
	failed := 0
	for _, c := range mixerSetup {
		out, err := exec.Command("/system/bin/tinymix", append([]string{c.name}, c.values...)...).CombinedOutput()
		if err != nil || strings.Contains(string(out), "Error") {
			failed++
			logf("mixer %q: %v %s", c.name, err, strings.TrimSpace(string(out)))
		}
	}
	if failed == 0 {
		logf("mixer set up (%d controls)", len(mixerSetup))
	}
}
