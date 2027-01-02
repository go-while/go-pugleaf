#!/usr/bin/env python3
"""cfreport.py: Perl cleanfeed-ng vs go-cleanfeed-ng comparison (plan cleanfeed-shadow-compare).

  perl-log    INN news log(s) + news.notice (cleanfeed_event lines) of the feeder -> perl.tsv
  lookup-list Perl refusals of perl.tsv -> 'message-id<TAB>groups' for cfjudge -lookup
  report      perl.tsv (perl-log or cfperl-judge.pl output) + cfjudge output(s) -> report dir

Run with python3 -I. Only the standard library; reads the files given, writes only -o / --out.
"""
import argparse
import collections
import datetime
import os
import re
import sys

C = collections.Counter
MONTHS = {m: i for i, m in enumerate("Jan Feb Mar Apr May Jun Jul Aug Sep Oct Nov Dec".split(), 1)}
# innd news log: "Dec 24 10:00:00.123 + feedsite <msgid> rest" (innd/art.c ARTlog)
NEWS_RE = re.compile(r"^(\w{3}) +(\d+) (\d\d):(\d\d):(\d\d)(?:\.\d+)? (\S) (\S+) (<[^>\s]*>|\(null\)) ?(.*)$")
# syslog, traditional "Dec 24 10:00:00 host innd[1]: msg" or RFC 3339 "2026-12-24T10:00:00.1+00:00 host innd: msg"
NOTICE_TS_RE = re.compile(r"^(?:(\w{3}) +(\d+) (\d\d):(\d\d):(\d\d)|(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)(?:\.\d+)?(Z|[+-]\d\d:?\d\d)?) ")
EVENT_KV_RE = re.compile(r'(\w+)=("(?:[^"\\]|\\.)*"|\S*)')
CODE_RE = re.compile(r"\[(CF-[A-Z0-9-]+)\]")
PERL_COLS = ["message_id", "decision", "code", "rule", "audits", "groups", "epoch", "feedsite", "reason"]
GO_COLS = ["message_id", "decision", "reject", "audit", "group", "imported", "date_sent", "source", "usec"]


def legacy_epoch(mon, day, hh, mm, ss, year, now):
    """Epoch of a year-less log time stamp; a date more than 2 days ahead of now is last year's."""
    t = datetime.datetime(year, MONTHS[mon], int(day), int(hh), int(mm), int(ss), tzinfo=datetime.timezone.utc)
    if t - now > datetime.timedelta(days=2):
        t = t.replace(year=year - 1)
    return int(t.timestamp())


def opener(path):
    if path.endswith(".gz"):
        import gzip
        return gzip.open(path, "rt", encoding="utf-8", errors="replace")
    return open(path, encoding="utf-8", errors="replace")


def read_tsv(path, cols):
    with opener(path) as f:
        for line in f:
            if line.startswith("#"):
                continue
            x = line.rstrip("\n").split("\t")
            x += [""] * (len(cols) - len(x))
            yield dict(zip(cols, x))


