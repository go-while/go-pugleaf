#!/bin/sh
# Use a separate descriptor for Python source so prompts and usermgr retain stdin.
exec python3 /dev/fd/3 "$0" "$@" 3<<'PYTHON'
import argparse
from collections import deque
import contextlib
import datetime
import fcntl
import fnmatch
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import platform
import re
import shlex
import shutil
import signal
import socket
import sqlite3
import ssl
import stat
import subprocess
import sys
import tarfile
import tempfile
import time

REPO = "go-while/go-pugleaf"
API = "https://api.github.com/repos/" + REPO
GITHUB = "https://github.com/" + REPO
RAW = "https://raw.githubusercontent.com/" + REPO
TAG = re.compile(r"v([0-9]+)\.([0-9]+)\.([0-9]+)")
NAME = re.compile(r"[a-zA-Z0-9][a-zA-Z0-9._-]*")
HOST = re.compile(r"(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?")
SERVICES = {"webserver", "pugleaf-nntp-server", "pugleaf-fetcher"}
READER = "reader"
TRANSIT = "transit"
PURE = "pure-transit"
UNIT = "go-pugleaf.service"
OVERRIDE = "--overwrite-public-webserver-listener-without-ssl"


class SetupError(Exception):
    pass


class CertificateError(SetupError):
    pass


class PortUnavailable(SetupError):
    def __init__(self, service, message):
        super().__init__(message)
        self.service = service


def require(condition, message):
    if not condition:
        raise SetupError(message)


def deployment_profile(settings):
    profile = settings.get("profile", READER)
    require(profile in (READER, TRANSIT, PURE), f"Unknown deployment profile {profile!r}.")
    return profile


def version(tag):
    match = TAG.fullmatch(tag)
    require(match, f"Expected a stable release tag like v0.6.26, got {tag!r}")
    return tuple(map(int, match.groups()))


def port(value):
    number = int(value)
    if not 1024 <= number <= 65535:
        raise argparse.ArgumentTypeError("expected a port from 1024 to 65535")
    return number


def answer(question, default=None):
    suffix = f" [{default}]" if default not in (None, "") else ""
    response = input(f"{question}{suffix}: ").strip()
    return response if response or default is None else default


def yes(question, default=False):
    while True:
        response = answer(question + (" [Y/n]" if default else " [y/N]"), "").lower()
        if response in ("y", "yes"):
            return True
        if response in ("n", "no", ""):
            return default if response == "" else False
        print("Enter yes or no.")


def menu(question, choices, default):
    for number, label in choices.items():
        print(f"  {number}) {label}")
    while True:
        choice = answer(question, default)
        if choice in choices:
            return choice
        print("Enter one of the listed choices.")


@contextlib.contextmanager
def lock(path, wait=False):
    with path.open("a") as handle:
        try:
            fcntl.flock(handle, fcntl.LOCK_EX | (0 if wait else fcntl.LOCK_NB))
        except BlockingIOError as exc:
            raise SetupError(f"{path.name} is held by another Pugleaf process") from exc
        yield


def sync_dir(path):
    fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def atomic_write(path, contents, mode=0o600):
    fd, temporary = tempfile.mkstemp(dir=path.parent)
    try:
        os.fchmod(fd, mode)
        with os.fdopen(fd, "wb") as handle:
            handle.write(contents)
            handle.flush()
            os.fsync(handle.fileno())
        os.replace(temporary, path)
        sync_dir(path.parent)
    finally:
        Path(temporary).unlink(missing_ok=True)


# Pre-streaming launchers ignore new keys and overwrite setup.sh even on a
# same-release rerun. Their strict tag parser rejects this manifest revision
# before that write. Only the on-disk tag carries it, never a release path.
ROLLING_SUFFIX = "+setup.rolling1"


def save_state(root, settings):
    if "streaming" in settings:
        settings = {**settings, "version": settings["version"] + ROLLING_SUFFIX}
    atomic_write(root / "install.json", (json.dumps(settings, indent=2) + "\n").encode())


def curl(url, output=None, progress=False):
    command = ["curl", "-q", "--fail", "--silent", "--show-error", "--location",
               "--proto", "=https", "--proto-redir", "=https", "--retry", "2",
               "--connect-timeout", "15"]
    command += ["--speed-limit", "1024", "--speed-time", "120"] if progress else ["--max-time", "300"]
    command.append(url)
    if output is None:
        return subprocess.check_output(command)
    if progress and sys.stderr.isatty():
        command[command.index("--silent")] = "--progress-bar"
    subprocess.run([*command, "--output", str(output)], check=True)


def api(resource):
    return json.loads(curl(API + "/" + resource))


def get_release(tag):
    if tag:
        version(tag)
    release = api("releases/tags/" + tag if tag else "releases/latest")
    version(release["tag_name"])
    require(not release["draft"] and not release["prerelease"], "Choose a published stable release.")
    return release


def sha256(path):
    with path.open("rb") as handle:
        digest = hashlib.sha256()
        for block in iter(lambda: handle.read(1024 * 1024), b""):
            digest.update(block)
        return digest.hexdigest()


def binary_checksums(content):
    expected = {}
    for line in content.decode("ascii").splitlines():
        match = re.fullmatch(r"([0-9a-f]{64}) [ *]([a-zA-Z0-9][a-zA-Z0-9._-]*)", line)
        require(match and match[2] not in expected, "Invalid or duplicate binary checksum.")
        expected[match[2]] = match[1]
    return expected


def valid_payload(directory, expected, required):
    return (directory.is_dir() and not directory.is_symlink() and required <= expected.keys()
            and {path.name for path in directory.iterdir()} == expected.keys() | {"checksums.sha256"}
            and all((path := directory / name).is_file() and not path.is_symlink()
                    and os.access(path, os.X_OK) and sha256(path) == checksum
                    for name, checksum in expected.items()))


def stage_release(root, release, arch, require_usermgr):
    tag = release["tag_name"]
    asset_name = f"go-pugleaf-{tag}-linux-{arch}.tar.gz"
    assets = [asset for asset in release["assets"] if asset["name"] == asset_name]
    require(len(assets) == 1, f"Release {tag} has no unique {asset_name}")
    digest = assets[0].get("digest") or ""
    require(re.fullmatch(r"sha256:[a-f0-9]{64}", digest),
            f"Release {tag} has no SHA-256 archive digest.")
    releases = root / "releases"
    releases.mkdir(exist_ok=True)
    url = f"{GITHUB}/releases/download/{tag}/"
    destination = releases / tag
    required = SERVICES | ({"usermgr"} if require_usermgr else set())
    manifest_name = f"checksums-linux-{arch}.sha256"
    detached = next((asset for asset in release["assets"] if asset["name"] == manifest_name), None)
    if destination.exists() and detached and re.fullmatch(r"sha256:[a-f0-9]{64}", detached.get("digest") or ""):
        manifest = curl(url + manifest_name)
        require("sha256:" + hashlib.sha256(manifest).hexdigest() == detached["digest"],
                "Published binary checksum file failed verification.")
        require(valid_payload(destination, binary_checksums(manifest), required),
                f"Cached release is incomplete or modified. Move {destination} aside and run setup again.")
        print(f"Reusing verified release {tag}.", flush=True)
        return destination
    with tempfile.TemporaryDirectory(dir=releases, prefix=".stage-") as staging:
        target = Path(staging)
        archive = target / asset_name
        size = assets[0]["size"] / (1024 * 1024)
        print(f"Downloading {tag} for Linux {arch} ({size:.0f} MiB) ...", flush=True)
        curl(url + asset_name, archive, progress=True)
        require(sha256(archive) == digest.removeprefix("sha256:"), "Release archive checksum failed.")
        payload = target / "bin"
        payload.mkdir()
        with tarfile.open(archive, "r:gz") as bundle:
            seen = set()
            for entry in bundle:
                name = entry.name
                if name == "build" and entry.isdir():
                    continue
                require(name not in seen and entry.isfile(), f"Unexpected archive member {name!r}")
                seen.add(name)
                if name in {"README.md", "LICENSE"}:
                    continue
                basename = name.removeprefix("build/")
                require(name.startswith("build/") and NAME.fullmatch(basename),
                        f"Unexpected archive path {name!r}")
                path = payload / basename
                with bundle.extractfile(entry) as source, path.open("xb") as output:
                    shutil.copyfileobj(source, output)

        manifest = payload / "checksums.sha256"
        require(manifest.is_file(), "Release archive has no binary checksum manifest.")
        expected = binary_checksums(manifest.read_bytes())
        actual = {item.name for item in payload.iterdir()} - {"checksums.sha256"}
        require(actual == set(expected), "The binary checksum manifest does not match the archive.")
        require(required <= actual, f"{tag} is missing required tools: {', '.join(sorted(required - actual))}")
        for name, checksum in expected.items():
            path = payload / name
            require(sha256(path) == checksum, f"Binary checksum failed for {name}.")
            path.chmod(0o700)
        # Only publish after all checks. A failed earlier attempt may have left the same
        # immutable release staged. Compare its on-disk content before using it again.
        if destination.exists():
            require(valid_payload(destination, expected, required),
                    f"Existing release directory {destination} does not match the published archive.")
        else:
            os.replace(payload, destination)
            sync_dir(releases)
    print(f"Verified {len(expected)} release tools.", flush=True)
    return destination


