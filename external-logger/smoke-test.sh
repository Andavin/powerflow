#!/bin/sh
# Checks the file server's access rules over the network, from the machine
# that will pull the logs.
#
#   LOG_TOKEN=<token> ./smoke-test.sh http://<logger-address>:8080
#
# Run from an address NOT in ALLOWED_IPS with --outside to check that every
# request is refused there, token or not:
#
#   LOG_TOKEN=<token> ./smoke-test.sh --outside http://<logger-address>:8080
#
# Exits non-zero if any check fails. Needs only sh and curl.
set -u

outside=0
if [ "${1:-}" = "--outside" ]; then outside=1; shift; fi
base=${1:?usage: LOG_TOKEN=<token> $0 [--outside] http://<host>:<port>}
base=${base%/}
: "${LOG_TOKEN:?set LOG_TOKEN to the token from the external logger .env}"

failures=0

code() { # code <curl args...> <url>  -> prints the HTTP status
	# curl prints 000 itself when it gets no response, so no fallback is needed.
	curl -s -o /dev/null -w '%{http_code}' --path-as-is --max-time 10 "$@" 2>/dev/null || true
}

expect() { # expect <want> <description> <curl args...> <url>
	want=$1 what=$2; shift 2
	got=$(code "$@")
	if [ "$got" = "$want" ]; then
		printf 'ok    %s  %s\n' "$got" "$what"
	else
		printf 'FAIL  %s  %s (expected %s)\n' "$got" "$what" "$want"
		failures=$((failures + 1))
	fi
}

auth="Authorization: Bearer $LOG_TOKEN"
json="Accept: application/json"

if [ "$outside" = 1 ]; then
	expect 403 "listing with token, from outside" -H "$auth" -H "$json" "$base/"
	expect 403 "status file with token, from outside" -H "$auth" "$base/.status.json"
	expect 403 "listing without token, from outside" "$base/"
	expect 403 "healthcheck, from outside" "$base/healthz"
else
	expect 401 "listing without token" "$base/"
	expect 401 "listing with a wrong token" -H "Authorization: Bearer wrong" "$base/"
	expect 401 "healthcheck is not public" "$base/healthz"
	expect 200 "listing with token" -H "$auth" -H "$json" "$base/"
	expect 200 "status file with token" -H "$auth" "$base/.status.json"
	expect 404 "config file is not served" -H "$auth" "$base/Caddyfile"
	expect 404 "path traversal is not served" -H "$auth" "$base/../etc/passwd"
	expect 404 "encoded traversal is not served" -H "$auth" "$base/%2e%2e/etc/passwd"
	expect 404 "non-log file is not served" -H "$auth" "$base/notes.txt"

	# Newest hour file named in the listing.
	hour=$(curl -s --max-time 10 -H "$auth" -H "$json" "$base/" |
		grep -o '"name":"[0-9T-]*\.ndjson\(\.gz\)\{0,1\}"' | sed 's/.*:"\(.*\)"/\1/' | sort | tail -n 1)
	if [ -n "$hour" ]; then
		expect 200 "hour file $hour with token" -H "$auth" "$base/$hour"
		expect 401 "hour file $hour without token" "$base/$hour"
		enc=$(curl -s -o /dev/null -D - --max-time 30 -H "$auth" -H "Accept-Encoding: gzip" "$base/$hour" |
			tr -d '\r' | sed -n 's/^[Cc]ontent-[Ee]ncoding: *//p')
		if [ "$enc" = gzip ]; then
			printf 'ok    gzip  hour file is compressed in transit\n'
		else
			printf 'FAIL  %s  hour file is compressed in transit (expected gzip)\n' "${enc:-none}"
			failures=$((failures + 1))
		fi
	else
		printf 'FAIL  -    no hour files in the listing yet (is the logger writing?)\n'
		failures=$((failures + 1))
	fi
fi

if [ "$failures" -eq 0 ]; then
	echo "all checks passed"
else
	echo "$failures check(s) failed"
	exit 1
fi
