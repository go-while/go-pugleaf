#!/usr/bin/env bash
# End-to-end checks for plan web-redesign (reader, legacy redirects, hidden articles,
# favorites, admin tabs, shell). Uses scratch data only; run it on a test host, never on the
# workstation.
# Usage: scripts/test-web-redesign.sh
# Env: PORT (18970), DATA (./data-test-webui), KEEP (1: keep $DATA at the end),
#      SQLQ (1: query with the built helper even when sqlite3 is installed),
#      NNTPHOST (default: the first of this host's FQDN, <hostname>.local, <hostname>.lan and
#      example.org that resolves; cmd/web and mbox-importer check it by DNS lookup)
# It builds cmd/web, cmd/usermgr and cmd/mbox-importer into $DATA/bin (never into build/),
# creates an admin and a normal user with usermgr (static test passwords of this script),
# imports a threaded group and a -no-threading group with mbox-importer from generated mbox
# files, starts the webserver on $PORT and checks over HTTP with curl.
# Safety: the server and the tools run with their working directory in $DATA/run (only web/ is
# linked there) and an absolute -data, so cwd-relative paths can never reach the checkout's
# ./data, data_ram or data_local. $DATA is removed on exit (trap) unless KEEP=1.
# Checks tagged [needs-slice-A] pass only once the wave 4 cleanup slice is merged.
set -u
TOP=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P) || exit 2
cd "$TOP" || exit 2
[ -f go.mod ] && [ -d cmd/web ] && [ -d web/templates ] || { echo "not a go-pugleaf checkout: $TOP"; exit 2; }
PORT="${PORT:-18970}"
DATA="${DATA:-./data-test-webui}"
BASE="http://127.0.0.1:${PORT}"
case "$DATA" in *..*) echo "refusing DATA=$DATA (no .. allowed)"; exit 2 ;; esac
case "$DATA" in ./data-test-*) ;; *) echo "refusing DATA=$DATA (must start with ./data-test-)"; exit 2 ;; esac
case "$DATA" in */*/*) echo "refusing DATA=$DATA (one directory below the checkout only)"; exit 2 ;; esac
[ -L "$DATA" ] && { echo "refusing DATA=$DATA (is a symlink)"; exit 2; }
case "$PORT" in ""|*[!0-9]*) echo "refusing PORT=$PORT"; exit 2 ;; esac
[ "$PORT" = 11980 ] && { echo "refusing the default web port 11980"; exit 2; }
for t in go curl timeout getent awk sed grep; do command -v "$t" >/dev/null || { echo "missing tool: $t"; exit 2; }; done
# usermgr reads passwords from a terminal: script(1) (util-linux) or python3's pty module gives it one
if command -v script >/dev/null; then PTY=script
elif command -v python3 >/dev/null; then PTY=python3
else echo "missing tool: script (util-linux) or python3"; exit 2; fi
# the default config blocks User-Agents containing "curl" (BadBots): send a neutral one everywhere
# every request goes straight to 127.0.0.1 (no proxy from the environment) and is time-bounded
curl() { command curl -A 'pugleaf-smoke/1.0' --noproxy '*' --connect-timeout 10 --max-time 60 "$@"; }
# processor.SetHostname wants an FQDN (not localhost, not an IP) that resolves (net.LookupIP)
if [ -z "${NNTPHOST:-}" ]; then
  for h in "$(hostname -f 2>/dev/null)" "$(hostname 2>/dev/null).local" "$(hostname 2>/dev/null).lan" example.org; do
    case "$h" in ""|localhost*|*[!A-Za-z0-9.-]*) continue ;; *.*) ;; *) continue ;; esac
    getent hosts "$h" >/dev/null 2>&1 && { NNTPHOST=$h; break; }
  done
fi
[ -n "${NNTPHOST:-}" ] || { echo "no resolvable FQDN for -nntphostname: set NNTPHOST=<fqdn that resolves>"; exit 2; }
# cmd/web renames ./.update and shuts down when it exists (monitorUpdateFile): never touch it
[ -e ./.update ] && { echo "refusing to run: ./.update exists in $(pwd)"; exit 2; }
# refuse to test against anything but a free port: a running server there would get the checks
[ "$(curl -s -o /dev/null -w '%{http_code}' --max-time 5 "$BASE/ping" 2>/dev/null)" = 000 ] || { echo "refusing to run: something already answers on $BASE"; exit 2; }

rm -rf -- "$DATA"; mkdir -p "$DATA/run" "$DATA/bin" "$DATA/in" || exit 2
DATA_ABS=$(cd "$DATA" && pwd -P)
case "$DATA_ABS" in "$TOP"/data-test-*) ;; *) echo "refusing: $DATA resolves to $DATA_ABS"; exit 2 ;; esac
RUN="$DATA_ABS/run"; BIN_DIR="$DATA_ABS/bin"
ln -s "$TOP/web" "$RUN/web" || exit 2
LOG="$DATA_ABS/webserver.log"; DB="$DATA_ABS/cfg/pugleaf.sq3"
JAR_ADMIN="$DATA_ABS/jar_admin"; JAR_USER="$DATA_ABS/jar_user"
BODY="$DATA_ABS/body"; HDRS="$DATA_ABS/headers"
# static test passwords: they exist only in this script and the scratch DB it deletes
PW_ADMIN='webui-admin-pass-0123456789'
PW_USER='webui-user-pass-0123456789'
PASSES=0; FAILS=0; PID=""; FAILED=""
SLICE_A="X01 X02 X03 X04"

pass() { PASSES=$((PASSES+1)); echo "PASS $1 [$2] $3"; }
fail() { FAILS=$((FAILS+1)); FAILED="$FAILED $1"; echo "FAIL $1 [$2] $3 :: ${4:-}"; }
info() { echo "INFO $1 [$2] $3"; }
# SQL on the scratch DBs: sqlite3 when installed, else the small helper built below (sqlq)
SQLCMD=(sqlite3 -cmd '.timeout 5000')
gq() { "${SQLCMD[@]}" "$1" "$2"; }
q() { gq "$DB" "$1"; }
code() { curl -s -o /dev/null -w '%{http_code}' "$@"; }
location() { curl -s -o /dev/null -D - "$@" | tr -d '\r' | awk 'tolower($1)=="location:"{print $2; exit}'; }
# fetch URL [curl args]: status in ST, headers in $HDRS, body in $BODY
fetch() { local u=$1; shift; ST=$(curl -s -o "$BODY" -D "$HDRS" -w '%{http_code}' "$@" "$u"); }
# hdr NAME: value of the response header NAME of the last fetch ("" when missing)
hdr() { tr -d '\r' <"$HDRS" | awk -v k="$(printf %s "$1" | tr '[:upper:]' '[:lower:]')" 'index(tolower($0), k ": ")==1 {print substr($0, length(k)+3); exit}'; }
has() { grep -qF -- "$1" "$BODY"; }
hasre() { grep -qE -- "$1" "$BODY"; }
# fragment: the last fetch is a pane fragment (noindex, private no-store, no page shell)
fragment_ok() {
  hdr X-Robots-Tag | grep -qi 'noindex' && hdr Cache-Control | grep -qi 'no-store' \
    && hdr Cache-Control | grep -qi 'private' && ! grep -qi '<html' "$BODY"
}
frag_info() { echo "status=$ST robots='$(hdr X-Robots-Tag)' cache='$(hdr Cache-Control)' html=$(grep -qi '<html' "$BODY" && echo yes || echo no)"; }
# header_block: the page header (<header class="pl-header"> ... </header>) of the last fetch
header_block() { awk '/<header class="pl-header"/{f=1} f{print} f && /<\/header>/{exit}' "$BODY"; }
alive() { [ -n "$PID" ] && kill -0 "$PID" 2>/dev/null; }
# The server listens on 127.0.0.1 only (it holds the static test passwords). A watchdog stops it
# when this script is gone without its cleanup (killed with SIGKILL): it polls the script's PID.
WPID=""
start_server() {
  ( cd "$RUN" && exec "$BIN_DIR/webserver" -data "$DATA_ABS" -webhost 127.0.0.1 -webport "$PORT" -nntphostname "$NNTPHOST" ) >>"$LOG" 2>&1 &
  PID=$!
  local me=$$ srv=$PID
  (
    while kill -0 "$me" 2>/dev/null && kill -0 "$srv" 2>/dev/null; do sleep 2; done
    if kill -0 "$srv" 2>/dev/null; then
      kill -INT "$srv" 2>/dev/null
      for _ in $(seq 1 30); do kill -0 "$srv" 2>/dev/null || exit 0; sleep 1; done
      kill -KILL "$srv" 2>/dev/null
    fi
  ) </dev/null >/dev/null 2>&1 &
  WPID=$!
  for _ in $(seq 1 90); do
    curl -fs --max-time 5 "$BASE/ping" >/dev/null 2>&1 && return 0
    alive || return 1
    sleep 1
  done
  return 1
}
# server_ours: $PID is alive and (where /proc exists) still runs our webserver binary, so a PID
# reused by another process after the server died never gets a signal from stop_server
server_ours() {
  alive || return 1
  [ -d "/proc/$PID" ] || return 0
  [ "$(readlink "/proc/$PID/exe" 2>/dev/null)" = "$BIN_DIR/webserver" ]
}
# stop_server stops the server first and only then its watchdog, so a script killed during the
# shutdown wait still leaves the watchdog to finish the job
stop_server() {
  if [ -n "$PID" ] && server_ours; then
    kill -INT "$PID" 2>/dev/null
    for _ in $(seq 1 90); do server_ours || break; sleep 1; done
    server_ours && kill -KILL "$PID" 2>/dev/null
  fi
  PID=""
  [ -n "$WPID" ] && { kill "$WPID" 2>/dev/null; wait "$WPID" 2>/dev/null; WPID=""; }
  return 0
}
cleanup() {
  local rc=$?
  stop_server
  if [ "${KEEP:-0}" = 1 ]; then
    echo "kept $DATA_ABS"
  else
    case "$DATA_ABS" in "$TOP"/data-test-*) rm -rf -- "$DATA_ABS" ;; esac
  fi
  exit "$rc"
}
die() { echo "SETUP FAILED: $1"; [ -n "${2:-}" ] && [ -f "$2" ] && tail -40 "$2"; exit 2; }
trap cleanup EXIT
trap 'exit 130' INT TERM HUP QUIT PIPE

# ---------------------------------------------------------------- build (into the scratch root)
VER=$(cat appVersion.txt 2>/dev/null || echo e2e)
for tool in web usermgr mbox-importer; do
  out=$tool; [ "$tool" = web ] && out=webserver
  go build -o "$BIN_DIR/$out" -ldflags "-X main.appVersion=$VER" "./cmd/$tool" >"$DATA_ABS/build-$out.log" 2>&1 \
    || die "go build ./cmd/$tool" "$DATA_ABS/build-$out.log"
done
if [ "${SQLQ:-0}" = 1 ] || ! command -v sqlite3 >/dev/null; then
  # sqlq DB SQL: runs SQL (several statements for writes) on DB and prints the rows of a SELECT
  # or PRAGMA like sqlite3 does ('|' between columns, NULL empty). It is built from the scratch
  # root, inside the module, with the module's own SQLite driver. Its directory starts with "_",
  # so a leftover scratch root (KEEP=1, a killed run) is skipped by go build/vet ./... .
  mkdir -p "$DATA_ABS/_sqlq" || exit 2
  cat >"$DATA_ABS/_sqlq/main.go" <<'GO'
package main

import (
	"database/sql"
	"fmt"
	"os"
	"strings"

	_ "github.com/mattn/go-sqlite3"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: sqlq DB SQL")
		os.Exit(2)
	}
	db, err := sql.Open("sqlite3", "file:"+os.Args[1]+"?_busy_timeout=5000")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer db.Close()
	stmt := strings.TrimSpace(os.Args[2])
	up := strings.ToUpper(stmt)
	if !strings.HasPrefix(up, "SELECT") && !strings.HasPrefix(up, "PRAGMA") {
		if _, err := db.Exec(stmt); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	rows, err := db.Query(stmt)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	vals := make([]sql.NullString, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		parts := make([]string, len(vals))
		for i, v := range vals {
			parts[i] = v.String
		}
		fmt.Println(strings.Join(parts, "|"))
	}
	if err := rows.Err(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
GO
  go build -o "$BIN_DIR/sqlq" "$DATA/_sqlq" >"$DATA_ABS/build-sqlq.log" 2>&1 || die "go build sqlq" "$DATA_ABS/build-sqlq.log"
  SQLCMD=("$BIN_DIR/sqlq")
  info S00 setup "querying with the sqlq helper (sqlite3 missing or SQLQ=1)"
fi

# ---------------------------------------------------------------- schema, users, groups
# first start creates the schema; everything else is seeded while the server is stopped
start_server || die "server failed to start" "$LOG"
stop_server
[ "$(q "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='config'" 2>/dev/null)" = 1 ] \
  || die "server did not create the schema in $DB (does it honor -data?)"

# usermgr reads the password from a terminal (term.ReadPassword): script(1) gives it a pty.
# The pipe stays open a few seconds so the tool has read both lines before stdin ends.
mkuser() { # name email password [-admin]
  local cmd
  cmd=$(printf '%q ' "$BIN_DIR/usermgr" -data "$DATA_ABS" -create -username "$1" -email "$2" ${4:+"$4"})
  if [ "$PTY" = script ]; then
    ( cd "$RUN" && { printf '%s\n%s\n' "$3" "$3"; sleep 4; } | timeout 120 script -qec "$cmd" /dev/null ) >>"$DATA_ABS/usermgr.log" 2>&1
  else
    ( cd "$RUN" && { printf '%s\n%s\n' "$3" "$3"; sleep 4; } | timeout 120 python3 -I -c 'import pty, sys; sys.exit(pty.spawn(sys.argv[1:]) >> 8)' \
        "$BIN_DIR/usermgr" -data "$DATA_ABS" -create -username "$1" -email "$2" ${4:+"$4"} ) >>"$DATA_ABS/usermgr.log" 2>&1
  fi
}
mkuser webuiadmin webuiadmin@webui.invalid "$PW_ADMIN" -admin   # user id 1
mkuser webuiuser webuiuser@webui.invalid "$PW_USER"
[ "$(q "SELECT count(*) FROM users WHERE username IN ('webuiadmin','webuiuser')")" = 2 ] \
  || { sed -e "s/$PW_ADMIN/<pw>/g" -e "s/$PW_USER/<pw>/g" "$DATA_ABS/usermgr.log" | tail -20; die "usermgr did not create both users"; }
[ "$(q "SELECT count(*) FROM user_permissions p JOIN users u ON u.id=p.user_id WHERE u.username='webuiadmin' AND p.permission='admin'")" = 1 ] \
  || die "usermgr -admin did not grant the admin permission"
info S01 setup "users webuiadmin (admin) and webuiuser created with usermgr"

GT=webui.test.threads   # threaded group
GF=webui.test.flat      # imported with -no-threading
GX=webui.test.extra     # active, no articles (favorites import)
GO=webui.test.off       # inactive (favorites import skips it for non-admins)
SEC=webuisec
# art MSGID SUBJECT DATE REFERENCES BODYMARKER: one mbox message
art() {
  printf 'From webui@webui.invalid Mon Jan  1 00:00:00 2024\n'
  printf 'Path: webui.invalid!not-for-mail\n'
  printf 'From: WebUI Tester <tester@webui.invalid>\n'
  printf 'Newsgroups: %s\n' "$NG"
  printf 'Subject: %s\n' "$2"
  printf 'Date: %s\n' "$3"
  printf 'Message-ID: %s\n' "$1"
  [ -n "$4" ] && printf 'References: %s\n' "$4"
  printf '\nBody line of %s.\n> a quoted line\n%s\n\n' "$1" "$5"
}
NG=$GT
{
  art '<a1@webui.invalid>' 'Thread alpha' 'Mon, 01 Jan 2024 10:00:00 +0000' '' 'a1-body-marker'
  art '<a2@webui.invalid>' 'Re: Thread alpha' 'Mon, 01 Jan 2024 10:05:00 +0000' '<a1@webui.invalid>' 'a2-body-marker'
  art '<a3@webui.invalid>' 'Re: Re: Thread alpha' 'Mon, 01 Jan 2024 10:10:00 +0000' '<a1@webui.invalid> <a2@webui.invalid>' 'a3-body-marker'
  art '<a4@webui.invalid>' 'Secret reply to hide' 'Mon, 01 Jan 2024 10:15:00 +0000' '<a1@webui.invalid>' 'a4-body-marker'
  art '<b1@webui.invalid>' 'Thread beta' 'Mon, 01 Jan 2024 11:00:00 +0000' '' 'b1-body-marker'
  art '<b2@webui.invalid>' 'Re: Thread beta' 'Mon, 01 Jan 2024 11:05:00 +0000' '<b1@webui.invalid>' 'b2-body-marker'
  art '<c1@webui.invalid>' 'Lonely article' 'Mon, 01 Jan 2024 12:00:00 +0000' '' 'c1-body-marker'
} >"$DATA_ABS/in/threads.mbox"
NG=$GF
FLATN=120 # more than one flat page (ListFlatPerPage = 100)
for i in $(seq 0 $((FLATN-1))); do
  art "<f$i@webui.invalid>" "Flat article $i" "$(printf 'Thu, 01 Feb 2024 %02d:%02d:00 +0000' $((10 + i / 60)) $((i % 60)))" '' "f$i-body-marker"
done >"$DATA_ABS/in/flat.mbox"
import() { # logname [flags] mbox
  local name=$1; shift
  ( cd "$RUN" && exec timeout 600 "$BIN_DIR/mbox-importer" -data "$DATA_ABS" -nntphostname "$NNTPHOST" \
      -trackdb off -mark-done=false "$@" ) >"$DATA_ABS/import-$name.log" 2>&1 \
    || die "mbox-importer ($name) failed" "$DATA_ABS/import-$name.log"
}
import threads "$DATA_ABS/in/threads.mbox"
import flat -no-threading "$DATA_ABS/in/flat.mbox"
GDB_T=$(find "$DATA_ABS/db" -name 'webui_test_threads.db' 2>/dev/null | head -1)
GDB_F=$(find "$DATA_ABS/db" -name 'webui_test_flat.db' 2>/dev/null | head -1)
[ -n "$GDB_T" ] && [ -n "$GDB_F" ] || die "group databases not found under $DATA_ABS/db"
num() { gq "$GDB_T" "SELECT article_num FROM articles WHERE message_id='$1'"; }
fnum() { gq "$GDB_F" "SELECT article_num FROM articles WHERE message_id='$1'"; }
A1=$(num '<a1@webui.invalid>'); A2=$(num '<a2@webui.invalid>'); A3=$(num '<a3@webui.invalid>')
A4=$(num '<a4@webui.invalid>'); B1=$(num '<b1@webui.invalid>'); B2=$(num '<b2@webui.invalid>'); C1=$(num '<c1@webui.invalid>')
F0=$(fnum '<f0@webui.invalid>'); FL=$(fnum "<f$((FLATN-1))@webui.invalid>")
for v in A1 A2 A3 A4 B1 B2 C1 F0 FL; do [ -n "${!v}" ] || die "article $v not imported" "$DATA_ABS/import-threads.log"; done
nt=$(gq "$GDB_T" "SELECT count(*) FROM thread_cache"); nf=$(gq "$GDB_F" "SELECT count(*) FROM thread_cache")
na=$(gq "$GDB_F" "SELECT count(*) FROM articles")
[ "$nt" -ge 3 ] && [ "$nf" = 0 ] && [ "$na" = "$FLATN" ] || die "unexpected import: thread_cache threads=$nt flat=$nf, flat articles=$na"
info S02 setup "imported $GT (threads: $nt) and $GF ($na articles, -no-threading)"
q "INSERT OR IGNORE INTO newsgroups(name,description,last_article,message_count,active,hierarchy) VALUES('$GX','extra',0,0,1,'webui'),('$GO','off',0,0,0,'webui');
INSERT OR IGNORE INTO sections(name,display_name) VALUES('$SEC','WebUI');
INSERT OR IGNORE INTO section_groups(section_id,newsgroup_name) VALUES((SELECT id FROM sections WHERE name='$SEC'),'$GT');" \
  || die "seeding $DB failed"
start_server || die "server failed to restart" "$LOG"

curl -s -o /dev/null -c "$JAR_ADMIN" -b "$JAR_ADMIN" -X POST --data-urlencode username=webuiadmin --data-urlencode "password=$PW_ADMIN" "$BASE/login"
[ "$(code -b "$JAR_ADMIN" "$BASE/profile")" = 200 ] || die "cannot log in as webuiadmin" "$LOG"
curl -s -o /dev/null -c "$JAR_USER" -b "$JAR_USER" -X POST --data-urlencode username=webuiuser --data-urlencode "password=$PW_USER" "$BASE/login"
[ "$(code -b "$JAR_USER" "$BASE/profile")" = 200 ] || die "cannot log in as webuiuser" "$LOG"

G="/groups/$GT"; F="/groups/$GF"

# ---------------------------------------------------------------- reader: threaded group
fetch "$BASE$G"
if [ "$ST" = 200 ] && has 'role="treegrid"' && has "id=\"thread-$A1\"" && has "id=\"thread-$B1\"" && has "id=\"thread-$C1\"" \
   && has "<link rel=\"canonical\" href=\"$G\">" && ! has 'name="robots"'; then
  pass R01 reader "threads view is the default of a threaded group (treegrid, canonical, indexable)"
else
  fail R01 reader "threads view is the default of a threaded group" "status=$ST"
fi
fetch "$BASE$G?expand=all"
if [ "$ST" = 200 ] && has "id=\"article-$A2\"" && has "id=\"article-$A3\"" && has 'content="noindex'; then
  pass R02 reader "?expand=all lists the replies, robots noindex"
else
  fail R02 reader "?expand=all lists the replies, robots noindex" "status=$ST"
fi
fetch "$BASE$G?open=$A1"
if [ "$ST" = 200 ] && has "id=\"article-$A3\"" && ! has "id=\"article-$B2\"" && has 'content="noindex' \
   && has "<link rel=\"canonical\" href=\"$G\">"; then
  pass R03 reader "?open=<root> expands that thread only, noindex, canonical to the list"
else
  fail R03 reader "?open=<root> expands that thread only" "status=$ST"
fi
fetch "$BASE$G?view=flat"
if [ "$ST" = 200 ] && has "id=\"article-$A1\"" && has "id=\"article-$C1\"" && has 'aria-label="Articles of'; then
  pass R04 reader "?view=flat lists the articles"
else
  fail R04 reader "?view=flat lists the articles" "status=$ST"
fi
c1=$(code "$BASE$G?sort=replies"); c2=$(code "$BASE$G?view=flat&sort=subject&order=asc"); c3=$(code "$BASE$G?page=2")
[ "$c1" = 200 ] && [ "$c2" = 200 ] && [ "$c3" = 200 ] && pass R05 reader "sorts and a page past the end answer 200" \
  || fail R05 reader "sorts and a page past the end answer 200" "replies=$c1 subject=$c2 page2=$c3"
fetch "$BASE$G?pane=list"
if [ "$ST" = 200 ] && fragment_ok && has 'role="treegrid"'; then
  pass R06 reader "group ?pane=list fragment (noindex, private no-store, no shell)"
else
  fail R06 reader "group ?pane=list fragment" "$(frag_info)"
fi
fetch "$BASE$G?pane=article"
if [ "$ST" = 200 ] && fragment_ok && has 'id="pl-article"'; then
  pass R07 reader "group ?pane=article fragment (group summary)"
else
  fail R07 reader "group ?pane=article fragment" "$(frag_info)"
fi
fetch "$BASE$G/threads/$A1"
if [ "$ST" = 200 ] && has "id=\"article-$A2\"" && has "id=\"article-$A3\"" && has "<link rel=\"canonical\" href=\"$G/threads/$A1\">"; then
  pass R08 reader "thread view /threads/<root> (expanded, canonical)"
else
  fail R08 reader "thread view /threads/<root>" "status=$ST"
fi
fetch "$BASE$G/threads/$A1?pane=list"
if [ "$ST" = 200 ] && fragment_ok && has "id=\"article-$A3\""; then
  pass R09 reader "thread view ?pane=list fragment"
else
  fail R09 reader "thread view ?pane=list fragment" "$(frag_info)"
fi
c=$(code "$BASE$G/threads/$A3"); loc=$(location "$BASE$G/threads/$A3")
[ "$c" = 302 ] && [ "$loc" = "$G/threads/$A1" ] && pass R10 reader "thread view of a reply goes to its thread (302)" \
  || fail R10 reader "thread view of a reply goes to its thread (302)" "status=$c location=$loc"
fetch "$BASE$G/articles/$A2"
if [ "$ST" = 200 ] && has 'id="pl-article"' && has 'a2-body-marker' && has "<link rel=\"canonical\" href=\"$G/articles/$A2\">" \
   && hasre "id=\"article-$A2\"[^>]*is-selected" && has "id=\"article-$A1\""; then
  pass R11 reader "article view (canonical, list pane = its thread, row selected)"
else
  fail R11 reader "article view" "status=$ST"
fi
fetch "$BASE$G/articles/$A2?pane=article"
if [ "$ST" = 200 ] && fragment_ok && has 'a2-body-marker'; then
  pass R12 reader "article ?pane=article fragment"
else
  fail R12 reader "article ?pane=article fragment" "$(frag_info)"
fi
fetch "$BASE$G/articles/$A2?pane=list"
if [ "$ST" = 200 ] && fragment_ok && hasre "id=\"article-$A2\"[^>]*is-selected"; then
  pass R13 reader "article ?pane=list fragment"
else
  fail R13 reader "article ?pane=list fragment" "$(frag_info)"
fi
fetch "$BASE$G/message/%3Ca2@webui.invalid%3E"
if [ "$ST" = 200 ] && has 'a2-body-marker' && has "<link rel=\"canonical\" href=\"$G/articles/$A2\">"; then
  pass R14 reader "message-id view with rel=canonical to /articles/<n>"
else
  fail R14 reader "message-id view with rel=canonical to /articles/<n>" "status=$ST"
fi
fetch "$BASE$G/message/%3Ca2@webui.invalid%3E?pane=article"
if [ "$ST" = 200 ] && fragment_ok && has 'a2-body-marker'; then
  pass R15 reader "message-id ?pane=article fragment"
else
  fail R15 reader "message-id ?pane=article fragment" "$(frag_info)"
fi
fetch "$BASE$G/thread/$A1"
if [ "$ST" = 200 ] && has 'a1-body-marker' && has 'a2-body-marker' && has 'a3-body-marker'; then
  pass R16 reader "whole-thread page /thread/<root>"
else
  fail R16 reader "whole-thread page /thread/<root>" "status=$ST"
fi
c1=$(code "$BASE/groups/nosuch.webui.group"); c2=$(code "$BASE$G/articles/999999"); c3=$(code "$BASE$G/threads/999999")
[ "$c1" = 404 ] && [ "$c2" = 404 ] && [ "$c3" = 404 ] && pass R17 reader "unknown group, article and thread answer 404" \
  || fail R17 reader "unknown group, article and thread answer 404" "group=$c1 article=$c2 thread=$c3"
fetch "$BASE/nav/tree?path=webui.test"
if [ "$ST" = 200 ] && hdr X-Robots-Tag | grep -qi noindex && has "/groups/$GT"; then
  pass R18 reader "sidebar /nav/tree fragment"
else
  fail R18 reader "sidebar /nav/tree fragment" "$(frag_info)"
fi

# ---------------------------------------------------------------- reader: -no-threading group
fetch "$BASE$F"
if [ "$ST" = 200 ] && has 'no thread index' && has "id=\"article-$FL\"" && ! has "id=\"article-$F0\"" \
   && has "<link rel=\"canonical\" href=\"$F\">"; then
  pass R19 reader "-no-threading group defaults to the flat date list (newest first, notice)"
else
  fail R19 reader "-no-threading group defaults to the flat date list" "status=$ST"
fi
next=$(grep -o "href=\"$F?[^\"]*cursor=[^\"]*\"" "$BODY" | head -1 | sed -e 's/^href="//' -e 's/"$//' -e 's/&#43;/+/g' -e 's/&amp;/\&/g')
if [ -n "$next" ]; then
  fetch "$BASE$next"
  if [ "$ST" = 200 ] && has "id=\"article-$F0\"" && ! has "id=\"article-$FL\"" && has 'cdate='; then
    pass R20 reader "flat cursor page (?cursor=&cdate=) continues the list"
  else
    fail R20 reader "flat cursor page continues the list" "status=$ST next=$next"
  fi
else
  fail R20 reader "flat cursor page continues the list" "no cursor link on page 1"
fi
fetch "$BASE$F?view=threads"
if [ "$ST" = 200 ] && has 'no thread index'; then
  pass R21 reader "-no-threading group ?view=threads explains the missing thread index"
else
  fail R21 reader "-no-threading group ?view=threads" "status=$ST"
fi
fetch "$BASE$F/articles/$F0"
if [ "$ST" = 200 ] && has "f0-body-marker" && hasre "id=\"article-$F0\"[^>]*is-selected" && has "<link rel=\"canonical\" href=\"$F/articles/$F0\">"; then
  pass R22 reader "-no-threading article deep link: flat list positioned at the article"
else
  fail R22 reader "-no-threading article deep link" "status=$ST"
fi
fetch "$BASE$F?pane=list"
if [ "$ST" = 200 ] && fragment_ok && has "id=\"article-$FL\""; then
  pass R23 reader "-no-threading ?pane=list fragment"
else
  fail R23 reader "-no-threading ?pane=list fragment" "$(frag_info)"
fi

# ---------------------------------------------------------------- legacy URLs (301)
redir() { # id desc url want_location [curl args]
  local id=$1 desc=$2 u=$3 want=$4; shift 4
  local st loc
  st=$(curl -s -o /dev/null -D "$HDRS" -w '%{http_code}' "$@" "$BASE$u")
  loc=$(hdr Location)
  [ "$st" = 301 ] && [ "$loc" = "$want" ] && pass "$id" legacy "$desc" || fail "$id" legacy "$desc" "status=$st location=$loc want=$want"
}
redir L01 "/groups/{g}/threads -> ?view=threads" "$G/threads" "$G?view=threads"
redir L02 "/groups/{g}/threads?page=3 keeps the page" "$G/threads?page=3" "$G?view=threads&page=3"
redir L03 "/groups/{g}/tree/{root} -> /threads/{root}" "$G/tree/$A1" "$G/threads/$A1"
redir L04 "HEAD /groups/{g}/tree/{root} -> /threads/{root}" "$G/tree/$A1" "$G/threads/$A1" -I
redir L05 "/{section}/{g}/ -> /groups/{g}" "/$SEC/$GT/" "$G"
redir L06 "/{section}/{g}/articles/{n} -> /groups/{g}/articles/{n}" "/$SEC/$GT/articles/$A2" "$G/articles/$A2"
redir L07 "/{section}/{g}/message/{mid} -> /groups/{g}/message/{mid}" "/$SEC/$GT/message/%3Ca2@webui.invalid%3E" "$G/message/%3Ca2@webui.invalid%3E"
redir L08 "/{section}/{g}/tree/{root} -> /groups/{g}/threads/{root}" "/$SEC/$GT/tree/$A1" "$G/threads/$A1"
c1=$(code "$BASE/groups/nosuch.webui.group/tree/1"); c2=$(code "$BASE$G/tree/abc"); c3=$(code "$BASE/$SEC/$GF/")
[ "$c1" = 404 ] && [ "$c2" = 400 ] && [ "$c3" = 404 ] && pass L09 legacy "no redirect for unknown group (404), bad root (400), group not in section (404)" \
  || fail L09 legacy "no redirect for unknown group, bad root, group not in section" "unknown=$c1 badroot=$c2 notinsection=$c3"

# ---------------------------------------------------------------- hidden article (D2)
# only an article flagged as spam can be hidden (IncrementArticleHide): the user flags it first
cs=$(code -b "$JAR_USER" -H 'Sec-Fetch-Site: same-origin' -X POST "$BASE$G/articles/$A4/spam")
c=$(code -b "$JAR_ADMIN" -H 'Sec-Fetch-Site: same-origin' -X POST "$BASE$G/articles/$A4/hide")
sh=$(gq "$GDB_T" "SELECT spam || '/' || hide FROM articles WHERE article_num=$A4")
[ "$cs" = 303 ] && [ "$c" = 303 ] && [ "${sh%/*}" -gt 0 ] 2>/dev/null && [ "${sh#*/}" -gt 0 ] 2>/dev/null && pass H01 hidden "user flags spam, admin hides the article (303s, counters set)" \
  || fail H01 hidden "user flags spam, admin hides the article" "spam_status=$cs hide_status=$c spam/hide=$sh"
