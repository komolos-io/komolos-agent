#!/bin/sh
# Builds komolos-agent on this machine and checks that it starts.
set -eu
go build -o komolos-agent.exe .
./komolos-agent.exe --version
./komolos-agent.exe --help >/dev/null
mkdir move
./komolos-agent.exe init move --json >/dev/null
code=0
./komolos-agent.exe --ready aws-lagos --no-input || code=$?
test "$code" = 3
