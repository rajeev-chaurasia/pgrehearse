#!/bin/sh
# Build the tool and its driver tests for the test containers.
set -e
cd "$(dirname "$0")"
export CGO_ENABLED=0 GOOS=linux
go build -o bin/sameanswer .
go test -c -o bin/driver.test .
