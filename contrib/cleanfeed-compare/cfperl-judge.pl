#!/usr/bin/perl
# cfperl-judge.pl: run cleanfeed-ng's filter_art over a judge stream the way INN 2.7's innd
# calls it (plan cleanfeed-shadow-compare). It loads the unmodified filter file; it contains
# no cleanfeed-ng code. Run it only on a test or judge host, never on a live INN.
#
# usage: cfjudge -export - ... | perl cfperl-judge.pl <filter_innd.pl> <config dir> <scratch dir> [active] > perl.tsv
#
# <config dir> is the CLEANFEED_CONFIG_DIR innd uses (cleanfeed.local, bad_* lists); it is
# only read: the harness copies its files into <scratch dir>/etc and appends a block to the
# copy of cleanfeed.local that points every output of cleanfeed (statistics, metrics,
# saveart, EMP dumps, log directory) into <scratch dir>/out. <scratch dir> must not exist or
# be an empty directory, not a link. The filter and its config run with the caller's
# permissions: run the harness as an unprivileged user. [active] is the INN active file
# INN::newsgroup answers from (moderation); best the feeder's own.
#
# Input records: "ART <len> <epoch> <seq> <group>\n" + <len bytes>: header lines + CRLF, an
# empty line, body lines + CRLF (dot-unstuffed, no terminator).
#
# What innd does (innd/art.c, innd/perl.c, INN 2.7) and this harness mirrors:
#  - %hdr holds only innd's "system" header fields (ARTheaders table) under their canonical
#    spelling; the first occurrence wins; the value starts two octets after the colon and
#    keeps the CRLF of folded lines; Message-ID and Supersedes are trimmed.
#  - $hdr{__BODY__} is the wire body: CRLF line ends, dot-stuffed, with the closing ".\r\n";
#    $hdr{__LINES__} is the number of body lines.
#  - filter_messageid() runs first (CHECK/IHAVE/TAKETHIS), then filter_art().
#  - time() is the replay clock: the record's epoch (arrival), never going backwards.
#  - INN::syslog is captured: "cleanfeed_event action=<a> rule=<r>" lines give the audit and
#    reject rules of each article.
#
# Environment: CFJ_INNLOG=<dir> also writes <dir>/news and <dir>/news.notice in the formats
# innd and syslog write them (accept "+", reject "-" lines; the captured syslog lines), so the
# log parser of cfreport.py can be tested against a known run; CFJ_FEEDSITE names the feeding
# site in those lines (default "upstream"), CFJ_HOST the host name (default "judge").
#
# Output (TSV, "#" header): seq message_id decision code reject_rule audit_rules usec group reason epoch
use strict;
use warnings;
no warnings 'once';

our $FAKE_NOW;
BEGIN {
    *CORE::GLOBAL::time = sub () { defined $main::FAKE_NOW ? $main::FAKE_NOW : CORE::time() };
}
use Time::HiRes qw(clock_gettime CLOCK_MONOTONIC);
use Fcntl qw(O_WRONLY O_CREAT O_EXCL O_NOFOLLOW);
use POSIX qw(strftime);

our @LOG;
our %ACTIVE;

package INN;
sub syslog { my ($lvl, $msg) = @_; push @main::LOG, [$lvl, defined $msg ? $msg : '']; return 1; }
sub newsgroup { my ($g) = @_; return $main::ACTIVE{$g}; }

package main;

my @INN_HEADERS = qw(
    Approved Control Date Distribution Expires From Lines Message-ID Newsgroups Path Reply-To
    Sender Subject Supersedes Bytes Also-Control References Xref Keywords X-Trace Date-Received
    Posted Posting-Version Received Relay-Version NNTP-Posting-Host Followup-To Organization
    Content-Type Content-Base Content-Disposition X-Newsreader X-Mailer X-Newsposter
    X-Cancelled-By X-Canceled-By Cancel-Key User-Agent X-Original-Message-ID Cancel-Lock
    Content-Transfer-Encoding Face Injection-Info List-ID MIME-Version Originator X-Auth
    X-Complaints-To X-Face X-HTTP-UserAgent X-HTTP-Via X-Modbot X-Modtrace X-No-Archive
    X-Original-Trace X-Originating-IP X-PGP-Key X-PGP-Sig X-Poster-Trace X-Postfilter
    X-Proxy-User X-Submissions-To X-Usenet-Provider In-Reply-To Injection-Date
    NNTP-Posting-Date X-User-ID X-Auth-Sender X-Original-NNTP-Posting-Host Original-Sender
    NNTP-Posting-Path Archive Archived-At Summary Comments Jabber-ID
);
my %CANON = map { lc($_) => $_ } @INN_HEADERS;