c1=$(code "$BASE$G/articles/$A4"); c2=$(code "$BASE$G/articles/$A4?pane=article"); c3=$(code "$BASE$G/message/%3Ca4@webui.invalid%3E")
c4=$(code -b "$JAR_USER" "$BASE$G/articles/$A4")
[ "$c1" = 404 ] && [ "$c2" = 404 ] && [ "$c3" = 404 ] && [ "$c4" = 404 ] && pass H02 hidden "hidden article is 404 for guests and users (page, fragment, message-id)" \
  || fail H02 hidden "hidden article is 404 for guests and users" "page=$c1 fragment=$c2 msgid=$c3 user=$c4"
fetch "$BASE$G/articles/$A4" -b "$JAR_ADMIN"
[ "$ST" = 200 ] && has 'a4-body-marker' && pass H03 hidden "hidden article is visible for the admin" \
  || fail H03 hidden "hidden article is visible for the admin" "status=$ST"
fetch "$BASE$G/threads/$A1"
if [ "$ST" = 200 ] && ! has 'Secret reply to hide' && has '[hidden article]'; then
  pass H04 hidden "guest thread view shows the placeholder, not the subject"
else
  fail H04 hidden "guest thread view shows the placeholder, not the subject" "status=$ST"
fi
# positive anchors: the visible root's subject on the list, its body on the thread page
fetch "$BASE$G?expand=all"; e1=$ST; s1=$(has 'Secret reply to hide' && echo yes || echo no); v1=$(has 'Thread alpha' && echo yes || echo no)
fetch "$BASE$G/thread/$A1"; e2=$ST; s2=$(has 'a4-body-marker' && echo yes || echo no); v2=$(has 'a1-body-marker' && echo yes || echo no)
[ "$e1" = 200 ] && [ "$s1" = no ] && [ "$v1" = yes ] && [ "$e2" = 200 ] && [ "$s2" = no ] && [ "$v2" = yes ] \
  && pass H05 hidden "guest list and whole-thread page leave the hidden article out (visible ones shown)" \
  || fail H05 hidden "guest list and whole-thread page leave the hidden article out" "list=$e1 hidden_subject=$s1 visible_subject=$v1 thread=$e2 hidden_body=$s2 root_body=$v2"
