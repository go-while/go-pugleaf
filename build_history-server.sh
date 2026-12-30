#!/bin/bash
echo "$0"
go build -o build/history-server -ldflags "-X main.appVersion=$(cat appVersion.txt)" ./cmd/history-server
