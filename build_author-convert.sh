#!/bin/bash
echo "$0"
GOEXPERIMENT=greenteagc go build -o build/author-convert -ldflags "-X main.appVersion=$(cat appVersion.txt)" ./cmd/author-convert