fetch "$BASE$G/threads/$A1" -b "$JAR_ADMIN"
[ "$ST" = 200 ] && has 'Secret reply to hide' && pass H06 hidden "admin thread view shows the hidden article" \
  || fail H06 hidden "admin thread view shows the hidden article" "status=$ST"

# ---------------------------------------------------------------- favorites
favs() { q "SELECT COALESCE(group_concat(name, ','), '') FROM (SELECT ng.name AS name FROM user_favorite_groups f JOIN newsgroups ng ON ng.id=f.newsgroup_id JOIN users u ON u.id=f.user_id WHERE u.username='webuiuser' ORDER BY f.position)"; }
favtotal() { q "SELECT count(*) FROM user_favorite_groups"; }
favpost() { # path [form fields...]: POST as webuiuser (same-origin), prints status
  local p=$1; shift
  local args=()
  for kv in "$@"; do args+=(--data-urlencode "$kv"); done
  curl -s -o /dev/null -D "$HDRS" -w '%{http_code}' -b "$JAR_USER" -H 'Sec-Fetch-Site: same-origin' -X POST "${args[@]}" "$BASE$p"
}
n0=$(favtotal)
c=$(curl -s -o /dev/null -D "$HDRS" -w '%{http_code}' -X POST --data-urlencode "group=$GT" --data-urlencode return=/favorites "$BASE/favorites/add")
loc=$(hdr Location)
case "$loc" in /login\?redirect=*) lok=yes ;; *) lok=no ;; esac
[ "$c" = 303 ] && [ "$lok" = yes ] && [ "$(favtotal)" = "$n0" ] && pass F01 favorites "guest POST /favorites/add -> 303 login, no write" \
  || fail F01 favorites "guest POST /favorites/add -> 303 login, no write" "status=$c location=$loc rows=$(favtotal) before=$n0"
