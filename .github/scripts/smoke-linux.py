"""Exercise the Hub bootstrap with a disposable, real systemd sing-box service."""

import contextlib
import grp
import hashlib
import http.cookiejar
import http.server
import io
import json
import os
from pathlib import Path
import secrets
import socket
import sqlite3
import subprocess
import tarfile
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from html.parser import HTMLParser


VERSION = "1.14.4"
ARCHIVE_SHA256 = "699a1b510aa4396b2176d32d1181920399ebf1e267835da6f3b598d0f7c24968"
ARCHIVE = f"sing-box-{VERSION}-linux-amd64"
RELEASE = f"https://github.com/SagerNet/sing-box/releases/download/v{VERSION}/{ARCHIVE}.tar.gz"
CORE = "sing-box.service"
AGENT = "sing-box-monitor.service"
NAIVE = "caddy-naive-monitor.service"
NAIVE_UNIT = Path("/etc/systemd/system") / NAIVE
NAIVE_STATE = Path("/etc/caddy-naive-monitor")
NAIVE_FILES = Path("/usr/local/lib/caddy-naive-monitor")
NAIVE_LOG = Path("/var/log/caddy-naive")
CORE_UNIT = Path("/run/systemd/system") / CORE
AGENT_UNIT = Path("/etc/systemd/system") / AGENT
AGENT_STATE = Path("/etc/sing-box-monitor")
AGENT_FILES = Path("/usr/local/lib/sing-box-monitor")
LOCK_DIR = Path("/run/sing-box-monitor")
MARKER = b"sing-box-monitor CI target\n"


def run(args, *, timeout=30):
    result = subprocess.run(args, capture_output=True, text=True, timeout=timeout)
    if result.returncode:
        raise RuntimeError(f"{args[0]} failed ({result.returncode}): {result.stderr.strip()}")
    return result.stdout.strip()


def sudo(*args, timeout=30):
    return run(["sudo", "-n", *map(str, args)], timeout=timeout)


def systemctl(*args):
    return sudo("systemctl", *args)


def free_port():
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


def wait_for(label, predicate, seconds=45):
    end = time.monotonic() + seconds
    last_error = None
    while time.monotonic() < end:
        try:
            result = predicate()
            if result:
                return result
        except (OSError, RuntimeError, sqlite3.Error) as exc:
            last_error = exc
        time.sleep(0.3)
    raise RuntimeError(f"timed out waiting for {label}") from last_error


class Target(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.send_header("Content-Length", str(len(MARKER)))
        self.end_headers()
        self.wfile.write(MARKER)

    def log_message(self, _format, *_args):
        pass


class ManagerPage(HTMLParser):
    def __init__(self, html):
        super().__init__()
        self.csrf = ""
        self.command = ""
        self.in_command = False
        self.feed(html)

    def handle_starttag(self, tag, pairs):
        attrs = dict(pairs)
        if tag == "input" and attrs.get("name") == "csrf":
            self.csrf = attrs["value"]
        if tag == "code" and attrs.get("id") == "node-command":
            self.in_command = True

    def handle_endtag(self, tag):
        if tag == "code":
            self.in_command = False

    def handle_data(self, data):
        if self.in_command:
            self.command += data


class Hub:
    def __init__(self, base):
        self.base = base
        self.client = urllib.request.build_opener(
            urllib.request.ProxyHandler({}),
            urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()),
        )

    def read(self, path, form=None):
        data = urllib.parse.urlencode(form).encode() if form is not None else None
        with self.client.open(self.base + path, data=data, timeout=3) as response:
            return response.read().decode()

    def manage(self):
        page = ManagerPage(self.read("/admin"))
        if not page.csrf:
            raise RuntimeError("agent management form is missing its CSRF token")
        return page

    def execute(self, path, action, form):
        page = ManagerPage(self.read(path, form))
        if not page.command or f" {action} " not in page.command:
            raise RuntimeError(f"Hub did not show the {action} command")
        run(["bash", "-c", page.command], timeout=180)
        return page.command

    def nodes(self):
        return json.loads(self.read("/admin/status"))