def seed_files(tag, scratch):
    commit = api("commits/" + tag)["sha"]
    require(re.fullmatch(r"[0-9a-f]{40}", commit), "Unexpected release commit ID.")
    files = api("contents/active_files/isc?ref=" + commit)
    names = [item["name"] for item in files if re.fullmatch(r"active\.isc\.[0-9]+", item["name"])]
    require(names, "No ISC active snapshot in the release source.")
    active = max(names, key=lambda name: int(name.rsplit(".", 1)[1]))
    paths = [f"active_files/isc/{active}", "preload/newsgroups.descriptions"]
    results = []
    for name in paths:
        meta = api("contents/" + name + "?ref=" + commit)
        path = scratch / Path(name).name
        curl(f"{RAW}/{commit}/{name}", path)
        content = path.read_bytes()
        blob = hashlib.sha1(b"blob " + str(len(content)).encode() + b"\0" + content).hexdigest()
        require(blob == meta["sha"], f"Seed blob checksum failed for {name}.")
        results.append(path)
    return results


def help_text(binary):
    result = subprocess.run([binary, "-h"], stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                            text=True, check=True, timeout=15)
    return result.stdout


def expiry_capabilities(binary):
    expire = binary / "expire-news"
    if not expire.is_file():
        return "unverified", False
    try:
        text = help_text(expire)
    except (OSError, subprocess.SubprocessError):
        return "unverified", False
    flags = cli_flags(text)
    if "-trim-history" not in flags:
        return "unverified", False
    if "Trim history one day after article deletion" in text:
        trim = "delayed"
    elif "Remove deleted articles from the history index" in text:
        trim = "immediate"
    else:
        trim = "unverified"
    return trim, "-peer-cutoff" in flags


def cli_flags(text):
    return set(re.findall(r"^[ \t]+(-[a-z][a-z0-9-]*)(?=\s|$)", text, re.MULTILINE))


# Prompt and save whole minutes, MiB and seconds. Convert to server units only at launch.
MIB = 1 << 20
PURE_FIELDS = {
    # key: prompt, default, minimum, units per input for the signed 64-bit limit
    "id_minutes": ("Minutes to remember Message-IDs", 2, 1, 60_000_000_000),
    "article_mib": ("Incoming article limit in MiB (0 keeps the server default)", 0, 0, MIB),
    "max_ids": ("Maximum recent Message-IDs", 4_000_000, 1, 1),
    "max_articles": ("Maximum articles queued in total", 40_000, 1, 1),
    "max_mib": ("Total queued payload in MiB", 256, 1, MIB),
    "peer_articles": ("Maximum articles queued per peer", 10_000, 1, 1),
    "peer_mib": ("Queued payload per peer in MiB", 64, 1, MIB),
    "drain": ("Seconds to drain on shutdown (0 skips the wait)", 30, 0, 1_000_000_000),
}
PURE_DEFAULTS = {key: default for key, (_, default, _, _) in PURE_FIELDS.items()}
STREAM_FLAGS = {"-transit-takethis-window", "-transit-check-window", "-transit-window-bytes", "-transit-direct"}
STREAM_FIELDS = {
    # Prompt, suggested value after opt-in, maximum (feed.MaxTransitWindow or int64).
    "takes": ("TAKETHIS slots per connection", 500, 131072),
    "checks": ("CHECK slots per connection", 500, 131072),
    "bytes": ("Shared byte budget per connection (8 MiB = 8388608 bytes)", 8388608, 2**63 - 1),
}


def ask_number(prompt, default, minimum, maximum):
    while True:
        raw = answer(prompt, str(default))
        if re.fullmatch(r"[0-9]{1,19}", raw) and minimum <= int(raw) <= maximum:
            return int(raw)
        print(f"Enter a whole number from {minimum} to {maximum}.")


def pure_options(settings):
    values = settings.get("pure")
    require(isinstance(values, dict), "Missing Pure Transit settings.")
    for key, (_, _, minimum, unit) in PURE_FIELDS.items():
        value = values.get(key)
        require(type(value) is int and minimum <= value <= (2**63 - 1) // unit,
                f"Invalid Pure Transit setting {key}.")
    return values


