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
| Speech server, ports 10400 / 10300 / 10200 | Wyoming openWakeWord, faster-whisper, Piper (`speech/`) |

## Install on a Dot

The Dot must be rooted with `grev.rc` in place and connected by adb.

```sh
deploy/install.sh          # build, push, add the boot service (reboots once)
deploy/install.sh --usb    # the same, and reach the speech server over USB
```

Point it at the speech server, or at `127.0.0.1` when using `--usb`:

```sh
adb shell /data/local/grev/grevdots -speech 192.168.1.143
adb shell setprop ctl.restart grevdots
```

Leave the Grev Home address empty and it searches the network; or set it with `-grev-home <tablet IP>`.

## Speech server

On a Linux machine that stays on:

```sh
uv tool install --python 3.11 wyoming-openwakeword --with 'numpy<2'
uv tool install --python 3.11 wyoming-faster-whisper
uv tool install --python 3.11 wyoming-piper
cp speech/*.service ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now wyoming-wake wyoming-stt wyoming-tts
loginctl enable-linger "$USER"   # keep them running when logged out
```

Allow the Dots through its firewall, for example with ufw:

```sh
sudo ufw allow from 192.168.1.0/24 to any port 10200:10400 proto tcp
```

## Checks

```sh
adb shell /data/local/grev/grevdots -test ring      # red, green, blue, then a pairing code
adb shell /data/local/grev/grevdots -test chime
adb shell /data/local/grev/grevdots -test buttons   # press each, short then held
adb shell /data/local/grev/grevdots -test mic
go test ./...
```

Stop the service first (`adb shell stop grevdots`) so the checks have the hardware to themselves.