def check_disposable_host():
    if any(g.gr_name == "naive-log" for g in grp.getgrall()):
        raise RuntimeError("naive-log already exists; use a disposable Linux runner")
    for unit in (CORE, AGENT, NAIVE):
        if systemctl("show", "--property=LoadState", "--value", unit) != "not-found":
            raise RuntimeError(f"{unit} already exists; use a disposable Linux runner")
    for path in (CORE_UNIT, AGENT_UNIT, AGENT_STATE, AGENT_FILES, LOCK_DIR, NAIVE_UNIT, NAIVE_STATE, NAIVE_FILES, NAIVE_LOG):
        sudo("test", "!", "-e", path)


def extract_core(path):
    print(f"Downloading official sing-box {VERSION} fixture", flush=True)
    with urllib.request.urlopen(RELEASE, timeout=45) as response:
        payload = response.read()
    if hashlib.sha256(payload).hexdigest() != ARCHIVE_SHA256:
        raise RuntimeError("official sing-box archive checksum mismatch")
    with tarfile.open(fileobj=io.BytesIO(payload), mode="r:gz") as archive:
        for name, mode in (("sing-box", 0o755), ("libcronet.so", 0o644)):
            target = path.parent / name
            with archive.extractfile(f"{ARCHIVE}/{name}") as member:
                target.write_bytes(member.read())
            target.chmod(mode)


def start_core(work, socks_port):
    core_bin = work / "sing-box"
    extract_core(core_bin)
    conf_dir = work / "conf"
    conf_dir.mkdir()
    config = conf_dir / "config.json"
    config.write_text(json.dumps({
        "log": {"level": "warn"},
        "inbounds": [
            {"type": "socks", "tag": "smoke", "listen": "127.0.0.1", "listen_port": socks_port}
        ],
        "outbounds": [{"type": "direct", "tag": "direct"}],
    }))
    unit = work / CORE
    unit.write_text(
        "[Service]\n"
        "Type=simple\n"
        f"WorkingDirectory={work}\n"
        f"ExecStart={core_bin} run -D {work} -C {conf_dir}\n"
    )
    sudo("install", "-m", "0644", unit, CORE_UNIT)
    systemctl("daemon-reload")
    systemctl("start", CORE)
    return config


def start_hub(work, binary, port):
    assets = work / "assets"
    arch = assets / "amd64"
    arch.mkdir(parents=True)
    (arch / "sing-box-monitor").write_bytes(binary.read_bytes())
    digest = hashlib.sha256((arch / "sing-box-monitor").read_bytes()).hexdigest()
    (arch / "sing-box-monitor.sha256").write_text(f"{digest}  sing-box-monitor\n")
    env = os.environ | {
        "MONITOR_ADMIN_PASSWORD": secrets.token_hex(24),
        "MONITOR_PUBLIC_URL": f"http://127.0.0.1:{port}",
        "MONITOR_DATA_DIR": str(work / "data"),
        "MONITOR_ASSET_DIR": str(assets),
        "MONITOR_LISTEN": f"127.0.0.1:{port}",
    }
    with (work / "hub.log").open("w") as log:
        p = subprocess.Popen([binary, "hub"], env=env, stdout=log, stderr=log)
    return p, Hub(env["MONITOR_PUBLIC_URL"]), env["MONITOR_ADMIN_PASSWORD"]