c1=$(favpost /favorites/add "group=$GT" return=/favorites); l1=$(hdr Location)
c2=$(favpost /favorites/add "group=$GF" return=/favorites)
f=$(favs)
[ "$c1" = 303 ] && [ "$l1" = /favorites ] && [ "$c2" = 303 ] && [ "$f" = "$GT,$GF" ] && pass F02 favorites "add two favorites (303 to return)" \
  || fail F02 favorites "add two favorites" "status=$c1/$c2 location=$l1 favorites=$f"
c=$(favpost /favorites/move "group=$GF" dir=up return=/favorites); f=$(favs)
[ "$c" = 303 ] && [ "$f" = "$GF,$GT" ] && pass F03 favorites "move a favorite up" || fail F03 favorites "move a favorite up" "status=$c favorites=$f"
c=$(favpost /favorites/remove "group=$GT" return=/favorites); f=$(favs)
[ "$c" = 303 ] && [ "$f" = "$GF" ] && pass F04 favorites "remove a favorite" || fail F04 favorites "remove a favorite" "status=$c favorites=$f"
c=$(favpost /favorites/import "groups=$GT,$GX,$GO,nosuch.webui.group,$GF" return=/favorites); loc=$(hdr Location); f=$(favs)
case "$loc" in *fav_imported=1*) iok=yes ;; *) iok=no ;; esac
[ "$c" = 303 ] && [ "$iok" = yes ] && [ "$f" = "$GF,$GT,$GX" ] && pass F05 favorites "import skips unknown, inactive and repeated groups" \
  || fail F05 favorites "import skips unknown, inactive and repeated groups" "status=$c location=$loc favorites=$f"