def cmd_perl_log(a):
    """Merge news log and news.notice lines into one Perl decision per message-id.
    Times in the logs are taken as UTC (set the host's TZ or --utc-offset if not)."""
    now = datetime.datetime.now(datetime.timezone.utc)
    year = a.year or now.year
    off = int(round(a.utc_offset * 3600))
    rec = {}

    def get(mid):
        r = rec.get(mid)
        if r is None:
            r = rec[mid] = dict.fromkeys(PERL_COLS, "")
            r["message_id"], r["audits"] = mid, []
        return r

    for path in a.news:
        with opener(path) as f:
            for line in f:
                m = NEWS_RE.match(line.rstrip("\n"))
                if not m or m.group(8) == "(null)":
                    continue
                code, site, mid, rest = m.group(6), m.group(7), m.group(8), m.group(9)
                r = get(mid)
                if code == "-" and r["decision"] in ("accept", "reject", "junk") and not CODE_RE.search(rest):
                    continue  # "Duplicate" from another peer: the first verdict stands
                r["epoch"] = str(legacy_epoch(*m.group(1, 2, 3, 4, 5), year, now) - off)
                r["feedsite"] = site
                if code == "-":
                    c = CODE_RE.search(rest)
                    r["decision"] = "reject" if c else "inn-reject"
                    r["code"] = c.group(1) if c else ""
                    r["reason"] = rest[:200]
                elif code in "+j":
                    r["decision"] = "accept" if code == "+" else "junk"
                elif code == "c":
                    r["decision"] = "cancel"
    for path in a.notice:
        with opener(path) as f:
            for line in f:
                i = line.find("cleanfeed_event ")
                if i < 0:
                    continue
                kv = {k: (v[1:-1].replace('\\"', '"').replace("\\\\", "\\") if v.startswith('"') else v)
                      for k, v in EVENT_KV_RE.findall(line[i + 16:])}
                mid = kv.get("message_id", "")
                if not mid:
                    continue
                r = get(mid)
                if kv.get("groups") and not r["groups"]:
                    r["groups"] = kv["groups"]
                if not r["epoch"]:
                    t = NOTICE_TS_RE.match(line)
                    if t and t.group(1):
                        r["epoch"] = str(legacy_epoch(*t.group(1, 2, 3, 4, 5), year, now) - off)
                    elif t:
                        iso = t.group(6) + (t.group(7) or "+00:00").replace("Z", "+00:00")
                        r["epoch"] = str(int(datetime.datetime.fromisoformat(iso).timestamp()))
                act, rule = kv.get("action", ""), kv.get("rule", "")
                if act == "reject":
                    r["rule"] = rule
                    if r["decision"] in ("", "accept"):
                        r["decision"] = "reject"  # the news log line is missing (rotated) or late
                    if not r["reason"]:
                        r["reason"] = kv.get("reason", "")[:200]
                elif act in ("audit", "bypass"):
                    r["audits"].append(rule if act == "audit" else "bypass:" + rule)
    out = open(a.o, "w") if a.o != "-" else sys.stdout
    out.write("#" + "\t".join(PERL_COLS) + "\n")
    n = C()
    for r in rec.values():
        if r["decision"] in ("", "accept") and r["audits"]:
            r["decision"] = "audit"  # accepted with audit events, as cfperl-judge.pl says
        elif not r["decision"]:
            r["decision"] = "unknown"
        n[r["decision"]] += 1
        r["audits"] = ",".join(r["audits"])
        out.write("\t".join(r[c].replace("\t", " ") for c in PERL_COLS) + "\n")
    print("perl-log: %s" % dict(n), file=sys.stderr)


def cmd_lookup_list(a):
    want = set(a.decisions.split(","))
    out = open(a.o, "w") if a.o != "-" else sys.stdout
    n = skipped = 0
    for r in read_tsv(a.perl, PERL_COLS):
        if r["decision"] not in want:
            continue
        if not r["groups"]:
            skipped += 1
            continue
        out.write("%s\t%s\n" % (r["message_id"], r["groups"]))
        n += 1
    print("lookup-list: %d message-ids, %d without groups (enable policy_include_groups)" % (n, skipped), file=sys.stderr)


def load_perl(path):
    """perl-log output, or cfperl-judge.pl output (header '#seq')."""
    with opener(path) as f:
        harness = f.readline().startswith("#seq")
    perl = {}
    if harness:
        cols = ["seq", "message_id", "decision", "code", "rule", "audits", "usec", "groups", "reason", "epoch"]
        for r in read_tsv(path, cols):
            perl[r["message_id"]] = r
    else:
        for r in read_tsv(path, PERL_COLS):
            perl[r["message_id"]] = r
    return perl


def load_go(paths):
    go = {}
    for p in paths:
        for r in read_tsv(p, GO_COLS):
            old = go.get(r["message_id"])
            if old is None or old["decision"] == "missing":
                go[r["message_id"]] = r
    return go


