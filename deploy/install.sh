#!/usr/bin/env bash
# Build GrevDots and install it on a rooted Echo Dot (2nd gen) connected by adb.
#   deploy/install.sh            build, push, and make sure it starts on boot
#   deploy/install.sh --usb      also forward the speech ports to this computer over USB
# Needs Go and adb. The Dot must already have /system/etc/init/grev.rc.
set -euo pipefail
cd "$(dirname "$0")/.."

GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o build/grevdots .

adb root >/dev/null
adb wait-for-device
adb shell 'mkdir -p /data/local/grev && chmod 700 /data/local/grev'
adb push build/grevdots /data/local/grev/grevdots.new >/dev/null
adb push deploy/start.sh /data/local/grev/start.sh >/dev/null
adb shell 'cd /data/local/grev && chmod 700 grevdots.new start.sh && mv grevdots.new grevdots'

if ! adb shell 'grep -q "^service grevdots" /system/etc/init/grev.rc'; then
    adb remount >/dev/null
    adb shell 'cp /system/etc/init/grev.rc /data/local/grev/grev.rc.bak'
    adb push deploy/grevdots.rc /data/local/tmp/grevdots.rc >/dev/null
    adb shell 'cat /data/local/tmp/grevdots.rc >> /system/etc/init/grev.rc && rm /data/local/tmp/grevdots.rc && sync'
    echo "boot service added; rebooting the Dot"
    adb reboot
    adb wait-for-device
    until [ "$(adb shell getprop grev.wifi | tr -d '\r')" = done ]; do sleep 2; done
else
    adb shell 'setprop ctl.restart grevdots'
fi

if [ "${1:-}" = --usb ]; then
    for p in 10400 10300 10200; do adb reverse tcp:$p tcp:$p; done
fi

sleep 5
echo "service: $(adb shell getprop init.svc.grevdots | tr -d '\r')"
adb shell 'tail -5 /data/local/grev/grevdots.log'