before=$(favs); n1=$(favtotal); bad=""
for spec in "/favorites/add group=$GO" "/favorites/remove group=$GT" "/favorites/move group=$GX dir=up" \
            "/favorites/import groups=$GO" "/favorites/reorder order=$GX,$GT,$GF"; do
  read -ra words <<<"$spec"
  p=${words[0]}
  args=(); for kv in "${words[@]:1}"; do args+=(--data-urlencode "$kv"); done
  c=$(code -b "$JAR_USER" -H 'Sec-Fetch-Site: cross-site' -H 'Origin: https://evil.example' -X POST "${args[@]}" "$BASE$p")
  [ "$c" = 403 ] || bad="$bad $p=$c"
done
[ -z "$bad" ] && [ "$(favs)" = "$before" ] && [ "$(favtotal)" = "$n1" ] && pass F06 favorites "cross-site POSTs answer 403 and write nothing" \
  || fail F06 favorites "cross-site POSTs answer 403 and write nothing" "statuses:${bad:- all 403} favorites=$(favs) before=$before"
c=$(favpost /favorites/reorder "order=$GX,$GT,$GF" return=/favorites); f=$(favs)
[ "$c" = 303 ] && [ "$f" = "$GX,$GT,$GF" ] && pass F07 favorites "reorder sets the order" || fail F07 favorites "reorder sets the order" "status=$c favorites=$f"
fetch "$BASE/favorites" -b "$JAR_USER"
[ "$ST" = 200 ] && has "$GX" && has "$GT" && has "$GF" && pass F08 favorites "GET /favorites lists the user's favorites" \
  || fail F08 favorites "GET /favorites lists the user's favorites" "status=$ST"

