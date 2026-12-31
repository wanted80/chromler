#!/bin/sh
# Run in the test image, with Docker networking disabled.
set -eu
ulimit -c 0
unformatted=$(gofmt -l .)
if [ -n "$unformatted" ]; then
  printf 'Run gofmt on these files\n%s\n' "$unformatted" >&2
  exit 1
fi
go mod verify
go mod tidy -diff
go vet ./...
go build ./...
go test -count=1 -p=1 -covermode=atomic -coverprofile=/tmp/coverage.out ./...
go tool cover -func=/tmp/coverage.out > /tmp/functions.txt
# Read the block counts directly so rounding cannot hide a missed statement.
awk '
  NR == 1 { next }
  { statements += $2 }
  $2 > 0 && $3 == 0 { print "Uncovered statements", $1, $2; missed += $2 }
  END {
    printf "Statements exercised: %d/%d\n", statements-missed, statements
    if (!statements || missed) exit 1
  }
' /tmp/coverage.out
awk '
  $1 == "total:" {print; next}
  {functions++}
  $NF == "0.0%" {print "Uncovered function", $0; uncovered++}
  END {
    printf "Functions exercised: %d/%d\n", functions-uncovered, functions
    if (!functions || uncovered) exit 1
  }
' /tmp/functions.txt
go test -count=1 -p=1 -race ./...
