#!/bin/bash
# setup-arc1-ca.sh: make a go-pugleaf nntp-server the capture node of the cleanfeed shadow
# comparison (plan cleanfeed-shadow-compare): accept the feed of the INN node web-can1 on 119.
# For the lead, on the capture host, as the user that owns the data root. Changes on arc1-ca
# are per event: the user decides before "apply" or "undo" runs.
#
#   setup-arc1-ca.sh check   read-only: server, flags, settings, peers, group coverage
#   setup-arc1-ca.sh apply   backup of the main DB, then one peers row (nothing restarts)
#   setup-arc1-ca.sh undo    backup of the main DB, then delete that peers row
#
# Environment (no defaults for what only the operator knows):
#   DATA         the nntp-server's -data root                  (required)
#   PEER_TOKEN   web-can1's Path identity (its INN pathhost)   (required for apply)
#   PEER_HOSTS   web-can1's addresses, comma list (IPs/CIDRs)  (required for apply)
#   PEER_NAME    peers.name                                    (default web-can1-cfcompare)
#   IN_MAX_SIZE  per-peer article limit, bytes                 (default 1048576, INN's default maxartsize)
#   MAX_CONNS_IN inbound connections of the peer               (default 4)
#   ACTIVE       a copy of web-can1's active file: check lists its groups this server lacks
set -euo pipefail
MODE=${1:-check}
DATA=${DATA:?set DATA to the nntp-server -data root}
DB=$DATA/cfg/pugleaf.sq3
PEER_NAME=${PEER_NAME:-web-can1-cfcompare}
IN_MAX_SIZE=${IN_MAX_SIZE:-1048576}
MAX_CONNS_IN=${MAX_CONNS_IN:-4}
command -v sqlite3 >/dev/null || { echo "sqlite3 missing"; exit 2; }
[ -f "$DB" ] || { echo "no main DB $DB"; exit 2; }
ro() { sqlite3 -readonly -cmd '.timeout 10000' "$DB" "$1"; }
rw() { sqlite3 -cmd '.timeout 10000' "$DB" "$1"; }
sq() { printf "'%s'" "${1//\'/\'\'}"; }
cfg() { ro "SELECT value FROM config WHERE key = $(sq "$1")"; }

backup() {
	local b
	b=$DB.bak-cfcompare-$(date -u +%Y%m%d-%H%M%S)
	sqlite3 -readonly -cmd '.timeout 10000' "$DB" ".backup $(sq "$b")"
	echo "backup: $b"
}

case "$MODE" in
check)
	echo "== nntp-server processes (flags: -nntphostname is our Path identity, -inn-artlog logs capture refusals)"
	pgrep -a -f 'nntp-server' | grep -v -e pgrep -e setup-arc1-ca || echo "none running"
	echo "== listeners on 119"
	ss -ltnp 2>/dev/null | awk '$4 ~ /:119$/' || true
	echo "== settings"
	for k in PathCluster MaxCrossPosts PeerArticleMaxAgeHours PeerArticleMaxFutureHours HistoryRejectDays; do
		printf '%-26s %s\n' "$k" "$(cfg "$k")"
	done
	ro "SELECT key, value FROM config WHERE key LIKE '%ize%' AND key NOT LIKE '%Page%'" | sed 's/^/size setting: /'
	echo "== peers (name|path_token|hosts|in_patterns|in_max_size|header_check|max_conns_in|enabled|out_enabled|out_host)"
	ro "SELECT name, path_token, hosts, in_patterns, in_max_size, header_check, max_conns_in, enabled, out_enabled, out_host FROM peers ORDER BY id"
	out=$(ro "SELECT count(*) FROM peers WHERE enabled = 1 AND out_enabled = 1")
	[ "$out" = 0 ] || echo "NOTE: $out peer(s) with an outgoing feed: nntp-server -feed (default on) queues every article accepted from web-can1 for them"
	if [ -n "${PEER_TOKEN:-}" ]; then
		ro "SELECT 'existing row for this path token: ' || name FROM peers WHERE lower(path_token) = lower($(sq "$PEER_TOKEN"))"
	fi
	echo "== groups"
	ro "SELECT 'newsgroups: ' || count(*) || ' (active ' || sum(active) || ', moderated ' || sum(status = 'm') || ')' FROM newsgroups"
	if [ -n "${ACTIVE:-}" ]; then
		tmp=$(mktemp -d)
		trap 'rm -rf "$tmp"' EXIT
		awk '{print $1}' "$ACTIVE" | sort -u >"$tmp/feeder"
		ro "SELECT name FROM newsgroups WHERE active = 1" | sort -u >"$tmp/here"
		comm -23 "$tmp/feeder" "$tmp/here" >"$tmp/missing"
		echo "web-can1 groups: $(wc -l <"$tmp/feeder"), not carried (or inactive) here: $(wc -l <"$tmp/missing") (articles only in those are refused: 'no valid newsgroup')"
		head -20 "$tmp/missing" | sed 's/^/  missing: /'
		cp "$tmp/missing" "./cfcompare-missing-groups.txt"
		echo "full list: ./cfcompare-missing-groups.txt"
	fi
	;;
apply)
	: "${PEER_TOKEN:?set PEER_TOKEN to web-can1's Path identity}" "${PEER_HOSTS:?set PEER_HOSTS to web-can1's addresses}"
	if [ "$(ro "SELECT count(*) FROM peers WHERE name = $(sq "$PEER_NAME")")" != 0 ]; then
		echo "peer $PEER_NAME exists already:"
		ro "SELECT name, path_token, hosts, in_patterns, in_max_size, header_check, max_conns_in, enabled FROM peers WHERE name = $(sq "$PEER_NAME")"
		exit 0
	fi
	backup
	# in_patterns '*': every group the feeder sends; what this server does not carry is dropped
	# at intake. header_check relay: innd's header rules, nothing a relaying INN accepted is lost.
	# No outgoing feed to web-can1 (out_enabled 0): the capture node only listens.
	rw "INSERT INTO peers (name, path_token, hosts, in_patterns, in_max_size, header_check, max_conns_in, out_enabled, enabled, notes)
	    VALUES ($(sq "$PEER_NAME"), $(sq "$PEER_TOKEN"), $(sq "$PEER_HOSTS"), '*', $IN_MAX_SIZE, 'relay', $MAX_CONNS_IN, 0, 1,
	            'cleanfeed shadow comparison capture (plan cleanfeed-shadow-compare)')"
	ro "SELECT id, name, path_token, hosts, in_max_size, header_check, max_conns_in, enabled FROM peers WHERE name = $(sq "$PEER_NAME")"
	echo "nntp-server reads the peer list again within 30 s; no restart needed."
	echo "Optional (needs a restart of nntp-server): -inn-artlog <file> logs every refused feed article with its reason."
	;;
undo)
	backup
	rw "DELETE FROM peers WHERE name = $(sq "$PEER_NAME")"
	echo "peer $PEER_NAME removed (nntp-server drops it within 30 s)"
	;;
*)
	echo "usage: $0 check|apply|undo"
	exit 2
	;;
esac
