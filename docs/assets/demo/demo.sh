#!/usr/bin/env bash
# The session that record.py records for the README's demo GIF (make demo),
# in its demo directory, against the gateway it started: VG_PORT is the API
# port, VG_SOCKET the admin socket. Each command is printed, then run; the
# output is the commands' own.
set -uo pipefail

show() { printf '\033[1;32m$\033[0m %s\n' "$1"; }
note() { printf '\033[2m# %s\033[0m\n' "$1"; }
# run CMD [PAUSE]: print CMD, run it, then pause so that its output can be read.
run() {
  show "$1"
  eval "$1"
  echo
  sleep "${2:-2}"
}
# stream CMD: run for a command whose output does not end its line.
stream() {
  show "$1"
  eval "$1"
  printf '\n\n'
  sleep 2
}

# A streamed chat completion for the alias chat, printing the tokens as
# they arrive.
chat() {
  printf "curl -sN localhost:%s/v1/chat/completions -d '%s' \\\\\n  | sed -un 's/^data: {/{/p' | jq --unbuffered -rj '.choices[0].delta.content // empty'" \
    "$VG_PORT" "{\"model\":\"chat\",\"stream\":true,\"max_tokens\":$1,\"messages\":[{\"role\":\"user\",\"content\":\"$2\"}]}"
}

note "vramgate serve on a GTX 1660 SUPER (6 GB), dev catalog, host mode. Nothing is loaded yet."
run "./bin/vramgate models status --admin-socket $VG_SOCKET" 3

note "The alias chat is qwen2.5-1.5b. Its first request starts the runtime: a cold load of over a minute on this card."
note "(Waits are shortened in this recording.)"
stream "$(chat 48 'Why run several models on one GPU? One sentence.')"

note "Swap the alias to the 0.5B model. It fits beside the 1.5B, so it loads first; then the alias flips."
run "./bin/vramgate models swap --admin-socket $VG_SOCKET chat qwen2.5-1.5b-instruct qwen2.5-0.5b-instruct"
stream "$(chat 32 'Say hello in five words.')"

note "LEARNED is the VRAM each runtime really used (nvidia-smi, its process tree)."
run "./bin/vramgate models status --admin-socket $VG_SOCKET" 3

run "./bin/vramgate doctor --catalog catalog/dev.yaml --store .data/models --admin-socket $VG_SOCKET" 4
