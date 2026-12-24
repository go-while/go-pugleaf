#!/bin/bash
# setup-arc1-ca.sh: make a go-pugleaf nntp-server the capture node of the cleanfeed shadow
# comparison (plan cleanfeed-shadow-compare): accept the feed of the INN node web-can1 on 119.
# For the lead, on the capture host, as the user that owns the data root. Changes on arc1-ca
# are per event: the user decides before "apply" or "undo" runs.
#
#   setup-arc1-ca.sh check   no database writes: server, flags, settings, peers, group coverage
#   setup-arc1-ca.sh apply   backup of the main DB, then one peers row (nothing restarts)
#   setup-arc1-ca.sh undo    backup of the main DB, then delete exactly the row apply made
#
# apply refuses when a peer of that name exists with other values, and when PEER_HOSTS
# overlaps the hosts of any existing peer (the first matching passwordless peer by name decides
# a connection's groups and limits, internal/nntp/nntp-peers.go). undo deletes the row only when
# it still carries this script's marker and exactly the values apply wrote.
#
# Environment (no defaults for what only the operator knows):
#   DATA         the nntp-server's -data root                     (required)
#   PEER_TOKEN   web-can1's Path identity (its INN pathhost)      (apply, undo)
#   PEER_HOSTS   web-can1's addresses, comma list of IPs/CIDRs    (apply, undo)
#   PEER_NAME    peers.name                                       (default web-can1-cfcompare)
#   IN_MAX_SIZE  per-peer article limit: 0 or 1024..16777216      (default 1048576, INN's maxartsize)
#   MAX_CONNS_IN inbound connections of the peer: 0..64           (default 4)
#   ACTIVE       a copy of web-can1's active file: check counts its groups this server lacks
#   MISSING_OUT  check writes the full list of those groups to this file (default: none)
set -euo pipefail
MODE=${1:-check}
DATA=${DATA:?set DATA to the nntp-server -data root}
DB=$DATA/cfg/pugleaf.sq3
PEER_NAME=${PEER_NAME:-web-can1-cfcompare}
IN_MAX_SIZE=${IN_MAX_SIZE:-1048576}
MAX_CONNS_IN=${MAX_CONNS_IN:-4}
MARKER='cleanfeed shadow comparison capture (plan cleanfeed-shadow-compare, setup-arc1-ca.sh)'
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

