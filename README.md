# GrevDots

Turns a rooted Echo Dot (2nd gen) into a voice speaker for [Grev Home](https://github.com/Grevyo/Grev-Home).

- Finds Grev Home on the home network and adds itself with a four-digit code shown on the light ring
  (type it into the GrevDots tile on the screen).
- Follows its settings from Grev Home straight away: light ring, buttons, sound, quiet hours and voice.
- Listens for a wake word, turns speech into text and speaks answers using Wyoming speech services.
- Sets its clock from Grev Home (the Dot's own time service needs Amazon's services, which are off).

## Pieces

| Where | What |
| --- | --- |
| Dot `/data/local/grev/grevdots` | this program |
| Dot `/data/local/grev/grevdots.json` | Grev Home address, speech server, saved pairing (key never logged) |
| Dot `/data/local/grev/grevdots.log` | log; one old copy kept as `.log.1` past 1 MB |
| Dot `/system/etc/init/grev.rc` | keeps Amazon's services off; `deploy/grevdots.rc` adds the boot service |
| Tablet, port 8471 | Grev Home's GrevDots API (`/dots/...`) |
| GrevZima (192.168.1.2), ports 10400 / 10300 / 10200 | Wyoming openWakeWord, faster-whisper, Piper or GrevMind's voices, in Docker (`speech/grevzima.sh`) |

Once installed the Dot runs on its own from wall power: it starts from `grev.rc`, finds Grev Home over Wi-Fi,
sets its clock from it, and uses the speech services on GrevZima. No computer needs to be connected.

## Install on a Dot

The Dot must be rooted with `grev.rc` in place and connected by adb (only while installing).

```sh
deploy/install.sh          # build, push, add the boot service (reboots once)
adb shell /data/local/grev/grevdots -speech 192.168.1.2
adb shell setprop ctl.restart grevdots
```

Leave the Grev Home address empty and it searches the network; or set it with `-grev-home <tablet IP>`.

## Speech server

The three services run as Docker containers on GrevZima, restarting by themselves. This adds any that are
missing, as plain CPU versions, and leaves the ones already there as they are:

```sh
ssh grevzima 'sh -s' < speech/grevzima.sh
```

Models are kept in `/DATA/AppData/grevdots-speech`. To replace a service, remove it (`docker rm -f grevdots-wake`)
and run this again. Once GrevMind's voice service (`grevmind-voice`) is set up it has port 10200, and `grevdots-tts`
stays stopped as the way back.

## Checks

```sh
adb shell /data/local/grev/grevdots -test ring      # red, green, blue, then a pairing code
adb shell /data/local/grev/grevdots -test echo      # 20 s of made-up music: how much of it is taken out of the microphones (stop the service first)
adb shell /data/local/grev/grevdots -test chime
adb shell /data/local/grev/grevdots -test buttons   # press each, short then held
adb shell /data/local/grev/grevdots -test mic
adb shell /data/local/grev/grevdots -test speech    # speak and hear back via the speech server
go test ./...
```

Stop the service first (`adb shell stop grevdots`) so the ring, chime, buttons and mic checks have the
hardware to themselves; the speech check can run alongside it.