# ---------------------------------------------------------------- admin tabs
# each tab template is <section id="TAB"> with <h1 id="TAB-title"> (admin_modular.html); an unknown
# tab renders "Unknown admin section"
for t in settings providers newsgroups sections sitenews users spam apitokens nntpusers aimodels stats crons postqueue; do
  fetch "$BASE/admin?tab=$t" -b "$JAR_ADMIN"
  unk=$(has 'Unknown admin section' && echo yes || echo no); mk=$(has "id=\"$t-title\"" && echo yes || echo no)
  [ "$ST" = 200 ] && [ "$unk" = no ] && [ "$mk" = yes ] && pass "A-$t" admin "/admin?tab=$t renders its tab" \
    || fail "A-$t" admin "/admin?tab=$t renders its tab" "status=$ST unknown_section=$unk marker_${t}-title=$mk"
done
for pm in "/admin/peers peers-title" "/admin/peers/stats peer-stats-title"; do
  p=${pm% *}; m=${pm#* }
  fetch "$BASE$p" -b "$JAR_ADMIN"
  [ "$ST" = 200 ] && has "id=\"$m\"" && pass "A-${p#/admin/}" admin "$p renders its page" \
    || fail "A-${p#/admin/}" admin "$p renders its page" "status=$ST marker_$m=$(has "id=\"$m\"" && echo yes || echo no)"