def pure_prompt():
    print("Pure Transit relays peer traffic without storing articles. Reading and POST are disabled.")
    print("A restart loses the Message-ID window and any outstanding deliveries, even for accepted articles.")
    require(yes("Accept this risk and use Pure Transit?"), "Pure Transit declined.")
    print("Peer size limits still apply. Allow extra RAM for IDs, connections and delivery metadata.")
    try:
        memory = re.search(r"^MemAvailable:\s+(\d+)", Path("/proc/meminfo").read_text(), re.MULTILINE)
        if memory:
            print(f"The host currently reports {int(memory[1]) // 1024:,} MiB available.")
    except OSError:
        pass
    values = PURE_DEFAULTS.copy()
    for key, (prompt, default, minimum, unit) in PURE_FIELDS.items():
        if key == "max_ids":
            print("Defaults allow 4 million IDs, 40,000 articles / 256 MiB total,")
            print("10,000 articles / 64 MiB per peer and 30 seconds to drain on shutdown.")
            if yes("Use the default queue limits and drain time?", default=True):
                break
        values[key] = ask_number(prompt, default, minimum, (2**63 - 1) // unit)
    if values["article_mib"] > min(values["max_mib"], values["peer_mib"]):
        print(f"Warning: The {values['article_mib']} MiB incoming limit exceeds a queue limit "
              f"({values['max_mib']} MiB total, {values['peer_mib']} MiB per peer).")
        print("Large articles can be repeatedly deferred even with empty queues.")
        print("Allow room in both queues for a full article including its stored headers and body.")
    return values


def streaming_options(settings):
    # Absence means legacy batch delivery. Never silently discard a saved opt-in.
    if "streaming" not in settings:
        return None
    options = settings["streaming"]
    require(isinstance(options, dict) and type(options.get("direct")) is bool,
            "Invalid Pure Transit streaming settings.")
    for key, (_, _, maximum) in STREAM_FIELDS.items():
        value = options.get(key)
        require(type(value) is int and 1 <= value <= maximum, f"Invalid Pure Transit streaming setting {key}.")
    return options


def streaming_prompt(settings, flags):
    previous = streaming_options(settings)
    if not STREAM_FLAGS <= flags:
        require(not previous, "This server lacks the saved Pure Transit streaming options.")
        print("This server supports batch delivery only.")
        return
    print("Rolling delivery keeps sending as replies arrive on primary MODE STREAM connections.")
    if not yes("Enable rolling delivery instead of batches?", default=bool(previous)):
        settings.pop("streaming", None)
        return
    print("Each stage accepts 1 to 131072 slots. Both stages share the byte budget on each connection.")
    print("One larger article can travel alone. Global and per-peer queue limits still apply.")
    current = previous or {}
    values = {key: ask_number(prompt, current.get(key, default), 1, maximum)
              for key, (prompt, default, maximum) in STREAM_FIELDS.items()}
    print("Direct mode sends full articles, even duplicates. Use only if all primary streaming peers accept unsolicited TAKETHIS.")
    values["direct"] = yes("Skip CHECK on all primary streaming feeds?", default=current.get("direct", False))
    settings["streaming"] = values


def show_streaming(settings):
    options = streaming_options(settings)
    if options:
        checks = "skip CHECK" if options["direct"] else f"CHECK {options['checks']}"
        print(f"Rolling delivery per connection: TAKETHIS {options['takes']}, {checks}, {options['bytes']:,} bytes.")
    else:
        print("Batch delivery. Rolling delivery is off.")


def nntp_flags(binary):
    return cli_flags(help_text(binary / "pugleaf-nntp-server"))


def pure_flags(flags, settings=None):
    # Check the bundled server before asking for limits and again at launch or upgrade.
    values = PURE_DEFAULTS if settings is None else pure_options(settings)
    args = ["-pure-transit", "-feed=true", f"-transit-id-minutes={values['id_minutes']}",
            f"-transit-max-ids={values['max_ids']}", f"-transit-max-articles={values['max_articles']}",
            f"-transit-max-bytes={values['max_mib'] * MIB}", f"-transit-peer-articles={values['peer_articles']}",
            f"-transit-peer-bytes={values['peer_mib'] * MIB}", f"-transit-drain={values['drain']}s"]
    if values["article_mib"]:
        args.append(f"-maxartsize={values['article_mib'] * MIB}")
    stream = streaming_options(settings) if settings is not None else None
    if stream:
        args += [f"-transit-takethis-window={stream['takes']}", f"-transit-check-window={stream['checks']}",
                 f"-transit-window-bytes={stream['bytes']}"]
        if stream["direct"]:
            args.append("-transit-direct")
    missing = {arg.partition("=")[0] for arg in args} - flags
    require(not missing, f"This release lacks Pure Transit support. Missing {', '.join(sorted(missing))}.")
    return args


def drain_seconds(settings):
    return pure_options(settings)["drain"] if deployment_profile(settings) == PURE else 0


def check_transit_release(binary, settings, previous=None):
    flags = nntp_flags(binary)
    required = {"-disable-webserver-post-threads", "-readauth", "-history", "-feed"}
    require(required <= flags, f"Release NNTP is missing Transit options: {', '.join(sorted(required - flags))}.")
    trim, peer_cutoff = expiry_capabilities(binary)
    settings["transit_history_trim"] = trim
    settings["transit_peer_cutoff"] = peer_cutoff
    settings["transit_expiry_enabled"] = False
    if trim == "delayed" and peer_cutoff:
        if previous and previous.get("transit_history_trim") == "delayed" and previous.get("transit_peer_cutoff"):
            settings["transit_expiry_enabled"] = previous.get("transit_expiry_enabled", False)
        else:
            print("Expiry scans every active group. Some releases create databases even for empty groups.")
            print("With the full ISC catalog this can use about 100 GiB on v0.6.38. Leave expiry off if space is limited.")
            settings["transit_expiry_enabled"] = yes("Run article expiry with the peer intake cutoff every hour?")


def show_transit_retention(settings):
    print("The peer intake cutoff uses PeerArticleMaxAgeHours (168 on new Transit installs).")
    trim = settings.get("transit_history_trim")
    if trim == "immediate":
        print(f"{settings['version']} removes history immediately with -trim-history.")
    elif trim == "delayed":
        print(f"{settings['version']} advertises one-day delayed history trimming.")
    else:
        print(f"Delayed history trimming is unverified for {settings['version']}.")
    if trim == "delayed" and settings.get("transit_peer_cutoff"):
        if settings.get("transit_expiry_enabled"):
            print("Matched expiry runs hourly and retains Message-ID history for at least 24 hours after deletion.")
        else:
            print("Matched expiry is available. Automatic expiry is off.")
    else:
        print("Automatic expiry is off pending a release with matched sender-age expiry and delayed history trimming.")


def hostname_prompt():
    suggested = socket.getfqdn().lower().rstrip(".")
    if not valid_hostname(suggested):
        suggested = None
    print("Use the DNS name that clients will use for your server. A local install still needs this name.")
    while True:
        hostname = answer("NNTP hostname (for example news.example.org)", suggested).lower().rstrip(".")
        if not valid_hostname(hostname):
            print("Enter a fully qualified DNS hostname.")
            continue
        try:
            socket.getaddrinfo(hostname, None)
        except socket.gaierror:
            print(f"Cannot resolve {hostname}.")
        else:
            return hostname


def valid_hostname(hostname):
    return len(hostname) <= 253 and HOST.fullmatch(hostname) and hostname != "localhost.localdomain"


def pem_candidates(script, hostname):
    candidates = []
    for base in dict.fromkeys((script.parent.resolve(), Path.cwd())):
        for directory in (base, base / "keys", base.parent / "keys",
                          base / "keys" / hostname, base.parent / "keys" / hostname):
            cert, key = directory / "fullchain.pem", directory / "privkey.pem"
            combined = directory / "combined.pem"
            for pair in ((cert, key), (combined, combined)):
                if pair not in candidates and all(path.is_file() for path in pair):
                    candidates.append(pair)
    return candidates


def openssl(*args, data=None):
    result = subprocess.run(["openssl", *map(str, args)], input=data, stdin=None if data is not None else subprocess.DEVNULL,
                            stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=15)
    require(result.returncode == 0, f"OpenSSL {args[0]} verification failed.")
    return result.stdout


def validate_pem(cert, key, hostname):
    require(cert.is_file() and key.is_file(), "Both certificate and key must be readable files.")
    mode = key.stat().st_mode
    require(mode & (stat.S_IRWXO | stat.S_IWGRP) == 0,
            f"Restrict {key} to the owner or a trusted read-only group.")
    cert_pub = openssl("x509", "-in", cert, "-noout", "-pubkey")
    key_pub = openssl("pkey", "-passin", "pass:", "-in", key, "-pubout")
    require(cert_pub == key_pub, "Certificate and key do not match.")
    san = openssl("x509", "-in", cert, "-noout", "-ext", "subjectAltName")
    require(b"DNS:" in san, "Certificate needs a DNS subject alternative name.")
    openssl("verify", "-partial_chain", "-trusted", cert, "-purpose", "sslserver",
            "-verify_hostname", hostname, cert)
    expiry = openssl("x509", "-in", cert, "-noout", "-enddate").decode().strip()
    try:
        openssl("verify", "-purpose", "sslserver", "-verify_hostname", hostname, "-untrusted", cert, cert)
    except SetupError:
        print("The system trust store could not verify this chain. Clients will need its issuer or certificate.")
    return expiry.removeprefix("notAfter=")


def tls_prompt(script, hostname, previous):
    choices = pem_candidates(script, hostname)
    if previous:
        choices = list(dict.fromkeys([tuple(Path(path) for path in previous), *choices]))
    while True:
        print("TLS protects web sign-in and enables NNTP STARTTLS.")
        for index, (cert, key) in enumerate(choices, 1):
            print(f"  {index}) {cert}" + (f" + {key}" if cert != key else " (combined PEM)"))
        print("  m) Enter PEM paths manually")
        print("  n) Continue without TLS (suitable for a loopback-only web server)")
        selected = answer("Choose TLS certificates", "1" if choices else "n")
        if selected == "n":
            return [], ""
        if selected == "m":
            cert_input = answer("Path to fullchain.pem or combined.pem")
            if not cert_input:
                print("Enter a certificate path.")
                continue
            cert = Path(cert_input).expanduser().absolute()
            key = Path(answer("Path to privkey.pem (same path for a combined PEM)", cert_input)).expanduser().absolute()
        elif selected.isdecimal() and 1 <= int(selected) <= len(choices):
            cert, key = choices[int(selected) - 1]
        else:
            print("Choose a listed number, m, or n.")
            continue
        try:
            expiry = validate_pem(cert, key, hostname)
        except (SetupError, OSError, subprocess.TimeoutExpired) as exc:
            print(f"Cannot use that PEM configuration. {exc}")
            continue
        return [str(cert), str(key)], expiry


def bind_prompt(service):
    if not yes(f"Make {service} reachable on a public interface?"):
        return "127.0.0.1"
    while True:
        try:
            return str(ipaddress.ip_address(answer(f"{service} bind address", "0.0.0.0")))
        except ValueError:
            print("Enter a numeric IPv4 or IPv6 bind address.")


def check_http_policy(settings, insecure):
    if not settings["tls"] and not ipaddress.ip_address(settings["web_bind"]).is_loopback:
        require(insecure == "accept", f"Public web requires TLS or {OVERRIDE} accept.")
        print("The public web listener will send traffic, including login credentials, over HTTP.")
        require(yes("Confirm public HTTP access?"), "Public HTTP was declined.")


def choose_available_ports(settings):
    while True:
        try:
            check_ports(settings)
            return
        except PortUnavailable as exc:
            print(exc)
            if not yes(f"Choose a different port for {exc.service}?", default=True):
                raise
            while True:
                try:
                    settings[exc.service + "_port"] = port(answer("New port (1024–65535)"))
                    break
                except (argparse.ArgumentTypeError, ValueError):
                    print("Enter a port number from 1024 to 65535.")


def confirm_tls(settings, expiry):
    host = settings["hostname"]
    reader = deployment_profile(settings) == READER
    print(f"NNTP {settings['nntp_bind']}:{settings['nntp_port']} for {host}")
    if reader:
        print(f"Web {settings['web_bind']}:{settings['web_port']} for {host}")
    else:
        print(f"Web peer administration is on demand at 127.0.0.1:{settings['web_port']}.")
    if settings["tls"]:
        print(f"{'HTTPS and ' if reader else ''}NNTP STARTTLS will use {settings['tls'][0]} and {settings['tls'][1]}.")
        print(f"Certificate expires {expiry}.")
    else:
        print("TLS is disabled for both listeners.")
    require(yes("Confirm these TLS and listener settings?"), "Listener setup declined.")


def main_db(data):
    path = data / "cfg/pugleaf.sq3"
    require(path.is_file(), f"Missing configuration database {path}")
    return sqlite3.connect(path.as_uri() + "?mode=rw", uri=True, timeout=10)


def choose_provider(db, hostname):
    choices = list(db.execute(
        """SELECT id, name, host, port FROM providers
           WHERE ssl=1 AND port=563 AND (name LIKE 'pugleaf - %'
                OR (name='BlueWorldHosting Archive' AND host='archive.usenet.blueworldhosting.com'))
           ORDER BY priority, id"""
    ))
    choices = [item for item in choices if item[2].lower() != hostname]
    recent = [item for item in choices if item[1].startswith("pugleaf - ")]
    archive = next((item for item in choices if item[1] == "BlueWorldHosting Archive"), None)
    options = {}
    if recent:
        options["1"] = "Recent articles from a Pugleaf node (from around September 2025)"
    if archive:
        options["2"] = "Older articles from the BlueWorldHosting archive"
    options["3"] = "Set up without a pull provider. Add a provider or peers in the web admin later."
    choice = menu("Where should Pugleaf get articles?", options, next(iter(options)))
    if choice != "1":
        return archive if choice == "2" else None
    nodes = {str(i): f"{name} ({host}:{nntp_port}, TLS)" for i, (_, name, host, nntp_port) in enumerate(recent, 1)}
    print("Choose the node closest to you, or press Enter for the default.")
    return recent[int(menu("Pugleaf node", nodes, "1")) - 1]


def fetch_scope(provider, catalog):
    if not provider:
        return ""
    _, name, host, nntp_port = provider
    print(f"Selected {name} at {host}:{nntp_port} (TLS).")
    archive = name == "BlueWorldHosting Archive"
    if archive:
        print("Archive fetching may pull years of articles. Start with a narrow group selection.")
    if not yes("Fetch selected groups while Pugleaf is running?", default=not archive):
        return ""
    suggested = ",".join(sorted({"comp.lang.c", "news.software.readers"} & catalog))
    print("The fetcher checks these groups every five minutes, up to 100 articles per group per run.")
    while True:
        groups = answer("Group names or prefix patterns (comma-separated)", suggested)
        patterns = list(dict.fromkeys(value.strip() for value in groups.split(",")))
        if not all(re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9._+-]*\*?", item) for item in patterns):
            print("Enter group names or prefix patterns, such as comp.lang.c,news.software.*.")
            continue
        matches = set()
        for pattern in patterns:
            if pattern.endswith("*"):
                matches.update(fnmatch.filter(catalog, pattern))
            elif pattern in catalog:
                matches.add(pattern)
        if not matches:
            print("Those patterns match no seeded groups. Try comp.lang.c or news.software.*.")
            continue
        if yes(f"Schedule fetching for {len(matches)} matching groups?", default=True):
            return ",".join(patterns)
        if not yes("Choose a different group selection?", default=True):
            return ""


def create_admin(binary, data):
    while True:
        username = answer("Web administrator username", "admin")
        if re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9_.-]{1,49}", username):
            break
        print("Use 2–50 letters, numbers, dots, underscores or dashes, starting with a letter or number.")
    while True:
        email = answer("Web administrator email (required)")
        if re.fullmatch(r"[^@\s]+@[^@\s]+\.[^@\s]+", email):
            break
        print("Enter a valid email address, such as admin@example.org.")
    print("Choose a password of at least 12 characters and at most 72 bytes. Typing is hidden.")
    while True:
        result = subprocess.run([str(binary), "-data", str(data), "-create", "-username", username,
                                 "-email", email, "-admin"])
        if result.returncode == 0:
            return username
        with contextlib.closing(main_db(data)) as db:
            empty = db.execute("SELECT COUNT(*) FROM users").fetchone() == (0,)
        require(empty and yes("Administrator creation failed. Try again?", default=True),
                "Could not create the administrator. No installation was published.")