def verify(work, binary):
    socks_port = free_port()
    config = start_core(work, socks_port)
    original = config.read_bytes()
    hub_process, hub, password = start_hub(work, binary, free_port())
    target = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Target)
    threading.Thread(target=target.serve_forever, daemon=True).start()
    destination = f"127.0.0.1:{target.server_port}"
    database = work / "data" / "monitor.db"

    def proxy_request():
        return run([
            "curl", "-fsS", "--max-time", "3", "--noproxy", "",
            "--socks5-hostname", f"127.0.0.1:{socks_port}", f"http://{destination}/proof",
        ]) == MARKER.decode().strip()

    def rows(query, *args):
        with contextlib.closing(sqlite3.connect(database)) as conn:
            return conn.execute(query, args).fetchall()

    try:
        wait_for("original SOCKS service", proxy_request)
        wait_for("Hub", lambda: hub.read("/healthz") == "ok\n")
        hub.read("/login", {"password": password})

        print("Installing Agent through the Hub-generated command", flush=True)
        hub.execute("/admin/nodes", "install", {"name": "ci-agent", "csrf": hub.manage().csrf})
        node_id = wait_for(
            "Agent online",
            lambda: next((n["id"] for n in hub.nodes() if n["state"] == "在线"), None),
        )
        if not proxy_request():
            raise RuntimeError("SOCKS request failed after Agent installation")
        wait_for(
            "proxied connection on Hub",
            lambda: rows(
                "SELECT source_ip, destination FROM connections WHERE node_id = ? AND destination = ?",
                node_id, destination,
            ) == [("127.0.0.1", destination)],
        )
        if destination not in hub.read("/?view=connections&range=24h"):
            raise RuntimeError("Hub connection page is missing the recorded destination")

        print("Checking independent NaiveProxy Agent alongside sing-box", flush=True)
        sudo("groupadd", "--system", "naive-log")
        sudo("install", "-d", "-m", "2750", "-o", os.getuid(), "-g", "naive-log", NAIVE_LOG)
        access = NAIVE_LOG / "access.json"
        access.touch(mode=0o640)
        hub.execute("/admin/nodes", "install-caddy", {
            "name": "ci-naive", "source": "caddy", "csrf": hub.manage().csrf,
        })
        naive_id = wait_for("Naive Agent online", lambda: next((
            n["id"] for n in hub.nodes() if n["id"] != node_id and n["state"] == "在线" and n["active"] == "—"
        ), None))
        with access.open("a") as stream:
            print(json.dumps({
                "ts": time.time(), "duration": 0, "bytes_read": 86, "size": 396, "status": 200,
                "request": {"remote_ip": "127.0.0.1", "method": "CONNECT",
                            "proto": "HTTP/2.0", "host": "example.org:443"},
            }), file=stream)
        wait_for("Naive tunnel on Hub", lambda: rows(
            "SELECT source_ip, upload, download FROM connections WHERE node_id = ?", naive_id,
        ) == [("127.0.0.1", 86, 396)])
        hub.execute(f"/admin/nodes/{naive_id}/uninstall", "uninstall-caddy", {"csrf": hub.manage().csrf})
        if systemctl("is-active", AGENT) != "active" or not proxy_request():
            raise RuntimeError("removing Naive Agent affected sing-box")

        print("Uninstalling and checking Hub and original SOCKS service", flush=True)
        uninstall_command = hub.execute(
            f"/admin/nodes/{node_id}/uninstall", "uninstall", {"csrf": hub.manage().csrf}
        )
        run(["bash", "-c", uninstall_command], timeout=180)
        if hub.nodes() or rows("SELECT id FROM nodes") or rows("SELECT destination FROM connections"):
            raise RuntimeError("node or connection records remained after uninstallation")
        if config.read_bytes() != original or (config.parent / "99-sing-box-monitor.json").exists():
            raise RuntimeError("uninstallation left changes to the original sing-box config")
        wait_for("original SOCKS service after uninstall", proxy_request)
    finally:
        target.shutdown()
        target.server_close()
        hub_process.terminate()
        try:
            hub_process.wait(timeout=12)
        except subprocess.TimeoutExpired:
            hub_process.kill()
            hub_process.wait()


def main():
    import sys

    check_disposable_host()
    binary = Path(sys.argv[1]).resolve(strict=True)
    with tempfile.TemporaryDirectory(prefix="sing-box-monitor-ci-") as tmp:
        work = Path(tmp)
        try:
            verify(work, binary)
        except Exception:
            log = work / "hub.log"
            if log.exists():
                print(log.read_text(), flush=True)
            subprocess.run(["sudo", "-n", "journalctl", "--no-pager", "-n", "40", "-u", CORE, "-u", AGENT, "-u", NAIVE])
            raise
        finally:
            subprocess.run(["sudo", "-n", "systemctl", "disable", "--now", AGENT, NAIVE], capture_output=True)
            subprocess.run(["sudo", "-n", "systemctl", "stop", CORE], capture_output=True)
            sudo("rm", "-f", CORE_UNIT, AGENT_UNIT, NAIVE_UNIT)
            sudo("rm", "-rf", AGENT_STATE, AGENT_FILES, LOCK_DIR, NAIVE_STATE, NAIVE_FILES, NAIVE_LOG)
            subprocess.run(["sudo", "-n", "groupdel", "naive-log"], capture_output=True)
            # The root-run core can leave state in our disposable directory.
            sudo("chown", "-R", f"{os.getuid()}:{os.getgid()}", work)
            systemctl("daemon-reload")


if __name__ == "__main__":
    main()