done
# requireAdminAuth: a guest goes to /login, a logged-in non-admin to /profile (303 both)
c1=$(curl -s -o /dev/null -D "$HDRS" -w '%{http_code}' -b "$JAR_USER" "$BASE/admin?tab=users"); l1=$(hdr Location)
c2=$(curl -s -o /dev/null -D "$HDRS" -w '%{http_code}' "$BASE/admin?tab=users"); l2=$(hdr Location)
[ "$c1" = 303 ] && [ "$l1" = /profile ] && [ "$c2" = 303 ] && [ "$l2" = /login ] \
  && pass A-denied admin "/admin: user 303 to /profile, guest 303 to /login" \
  || fail A-denied admin "/admin: user 303 to /profile, guest 303 to /login" "user=$c1 location=$l1 guest=$c2 location=$l2"

# ---------------------------------------------------------------- shell, stats, logo
fetch "$BASE/stats"
# positive anchors: the section headings only stats.html renders
[ "$ST" = 200 ] && has 'id="stats-groups"' && has 'id="stats-server"' && ! has 'System Features' && ! has 'All systems operational' \
  && pass P01 pages "/stats renders its sections, without the System Features block" \
  || fail P01 pages "/stats renders its sections, without the System Features block" "status=$ST stats-groups=$(has 'id="stats-groups"' && echo yes || echo no) features=$(has 'System Features' && echo yes || echo no)"