my ($filter, $cfgdir, $scratch, $active) = @ARGV;
die "usage: $0 <filter_innd.pl> <config dir> <scratch dir> [active]\n" if not defined $scratch;
if ($active) {
    open(my $fh, '<', $active) or die "active: $!\n";
    while (<$fh>) { chomp; my @f = split / /; $ACTIVE{$f[0]} = $f[3] if @f >= 4; }
    close $fh;
}

# The scratch dir must be new or an empty directory (never a link): the harness creates
# everything in it itself, with O_EXCL|O_NOFOLLOW, so it never writes through a link it finds.
die "scratch dir $scratch is a symbolic link\n" if -l $scratch;
if (-e $scratch) {
    opendir(my $sd, $scratch) or die "scratch dir $scratch: $!\n";
    my @in = grep { $_ ne '.' and $_ ne '..' } readdir $sd;
    closedir $sd;
    die "scratch dir $scratch is not empty\n" if @in;
} else {
    mkdir($scratch, 0700) or die "mkdir $scratch: $!\n";
}
my $etc = "$scratch/etc";
my $outdir = "$scratch/out";
for my $d ($etc, $outdir) { mkdir($d, 0700) or die "mkdir $d: $!\n"; }

sub slurp {
    my ($f) = @_;
    open(my $in, '<:raw', $f) or die "read $f: $!\n";
    local $/;
    my $c = <$in>;
    close $in;
    return defined $c ? $c : '';
}

sub write_new {
    my ($f, $content) = @_;
    sysopen(my $out, $f, O_WRONLY | O_CREAT | O_EXCL | O_NOFOLLOW, 0600) or die "create $f: $!\n";
    binmode $out;
    print $out $content or die "write $f: $!\n";
    close $out or die "close $f: $!\n";
}

# The config copy: every plain file of the config dir; cleanfeed.local gets a block at its end
# that runs after the site's local_config() and points every output of cleanfeed into
# <scratch>/out. The block reads its paths from the environment: nothing is interpolated.
opendir(my $dh, $cfgdir) or die "config dir $cfgdir: $!\n";
my @cfgfiles = grep { !/^\./ and $_ ne 'cleanfeed.local' and -f "$cfgdir/$_" } readdir $dh;
closedir $dh;
write_new("$etc/$_", slurp("$cfgdir/$_")) for @cfgfiles;
my $site_local = -f "$cfgdir/cleanfeed.local" ? slurp("$cfgdir/cleanfeed.local") : '';
write_new("$etc/cleanfeed.local", $site_local . <<'END_OVERRIDE');

# --- appended by cfperl-judge.pl: every output of cleanfeed goes to $ENV{CFJ_OUT_DIR} ---
{
    no warnings 'redefine';
    my $cfj_site = defined &local_config ? \&local_config : undef;
    *local_config = sub {
        $cfj_site->() if $cfj_site;
        $config_local{$_} = '' for qw(statfile html_statfile metrics_status_file metrics_csv_file emp_dump_file);
        $config_local{metrics_enabled} = 0;
        $config_local{do_emp_dump} = 0;
        $config_local{debug_batch_directory} = $ENV{CFJ_OUT_DIR};
        $config_local{log_directory} = $ENV{CFJ_OUT_DIR};
        $config_local{active_file} = $ENV{CFJ_ACTIVE_FILE};
    };
}
1;
END_OVERRIDE
$ENV{CFJ_OUT_DIR} = $outdir;
$ENV{CFJ_ACTIVE_FILE} = defined $active ? $active : '';
$ENV{CLEANFEED_CONFIG_DIR} = $etc;

my ($NEWS, $NOTICE);
if ($ENV{CFJ_INNLOG}) {
    open($NEWS, '>>', "$ENV{CFJ_INNLOG}/news") or die "news log: $!\n";
    open($NOTICE, '>>', "$ENV{CFJ_INNLOG}/news.notice") or die "news.notice: $!\n";
}
my $FEEDSITE = $ENV{CFJ_FEEDSITE} || 'upstream';
my $HOST = $ENV{CFJ_HOST} || 'judge';

binmode STDIN;
binmode STDOUT;

sub read_record {
    my $line = <STDIN>;
    return undef if not defined $line;
    chomp $line;
    my (undef, $len, $epoch, $seq, $group) = split / /, $line, 5;
    die "bad record header: $line\n" if not defined $len or $len !~ /^\d+$/;
    my $data = '';
    while (length($data) < $len) {
        my $n = read(STDIN, $data, $len - length($data), length($data));
        die "short read\n" if not $n;
    }
    return [$epoch, $seq, $group, $data];
}