def configure_fresh(data, username, provider, settings):
    with contextlib.closing(main_db(data)) as db, db:
        db.execute("BEGIN IMMEDIATE")
        if username:
            admin = db.execute("""SELECT u.id FROM users u JOIN user_permissions p ON p.user_id=u.id
                                  WHERE u.username=? AND p.permission='admin'""", (username,)).fetchone()
            require(admin, "usermgr did not grant admin permission.")
        # Match the config writes used by the application and guard changes to release
        # provider defaults by matching the exact row selected during setup.
        require(db.execute("SELECT COUNT(*) FROM providers WHERE enabled<>0").fetchone() == (0,),
                "Unexpected pre-enabled providers in the fresh database.")
        changed = db.execute("UPDATE config SET value='false' WHERE key='registration_enabled'")
        require(changed.rowcount == 1, "Unrecognized registration configuration in this release.")
        db.execute("INSERT OR REPLACE INTO config(key, value) VALUES ('local_nntp_hostname', ?)", (settings["hostname"],))
        if deployment_profile(settings) == TRANSIT:
            changed = db.execute("UPDATE config SET value='168' WHERE key='PeerArticleMaxAgeHours'")
            require(changed.rowcount == 1, "This release has no recognized peer intake age setting.")
        if provider:
            changed = db.execute("""UPDATE providers SET enabled=1, posting=0
                                    WHERE id=? AND name=? AND host=? AND port=? AND ssl=1""", provider)
            require(changed.rowcount == 1, "The selected provider changed during setup.")


def run_setup_step(root, label, command, detached=False):
    path = root / "setup.log"
    with path.open("ab") as log:
        log.write((f"\n--- {label} ---\n").encode())
        log.flush()
        result = subprocess.run(command, stdout=log, stderr=log, start_new_session=detached)
    if result.returncode:
        with path.open(errors="replace") as log:
            print("".join(deque(log, maxlen=20)), file=sys.stderr, end="")
        raise SetupError(f"{label} failed. Full log: {path}")


def boot_data(root, settings, binary, scratch):
    print("Downloading the ISC group catalog and descriptions for this release ...", flush=True)
    active, desc = seed_files(settings["version"], scratch)
    data = scratch / "data"
    print(f"Preparing the news catalog. Follow database logs in {root / 'setup.log'}.", flush=True)
    run_setup_step(root, "ISC catalog import", [str(binary / "webserver"), "-data", str(data),
                   "-import-active", str(active), "-update-newsgroups-descriptions-file", str(desc),
                   "-update-newsgroups-descriptions-import-create-newsgroups=false"])
    expected = {parts[0] for line in active.read_text(errors="replace").splitlines()
                if len(parts := line.split()) >= 4}
    descriptions = {line.split("\t", 1)[0].strip() for line in desc.read_text(errors="replace").splitlines()
                    if "\t" in line}
    with contextlib.closing(main_db(data)) as db:
        counts = db.execute("SELECT count(*), sum(description<>'') FROM newsgroups").fetchone()
        require(counts[0] == len(expected) and counts[1] >= len(expected & descriptions),
                "The ISC import did not populate all expected group records and descriptions.")
        print(f"Catalog ready: {counts[0]} newsgroups and {counts[1]} descriptions.")
        if deployment_profile(settings) == READER:
            print("3. Choose a news source")
            provider = choose_provider(db, settings["hostname"])
        else:
            provider = None
    settings["provider"] = provider[1] if provider else ""
    settings["groups"] = fetch_scope(provider, expected)
    username = None
    if deployment_profile(settings) == READER:
        print("4. Create the web administrator")
        username = create_admin(binary / "usermgr", data)
    configure_fresh(data, username, provider, settings)
    if username:
        print(f"Administrator {username} created. Public registration is closed.")
    return data


def web_command(root, settings):
    binary = root / "releases" / settings["version"]
    web = [str(binary / "webserver"), "-data", settings["data"], "-webhost", settings["web_bind"],
           "-webport", str(settings["web_port"]), "-no-cronjobs"]
    if settings["tls"]:
        cert, key = settings["tls"]
        web += ["-webssl", "-websslcert", cert, "-websslkey", key]
    return web


def commands(root, settings):
    binary = root / "releases" / settings["version"]
    base = ["-data", settings["data"]]
    nntp = [str(binary / "pugleaf-nntp-server"), *base, "-nntpbind", settings["nntp_bind"],
            "-nntptcpport", str(settings["nntp_port"]), "-plaintextauth", "refuse"]
    if settings["tls"]:
        cert, key = settings["tls"]
        nntp += ["-nntpcertfile", cert, "-nntpkeyfile", key]
    if settings["nntps_port"]:
        nntp += ["-nntptlsport", str(settings["nntps_port"])]
    if deployment_profile(settings) == PURE:
        return [("nntp", nntp + pure_flags(nntp_flags(binary), settings))], None
    if deployment_profile(settings) == TRANSIT:
        nntp += ["-disable-webserver-post-threads", "-readauth", "-history=true", "-feed=true"]
        periodic = None
        if settings.get("transit_expiry_enabled"):
            if expiry_capabilities(binary) == ("delayed", True):
                periodic = ([str(binary / "expire-news"), *base, "-group", "$all", "-peer-cutoff", "-force",
                             "-trim-history"], 3600)
            else:
                print("Automatic expiry is off. The installed binary lacks matched expiry or delayed trimming.")
        return [("nntp", nntp)], periodic
    periodic = None
    if settings["groups"]:
        periodic = ([str(binary / "pugleaf-fetcher"), *base, "-provider", settings["provider"],
                     "-group", settings["groups"], "-max-batch", "100"], 300)
    return [("web", web_command(root, settings)), ("nntp", nntp)], periodic


def listeners(settings):
    if deployment_profile(settings) == READER:
        yield settings["web_bind"], settings["web_port"], "web"
    yield settings["nntp_bind"], settings["nntp_port"], "nntp"
    if settings["nntps_port"]:
        yield settings["nntp_bind"], settings["nntps_port"], "nntps"


