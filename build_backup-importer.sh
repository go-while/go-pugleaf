#!/bin/bash
echo "$0"
go build -o build/backup-importer -ldflags "-X main.appVersion=$(cat appVersion.txt)" ./cmd/backup-importer
