#!/bin/bash
# ct100-selftest.sh: end-to-end check of the cleanfeed-compare tools on a test host (CT 100 on
# feed-us-oh, user matrix). Never on nuc, never on a live host.
#
# It plays the whole topology with scratch data: a synthetic corpus judged by Perl cleanfeed-ng
# as the feeding INN would (cfperl-judge.pl writes INN-style news/news.notice logs), a scratch
# go-pugleaf nntp-server as the capture node (port $PORT) fed with IHAVE by a simulated feeder
# (Perl-accepted articles, Path identity news-can.test) and by an "other source" (half of the
# Perl-refused articles), then cfjudge (range + lookup), cfperl-judge.pl over the captured
# articles and cfreport.py. Checks (PASS/FAIL lines):
#   S1 cfjudge unit tests, vet, gofmt
#   S2 every article the feeder accepted and the capture node stored is found by the range run
#   S3 Perl over the captured articles (Path stripped, rebuilt from the group DBs) gives the
#      feeder's verdict again for every one of them, and no stored article is missing
#   S4 the lookup run finds the refused articles the other source delivered
#   S5 cfreport.py perl-log reproduces the feeder's decisions from its logs
#   S6 the private LAX1 profile (if given) loads and judges
#   S7 setup-arc1-ca.sh on the scratch main DB: refusals (overlap, bad numbers, foreign row),
#      apply, idempotent apply, undo of its own row only
#   S8 cfperl-judge.pl refuses a non-empty and a linked scratch dir
#
# Inputs in $W/in: go-pugleaf.tar (git archive of this tree), go-cleanfeed-ng.tar (9fc1346+),
# cleanfeed-ng.tar (cleanfeed + docs/REASON-CODES.md), optional lax1-profile.json (only loaded
# by cfjudge, then deleted).
# usage: W=/srv/pugleaf/agents/cleanfeed-compare PORT=31419 bash ct100-selftest.sh
set -uo pipefail
W=${W:?}
PORT=${PORT:-31419}
CAP=${CAP:-example.org} # capture Path identity: -nntphostname must resolve (net.LookupIP)
case "$W" in /srv/pugleaf/agents/?*) ;; *) echo "W must be below /srv/pugleaf/agents"; exit 2 ;; esac
export PATH=/usr/local/go/bin:$PATH GOMAXPROCS=16 GOTOOLCHAIN=local TMPDIR=$W/tmp
R=$W/run
DATA=$R/data-test-cleanfeed-compare
FAILS=0
pass() { echo "PASS $*"; }
fail() { echo "FAIL $*"; FAILS=$((FAILS + 1)); }
die() { echo "SETUP FAILED: $*"; exit 2; }

rm -rf "$W/src" "$R" "$W/tmp"
mkdir -p "$W/tmp" "$W/src/go-pugleaf" "$W/src/go-cleanfeed-ng" "$W/src/cleanfeed-ng" "$R/etc" "$R/feeder-logs" || die mkdir
tar -xf "$W/in/go-pugleaf.tar" -C "$W/src/go-pugleaf" &&
	tar -xf "$W/in/go-cleanfeed-ng.tar" -C "$W/src/go-cleanfeed-ng" &&
	tar -xf "$W/in/cleanfeed-ng.tar" -C "$W/src/cleanfeed-ng" || die untar
T=$W/src/go-pugleaf/contrib/cleanfeed-compare
CF=$W/src/cleanfeed-ng/cleanfeed
CODES=$W/src/cleanfeed-ng/docs/REASON-CODES.md

# ---- S1: build and unit tests
(cd "$W/src/go-pugleaf" && timeout 900 go build -p 8 -o "$R/nntp-server" -ldflags "-X main.appVersion=selftest" ./cmd/nntp-server) ||
	die "nntp-server build"
cd "$T/cfjudge" || die cd
timeout 120 go work init . "$W/src/go-cleanfeed-ng" || die "go work init"
out=$(gofmt -l . 2>&1)
if [ -z "$out" ] && timeout 300 go vet ./... && timeout 600 go test -race -count=1 -p 8 ./... &&
	timeout 300 go build -o "$R/cfjudge" .; then
	pass "S1 cfjudge gofmt/vet/test -race/build"
else
	fail "S1 cfjudge gofmt/vet/test -race/build ($out)"
	[ -x "$R/cfjudge" ] || die "no cfjudge binary"
fi

