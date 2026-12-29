#!/bin/sh
# Start the Wyoming speech services for GrevDots on the home server (GrevZima, 192.168.1.2). Run on the server:
#   ssh grevzima 'sh -s' < speech/grevzima.sh
# Ports: 10400 wake word, 10300 speech-to-text, 10200 text-to-speech.
# Safe to run again: it only adds what's missing. A service that's already there is left as it is, because the
# ones in use may be better than these plain CPU ones (GrevMind's voices, speech-to-text on the graphics card).
# To replace one, remove it first (docker rm -f grevdots-wake). Downloaded models are kept.
set -e
export DOCKER_CONFIG=${DOCKER_CONFIG:-/tmp/dcfg}   # /DATA/.docker is not readable
mkdir -p "$DOCKER_CONFIG"
D=${SPEECH_DATA:-/DATA/AppData/grevdots-speech}
C="--restart unless-stopped --log-driver local --log-opt max-size=10m --log-opt max-file=3 --label grevdots=speech"
docker ps >/dev/null # stops here if Docker can't be asked, rather than taking that for "nothing is there"
there() { docker inspect "$1" >/dev/null 2>&1; }
have() { # have <container>: true if it's there, and started if it was stopped
    there "$1" || return 1
    docker start "$1" >/dev/null; echo "$1 is already there: left as it is"; }

mkdir -p $D/openwakeword $D/whisper $D/piper
if ! have grevdots-wake; then
    W="--preload-model alexa --preload-model hey_jarvis"
    [ ! -e $D/openwakeword/grevmind.tflite ] || W="--preload-model grevmind"
    # Ours, so each Dot can say how sure it must be. Copy it there first:
    #   scp speech/wake/handler.py grevzima:/DATA/AppData/grevdots-speech/wake-handler.py
    H=""; [ ! -f $D/wake-handler.py ] || H="-v $D/wake-handler.py:/usr/src/wyoming_openwakeword/handler.py:ro"
    docker run -d --name grevdots-wake $C --cpus 1 --memory 1g -p 10400:10400 -v $D/openwakeword:/custom $H \
        rhasspy/wyoming-openwakeword --custom-model-dir /custom $W
fi
have grevdots-stt || docker run -d --name grevdots-stt $C --cpus 3 --memory 3g -p 10300:10300 -v $D/whisper:/data \
    rhasspy/wyoming-whisper --model base-int8 --language en
# GrevMind's voice service has port 10200 once it's set up. grevdots-tts then stays stopped, as the way back.
if there grevmind-voice; then echo "GrevMind does the voice: left as it is"
else have grevdots-tts || docker run -d --name grevdots-tts $C --cpus 2 --memory 1g -p 10200:10200 -v $D/piper:/data \
    rhasspy/wyoming-piper --voice en_GB-alba-medium
fi
docker ps --format '{{.Names}}\t{{.Status}}' | grep -E '^(grevdots-(wake|stt|tts)|grevmind-voice)'