def check_ports(settings, only=None):
    held = []
    try:
        for host, number, service in listeners(settings):
            if only is not None and service != only:
                continue
            sock = socket.socket(socket.AF_INET6 if ":" in host else socket.AF_INET)
            held.append(sock)
            try:
                sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
                sock.bind((host, number))
                sock.listen(1)
            except OSError as exc:
                raise PortUnavailable(service, f"Cannot bind {service} to {host}:{number}. {exc}") from exc
    finally:
        for sock in held:
            sock.close()


def readiness(settings, service):
    host, number, _ = next(item for item in listeners(settings) if item[2] == service)
    address = {"0.0.0.0": "127.0.0.1", "::": "::1"}.get(host, host)
    with contextlib.ExitStack() as stack:
        conn = stack.enter_context(socket.create_connection((address, number), timeout=2))
        if service == "nntps" or (service == "web" and settings["tls"]):
            ctx = ssl.create_default_context(cafile=settings["tls"][0])
            ctx.verify_flags |= ssl.VERIFY_X509_PARTIAL_CHAIN
            conn = stack.enter_context(ctx.wrap_socket(conn, server_hostname=settings["hostname"]))
        if service == "web":
            return True
        with conn.makefile("rb") as response:
            reply = response.readline(1024)
        if reply[:3] not in (b"200", b"201"):
            return False
        if service == "nntp" and settings["tls"]:
            conn.sendall(b"STARTTLS\r\n")
            with conn.makefile("rb") as response:
                if response.readline(1024)[:3] != b"382":
                    return False
            ctx = ssl.create_default_context(cafile=settings["tls"][0])
            ctx.verify_flags |= ssl.VERIFY_X509_PARTIAL_CHAIN
            stack.enter_context(ctx.wrap_socket(conn, server_hostname=settings["hostname"]))
        return True


def wait_ready(settings, service, processes, output):
    next_report = time.monotonic() + 60
    while True:
        for process in processes:
            if process.poll() is not None:
                message = f"{Path(process.args[0]).name} exited with status {process.returncode} while waiting for {service}."
                output.write((message + "\n").encode())
                raise SetupError(message)
        try:
            if readiness(settings, service):
                return
            reason = "unexpected NNTP greeting or STARTTLS response"
        except ssl.SSLCertVerificationError as exc:
            message = (f"{service} certificate verification failed for {settings['hostname']}: {exc.verify_message}. "
                       "Check the certificate and hostname, then restart Pugleaf.")
            output.write((message + "\n").encode())
            raise CertificateError(message) from exc
        except OSError as exc:
            reason = str(exc)
        if time.monotonic() >= next_report:
            message = f"Still waiting for {service}: {reason}"
            output.write((message + "\n").encode())
            print(message, file=sys.stderr, flush=True)
            next_report = time.monotonic() + 60
        time.sleep(0.3)


def notify_ready():
    address = os.environ.get("NOTIFY_SOCKET")
    if address:
        if address.startswith("@"):
            address = "\0" + address[1:]
        with socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM) as bus:
            bus.sendto(b"READY=1\nSTATUS=Pugleaf listeners are ready", address)


def stop(processes, drain=0):
    running = [p for p in processes if p.poll() is None]
    for process in running:
        process.terminate()
    deadline = time.monotonic() + 65 + drain
    for process in running:
        try:
            process.wait(timeout=max(0, deadline - time.monotonic()))
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait()


def run_services(root, settings):
    services, periodic = commands(root, settings)
    check_ports(settings)
    print(f"Starting Pugleaf. Follow logs in {root / 'service.log'}", flush=True)
    with (root / "service.log").open("ab", buffering=0) as output:
        processes = []
        running_task = None
        try:
            for name, command in services:
                process = subprocess.Popen(command, cwd=root, stdout=output, stderr=output, start_new_session=True)
                processes.append(process)
                wait_ready(settings, name, processes, output)
            if settings["nntps_port"]:
                wait_ready(settings, "nntps", processes, output)
            notify_ready()
            print("Pugleaf is ready.", flush=True)
            next_run = time.monotonic()
            while all(process.poll() is None for process in processes):
                if periodic and time.monotonic() >= next_run and (
                        running_task is None or running_task.poll() is not None):
                    command, interval = periodic
                    running_task = subprocess.Popen(command, cwd=root, stdout=output, stderr=output, start_new_session=True)
                    next_run = time.monotonic() + interval
                time.sleep(0.5)
            raise SetupError("A Pugleaf listener exited. See service.log.")
        finally:
            if running_task is not None:
                processes.append(running_task)
            stop(processes, drain_seconds(settings))


def systemd_usable():
    return shutil.which("systemctl") and subprocess.run(
        ["systemctl", "--user", "show-environment"], stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL, timeout=10).returncode == 0


def systemctl(*args, check=True, timeout=110):
    return subprocess.run(["systemctl", "--user", *args], check=check, timeout=timeout,
                          stdout=subprocess.DEVNULL if not check else None,
                          stderr=subprocess.DEVNULL if not check else None)


def install_service(root, settings):
    config = Path(os.environ.get("XDG_CONFIG_HOME") or Path.home() / ".config")
    units = config / "systemd/user"
    units.mkdir(parents=True, exist_ok=True)
    quoted = json.dumps(str(root / "setup.sh").replace("%", "%%"), ensure_ascii=False)
    home = json.dumps(f"HOME={Path.home()}".replace("%", "%%"), ensure_ascii=False)
    unit = f"""[Unit]
Description=Go-Pugleaf NNTP and web
[Service]
Type=notify
NotifyAccess=main
TimeoutStartSec=infinity
ExecStart=:{quoted} --run
Environment={home}
Restart=on-failure
RestartPreventExitStatus=78
SuccessExitStatus=130
KillMode=mixed
TimeoutStopSec={75 + drain_seconds(settings)}
[Install]
WantedBy=default.target
"""
    atomic_write(units / UNIT, unit.encode())
    systemctl("daemon-reload")
    systemctl("enable", "--now", "--no-block", UNIT)


def show_linger():
    if not shutil.which("loginctl"):
        return
    try:
        result = subprocess.run(["loginctl", "show-user", str(os.getuid()), "-p", "Linger", "--value"],
                                capture_output=True, text=True, timeout=10)
    except (OSError, subprocess.SubprocessError):
        return
    if result.returncode == 0 and result.stdout.strip() == "no":
        print("User lingering is off. Services stop after logout and start at the next login.")
        print("To keep services running after logout and start them at boot, run loginctl enable-linger for your account.")


def active_writers(data):
    for process in Path("/proc").iterdir():
        if not process.name.isdecimal():
            continue
        try:
            if process.stat().st_uid != os.getuid():
                continue
            args = (process / "cmdline").read_bytes().split(b"\0")[:-1]
            if not args:
                continue
            command = Path(os.fsdecode(args[0])).name
            if command not in SERVICES | {"post-queue", "expire-news", "mbox-importer", "rslight-importer",
                                           "history-rebuild", "recover-db", "nntp-transfer", "usermgr",
                                           "import-flat-files", "fix-references", "fix-thread-activity"}:
                continue
            args = [os.fsdecode(value) for value in args[1:]]
            directory = "./data"
            flags = ("-data", "--data", "-db", "--db") if command == "recover-db" else ("-data", "--data")
            for index, arg in enumerate(args):
                if arg in flags and index + 1 < len(args):
                    directory = args[index + 1]
                elif "=" in arg and arg.split("=", 1)[0] in flags:
                    directory = arg.split("=", 1)[1]
            if ((process / "cwd").resolve(strict=True) / directory).resolve() == data:
                yield f"{command} (PID {process.name})"
        except (FileNotFoundError, PermissionError, ProcessLookupError):
            continue


def require_no_writers(data):
    writers = list(active_writers(data))
    require(not writers, f"Stop the active data writers first: {', '.join(writers)}")


def backup_ignores(path, names, data):
    if Path(path) != data:
        return []
    return [name for name in names if name.startswith(".pugleaf-rollback-")]


def backup_size(data):
    size = 0
    for folder, directories, files in os.walk(data):
        excluded = set(backup_ignores(folder, directories + files, data))
        directories[:] = [name for name in directories if name not in excluded]
        for name in directories + [name for name in files if name not in excluded]:
            path = Path(folder) / name
            require(not path.is_symlink(), f"Move the symlink {path} out of the data directory before backing up.")
            if path.is_file():
                size += path.stat().st_size
    return size


def snapshot(root, data, tag):
    backups = root / "backups"
    require(not backups.resolve().is_relative_to(data), "Keep the backup directory outside the data directory.")
    backups.mkdir(exist_ok=True)
    size = backup_size(data)
    require(shutil.disk_usage(backups).free > size + 16 * 1024 * 1024,
            f"Not enough space in {backups} for a consistent {size}-byte data backup.")
    stamp = datetime.datetime.now(datetime.timezone.utc).strftime("%Y%m%dT%H%M%S.%fZ")
    backup = backups / f"{tag}-{stamp}"
    with tempfile.TemporaryDirectory(dir=backups, prefix=".stage-") as scratch:
        pending = Path(scratch) / "backup"
        pending.mkdir()
        shutil.copytree(data, pending / "data", ignore=lambda path, names: backup_ignores(path, names, data))
        shutil.copy2(root / "install.json", pending / "install.json")
        os.rename(pending, backup)
        sync_dir(backups)
    print(f"Pre-upgrade backup: {backup}", flush=True)
    return backup


