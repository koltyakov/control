#!/bin/sh
set -eu

# Xterm reports a button press/release as SGR sequences ending in M/m.
# The only input consumer is read. Never interpret the typed line as a command.
xterm -geometry 100x34+0+0 -bg red -fg white -e sh -c '
    printf "\033[?1000h\033[?1006hClick here, type test and press Enter.\n"
    IFS= read -r line
    case "$line" in
        *M*mtest) printf "\033]11;#00ff00\007\033[2JSuccess\n" ;;
        *) printf "Unexpected input\n" ;;
    esac
    sleep 120
' &

cat > config.json <<EOF
{
  "name": "worker",
  "gateway": "http://gateway:7330",
  "listen": "127.0.0.1:7331",
  "dataDir": "/home/ubuntu/state",
  "workDir": "/home/ubuntu/work",
  "relayOnly": ${CONTROL_RELAY_ONLY:-false},
  "screen": {"cli": "/usr/bin/blooddesk-control"}
}
EOF
exec control node --config config.json
