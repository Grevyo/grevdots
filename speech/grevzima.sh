#!/bin/sh
# Start the Wyoming speech services for GrevDots on the home server (GrevZima,
# 192.168.1.2), CPU only (GrevMind keeps the GPUs). Run on the server:
#   ssh grevzima 'sh -s' < speech/grevzima.sh
# Ports: 10400 wake word, 10300 speech-to-text, 10200 text-to-speech.
# Safe to run again: replaces the three containers, keeps downloaded models.
set -e
export DOCKER_CONFIG=${DOCKER_CONFIG:-/tmp/dcfg}   # /DATA/.docker is not readable
mkdir -p "$DOCKER_CONFIG"
D=/DATA/AppData/grevdots-speech
mkdir -p $D/openwakeword $D/whisper $D/piper
C="--restart unless-stopped --log-driver local --log-opt max-size=10m --log-opt max-file=3 --label grevdots=speech"
for n in wake stt tts; do docker rm -f grevdots-$n >/dev/null 2>&1 || true; done
docker run -d --name grevdots-wake $C --cpus 1 --memory 1g -p 10400:10400 -v $D/openwakeword:/custom \
    rhasspy/wyoming-openwakeword --preload-model alexa --preload-model hey_jarvis
docker run -d --name grevdots-stt $C --cpus 3 --memory 3g -p 10300:10300 -v $D/whisper:/data \
    rhasspy/wyoming-whisper --model base-int8 --language en
docker run -d --name grevdots-tts $C --cpus 2 --memory 1g -p 10200:10200 -v $D/piper:/data \
    rhasspy/wyoming-piper --voice en_GB-alba-medium
docker ps --filter label=grevdots=speech --format '{{.Names}}\t{{.Status}}'