def move_entries(source, dest, exclude=()):
    for path in source.iterdir():
        if path.name in exclude:
            continue
        target = dest / path.name
        require(not os.path.lexists(target), f"Cannot publish {path.name}. {target} already exists.")
        path.rename(target)
    sync_dir(source)
    sync_dir(dest)


def complete_fresh(root, settings):
    data = Path(settings["data"])
    staging = Path(settings["pending_data"])
    if not staging.is_dir() and not (data / "cfg/pugleaf.sq3").is_file():
        require(not data.exists() or (data.is_dir() and not any(data.iterdir())),
                f"The staged database is missing and {data} is in use. Inspect the data directory before retrying.")
        (root / "install.json").unlink()
        sync_dir(root)
        print("The interrupted setup had no staged data to recover. Starting a fresh setup.")
        return None
    if staging.is_dir():
        data.mkdir(parents=True, exist_ok=True)
        if staging.parent.parent != data:
            # A manifest written by an older installer staged beside the data directory.
            copied = Path(tempfile.mkdtemp(dir=data, prefix=".pugleaf-setup-")) / "data"
            shutil.copytree(staging, copied)
            settings["pending_data"] = str(copied)
            save_state(root, settings)
            staging = copied
        move_entries(staging, data)
    require((data / "cfg/pugleaf.sq3").is_file(), "The pending install has no completed database.")
    settings.pop("pending_data")
    save_state(root, settings)
    if staging.parent.parent == data and staging.parent.name.startswith(".pugleaf-setup-"):
        shutil.rmtree(staging.parent, ignore_errors=True)
    return settings


def install_fresh(root, script, release, arch, args):
    data = (args.data_dir or root / "data").expanduser().resolve()
    if data.is_dir() and any(data.glob(".pugleaf-setup-*")):
        raise SetupError(f"Found unfinished setup files in {data}. Inspect .pugleaf-setup-* and move any "
                         "abandoned staging directories aside before retrying, or choose another empty directory.")
    require(not data.exists() or (data.is_dir() and not any(data.iterdir())),
            f"Data directory {data} is in use. Choose an empty directory.")
    require(not data.is_relative_to(root / "releases") and not data.is_relative_to((root / "backups").resolve()),
            "The data directory needs its own location.")
    print(f"\nGo-Pugleaf setup · {release['tag_name']}")
    print(f"Data directory: {data}")
    print("Press Enter to use the answer in brackets. Press Ctrl+C to cancel.")
    profile = {"1": READER, "2": TRANSIT, "3": PURE}[menu("Deployment profile", {
        "1": "Reader: web interface, NNTP reading and optional article fetching",
        "2": "Transit: standalone NNTP for peer feeds with disk storage",
        "3": "Pure Transit: RAM-only relay for peers (requires a supporting release)",
    }, "1")]
    settings = {"version": release["tag_name"], "data": str(data), "profile": profile,
                "nntp_port": args.nntp_port or 1119, "web_port": args.web_port or 11980,
                "nntps_port": args.nntps_port or 0}
    binary = None
    if profile == PURE:
        binary = stage_release(root, release, arch, require_usermgr=True)
        flags = nntp_flags(binary)
        pure_flags(flags)
        settings["pure"] = pure_prompt()
        streaming_prompt(settings, flags)
        pure_flags(flags, settings)
    print("1. Name your server")
    settings["hostname"] = hostname_prompt()
    print("2. Choose how clients connect")
    settings["tls"], expiry = tls_prompt(script, settings["hostname"], [])
    require(settings["tls"] or not settings["nntps_port"], "--nntps-port requires certificates.")
    settings["nntp_bind"] = bind_prompt("NNTP")
    settings["web_bind"] = "127.0.0.1"
    if profile == READER:
        settings["web_bind"] = bind_prompt("the web server")
        if (not settings["tls"] and not ipaddress.ip_address(settings["web_bind"]).is_loopback
                and args.public_http != "accept"):
            print("Public web access requires TLS. You can finish this setup using a local web listener.")
            if yes("Use a loopback web listener and continue?", default=True):
                settings["web_bind"] = "127.0.0.1"
        check_http_policy(settings, args.public_http)
    choose_available_ports(settings)
    confirm_tls(settings, expiry)
    data.mkdir(parents=True, exist_ok=True)
    if binary is None:
        binary = stage_release(root, release, arch, require_usermgr=True)
    if profile == TRANSIT:
        check_transit_release(binary, settings)
    scratch = Path(tempfile.mkdtemp(dir=data, prefix=".pugleaf-setup-"))
    try:
        staged = boot_data(root, settings, binary, scratch)
        atomic_write(root / "setup.sh", script.read_bytes(), 0o700)
        settings["pending_data"] = str(staged)
        save_state(root, settings)
    except BaseException:
        # If the atomic write already published this path, recovery owns it.
        if (read_state(root) or {}).get("pending_data") != str(scratch / "data"):
            shutil.rmtree(scratch, ignore_errors=True)
        raise
    return complete_fresh(root, settings)


@contextlib.contextmanager
def defer_interrupts(message):
    received = []

    def remember(number, _frame):
        if not received:
            print(message, file=sys.stderr, flush=True)
        received.append(number)

    signals = (signal.SIGINT, signal.SIGTERM, signal.SIGHUP)
    previous = {number: signal.signal(number, remember) for number in signals}
    try:
        yield received
    finally:
        for number, handler in previous.items():
            signal.signal(number, handler)


def restore_running_service(stop_settled, stop_timeout):
    with defer_interrupts("Finishing recovery of the previous service."):
        if not stop_settled:
            try:
                systemctl("stop", UNIT, check=False, timeout=stop_timeout)
            except (OSError, subprocess.SubprocessError):
                print("The stop did not settle. Requesting the previous service again.", file=sys.stderr)
        # Replace any outstanding stop job. The launcher waits for install.lock.
        try:
            systemctl("start", "--job-mode=replace", "--no-block", UNIT)
        except (OSError, subprocess.SubprocessError) as exc:
            print(f"Could not restart the previous service. Run setup.sh --start. {exc}", file=sys.stderr)


def upgrade(root, script, settings, release, arch, args):
    target = release["tag_name"]
    require(not any((args.data_dir, args.nntp_port, args.web_port, args.nntps_port)),
            "Data directory and port options are for a fresh install.")
    was_running = systemd_usable() and systemctl("is-active", "--quiet", UNIT, check=False).returncode == 0
    require(was_running or not runtime_active(root),
            f"Stop a starting service with systemctl --user stop {UNIT} or a foreground instance with Ctrl+C, "
            "then rerun setup.")
    data = Path(settings["data"])
    new = {**settings, "version": target, "profile": deployment_profile(settings)}
    new["tls"], expiry = tls_prompt(script, settings["hostname"], settings["tls"])
    require(new["tls"] or not new["nntps_port"], "This installation has an implicit TLS listener.")
    if new["profile"] == READER:
        check_http_policy(new, args.public_http)
    confirm_tls(new, expiry)
    if new["profile"] == PURE:
        print("Restarting Pure Transit loses recent IDs and any deliveries left after draining.")
    print(f"Before migrating {data}, setup will copy it to {root / 'backups'}.")
    require(yes("All unmanaged imports and maintenance writers must be stopped. Continue with the upgrade?"),
            "Upgrade declined.")
    # A relay can be upgraded before the first peer-console administrator exists.
    binary = stage_release(root, release, arch, require_usermgr=new["profile"] == PURE)
    if new["profile"] == TRANSIT:
        check_transit_release(binary, new, settings)
    elif new["profile"] == PURE:
        pure_flags(nntp_flags(binary), new)
    stop_timeout = 110 + drain_seconds(settings)
    backup = None
    migration_started = False
    stop_settled = False
    try:
        if was_running:
            systemctl("stop", UNIT, timeout=stop_timeout)
            stop_settled = True
        with lock(root / "runtime.lock"):
            require_no_writers(data)
            backup = snapshot(root, data, settings["version"])
            with tempfile.TemporaryDirectory(dir=root) as scratch:
                require_no_writers(data)
                recovery = {**settings, "upgrade_backup": str(backup), "upgrade_target": target}
                atomic_write(root / "setup.sh", script.read_bytes(), 0o700)
                save_state(root, recovery)
                with defer_interrupts("Migration is in progress. Waiting for the database to finish safely.") as interrupted:
                    require_no_writers(data)
                    if interrupted:
                        raise KeyboardInterrupt
                    migration_started = True
                    print(f"Checking and migrating the database. Follow logs in {root / 'setup.log'}.", flush=True)
                    run_setup_step(root, "Database upgrade", [str(binary / "webserver"), "-data", str(data),
                                   "-write-active-file", str(Path(scratch) / "active")], detached=True)
                    with contextlib.closing(main_db(data)) as db:
                        require(db.execute("PRAGMA quick_check").fetchone() == ("ok",),
                                "The migrated config database failed its quick check.")
                    save_state(root, new)
    except (SetupError, OSError, sqlite3.Error, subprocess.SubprocessError, KeyboardInterrupt):
        if backup:
            print(f"Upgrade did not finish. Backup and previous install manifest: {backup}", file=sys.stderr)
        if not migration_started:
            if (read_state(root) or {}).get("upgrade_target") == target:
                save_state(root, settings)
            if was_running:
                restore_running_service(stop_settled, stop_timeout)
        elif (read_state(root) or {}).get("upgrade_target") == target:
            print("Use setup.sh --rollback to restore the previous installation.", file=sys.stderr)
        raise
    if interrupted:
        print(f"Upgrade to {target} finished safely. Run setup.sh --start to start the services.")
        raise KeyboardInterrupt
    return new