def load_codes(path):
    codes = {}
    if path:
        with open(path, encoding="utf-8") as f:
            for line in f:
                m = re.match(r"^\| `([a-z0-9_.]+)` \| `(CF-[A-Z0-9-]+)` \|", line)
                if m:
                    codes[m.group(1)] = m.group(2)
    return codes


def day(epoch):
    try:
        return datetime.datetime.fromtimestamp(int(float(epoch)), datetime.timezone.utc).strftime("%Y-%m-%d")
    except (ValueError, OverflowError, OSError):
        return "?"


def cmd_report(a):
    perl, go, codes = load_perl(a.perl), load_go(a.go), load_codes(a.codes)
    capture = {}
    for path in a.capture_log or []:
        with opener(path) as f:
            for line in f:
                m = NEWS_RE.match(line.rstrip("\n"))
                if m and m.group(6) == "-":
                    capture[m.group(8)] = m.group(9)[:120]
    os.makedirs(a.out, exist_ok=True)
    head = "message_id\tday\tgroups\tperl_decision\tperl_code\tperl_rule\tperl_audits\tperl_reason\tgo_decision\tgo_reject\tgo_audit\tgo_source\tnote\n"
    lists = {k: open(os.path.join(a.out, k + ".tsv"), "w") for k in
             ("perl_only", "go_only", "code_diff", "audit_diff", "perl_reject_not_judged", "not_captured")}
    for f in lists.values():
        f.write(head)
    cat, daily = C(), collections.defaultdict(C)
    perl_rule, perl_audit, go_rej, go_audit = C(), C(), C(), C()
    per_rule = collections.defaultdict(C)  # Perl reject rule -> what Go did
    for mid in set(perl) | set(go):
        p, g = perl.get(mid), go.get(mid)
        pd = p["decision"] if p else "none"
        gd = g["decision"] if g else "none"
        prej, grej = pd == "reject", gd == "reject"
        prule = (p["rule"] or p["code"] or "?") if prej else ""
        pcode = (p["code"] or codes.get(p["rule"], "")) if prej else ""
        d = day(p["epoch"] if p and p["epoch"] else (g["imported"] if g else ""))
        judged = gd in ("accept", "audit", "reject")
        note = capture.get(mid, "")
        row = [mid, d, (p or {}).get("groups", "") or (g or {}).get("group", ""), pd,
               (p or {}).get("code", ""), (p or {}).get("rule", ""), (p or {}).get("audits", ""),
               (p or {}).get("reason", ""), gd, (g or {}).get("reject", ""), (g or {}).get("audit", ""),
               (g or {}).get("source", ""), note]
        line = "\t".join(x.replace("\t", " ") for x in row) + "\n"
        D = daily[d]
        if p:
            D["perl_seen"] += 1
        if judged:
            D["go_judged"] += 1
        if prej:
            perl_rule[prule] += 1
            D["perl_reject"] += 1
            per_rule[prule]["go " + (g["reject"] if grej else gd if judged else "not judged")] += 1
        for x in filter(None, (p or {}).get("audits", "").split(",")):
            perl_audit[x] += 1
        if grej:
            go_rej[g["reject"]] += 1
            D["go_reject"] += 1
        if g and g["audit"]:
            go_audit[g["audit"]] += 1
        if gd == "parse-error":
            k = "stored here, Go parse-error (not judged)"
        elif p and not judged and pd in ("accept", "audit"):
            k = "Perl accepted, not captured" + (" (refused at capture)" if note else "")
            lists["not_captured"].write(line)
        elif prej and not judged:
            k = "Perl reject, not judged (article not stored here)"
            lists["perl_reject_not_judged"].write(line)
        elif not p:
            k = "Go judged, no Perl record (log gap or not from the feeder)"
        elif not judged:
            k = "Perl %s, not judged" % pd
        elif pd not in ("accept", "audit", "reject"):
            # inn-reject, junk, cancel, unknown: no cleanfeed verdict to compare with
            k = "Perl %s (no cleanfeed verdict), Go %s" % (pd, gd)
        elif prej and grej:
            k = "both reject, same code" if pcode == g["reject"] else "both reject, other code"
            if pcode != g["reject"]:
                lists["code_diff"].write(line)
        elif prej:
            k = "Perl only reject"
            D["perl_only"] += 1
            lists["perl_only"].write(line)
        elif grej:
            k = "Go only reject"
            D["go_only"] += 1
            lists["go_only"].write(line)
        else:
            k = "both accept"
            pa = {codes.get(x, x) for x in filter(None, p["audits"].split(","))}
            if pa != ({g["audit"]} if g["audit"] else set()):
                lists["audit_diff"].write(line)
        cat[k] += 1
    for f in lists.values():
        f.close()

    out = []
    w = out.append

    def table(hdr, rows):
        w("| " + " | ".join(hdr) + " |")
        w("|" + "---|" * len(hdr))
        for r in rows:
            w("| " + " | ".join(str(x) for x in r) + " |")
        w("")

    w("# Cleanfeed comparison: Perl cleanfeed-ng vs go-cleanfeed-ng")
    w("")
    w("Inputs: perl %s (%d message-ids), go %s (%d), capture log %d refusals. Lists (TSV, message-ids) in this directory."
      % (a.perl, len(perl), ", ".join(a.go), len(go), len(capture)))
    w("")
    w("## Agreement")
    table(["category", "articles"], cat.most_common())
    w("## Perl reject rules and what Go did with the same articles")
    cols = sorted({k for c in per_rule.values() for k in c})
    table(["Perl rule", "code", "total"] + cols,
          [[r, codes.get(r, ""), n] + [per_rule[r].get(c, 0) for c in cols] for r, n in perl_rule.most_common()])
    w("## Go reject codes")
    table(["code", "articles"], go_rej.most_common())
    w("## Audits")
    table(["Perl audit rule", "articles"], perl_audit.most_common())
    table(["Go audit code", "articles"], go_audit.most_common())
    if codes:
        fired = set(perl_rule) | {x.replace("bypass:", "") for x in perl_audit}
        w("## Perl rules that never fired in this window")
        w(", ".join("`%s`" % r for r in sorted(codes) if r not in fired) or "none")
        w("")
    w("## Daily series (UTC, by the feeder's log time, else arrival here)")
    keys = ["perl_seen", "go_judged", "perl_reject", "go_reject", "perl_only", "go_only"]
    table(["day"] + keys, [[d] + [daily[d].get(k, 0) for k in keys] for d in sorted(daily)])
    with open(os.path.join(a.out, "report.md"), "w") as f:
        f.write("\n".join(out))
    print("\n".join(out[:4 + len(cat) + 4]))


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = ap.add_subparsers(dest="cmd", required=True)
    s = sub.add_parser("perl-log")
    s.add_argument("--news", nargs="*", default=[], help="innd news log files (.gz ok)")
    s.add_argument("--notice", nargs="*", default=[], help="news.notice files with cleanfeed_event lines (.gz ok)")
    s.add_argument("--year", type=int, default=0, help="year of the year-less time stamps (default: this year, Dec->Jan aware)")
    s.add_argument("--utc-offset", type=float, default=0, help="hours the log host's local time is ahead of UTC")
    s.add_argument("-o", default="-")
    s = sub.add_parser("lookup-list")
    s.add_argument("--perl", required=True)
    s.add_argument("--decisions", default="reject")
    s.add_argument("-o", default="-")
    s = sub.add_parser("report")
    s.add_argument("--perl", required=True, help="perl-log output or cfperl-judge.pl output")
    s.add_argument("--go", nargs="+", required=True, help="cfjudge outputs (range and lookup runs)")
    s.add_argument("--capture-log", nargs="*", help="nntp-server -inn-artlog file(s) of the capture node")
    s.add_argument("--codes", help="cleanfeed-ng docs/REASON-CODES.md (rule -> CF code)")
    s.add_argument("--out", required=True)
    a = ap.parse_args()
    {"perl-log": cmd_perl_log, "lookup-list": cmd_lookup_list, "report": cmd_report}[a.cmd](a)


if __name__ == "__main__":
    main()
