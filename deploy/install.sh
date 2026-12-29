#!/usr/bin/env bash
# Build GrevDots and install it on a rooted Echo Dot (2nd gen) connected by adb.
#   deploy/install.sh                 build, push, and make sure it starts on boot
#   deploy/install.sh 192.168.1.62    the same over Wi-Fi, from a computer the Dot already trusts
#   deploy/install.sh --back [address]  put back the program from before the last install
# adb is only for installing: afterwards the Dot runs on its own from wall power.
# Needs Go and adb. The Dot must already have /system/etc/init/grev.rc.
set -euo pipefail
cd "$(dirname "$0")/.."

back=
if [ "${1:-}" = --back ]; then back=1; shift; fi
dot=${1:-}
join() { # join the Dot over Wi-Fi, if an address was given; "adb root" drops it
    [ -n "$dot" ] || return 0
    export ANDROID_SERIAL="$dot:5555"
    adb connect "$ANDROID_SERIAL" >/dev/null
}
join
if [ "$(adb get-state 2>/dev/null)" != device ]; then
    echo "Can't reach the Dot. Plug it in, or give its address from a computer it trusts." >&2; exit 1
fi

if [ -n "$back" ]; then
    adb root >/dev/null; sleep 2; join; adb wait-for-device
    adb shell 'cd /data/local/grev && [ -f grevdots.old ] && mv grevdots.old grevdots && setprop ctl.restart grevdots && echo "the old program is back"'
    exit
fi

GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o build/grevdots .

adb root >/dev/null; sleep 2; join
adb wait-for-device
adb shell 'mkdir -p /data/local/grev && chmod 700 /data/local/grev'
adb push build/grevdots /data/local/grev/grevdots.new >/dev/null
adb push deploy/start.sh /data/local/grev/start.sh >/dev/null
adb shell 'cd /data/local/grev && chmod 700 grevdots.new start.sh && { [ ! -f grevdots ] || cp -p grevdots grevdots.old; } && mv grevdots.new grevdots'

if ! adb shell 'grep -q "^service grevdots" /system/etc/init/grev.rc'; then
    adb remount >/dev/null
    adb shell 'cp /system/etc/init/grev.rc /data/local/grev/grev.rc.bak'
    adb push deploy/grevdots.rc /data/local/tmp/grevdots.rc >/dev/null
    adb shell 'cat /data/local/tmp/grevdots.rc >> /system/etc/init/grev.rc && rm /data/local/tmp/grevdots.rc && sync'
    echo "boot service added; rebooting the Dot"
    adb reboot
    sleep 5
    until join; [ "$(adb shell getprop grev.wifi | tr -d '\r')" = done ]; do sleep 2; done
else
    adb shell 'setprop ctl.restart grevdots'
fi

sleep 5
echo "service: $(adb shell getprop init.svc.grevdots | tr -d '\r')"
adb shell 'tail -5 /data/local/grev/grevdots.log'