def restore_backup(root, settings):
    backup = Path(settings["upgrade_backup"])
    data = Path(settings["data"])
    require(not backup.is_symlink() and backup.resolve().parent == (root / "backups").resolve(),
            "The recorded backup is outside the installation's backup directory.")
    previous = read_state(backup)
    check_install_ready(previous)
    require(previous["data"] == settings["data"] and previous["version"] == settings["version"],
            "The backup manifest does not match the installation being recovered.")
    require((backup / "data/cfg/pugleaf.sq3").is_file(), "The backup is missing its configuration database.")
    version(previous["version"])
    require((root / "releases" / previous["version"] / "pugleaf-nntp-server").is_file(),
            "The previous release is missing. Restore its binaries before rolling back.")
    require(sys.stdin.isatty() and yes(f"Restore {previous['version']} from {backup}? The interrupted data will be kept"),
            "Rollback declined.")
    with lock(root / "runtime.lock"):
        require_no_writers(data)
        if "rollback_stage" not in settings:
            size = backup_size(backup / "data")
            require(shutil.disk_usage(data).free > size + 16 * 1024 * 1024,
                    f"Not enough space in {data} for the {size}-byte restore.")
            stage = Path(tempfile.mkdtemp(dir=data, prefix=".pugleaf-rollback-"))
            try:
                print(f"Preparing rollback from {backup} ...", flush=True)
                shutil.copytree(backup / "data", stage / "saved")
                (stage / "interrupted-data").mkdir()
                settings.update(rollback_stage=str(stage), rollback_phase="park")
                save_state(root, settings)
            except BaseException:
                if (read_state(root) or {}).get("rollback_stage") != str(stage):
                    shutil.rmtree(stage, ignore_errors=True)
                raise
        stage = Path(settings["rollback_stage"])
        require(stage.parent == data and stage.name.startswith(".pugleaf-rollback-") and not stage.is_symlink(),
                "Invalid rollback staging directory.")
        saved, interrupted_data = stage / "saved", stage / "interrupted-data"
        require(saved.is_dir() and interrupted_data.is_dir(), "The rollback staging directory is incomplete.")
        require_no_writers(data)
        if settings["rollback_phase"] == "park":
            move_entries(data, interrupted_data, backup_ignores(data, (p.name for p in data.iterdir()), data))
            settings["rollback_phase"] = "restore"
            save_state(root, settings)
        require(settings["rollback_phase"] == "restore", "Invalid rollback phase.")
        move_entries(saved, data)
        with contextlib.closing(main_db(data)) as db:
            require(db.execute("PRAGMA quick_check").fetchone() == ("ok",),
                    "The restored configuration database failed its quick check.")
        save_state(root, previous)
    print(f"Restored {previous['version']}. Interrupted data is in {interrupted_data}.")
    print("Run setup.sh --start to start the restored services.")


def read_state(root):
    path = root / "install.json"
    if path.is_file():
        settings = json.loads(path.read_bytes())
        tag = settings["version"]
        if tag.endswith(ROLLING_SUFFIX):
            require("streaming" in settings and deployment_profile(settings) == PURE,
                    "Missing rolling delivery settings. Restore install.json from backup.")
            streaming_options(settings)
            settings["version"] = tag[:-len(ROLLING_SUFFIX)]
        version(settings["version"])
        return settings
    return None


def runtime_active(root):
    try:
        with lock(root / "runtime.lock"):
            return False
    except SetupError:
        return True


def check_install_ready(settings):
    require(settings, "Pugleaf is not installed for this user. Run setup.sh to begin.")
    require("upgrade_target" not in settings,
            f"An incomplete upgrade needs recovery. Run setup.sh --rollback. Backup: {settings.get('upgrade_backup')}")
    require("pending_data" not in settings, "Setup is incomplete. Rerun setup.sh to finish it.")
    deployment_profile(settings)


def web_connection_info(settings, path="/login", label="Web sign-in"):
    web_host = settings["hostname"]
    is_local = ipaddress.ip_address(settings["web_bind"]).is_loopback
    protocol = "https" if settings["tls"] else "http"
    if protocol == "http" and is_local:
        web_host = settings["web_bind"]
        if ":" in web_host:
            web_host = f"[{web_host}]"
    print(f"{label}: {protocol}://{web_host}:{settings['web_port']}{path}")
    if is_local and os.environ.get("SSH_CONNECTION"):
        forward = shlex.quote(f"{settings['web_port']}:{settings['web_bind']}:{settings['web_port']}")
        print(f"The web listener is local to this server. Add -L {forward} to your SSH connection to reach it.")
        if settings["tls"]:
            print(f"Resolve {web_host} to 127.0.0.1 on your client while using this tunnel so the certificate matches.")


def connection_info(root, settings):
    if deployment_profile(settings) == READER:
        web_connection_info(settings)
    else:
        command = shlex.join([str(root / "setup.sh"), "--configure-peers"])
        print(f"To add peers, stop the instance and run {command}.")
        if deployment_profile(settings) == PURE:
            p = pure_options(settings)
            limit = f"{p['article_mib']} MiB" if p["article_mib"] else "server default"
            print("Pure Transit runs NNTP peer feeds only. Reading, POST and expiry are off.")
            print("A restart loses recent IDs and any deliveries left in RAM.")
            print(f"Message-IDs: {p['id_minutes']} min, up to {p['max_ids']:,} IDs. Article limit: {limit}.")
            print(f"Queue: {p['max_articles']:,} articles / {p['max_mib']} MiB total, "
                  f"{p['peer_articles']:,} articles / {p['peer_mib']} MiB per peer. Drain: {p['drain']}s.")
            show_streaming(settings)
            print("To change delivery, stop the relay and run setup.sh --configure-streaming.")
        else:
            print("Transit starts NNTP with authenticated reader commands, persistent history and outbound feeding.")
            show_transit_retention(settings)
    print(f"NNTP: {settings['hostname']}:{settings['nntp_port']} (bind {settings['nntp_bind']})")


def configure_streaming(root, script):
    require(root.is_dir(), "Pugleaf is not installed for this user.")
    with lock(root / "install.lock"), lock(root / "runtime.lock"):
        settings = read_state(root)
        check_install_ready(settings)
        require(deployment_profile(settings) == PURE, "Rolling delivery requires a Pure Transit installation.")
        flags = nntp_flags(root / "releases" / settings["version"])
        require(STREAM_FLAGS <= flags, "Update the server to configure rolling delivery.")
        streaming_prompt(settings, flags)
        pure_flags(flags, settings)
        show_streaming(settings)
        if yes("Save these delivery settings?"):
            # A pre-streaming installed launcher would ignore the new options.
            atomic_write(root / "setup.sh", script.read_bytes(), 0o700)
            save_state(root, settings)
            print("Delivery settings saved. Run setup.sh --start to start the relay.")


def setup_peers(root, web_port):
    require(root.is_dir(), "Pugleaf is not installed for this user. Run setup.sh to begin.")
    with contextlib.ExitStack() as maintenance:
        with lock(root / "install.lock"):
            settings = read_state(root)
            check_install_ready(settings)
            require(deployment_profile(settings) != READER, "Use the Reader web interface at /admin/peers.")
            try:
                maintenance.enter_context(lock(root / "runtime.lock"))
            except SetupError as exc:
                raise SetupError("Stop Transit before opening the peer console.") from exc
        data = Path(settings["data"])
        writers = list(active_writers(data))
        require(not writers, f"Stop the active data writers first: {', '.join(writers)}")
        console = {**settings, "profile": READER, "web_bind": "127.0.0.1",
                   "web_port": web_port or settings["web_port"]}
        check_ports(console, only="web")
        with contextlib.closing(main_db(data)) as db:
            admin = db.execute("SELECT 1 FROM user_permissions WHERE permission='admin' LIMIT 1").fetchone()
        if not admin:
            require(sys.stdin.isatty(), "Open the peer console in a terminal to create the first administrator.")
            usermgr = root / "releases" / settings["version"] / "usermgr"
            require(usermgr.is_file(), "This release lacks usermgr. Update to create a peer administrator.")
            print("Create a web administrator for peer configuration. Public registration stays closed.")
            create_admin(usermgr, data)
        log = root / "peer-console.log"
        with log.open("ab", buffering=0) as output:
            command = [*web_command(root, console), "-feed=false"]
            if deployment_profile(settings) == PURE:
                command.append("-history=false")
            process = subprocess.Popen(command, cwd=root,
                                       stdout=output, stderr=output, start_new_session=True)
            try:
                wait_ready(console, "web", [process], output)
                web_connection_info(console, "/admin/peers", "Peer console")
                print("Press Ctrl+C to close the console, then start Transit to use the configured peers.", flush=True)
                require(process.wait() == 0, f"Peer console ended with an error. See {log}.")
            finally:
                stop([process])