shellbad() { # prints what branding the header/title of the last fetch still carries
  local hb tb
  hb=$(header_block); tb=$(grep -o '<title>[^<]*</title>' "$BODY" | head -1)
  for w in RockSolid 'Retro Guy' '🚀'; do
    printf %s "$hb" | grep -qF -- "$w" && printf ' header:%s' "$w"
    printf %s "$tb" | grep -qF -- "$w" && printf ' title:%s' "$w"
  done
  [ -n "$hb" ] || printf ' no-header'
  [ -n "$tb" ] || printf ' no-one-line-title'
}
fetch "$BASE/"; b1=$(shellbad); s1=$ST
fetch "$BASE$G"; b2=$(shellbad); s2=$ST
fetch "$BASE/admin?tab=settings" -b "$JAR_ADMIN"; b3=$(shellbad); s3=$ST
[ "$s1$s2$s3" = 200200200 ] && [ -z "$b1$b2$b3" ] && pass P02 pages "header and title without RockSolid / Retro Guy / rocket (home, reader, admin)" \
  || fail P02 pages "header and title without RockSolid / Retro Guy / rocket" "status=$s1/$s2/$s3 home:${b1} reader:${b2} admin:${b3}"
fetch "$BASE/static/logos/pug.svg"
ct=$(hdr Content-Type)
[ "$ST" = 200 ] && printf %s "$ct" | grep -qi '^image/svg+xml' && has '<svg' && pass P03 pages "/static/logos/pug.svg is image/svg+xml" \
  || fail P03 pages "/static/logos/pug.svg is image/svg+xml" "status=$ST content-type=$ct"
# the reader reads with thread_list.go only; the old tree builder wrote these tables on GET
w=$(gq "$GDB_T" "SELECT (SELECT count(*) FROM cached_trees) + (SELECT count(*) FROM tree_stats)" 2>&1)
[ "$w" = 0 ] && pass P04 pages "reader GETs wrote no tree cache rows" || fail P04 pages "reader GETs wrote no tree cache rows" "rows=$w"

# ---------------------------------------------------------------- removed files (wave 4 cleanup)
# A path without a route may first answer the router's trailing-slash 301 (/demo/thread-tree ->
# /demo/thread-tree/): redirects are followed (at most 3) and the final answer must be 404.
removed() { # id url [url...]: every url ends in 404
  local id=$1 u c got="" ok=1
  shift
  for u in "$@"; do
    c=$(code -L --max-redirs 3 "$BASE$u")
    got="$got $u=$c"
    [ "$c" = 404 ] || ok=0
  done
  [ "$ok" = 1 ] && pass "$id" needs-slice-A "$* gone (final 404)" || fail "$id" needs-slice-A "$* gone (final 404)" "status:$got"
}
removed X01 /static/theme-rocksolid.css
removed X02 /static/js/thread-tree.js
removed X03 /static/icons.html
removed X04 /demo/thread-tree /demo/thread-tree/

# ---------------------------------------------------------------- summary
stop_server
if [ "$FAILS" -gt 0 ]; then
  echo "---- last lines of $LOG"
  tail -30 "$LOG"
  echo "----"
fi
pending=""
for id in $FAILED; do case " $SLICE_A " in *" $id "*) pending="$pending $id" ;; esac; done
echo "SUMMARY pass=$PASSES fail=$FAILS data=$DATA"
[ -n "$FAILED" ] && echo "FAILED:$FAILED"
[ -n "$pending" ] && echo "FAILED until the wave 4 cleanup slice (A) is merged:$pending"
[ "$FAILS" -gt 125 ] && FAILS=125
exit "$FAILS"
