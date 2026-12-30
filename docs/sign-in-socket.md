# The sign-in socket (qits-5828)

A person signs the platform in to a harness, Claude Code or Antigravity, through a short-lived container that runs
`qits-workspace-daemon` in its sign-in mode. The daemon runs the harness's own login in an empty home, relays the address where
the person signs in, takes the code, and hands the login to the service, which stores it in `qits-egress`. This is the contract
between the daemon (`internal/signinmode`) and the service (`qits-workspaces`). The files in [sign-in-socket/](sign-in-socket) are
one example of each frame, for the tests of both sides. Nothing in them is real.

## The start

| Variable | Value |
| --- | --- |
| `QITS_AGENT_DAEMON_MODE` | `sign-in` |
| `QITS_SIGN_IN_HARNESS` | `claude` or `agy` |
| `QITS_SIGN_IN_URL` | the address of the socket; `wss`, or `ws` to a loopback address, for tests |
| `QITS_SIGN_IN_TOKEN` | the bearer for it, good for one connection |

A missing or wrong variable ends the daemon with exit code 2. The log names the variable, never its value.

The container needs nothing else: no workspace, no credential volume, no other token. The daemon passes the CLI no proxy
variable, so the CLI dials the harness's vendor directly.

## The connection

The daemon dials `wss://workspaces.qits.<domain>/workspaces/sign-in/{signInId}` with `Authorization: Bearer <QITS_SIGN_IN_TOKEN>`.

- Without any answer it tries again for up to 30 seconds, also after a 502, 503 or 504, with which a gateway says that the
  service is not there. Any other answer than the socket ends it at once; it follows no redirect.
- It connects once. After a connection it never dials again: a lost one ends the CLI.
- It sends a ping every 20 seconds. Without a pong within 5 seconds the connection counts as lost, so the service has to
  read all the time.

## The frames

Text frames of one JSON object, at most 64 KiB either way; a bigger one ends the connection. Each side ignores an unknown
`type`, and the daemon also ignores what is no such object.

| From | Frame | Example |
| --- | --- | --- |
| daemon | `progress`, `STARTING`, with a `detail`; any number | [progress-starting.json](sign-in-socket/progress-starting.json) |
| daemon | `progress`, `AWAITING_CODE`, with the `url` for the person; once | [progress-awaiting-code.json](sign-in-socket/progress-awaiting-code.json) |
| daemon | `credential`, with `harness` and `credential`; once | [credential-claude.json](sign-in-socket/credential-claude.json), [credential-agy.json](sign-in-socket/credential-agy.json) |
| daemon | `failed`, with a `detail`; then it closes | [failed.json](sign-in-socket/failed.json) |
| service | `code`, what the person pasted | [code.json](sign-in-socket/code.json) |
| service | `cancel` | [cancel.json](sign-in-socket/cancel.json) |

- **`credential`** is exactly the body of the `PUT` to `/egress/api/{claude,agy}-credential` of `qits-egress`. A field that the
  login lacks is left out. It is a real login: never log the frame, nor an error that quotes it.
- **`code`** is one line of at most 4095 bytes in UTF-8, without control characters; space around it is dropped. Any other is
  ignored without an answer, so the service checks the code before it sends it.
- **A further `code`** is taken for as long as the CLI runs, as the CLI may ask again after a wrong one. No frame tells that it
  does: the sign-in stays at `AWAITING_CODE` until `credential` or `failed`, so the service lets the person send another code
  until then. One that the CLI did not ask for goes to its input all the same. All codes share the 10 minutes, which start with
  the connection. A code before `AWAITING_CODE` is ignored.
- **`detail`** is for a person. That of `failed` can be the last line of the CLI, at most 300 characters; `[removed]` stands for a
  secret, an address or any word of 24 characters or more. The service shows it as text.
- **`cancel`** counts until the login is sent: one that has arrived by then always wins, also over a failure that is not sent
  yet. It can cross a `credential` or a `failed` on its way, so the service drops one that comes after its `cancel`.

## The end

| What happens | The daemon | Exit code |
| --- | --- | --- |
| The CLI left a login | sends `credential`, then waits up to 30 seconds for the close | 0 when the service closes with 1000, else 1 |
| `cancel` | closes with 1000 | 0 |
| The CLI failed, or left no login | sends `failed`, closes with 1000 | 1 |
| 10 minutes are over | sends `failed`, closes with 1000 | 1 |
| SIGTERM, SIGINT, SIGHUP or SIGQUIT | sends `failed`, closes with 1000; after `credential` it only closes | 1 |
| The connection is lost, or closed before `credential` | nothing | 1 |

The service closes with 1000 only once it has taken the login. Whether `qits-egress` stored it is known to the service alone.
Before the daemon sends `credential` or `failed`, and before it ends, the CLI with all its processes and its home are gone.

**A kill is the exception.** After a SIGKILL, also that of the kernel when memory runs out, the daemon cannot clean up. The home
`/tmp/qits-sign-in-*` stays in the container's own file system, with the login if the CLI had written it. The CLI runs on, unless
the daemon was the container's main process. So the service always removes the container, however the sign-in ended: stopping it
is not enough, and nothing may keep or start it again. Its `/tmp` is no volume that outlives it.
