#!/usr/bin/env python3
"""feed.py: scratch corpus and IHAVE feeder for ct100-selftest.sh (test hosts only).

  corpus OUT.stream            write the synthetic articles as a judge stream (ART records)
  feed STREAM PERL.tsv ...     offer articles to a scratch nntp-server with IHAVE, the way the
                               feeding INN does: its Path identity prepended
"""
import argparse
import socket
import sys
import time

GROUPS = ["test.a", "test.b", "test.c", "test.d", "test.e", "test.f", "test.g", "test.h", "test.i"]


def article(n, groups, subject, body, extra=(), path="up.example!not-for-mail", ctype=None):
    mid = "<cfsel.%d@test.invalid>" % n
    head = ["Path: " + path, "From: Tester %d <t%d@test.invalid>" % (n % 7, n % 7), "Newsgroups: " + groups,
            "Subject: " + subject, "Date: " + time.strftime("%a, %d %b %Y %H:%M:%S +0000", time.gmtime()),
            "Message-ID: " + mid, "Injection-Info: news.test.invalid; posting-account=\"acct%d\"" % (n % 5)]
    if ctype:
        head += ["MIME-Version: 1.0", "Content-Type: " + ctype]
    head += list(extra)
    return mid, head, body


def corpus():
    arts = []
    n = 0
    for i in range(24):  # ordinary text, with folded headers and dot-leading lines
        n += 1
        arts.append(article(n, GROUPS[i % 4], "plain %d" % n,
                            ["Hello %d." % n, ".a line that starts with a dot", "", "-- ", "sig"],
                            extra=["X-Folded: one", "\ttwo"]))
    n += 1
    arts.append(article(n, "test.a", "html", ["<html><body><p>hi</p></body></html>"], ctype="text/html"))
    n += 1
    arts.append(article(n, "test.b", "uu", ["begin 644 x.bin"] + ["M" + "86)C9&5F9VAI:FML;6YO<'%R<W1U=G=X>7I!0D-$149'2$E*2TQ-3D]0" ] * 30 + ["`", "end"]))
    n += 1
    arts.append(article(n, "test.c", "yenc", ["=ybegin line=128 size=1000 name=x.bin"] + ["abcdefghij" * 12] * 10 + ["=yend size=1000"]))
    n += 1
    b64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="
    arts.append(article(n, "test.d", "image", ["--b1", "Content-Type: text/plain", "", "see attachment", "--b1",
                                               "Content-Type: image/png; name=x.png", "Content-Transfer-Encoding: base64",
                                               "Content-Disposition: attachment; filename=x.png", ""] + [b64] * 40 + ["--b1--"],
                        ctype='multipart/mixed; boundary="b1"'))
    n += 1
    arts.append(article(n, ",".join(GROUPS), "crosspost to nine", ["crossposted"]))
    n += 1
    arts.append(article(n, "test.a", "followups", ["many followups"],
                        extra=["Followup-To: " + ",".join(GROUPS + ["test.j", "test.k"])]))
    n += 1
    arts.append(article(n, "test.mod", "moderated", ["approved post"], extra=["Approved: mod@test.invalid"]))
    n += 1
    arts.append(article(n, "unknown.group", "not carried at the capture node", ["text"]))
    n += 1
    arts.append(article(n, "test.b", "bad path", ["text"], path="up.example!!!not-for-mail"))
    return arts


def wire(head, body):
    return "".join(l + "\r\n" for l in head) + "\r\n" + "".join(l + "\r\n" for l in body)


def cmd_corpus(a):
    with open(a.out, "wb") as f:
        t = int(time.time())
        for seq, (mid, head, body) in enumerate(corpus(), 1):
            data = wire(head, body).encode()
            group = [h for h in head if h.startswith("Newsgroups: ")][0][12:].split(",")[0]
            f.write(b"ART %d %d %d %s\n" % (len(data), t + seq, seq, group.encode()) + data)


def read_stream(path):
    with open(path, "rb") as f:
        while True:
            hdr = f.readline()
            if not hdr:
                return
            _, size, _, _, _ = hdr.decode().split(" ", 4)
            yield f.read(int(size)).decode()


def cmd_feed(a):
    verdict = {}
    with open(a.perl) as f:
        for line in f:
            if not line.startswith("#"):
                x = line.rstrip("\n").split("\t")
                verdict[x[1]] = x[2]
    s = socket.create_connection((a.host, a.port), timeout=20, source_address=(a.source, 0))
    r = s.makefile("rb")

    def reply():
        return r.readline().decode().rstrip("\r\n")

    print("greeting:", reply())
    n = 0
    for art in read_stream(a.stream):
        head, _, body = art.partition("\r\n\r\n")
        mid = [l for l in head.split("\r\n") if l.lower().startswith("message-id:")][0].split(":", 1)[1].strip()
        if (verdict.get(mid) == "reject") != (a.which == "rejected"):
            continue
        if a.which == "rejected" and int(mid.split(".")[1].split("@")[0]) % 2:
            continue  # only every other refused article reaches the capture node from elsewhere
        head = head.replace("Path: ", "Path: %s!" % a.prepend, 1)
        s.sendall(("IHAVE %s\r\n" % mid).encode())
        rep = reply()
        if rep.startswith("335"):
            lines = (head + "\r\n\r\n" + body).split("\r\n")
            if lines and lines[-1] == "":
                lines.pop()
            data = "".join(("." + l if l.startswith(".") else l) + "\r\n" for l in lines) + ".\r\n"
            s.sendall(data.encode())
            rep = reply()
        print("%s %s" % (mid, rep))
        n += 1
    s.sendall(b"QUIT\r\n")
    print("offered %d (%s)" % (n, a.which))


def main():
    ap = argparse.ArgumentParser()
    sub = ap.add_subparsers(dest="cmd", required=True)
    c = sub.add_parser("corpus")
    c.add_argument("out")
    f = sub.add_parser("feed")
    f.add_argument("stream")
    f.add_argument("perl", help="cfperl-judge.pl output of the 'feeder' (its decisions)")
    f.add_argument("--which", choices=["accepted", "rejected"], default="accepted")
    f.add_argument("--prepend", required=True, help="Path identity of the simulated feeder")
    f.add_argument("--host", default="127.0.0.1")
    f.add_argument("--port", type=int, required=True)
    f.add_argument("--source", default="127.0.0.2", help="source address (the peer row matches it)")
    a = ap.parse_args()
    {"corpus": cmd_corpus, "feed": cmd_feed}[a.cmd](a)


if __name__ == "__main__":
    main()
