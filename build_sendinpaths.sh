#!/bin/bash
echo "$0"
GOEXPERIMENT=greenteagc go build -o build/sendinpaths -ldflags "-X main.appVersion=$(cat appVersion.txt)" ./cmd/sendinpaths
exit $?