# Split an article into innd's %hdr.
sub inn_hdr {
    my ($art) = @_;
    my $sep = index($art, "\r\n\r\n");
    my ($head, $body);
    if ($sep < 0) { $head = $art; $body = ''; }
    else { $head = substr($art, 0, $sep + 2); $body = substr($art, $sep + 4); }
    my (%h, @fields);
    for my $l (split /(?<=\r\n)/, $head) {
        if (@fields and $l =~ /^[ \t]/) { $fields[-1] .= $l; }
        else { push @fields, $l; }
    }
    for my $f (@fields) {
        my $c = index($f, ':');
        next if $c < 0 or substr($f, $c + 1, 1) !~ /^[ \t]$/;
        my $name = $CANON{lc substr($f, 0, $c)};
        next if not defined $name or exists $h{$name};
        my $v = substr($f, $c + 2);
        $v =~ s/\r\n\z//;
        if ($name eq 'Message-ID' or $name eq 'Supersedes') { $v =~ s/^[ \t]+//; $v =~ s/[ \t]+\z//; }
        $h{$name} = $v;
    }
    my $lines = 0;
    my $wire = '';
    if ($body ne '') {
        $lines = ($body =~ tr/\n//);
        ($wire = $body) =~ s/^\./../mg;
    }
    $h{__BODY__} = $wire . ".\r\n";
    $h{__LINES__} = $lines;
    return \%h;
}

sub clean { my ($s) = @_; $s = '' if not defined $s; $s =~ s/[\t\r\n]+/ /g; return substr($s, 0, 200); }

sub innlog {
    my ($code, $mid, $text) = @_;
    return if not $NEWS;
    my @t = localtime($FAKE_NOW);
    printf $NEWS "%s.000 %s %s %s %s\n", strftime('%b %e %H:%M:%S', @t), $code, $FEEDSITE, $mid, $text;
    for my $m (@LOG) {
        printf $NOTICE "%s %s innd[1]: %s\n", strftime('%b %e %H:%M:%S', @t), $HOST, $m->[1]
            if $m->[0] =~ /^[NIWE]/;
    }
}

# Prime the clock with the first article before loading: the filter's start-up timestamps
# (trim/stats intervals) are then in replay time.
my $first = read_record();
exit 0 if not $first;
$FAKE_NOW = $first->[0];
{
    package main;
    my $rc = do $filter;
    die "loading $filter failed: $@\n" if $@;
    die "loading $filter: $!\n" if not defined $rc and $!;
}
die "filter_art not defined\n" if not defined &main::filter_art;
for my $m (@LOG) { print STDERR "load log [$m->[0]] $m->[1]\n"; }
@LOG = ();

print "#seq\tmessage_id\tdecision\tcode\treject_rule\taudit_rules\tusec\tgroup\treason\tepoch\n";
my ($n, $tsum) = (0, 0);
my %errs;
my $rec = $first;
while ($rec) {
    my ($epoch, $seq, $group, $art) = @$rec;
    $FAKE_NOW = $epoch if $epoch > $FAKE_NOW;
    my $h = inn_hdr($art);
    my $mid = defined $h->{'Message-ID'} ? $h->{'Message-ID'} : '';
    @LOG = ();
    my $t0 = clock_gettime(CLOCK_MONOTONIC);
    my $reason = '';
    my $midr = defined &main::filter_messageid ? main::filter_messageid($mid) : '';
    if (defined $midr and $midr ne '') {
        $reason = "mid:$midr";
    } else {
        %main::hdr = %$h;
        my $r = eval { main::filter_art() };
        if ($@) { my $e = $@; $e =~ s/\s+/ /g; $errs{substr($e, 0, 120)}++; $r = 'died'; }
        %main::hdr = ();
        $reason = defined $r ? $r : '';
    }
    my $us = int((clock_gettime(CLOCK_MONOTONIC) - $t0) * 1e6);
    $tsum += $us;
    $n++;
    my (@audit, $rrule);
    for my $m (@LOG) {
        next if $m->[1] !~ /^cleanfeed_event action=(\S+) rule=(\S+)/;
        if ($1 eq 'audit') { push @audit, $2; }
        elsif ($1 eq 'reject') { $rrule = $2; }
        elsif ($1 eq 'bypass') { push @audit, "bypass:$2"; }
    }
    my $code = $reason =~ /^\[(CF-[A-Z0-9-]+)\]/ ? $1 : '';
    my $decision = $reason ne '' ? 'reject' : (@audit ? 'audit' : 'accept');
    innlog($decision eq 'reject' ? '-' : '+', $mid, $decision eq 'reject' ? '437 ' . clean($reason) : 'arc1');
    print join("\t", $seq, $mid, $decision, $code, (defined $rrule ? $rrule : ''),
        join(',', @audit), $us, $group, clean($reason), $epoch), "\n";
    $rec = read_record();
}
printf STDERR "done: %d articles, %.1f us/article (filter only)\n", $n, $n ? $tsum / $n : 0;
for my $e (sort { $errs{$b} <=> $errs{$a} } keys %errs) { print STDERR "died $errs{$e}x: $e\n"; }