def service_request(root, start):
    # Runtime exclusivity is also held by stopped-instance maintenance.
    # Take the installation lock before interpreting it or reading state.
    if not root.is_dir():
        if start:
            check_install_ready(None)
        show_status(root, None)
        return
    with contextlib.ExitStack() as locks:
        try:
            locks.enter_context(lock(root / "install.lock"))
        except SetupError as exc:
            message = "Setup or maintenance in progress. Try again when it finishes."
            if start:
                raise SetupError(message) from exc
            print(message)
            return
        settings = read_state(root)
        if start:
            start_installation(root, settings)
        else:
            show_status(root, settings)


def show_status(root, settings):
    if not settings:
        print("Pugleaf is not installed. Run setup.sh to begin.")
        return
    profile = deployment_profile(settings)
    print(f"Go-Pugleaf {settings['version']} · {profile.replace('-', ' ').title()} · {settings['data']}")
    if "upgrade_target" in settings:
        print(f"Upgrade to {settings['upgrade_target']} needs recovery. Backup: {settings['upgrade_backup']}")
        print("Run setup.sh --rollback to restore the previous installation.")
    elif "pending_data" in settings:
        print("Setup is incomplete. Rerun setup.sh to finish it.")
    else:
        if runtime_active(root):
            print("Service supervisor is active." if profile == READER else "Transit or its peer console is active.")
        else:
            print("Services are stopped.")
        connection_info(root, settings)
    print(f"Service log: {root / 'service.log'}")


def start_installation(root, settings):
    check_install_ready(settings)
    if runtime_active(root):
        print("Pugleaf is already running or starting.")
        connection_info(root, settings)
        return
    if deployment_profile(settings) == PURE:
        pure_flags(nntp_flags(root / "releases" / settings["version"]), settings)
    connection_info(root, settings)
    if systemd_usable():
        try:
            install_service(root, settings)
        except (SetupError, subprocess.SubprocessError) as exc:
            raise SetupError(f"Services could not be started with systemd. See {root / 'service.log'}. {exc}") from exc
        print(f"Startup requested. Check readiness with systemctl --user status {UNIT}.")
        show_linger()
    else:
        print("Services will run in this terminal. Press Ctrl+C to stop them.", flush=True)
        os.execv(root / "setup.sh", [str(root / "setup.sh"), "--run"])


def signal_exit(_number, _frame):
    raise KeyboardInterrupt


def main():
    script = Path(sys.argv[1]).expanduser().absolute()
    parser = argparse.ArgumentParser(allow_abbrev=False,
                                     description="Set up Reader, Transit or Pure Transit for this Linux user.")
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--check", action="store_true", help="show installed and latest published version")
    mode.add_argument("--status", action="store_true", help="show local setup and service status without a network check")
    mode.add_argument("--start", action="store_true", help="start the installed instance without a network check")
    mode.add_argument("--run", action="store_true", help="run the installed services in the foreground")
    mode.add_argument("--configure-peers", action="store_true", help="open the stopped Transit instance's loopback peer console")
    mode.add_argument("--configure-streaming", action="store_true", help="change delivery on a stopped Pure Transit relay")
    mode.add_argument("--rollback", action="store_true", help="restore the backup from an interrupted or failed upgrade")
    parser.add_argument("--version", metavar="TAG", help="select a published stable release")
    parser.add_argument("--data-dir", type=Path, help="absolute or relative path for an empty data directory")
    parser.add_argument("--no-start", action="store_true", help="install or update with services stopped")
    parser.add_argument("--nntp-port", type=port, help="NNTP port (default 1119)")
    parser.add_argument("--web-port", type=port, help="web port (default 11980)")
    parser.add_argument("--nntps-port", type=port, help="optional implicit TLS port")
    parser.add_argument(OVERRIDE, dest="public_http", choices=["accept"], metavar="accept",
                        help="allow explicitly confirmed public HTTP")
    args = parser.parse_args(sys.argv[2:])
    os.umask(0o077)
    require(platform.system() == "Linux" and os.getuid() != 0, "Run setup as the Linux account that will own the instance.")
    arch = {"x86_64": "amd64", "aarch64": "arm64"}.get(platform.machine())
    require(arch, f"No supported release for {platform.machine()}")
    root = (Path.home() / ".local/share/go-pugleaf").resolve()
    if args.status or args.start:
        service_request(root, args.start)
        return
    if args.configure_peers:
        setup_peers(root, args.web_port)
        return
    if args.configure_streaming:
        require(sys.stdin.isatty(), "Configure streaming from a terminal.")
        configure_streaming(root, script)
        return
    if args.rollback:
        require(root.is_dir(), "Pugleaf is not installed for this user.")
        with lock(root / "install.lock"):
            settings = read_state(root)
            require(settings and "upgrade_target" in settings, "No incomplete upgrade to roll back.")
            restore_backup(root, settings)
        return
    if args.run:
        require(root.is_dir(), "Pugleaf is not installed for this user.")
        with contextlib.ExitStack() as running:
            with lock(root / "install.lock", wait=True):
                settings = read_state(root)
                check_install_ready(settings)
                running.enter_context(lock(root / "runtime.lock"))
            run_services(root, settings)
        return
    require(shutil.which("curl") and shutil.which("openssl"), "Install curl and openssl before running setup.")
    release = get_release(args.version)
    latest_tag = release["tag_name"]
    if not args.version:
        try:
            main_tag = "v" + curl(f"{RAW}/main/appVersion.txt").decode().strip()
            if main_tag != latest_tag:
                print(f"main advertises {main_tag}; the latest published release is {latest_tag}.")
        except (OSError, subprocess.SubprocessError):
            print("Could not read main's version. Using the latest published release.")
    if args.check:
        settings = read_state(root)
        print(f"Installed: {settings['version'] if settings else 'none'}. Selected release: {latest_tag}.")
        if settings and "upgrade_target" in settings:
            print(f"Upgrade to {settings['upgrade_target']} incomplete. Backup: {settings['upgrade_backup']}")
        return
    require(sys.stdin.isatty(), "Download setup.sh and run it from a terminal for the interactive prompts.")
    root.mkdir(parents=True, exist_ok=True)
    with lock(root / "install.lock"):
        settings = read_state(root)
        if settings and "pending_data" in settings:
            settings = complete_fresh(root, settings)
        if settings:
            print(f"Installed: {settings['version']}. Selected release: {latest_tag}.")
            require("upgrade_target" not in settings,
                    f"An incomplete upgrade needs recovery. Run setup.sh --rollback. Backup: {settings.get('upgrade_backup')}")
            if version(latest_tag) <= version(settings["version"]):
                launcher = root / "setup.sh"
                source = script.read_bytes()
                if not launcher.is_file() or launcher.read_bytes() != source:
                    atomic_write(launcher, source, 0o700)
                    print("Updated the local setup launcher.")
                if "streaming" in settings:
                    # Protect manifests written by the original streaming preview too.
                    save_state(root, settings)
                show_status(root, settings)
                print(f"Start with {shlex.quote(str(root / 'setup.sh'))} --start.")
                return
            if not yes(f"Update to {latest_tag}?"):
                print("Update declined.")
                return
            settings = upgrade(root, script, settings, release, arch, args)
        else:
            settings = install_fresh(root, script, release, arch, args)
    print(f"Pugleaf {settings['version']} installed. Data: {settings['data']}")
    if args.no_start:
        connection_info(root, settings)
        print(f"Start with {shlex.quote(str(root / 'setup.sh'))} --start.")
    else:
        start_installation(root, settings)


try:
    signal.signal(signal.SIGTERM, signal_exit)
    signal.signal(signal.SIGHUP, signal_exit)
    main()
except CertificateError as exc:
    print(f"setup.sh: {exc}", file=sys.stderr)
    sys.exit(os.EX_CONFIG)  # The user unit must not restart with the same invalid certificate.
except (SetupError, OSError, sqlite3.Error, subprocess.SubprocessError, ValueError, EOFError, KeyError) as exc:
    print(f"setup.sh: {exc}", file=sys.stderr)
    sys.exit(1)
except KeyboardInterrupt:
    print("Pugleaf setup or foreground services stopped.", file=sys.stderr)
    sys.exit(130)
PYTHON