# The numbers go into SQL: decimal integers within the bounds of ValidatePeer
# (internal/database/peers.go: in_max_size 0 or 1024..16 MiB, max_conns_in 0..64).
validate() {
	: "${PEER_TOKEN:?set PEER_TOKEN to web-can1's Path identity}" "${PEER_HOSTS:?set PEER_HOSTS to web-can1's IPs/CIDRs}"
	[[ $IN_MAX_SIZE =~ ^[0-9]{1,8}$ ]] && { [ "$((10#$IN_MAX_SIZE))" = 0 ] ||
		{ [ "$((10#$IN_MAX_SIZE))" -ge 1024 ] && [ "$((10#$IN_MAX_SIZE))" -le 16777216 ]; }; } ||
		{ echo "IN_MAX_SIZE must be 0 or 1024..16777216"; exit 2; }
	[[ $MAX_CONNS_IN =~ ^[0-9]{1,2}$ ]] && [ "$((10#$MAX_CONNS_IN))" -le 64 ] ||
		{ echo "MAX_CONNS_IN must be 0..64"; exit 2; }
	IN_MAX_SIZE=$((10#$IN_MAX_SIZE))
	MAX_CONNS_IN=$((10#$MAX_CONNS_IN))
	[[ $PEER_TOKEN =~ ^[^![:space:],]+$ ]] || { echo "PEER_TOKEN must be one Path element"; exit 2; }
}

# where = the row exactly as apply writes it
row_where() {
	echo "name = $(sq "$PEER_NAME") AND path_token = $(sq "$PEER_TOKEN") AND hosts = $(sq "$PEER_HOSTS")
	  AND in_patterns = '*' AND in_max_size = $IN_MAX_SIZE AND header_check = 'relay' AND max_conns_in = $MAX_CONNS_IN
	  AND in_username = '' AND out_enabled = 0 AND standby_for = 0 AND enabled = 1 AND notes = $(sq "$MARKER")"
}

# overlap: refuse when PEER_HOSTS (IPs/CIDRs only) shares an address with any existing peer's
# hosts (IPs, CIDRs, or host names resolved here). Prints the normalized PEER_HOSTS on success.
overlap_check() {
	ro "SELECT name || char(9) || hosts FROM peers WHERE name != $(sq "$PEER_NAME")" |
		python3 -I -c '
import ipaddress, socket, sys
mine = []
for h in sys.argv[1].replace(" ", ",").split(","):
    if h.strip():
        try:
            mine.append(ipaddress.ip_network(h.strip(), strict=False))
        except ValueError:
            sys.exit("PEER_HOSTS entry %r is not an IP or CIDR" % h)
if not mine:
    sys.exit("PEER_HOSTS is empty")
bad = []
for line in sys.stdin:
    name, _, hosts = line.rstrip("\n").partition("\t")
    for h in hosts.replace(" ", ",").split(","):
        h = h.strip()
        if not h:
            continue
        try:
            nets = [ipaddress.ip_network(h, strict=False)]
        except ValueError:
            try:
                nets = [ipaddress.ip_network(a[4][0]) for a in socket.getaddrinfo(h, None)]
            except OSError:
                bad.append("%s: host name %s does not resolve here (cannot rule out an overlap)" % (name, h))
                continue
        for n in nets:
            for m in mine:
                if n.version == m.version and n.overlaps(m):
                    bad.append("%s: %s overlaps %s" % (name, h, m))
if bad:
    sys.exit("refused, address overlap with existing peers:\n  " + "\n  ".join(sorted(set(bad))))
print(",".join(str(m) if m.num_addresses > 1 else str(m.network_address) for m in mine))
' "$PEER_HOSTS"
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
	ro "SELECT name, path_token, hosts, in_patterns, in_max_size, header_check, max_conns_in, enabled, out_enabled, out_host FROM peers ORDER BY name"
	out=$(ro "SELECT count(*) FROM peers WHERE enabled = 1 AND out_enabled = 1")
	[ "$out" = 0 ] || echo "NOTE: $out peer(s) with an outgoing feed: nntp-server -feed (default on) queues every article accepted from web-can1 for them"
	if [ -n "${PEER_TOKEN:-}" ]; then
		ro "SELECT 'existing row for this path token: ' || name FROM peers WHERE lower(path_token) = lower($(sq "$PEER_TOKEN"))"
	fi
	if [ -n "${PEER_HOSTS:-}" ]; then
		overlap_check >/dev/null && echo "PEER_HOSTS overlaps no existing peer"
	fi
	echo "== groups"
	ro "SELECT 'newsgroups: ' || count(*) || ' (active ' || sum(active) || ', moderated ' || sum(status = 'm') || ')' FROM newsgroups"
	if [ -n "${ACTIVE:-}" ]; then
		missing=$(comm -23 <(awk '{print $1}' "$ACTIVE" | LC_ALL=C sort -u) \
			<(ro "SELECT name FROM newsgroups WHERE active = 1" | LC_ALL=C sort -u))
		echo "web-can1 groups: $(awk '{print $1}' "$ACTIVE" | sort -u | wc -l), not carried (or inactive) here: $(printf '%s' "$missing" | grep -c .) (articles only in those are refused: 'no valid newsgroup')"
		if [ -n "${MISSING_OUT:-}" ]; then
			printf '%s\n' "$missing" >"$MISSING_OUT"
			echo "full list: $MISSING_OUT"
		fi
		sed -n '/^$/d; s/^/  missing: /p; 20q' <<<"$missing" # no pipe: head would SIGPIPE under pipefail
	fi
	;;
apply)
	validate
	PEER_HOSTS=$(overlap_check) || exit 1
	if [ "$(ro "SELECT count(*) FROM peers WHERE name = $(sq "$PEER_NAME")")" != 0 ]; then
		if [ "$(ro "SELECT count(*) FROM peers WHERE $(row_where)")" = 1 ]; then
			echo "peer $PEER_NAME is already applied with these values"
			exit 0
		fi
		echo "refused: a peer named $PEER_NAME exists with other values (not this setup's row):"
		ro "SELECT name, path_token, hosts, in_patterns, in_max_size, header_check, max_conns_in, enabled, out_enabled, notes FROM peers WHERE name = $(sq "$PEER_NAME")"
		exit 1
	fi
	backup
	# in_patterns '*': every group the feeder sends; what this server does not carry is dropped
	# at intake. header_check relay: innd's header rules, nothing a relaying INN accepted is lost.
	# No outgoing feed to web-can1 (out_enabled 0): the capture node only listens.
	rw "INSERT INTO peers (name, path_token, hosts, in_patterns, in_max_size, header_check, max_conns_in, out_enabled, enabled, notes)
	    VALUES ($(sq "$PEER_NAME"), $(sq "$PEER_TOKEN"), $(sq "$PEER_HOSTS"), '*', $IN_MAX_SIZE, 'relay', $MAX_CONNS_IN, 0, 1, $(sq "$MARKER"))"
	ro "SELECT id, name, path_token, hosts, in_max_size, header_check, max_conns_in, enabled FROM peers WHERE name = $(sq "$PEER_NAME")"
	echo "nntp-server reads the peer list again within 30 s; no restart needed."
	echo "Optional (needs a restart of nntp-server): -inn-artlog <file> logs every refused feed article with its reason."
	;;
undo)
	validate
	PEER_HOSTS=$(python3 -I -c '
import ipaddress, sys
print(",".join((lambda m: str(m) if m.num_addresses > 1 else str(m.network_address))(ipaddress.ip_network(h.strip(), strict=False))
               for h in sys.argv[1].replace(" ", ",").split(",") if h.strip()))' "$PEER_HOSTS") || exit 1
	n=$(ro "SELECT count(*) FROM peers WHERE $(row_where)")
	if [ "$n" != 1 ]; then
		echo "refused: no peer $PEER_NAME with this setup's marker and exactly these values; nothing deleted"
		ro "SELECT name, path_token, hosts, in_patterns, in_max_size, header_check, max_conns_in, out_enabled, notes FROM peers WHERE name = $(sq "$PEER_NAME")"
		exit 1
	fi
	if [ "$(ro "SELECT count(*) FROM peers WHERE standby_for = (SELECT id FROM peers WHERE $(row_where))")" != 0 ]; then
		echo "refused: another peer stands in for $PEER_NAME (standby_for); nothing deleted"
		exit 1
	fi
	backup
	rw "DELETE FROM peers WHERE $(row_where)"
	echo "peer $PEER_NAME removed: new connections stop matching it within 30 s; connections already open keep it until they close"
	;;
*)
	echo "usage: $0 check|apply|undo"
	exit 2
	;;
esac