# ---- the feeder: Perl cleanfeed-ng over the corpus, INN-style logs
cd "$R" || die cd
cp "$T/selftest/cleanfeed.local" "$R/etc/"
{
	for g in test.a test.b test.c test.d test.e test.f test.g test.h test.i unknown.group; do echo "$g 0000000000 0000000001 y"; done
	echo "test.mod 0000000000 0000000001 m"
} >"$R/active"
python3 -I "$T/selftest/feed.py" corpus "$R/corpus.stream" || die corpus
CFJ_INNLOG=$R/feeder-logs CFJ_FEEDSITE=up.example CFJ_HOST=news-can timeout 300 \
	perl "$T/cfperl-judge.pl" "$CF" "$R/etc" "$R/perl-feeder" "$R/active" <"$R/corpus.stream" >"$R/feeder.tsv" 2>"$R/feeder.err" ||
	die "feeder perl judge: $(tail -3 "$R/feeder.err")"
echo "feeder verdicts: $(grep -v '^#' "$R/feeder.tsv" | cut -f3 | sort | uniq -c | tr '\n' ' ')"

# ---- the capture node: scratch nntp-server
PID=
start() {
	(exec timeout 900 "$R/nntp-server" -data "$DATA" -nntptcpport "$PORT" -nntphostname "$CAP" \
		-inn-artlog "$R/capture-artlog") >>"$R/server.log" 2>&1 &
	PID=$!
	for _ in $(seq 1 60); do
		(exec 3<>"/dev/tcp/127.0.0.1/$PORT") 2>/dev/null && return 0
		sleep 1
	done
	die "server did not listen on $PORT: $(tail -5 "$R/server.log")"
}
stop() {
	[ -n "$PID" ] || return 0
	kill -INT "$PID" 2>/dev/null
	for _ in $(seq 1 60); do kill -0 "$PID" 2>/dev/null || { PID=; return 0; }; sleep 1; done
	kill -KILL "$PID" 2>/dev/null
	PID=
}
trap stop EXIT
start
stop
q() { sqlite3 -cmd '.timeout 5000' "$DATA/cfg/pugleaf.sq3" "$1"; }
for g in test.a test.b test.c test.d test.e test.f test.g test.h test.i test.mod; do
	st=y
	[ $g = test.mod ] && st=m
	q "INSERT INTO newsgroups(name,description,last_article,message_count,active,hierarchy,status,low_water,high_water)
	   VALUES('$g','',0,0,1,'test','$st',1,0)" || die "seed $g"
done
q "INSERT INTO peers(name,path_token,hosts,in_patterns,in_max_size,header_check,max_conns,enabled)
   VALUES('web-can1-sim','news-can.test','127.0.0.2','*',1048576,'relay',4,1),
         ('other-sim','other.test','127.0.0.3','*',0,'relay',4,1)" || die "seed peers"
start
timeout 120 python3 -I "$T/selftest/feed.py" feed "$R/corpus.stream" "$R/feeder.tsv" --which accepted \
	--prepend news-can.test --port "$PORT" --source 127.0.0.2 >"$R/feed-accepted.log" 2>&1 || die "feed: $(tail -3 "$R/feed-accepted.log")"
timeout 120 python3 -I "$T/selftest/feed.py" feed "$R/corpus.stream" "$R/feeder.tsv" --which rejected \
	--prepend other.test --port "$PORT" --source 127.0.0.3 >"$R/feed-other.log" 2>&1 || die "feed other: $(tail -3 "$R/feed-other.log")"
sleep 10 # batch commit
stop
echo "capture replies: $(grep '^<' "$R/feed-accepted.log" "$R/feed-other.log" | awk '{print $2}' | sort | uniq -c | tr '\n' ' ')"

# ---- judges and report
FROM=$(date -u -d '-1 hour' +%Y-%m-%dT%H:%M:%SZ)
J=(-data "$DATA" -self "$CAP" -feeder news-can.test -profile "$T/selftest/profile.json" -active "$R/active")
timeout 300 "$R/cfjudge" "${J[@]}" -groups 'test.*' -from "$FROM" -out "$R/go-range.tsv" 2>"$R/go-range.err" ||
	die "cfjudge range: $(tail -3 "$R/go-range.err")"
timeout 120 python3 -I "$T/cfreport.py" perl-log --news "$R/feeder-logs/news" --notice "$R/feeder-logs/news.notice" -o "$R/perl-live.tsv" ||
	die "perl-log"
