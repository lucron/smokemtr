#!/bin/sh
# Fails if the build or tests use a module that docs/dependencies.txt does not allow.
set -eu
allowed=docs/dependencies.txt
patterns=$(mktemp)
trap 'rm -f "$patterns"' EXIT
grep -Ev '^[[:space:]]*(#|$)' "$allowed" > "$patterns" || true   # blank lines would match everything

used=$(go list -deps -test -f '{{with .Module}}{{if not .Main}}{{.Path}}{{end}}{{end}}' ./... | sort -u)
bad=$(printf '%s\n' "$used" | grep -v '^$' | grep -vxEf "$patterns" || true)
if [ -n "$bad" ]; then
	echo "modules not allowed by $allowed:"
	echo "$bad"
	exit 1
fi
echo "ok ($(printf '%s\n' "$used" | grep -c . || true) modules)"
