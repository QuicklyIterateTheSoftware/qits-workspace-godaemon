#!/usr/bin/env python3
"""The check of the sign-in mode in a workspace, without a login (qits-5828).

    python3 sign-in-check.py claude|agy [path of qits-workspace-daemon]

It is the service of docs/sign-in-socket.md on a loopback address: it starts the daemon in its sign-in mode, waits for
AWAITING_CODE and sends cancel, so no code is entered and no login is made. Then it looks at what is left: the home below /tmp,
processes of the CLI, and the two login files of the credential volume, by time and SHA-256. It never prints the sign-in URL.
"""
import base64, glob, hashlib, json, os, secrets, socket, struct, subprocess, sys

harness = sys.argv[1]
daemon = sys.argv[2] if len(sys.argv) > 2 else "qits-workspace-daemon"
FILES = ("/claude-home/.claude/.credentials.json", "/claude-home/.gemini/antigravity-cli/antigravity-oauth-token")


def volume():
    state = {}
    for path in FILES:
        try:
            with open(path, "rb") as file:
                state[path] = (os.stat(path).st_mtime_ns, hashlib.sha256(file.read()).hexdigest())
        except OSError as error:
            state[path] = error.strerror
    return state


def homes():
    return set(glob.glob("/tmp/qits-sign-in-*"))


def processes():
    found = []
    for path in glob.glob("/proc/[0-9]*/environ"):
        try:
            with open(path, "rb") as file:
                if b"HOME=/tmp/qits-sign-in-" in file.read():
                    found.append(path.split("/")[2])
        except OSError:
            pass
    return found


def exactly(conn, n):
    data = b""
    while len(data) < n:
        more = conn.recv(n - len(data))
        if not more:
            raise SystemExit("FAILED: the connection is lost")
        data += more
    return data


def write(conn, opcode, data):
    conn.sendall(bytes([0x80 | opcode, len(data)]) + data)  # all frames here are short


def frames(conn):
    """The text frames of the daemon, until it closes."""
    while True:
        first, second = exactly(conn, 2)
        size = second & 0x7F
        if size > 125:
            size = struct.unpack(">H" if size == 126 else ">Q", exactly(conn, 2 if size == 126 else 8))[0]
        mask = exactly(conn, 4)
        data = bytes(b ^ mask[i % 4] for i, b in enumerate(exactly(conn, size)))
        if first & 0x0F == 8:
            write(conn, 8, data)
            return
        if first & 0x0F == 9:
            write(conn, 10, data)
        if first & 0x0F == 1:
            yield json.loads(data)


before, old = volume(), homes()
listener = socket.create_server(("127.0.0.1", 0))
listener.settimeout(40)
token = secrets.token_hex(16)
process = subprocess.Popen([daemon], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, env={
    **os.environ, "QITS_AGENT_DAEMON_MODE": "sign-in", "QITS_SIGN_IN_HARNESS": harness, "QITS_SIGN_IN_TOKEN": token,
    "QITS_SIGN_IN_URL": "ws://127.0.0.1:%d/" % listener.getsockname()[1]})
conn, _ = listener.accept()
conn.settimeout(120)
head = b""
while not head.endswith(b"\r\n\r\n"):
    head += exactly(conn, 1)
headers = dict(line.split(": ", 1) for line in head.decode().split("\r\n")[1:] if ": " in line)
bearer = headers["Authorization"] == "Bearer " + token
accept = base64.b64encode(hashlib.sha1((headers["Sec-Websocket-Key"] + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11").encode()).digest())
conn.sendall(b"HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + b"\r\n\r\n")

address = None
for frame in frames(conn):
    print("frame:", frame.get("type"), frame.get("state", ""), frame.get("detail", ""))
    if frame.get("state") == "AWAITING_CODE":
        address = frame["url"]
        write(conn, 1, b'{"type":"cancel"}')
log, _ = process.communicate(timeout=60)

checks = {
    "the token came as a bearer": bearer,
    "AWAITING_CODE with an https address": bool(address) and address.startswith("https://"),
    "exit code 0 after cancel": process.returncode == 0,
    "the log holds neither token nor address": token not in log and "https://" not in log,
    "no home is left": homes() <= old,
    "no process of the CLI is left": not processes(),
    "both login files are unchanged": volume() == before,
}
for name, passed in checks.items():
    print("ok    " if passed else "FAILED", name)
sys.exit(0 if all(checks.values()) else 1)