timeout 120 python3 -I "$T/cfreport.py" lookup-list --perl "$R/perl-live.tsv" -o "$R/lookup.tsv" || die "lookup-list"
timeout 300 "$R/cfjudge" "${J[@]}" -lookup "$R/lookup.tsv" -out "$R/go-lookup.tsv" 2>"$R/go-lookup.err" ||
	die "cfjudge lookup: $(tail -3 "$R/go-lookup.err")"
timeout 300 "$R/cfjudge" "${J[@]}" -groups 'test.*' -from "$FROM" -export - 2>"$R/export.err" |
	timeout 300 perl "$T/cfperl-judge.pl" "$CF" "$R/etc" "$R/perl-capture" "$R/active" >"$R/perl-capture.tsv" 2>"$R/perl-capture.err" ||
	die "offline perl: $(tail -3 "$R/perl-capture.err")"
timeout 120 python3 -I "$T/cfreport.py" report --perl "$R/perl-live.tsv" --go "$R/go-range.tsv" "$R/go-lookup.tsv" \
	--capture-log "$R/capture-artlog" --codes "$CODES" --out "$R/report-live" >/dev/null || die "report live"
timeout 120 python3 -I "$T/cfreport.py" report --perl "$R/perl-capture.tsv" --go "$R/go-range.tsv" \
	--codes "$CODES" --out "$R/report-offline" >/dev/null || die "report offline"

# ---- checks
stored=$(grep -c ' 235' "$R/feed-accepted.log")
judged=$(grep -vc '^#' "$R/go-range.tsv")
[ "$stored" -gt 0 ] && [ "$stored" = "$judged" ] && pass "S2 range run judged all $judged articles the feeder delivered" ||
	fail "S2 feeder stored $stored, range judged $judged"
python3 -I - "$R/feeder.tsv" "$R/perl-capture.tsv" "$R/feed-accepted.log" <<'EOF' && pass "S3 offline Perl over the capture repeats the feeder's verdicts" || fail "S3 verdicts differ or articles missing"
import sys
def load(p):
    return {x[1]: (x[2], x[3], x[4]) for x in (l.rstrip("\n").split("\t") for l in open(p)) if not x[0].startswith("#")}
a, b = load(sys.argv[1]), load(sys.argv[2])
stored = {l.split()[0] for l in open(sys.argv[3]) if l.startswith("<") and l.split()[1] == "235"}
bad = [(m, a.get(m), v) for m, v in b.items() if a.get(m) != v]
lost = sorted(stored - set(b))
print("S3: %d stored, %d replayed, %d differ %s, %d missing %s" % (len(stored), len(b), len(bad), bad[:5], len(lost), lost[:5]))
sys.exit(1 if bad or lost or not b or set(b) != stored else 0)
EOF
other=$(grep -c ' 235' "$R/feed-other.log")
found=$(grep -v '^#' "$R/go-lookup.tsv" | awk -F'\t' '$2 != "missing"' | wc -l)
[ "$other" -gt 0 ] && [ "$other" = "$found" ] && pass "S4 lookup found the $found refused articles the other source delivered" ||
	fail "S4 other source stored $other, lookup found $found"
python3 -I - "$R/feeder.tsv" "$R/perl-live.tsv" <<'EOF' && pass "S5 perl-log rebuilds the feeder's decisions from its logs" || fail "S5 perl-log differs"
import sys
h = {x[1]: (x[2], x[3], x[4]) for x in (l.rstrip("\n").split("\t") for l in open(sys.argv[1])) if not x[0].startswith("#")}
p = {x[0]: (x[1], x[2], x[3]) for x in (l.rstrip("\n").split("\t") for l in open(sys.argv[2])) if not x[0].startswith("#")}
bad = [(m, v, p.get(m)) for m, v in h.items() if p.get(m) != v]
print("S5: %d articles, %d differ %s" % (len(h), len(bad), bad[:5]))
sys.exit(1 if bad else 0)
EOF

# ---- the private LAX1 profile: does it load and judge with this go-cleanfeed-ng? (then deleted)
if [ -f "$W/in/lax1-profile.json" ]; then
	if timeout 300 "$R/cfjudge" -data "$DATA" -self "$CAP" -feeder news-can.test -profile "$W/in/lax1-profile.json" \
		-repeat-poster 0 -active "$R/active" -groups 'test.*' -from "$FROM" -out "$R/go-range-lax1.tsv" 2>"$R/go-range-lax1.err"; then
		pass "S6 LAX1 profile loads: $(tail -1 "$R/go-range-lax1.err")"
	else
		fail "S6 LAX1 profile: $(tail -2 "$R/go-range-lax1.err")"
	fi
	rm -f "$W/in/lax1-profile.json"
fi

# ---- S7: setup-arc1-ca.sh against the scratch main DB (server stopped)
S=$T/setup-arc1-ca.sh
st() { env DATA="$DATA" PEER_TOKEN=news-can.example PEER_HOSTS=192.0.2.10 "$@"; }
s7=0
step() { # step <want exit> <label> <command...>
	local want=$1 label=$2
	shift 2
	"$@" >>"$R/setup.log" 2>&1
	local rc=$?
	echo "S7 $label: exit $rc (want $want)" >>"$R/setup.log"
	[ "$rc" = "$want" ] || { echo "S7 step failed: $label (exit $rc, want $want)"; s7=1; }
}
q "INSERT INTO peers(name,path_token,hosts,in_patterns,max_conns,enabled) VALUES('z-restricted','z.example','192.0.2.0/24','comp.*',4,1),
   ('a-same-name-other','x.example','198.51.100.1','*',4,1)"
step 0 check st ACTIVE="$R/active" MISSING_OUT="$R/missing.txt" bash "$S" check
grep -qx unknown.group "$R/missing.txt" || { echo "S7 check: missing-groups file lacks unknown.group"; s7=1; }
step 1 "apply refused: overlap with z-restricted" st bash "$S" apply
q "DELETE FROM peers WHERE name = 'z-restricted'"
step 2 "apply refused: MAX_CONNS_IN=4.5" st MAX_CONNS_IN=4.5 bash "$S" apply
step 2 "apply refused: IN_MAX_SIZE=1e6" st IN_MAX_SIZE=1e6 bash "$S" apply
step 2 "apply refused: IN_MAX_SIZE=512" st IN_MAX_SIZE=512 bash "$S" apply
step 1 "apply refused: name of another peer" st PEER_NAME=a-same-name-other PEER_HOSTS=203.0.113.9 bash "$S" apply
step 1 "undo refused: not this setup's row" st PEER_NAME=a-same-name-other PEER_HOSTS=198.51.100.1 bash "$S" undo
step 0 apply st bash "$S" apply
step 0 "apply again: already applied" st bash "$S" apply
q "UPDATE peers SET enabled = 0 WHERE name = 'web-can1-cfcompare'"
step 1 "apply refused: row disabled by an admin" st bash "$S" apply
step 1 "undo refused: row disabled by an admin" st bash "$S" undo
q "UPDATE peers SET enabled = 1 WHERE name = 'web-can1-cfcompare'"
step 1 "undo refused: other values" st MAX_CONNS_IN=5 bash "$S" undo
step 0 undo st bash "$S" undo
left=$(q "SELECT group_concat(name) FROM peers WHERE name IN ('web-can1-cfcompare','a-same-name-other')")
[ "$s7" = 0 ] && [ "$left" = a-same-name-other ] && pass "S7 setup-arc1-ca.sh: refusals, apply, idempotent apply, undo of its own row only" ||
	fail "S7 setup-arc1-ca.sh (rows left: $left; see $R/setup.log)"

# ---- S8: the Perl harness refuses a non-empty or linked scratch dir
# the link points at an independent empty dir, so only the link check can refuse it
mkdir -p "$R/s8-busy" "$R/s8-empty" && touch "$R/s8-busy/x" && ln -s "$R/s8-empty" "$R/s8-link"
if ! perl "$T/cfperl-judge.pl" "$CF" "$R/etc" "$R/s8-busy" </dev/null >/dev/null 2>"$R/s8.err" &&
	! perl "$T/cfperl-judge.pl" "$CF" "$R/etc" "$R/s8-link" </dev/null >/dev/null 2>>"$R/s8.err" &&
	[ "$(ls "$R/s8-busy")" = x ] && [ -z "$(ls -A "$R/s8-empty")" ] && grep -q 'symbolic link' "$R/s8.err"; then
	pass "S8 harness refuses a non-empty and a linked scratch dir"
else
	fail "S8 harness scratch dir checks ($(cat "$R/s8.err"))"
fi
rm -rf "$R/s8-busy" "$R/s8-link" "$R/s8-empty"

echo "--- report-live/report.md (head)"
head -40 "$R/report-live/report.md"
echo "--- report-offline agreement"
sed -n '/## Agreement/,/## Perl reject/p' "$R/report-offline/report.md"
rm -rf "$DATA" "$W/src" "$W/tmp" "$R/perl-feeder" "$R/perl-capture"
echo "selftest done: $FAILS failure(s); results in $R"
exit $((FAILS > 0))
