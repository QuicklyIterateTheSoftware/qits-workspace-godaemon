# This repository

> Replace this file with a description of what this component is and does.

This is a **component repository** of a qits project. It was created blank and attached to its
project's wrapper repository as a submodule, at `components/<component>/<repository>` — the
directory says which component it belongs to, and its name tells a reader the role it plays
(`-service`, `-daemon`, `-frontend`, `-app`, `-cli`, `-oci`, `-javalib`/`-jslib`). The name decides
nothing: what kind of component it is is stated in `.config/qits/repository.yml`
(`repository: { archetype: DAEMON }`) or when it is created.

The wrapper is the project: a repository that is not one of its `.gitmodules` entries is not part of
the project, and reconciling the wrapper is what puts a stray one back.

## Files

- `.config/qits/repository.yml` — this repository's qits configuration: its actions and bootstrap
  chain. It is read in-container per workspace from your branch's checkout, so editing it is an
  ordinary commit.
- `.gitignore` — build output and local state, per language. Add yours as the component grows.

## The generated API (qits-4859)

`openapigen` makes `internal/apigen`, the types and the operations, from `docs/openapi.yml`.
Run it after a change there and commit what it writes:
`go run qits.wohlben.eu/qits-integrations-golib/openapigen generate`. The release's gate runs its `check`.
A status, a field or an enum value the document lacks does not compile. A refusal of a status the
operation does not name there is a 500, so a new one goes into the document first. `ServeHTTP` in
`internal/workspacemode/api.go` tells the paths apart, since what is not wired yet or not allowed is answered before an operation is
reached: a new operation needs its line there too. The hook webhook and the web sockets are no operations.

## The daemon's log

A log line is a constant message with key and value pairs; what varies goes into the attributes, never into
the message (qits-5124). A warning or an error also names a `reason`, one of the codes in
`internal/daemonlog/vocabulary.go`. The same file lists every attribute key as exported or local: a key whose
value can quote a program, a file, an error or a person is local. `go test ./internal/daemonlog` checks all
of this. The logger masks credentials it can tell and cuts long texts, but it cannot tell a prompt: never log
one, nor an error that holds one.

### The start of the container (qits-5438)

A workspace's daemon writes `container start times` after its first line (`internal/startup`), all in whole
milliseconds: `sinceInitMs` from the start of process 1 to the daemon, `entrypointAfterMs` to the begin of the
entrypoint, its `steps`, and the pressure stall totals of the container's cgroup (`ioSomeMs`, `ioFullMs`,
`cpuSomeMs`, `cpuFullMs`, `memorySomeMs`, `memoryFullMs`). What is not known is left out. The entrypoint
`qits-trust-init` hands its times over in `QITS_INIT_TIMES`, e.g. `begin=20287871160 anchors=20 keytool=190`,
where `begin` is an uptime. The daemon takes the variable out of its environment.

### The export to qits-observability

With `QITS_WORKSPACE_DAEMON_TELEMETRY=true` the daemon of a workspace also sends its log and a few spans to
`https://observability.qits.<domain>/observability/api/otel` (`internal/telemetry`, qits-5124).
qits-workspaces sets the variable, never on a person's own machine. Any other value
means no export and no connection.

- stdout stays complete. What leaves is the time, the level from INFO up, the constant message and the
  attributes of `ExportedKeys`, each text redacted and at most 300 characters. So a new key on that list
  leaves the container.
- The sender is `service.name=qits-workspace-godaemon` with its version, the workspace, the repository's
  name and the project. qits-observability takes the identity from the token, whatever this says.
- The bearer is the daemon's own token, read for each request, and goes to the platform's hosts only.
- A 401 or 403 is one line on stdout and a pause of 10 minutes. Other failures are at most one line a
  minute. Neither line is exported.
- The daemon never waits for it, except at the very end of its stop: up to 2 seconds when the receiver
  does not answer, none when it already failed. What is not sent then is lost.
- The daemon takes the variable out of its own environment, so no program it starts sees it. No `OTEL_`
  variable is set. No metrics are sent.

The spans (`internal/telemetry/spans.go`) are for coarse operations, and none runs by a clock:

| Span | When |
|---|---|
| `provision`, below it `provision.clone` and `provision.submodules` | the workspace's own checkout, at the start |
| `agent.start`, below it `agent.launch` | a start of an agent that does not run; `agent.launch` alone when a turn starts its harness again |
| `session.restore` | from the first question to the host for a session until the start that follows it |
| `push` | one push of an agent's branch, with its retries |
| `control.connect` | one attempt to connect to qits-workspaces, not the connection |

- `Spans` is the only way to the exporter. It holds the lists of names, attributes and reasons, redacts and
  cuts each text, and makes at most 30 spans of one operation in a minute. What is not listed is left out.
  There are no events and no links. A library's span does not leave.
- A failed span has a reason of `daemonlog` as its status, never the error. A stop of the daemon is
  `result=cancelled`, no failure. `End` must be deferred: a span that ends with nothing said failed by a panic.
- A log line written with the context of a span carries its trace id in the export.
- No request and no program gets a trace id from the daemon.

A test sends to `internal/telemetry/receiver`, never to the live service.

### The telemetry of programs

With the same switch the daemon also takes the telemetry of programs that run in the workspace, and sends
it with its own token (`internal/programs`, qits-5126). A program must be registered for it:
`POST /telemetry/launches` on the hook port answers an address on `127.0.0.1` with a port and a path that
are random. Nothing listens there before the first registration, and never on 4317 or 4318. No program sees
the token, and nothing of a program's request but its records goes on.

- It takes OTLP over HTTP, protobuf or JSON, plain or gzip. No gRPC. Metrics are read and dropped.
- The records have a source of their own, `_workspace/<project>/<repository>/ws-<id>/programs`, by the
  attribute `qits.workspace.program=true`. With it go `qits.program.launch`, `qits.program.command`,
  `qits.agent.id` and `qits.work.id`; what the program says under `qits.` in its resource is removed.
- `clean.go` builds each record anew from the fields it knows, and `redact.Strict` masks every text. An
  attribute whose name says it holds a secret becomes `***`. Command lines, `host.*` and binary values are
  left out. Texts, attributes, events and links are bounded; a text is cut after it is masked.
- What masking cannot catch: a secret in a sentence or of an unknown form, one split over two records,
  customer data. So nobody's telemetry is on unless asked for.
- All programs together get 600 records, 8 MiB read and 1 MiB kept a minute. A request may have 1 MiB and
  2000 records, else it gets a 413. It is counted before it is decoded: a megabyte of empty spans would
  take 150 as objects.
- Beyond a limit the answer is still 200, since any other makes a program wait or complain. Once a minute a
  WARN record `records of a program were dropped` says `reason`, `records`, `bytes` and `requests`.
  `records` is 0 where they were not counted.
- Records are collected for 5 seconds. The queue holds 2 MiB; what comes when it is full is dropped. A 401
  or 403 pauses it for 10 minutes. All of it is apart from the daemon's own export.
- The daemon's log never has the random path or anything a program said.

`qits-with-telemetry go run .` is how a program gets there (`internal/withtelemetry`). The command is the
daemon's binary under a second name. It registers, sets the variables of OpenTelemetry, Quarkus and our own
libraries for this one program, says on stderr how to find the records, and becomes the program, so exit
code, signals and terminal are the program's own. An `OTEL_` or `QUARKUS_OTEL_` variable that is set already
stays. Where the daemon sends nothing it says so and runs the program all the same. Nothing else sets these
variables: not for an agent, not for a command of the daemon.

## Pasted images

`POST <base>/agent-worktrees/{agentId}/images` stores a PNG or JPEG that a person pastes into an
agent's terminal, and answers its path (`internal/workspacemode/agent_images.go`, qits-5041). The
images are in `/var/tmp/qits-agent-images/<agentId>/`, on the container's own disk, so no commit can
hold one. One image is at most 20 MB. An agent keeps its 50 newest, and removing the agent removes
them.

## A workspace that is filled before the start

qits-workspaces can link the checkouts of all projects from the node's mirror before the container starts
(qits-5400, `internal/workspacemode/filled.go`): `/workspace/base/<slug>` is the wrapper of each project with
its submodules. The daemon recognises that at its start: `/workspace/base` is no checkout itself, and one
below it has this workspace's own repository as its origin. That one is then the base clone. In any other
workspace the base clone is `/workspace/base` (`/workspace` for the desk), and the daemon clones it as before.

- Nothing is cloned. Every repository is fetched, 8 at once and past the node's git routing, since the mirror
  it was filled from may be behind.
- A wrapper that is clean and on its default branch goes to that branch's head, once the new commit of each
  changed submodule was fetched too. A submodule that is clean and
  stands at the recorded commit goes to the new one. Anything else is somebody's work and stays. So a restart
  does the same and loses nothing. The desk's checkouts go to the newest release instead, as everywhere.
- A submodule the mirror lacked is cloned from the git host.
- What cannot be fetched is a warning, and stays as it was filled. All of it has 2 minutes: then the workspace is
  ready, and submodules that are still being cloned come later.
- When the wrapper was renamed since, or somebody edited its origin, the checkout is found by its project or its
  directory, and the origin is set right. One that the filling left out, as it had no commit yet, is cloned to
  `/workspace/base/<slug>`.
- The agents' worktrees are in `/workspace/agents` as before. `qits worktree` makes its own beside the
  checkout, so in `/workspace/base/worktrees`.
- An agent can have a worktree in the other projects too, see below.
- Claude Code names its folder of sessions and memory after the path, which was `/workspace/base` (`/workspace`
  for the desk). Before each launch in the filled checkout the daemon takes over what the former folder holds
  (`former_folder.go`), and moves or deletes nothing there, as workspaces with the old layout still use it:
  - The session that is resumed is hard-linked, so its size costs no time. It is one file under both paths,
    and what is written later is in both.
  - The memory is copied, once. Later changes on either side stay there. The desk and the project's agents
    now have one folder, so the memory of both comes together: a file of the same name and another text gets the
    former folder's name added, and so does the second `MEMORY.md`, to which the first gets a link in its first
    line. A file that cannot be read is logged and left out. `qits-taken-over<former folder>.md` in the
    memory folder says that it was done, on the project's other machines too.
  - An agent below `/workspace/agents` keeps its path. Antigravity names nothing by path.

## A checkout that was cut off

A start that finds a checkout takes it over: it clones nothing and changes no file. Except when git was killed
while it checked the files out (qits-5459, `internal/workspacemode/cut_off_checkout.go`). git writes the index
last, so a checkout with a commit and no index is one that was cut off, and nobody has staged or committed
anything in it.

- The daemon fetches what a partial clone lacks, adds the missing files, and writes the index last. It logs one
  WARN, `the clone at … was cut off during its checkout and is now completed`. It names the file that was written
  again and up to five of the files that were left as they are.
- A file that is there stays as it is, since standing agents work in the base clone. Only a file that holds
  just the beginning of the committed text, or nothing, is written again: git leaves one like that. It never leaves
  two, as it writes them one after the other. So two or more are somebody's work, and all of them stay.
- What cannot be completed is refused with the reason, and the next start tries again. So is a cut-off clone
  whose git config carries settings the daemon never writes.
- A checkout with an index is never looked at further, whatever is missing in it: that is somebody's work.
- A submodule of the base clone is completed the same way, with an INFO, and then updated as any other. It is completed at
  the commit it has. In one whose first checkout was cut off that is the commit the wrapper names. One that cannot be
  completed is a WARN, and the workspace starts without it. All this holds in a filled workspace too, at every depth and
  for the wrappers of the other projects.
- A submodule that was killed while it was still downloading is removed and cloned again. An agent's worktree that was
  killed before it had a commit is removed and made again. Both only when nothing can be lost: no file beside `.git`, no
  index, no commit in HEAD. In the clone there also has to be no branch, nothing that `git clone` does not write
  itself (a list of names, `cloneWrites`), and no object that is not from the origin: those packs have a `.promisor` file.
  Any other is left as it is, with a WARN.
- An agent's worktree that was cut off is completed the same way when the agent starts.
- In a filled workspace the submodules are completed within the 2 minutes that the update has. A WARN names each that
  is left, and the next start completes it.
- A `config.lock` that a killed git left in the base clone is removed at the start, once it is 10 seconds old and has not
  changed: git holds it for one small file, and the daemon runs no git yet.

One broken submodule does not hide the others, although `git submodule status` and `git submodule sync` stop at it:

- The list of repositories looks at each checkout by itself. A broken one is not in it: the daemon neither fetches nor
  pushes it, installs no commit guard, and gives new agents no worktree of it. A WARN says which and why.
- The cleanup check looks at every checkout the agent has, also at those that are not in that list. What it
  cannot read is among the `dirty` ones with the reason and what to do, so the agent is not removed without `force`.
- A submodule whose origin could not be set to that of the project is named in a WARN and is not in the list
  either, until its origin is another one or the daemon starts again.

A clone that the agent made itself is deleted with its worktree, so the check looks further there (qits-5468). A
worktree of the base clone leaves its branches and stashes in the base clone; there only HEAD counts, and what a checkout left behind.

- Commits on every branch, tag and stash and on a detached HEAD count as `unpushed` when no ref from its origin has
  them. Another remote does not count, nor does an origin in the directory of an agent, which goes too: there the origin
  of that one is asked.
  For what is left the origin is asked once for its branches and tags, 15 seconds in all: a commit that a release tag of
  the origin has is not the agent's. An origin that does not answer is named, and the agent stays.
- A submodule's clone whose checkout is gone (`git submodule deinit`) is found by its git directory.
- Clones in directories that git ignores, and beside the wrapper, are searched for by their `.git`: 50 000 directories or
  3 seconds, the upper ones first. When that is not enough a WARN says so, and the agent is not kept for it.
- A half clone that a killed git left is clean when it has no file, and no object that the origin's refs do not reach.
- Commits on a detached HEAD that a checkout then moved away, as `git submodule update` does, count with the branch
  `reflog`, in every checkout. One with a later copy of the same author and author time does not: it was amended,
  rebased or picked. Nor does one that a reset took back.
- All fetches of one check end after the same 15 seconds. What is not fetched then counts as it is known here.
- Not seen: other commits that only the reflog has, bare clones in ignored directories, and what the limits cut off.

### The last agent answers for the base clones

The workspace ends with its last agent, and `/workspace/base` is deleted with it. So the cleanup check and the removal of
the last agent also look there (qits-5499, `internal/workspacemode/base_work.go`): in the wrapper of every project with its
submodules, in clones without a checkout, and in their worktrees, wherever those are (`qits worktree`, `/workspace/wt`). The answer has the same form;
`repository` is the path there. An agent is the last one when no other has a worktree or is a standing one, running or not.
A standing agent works in the base clone, so as the last one it answers for that too. While others are there, the check of
one leaves the base clones out: they stay until the last one goes, and nobody can tell whose work it is.

The caller can know better, and says so with `whole` on the check and on the removal:

- `whole=true`: all of the workspace is deleted. The check is then for the base clones and for every agent directory, also
  one that nobody knows any more, in all projects. An entry of another agent ends in `(agent <id>)`, and the answer has `whole: true`, by
  which the caller tells a daemon from before the parameter, which ignores it.
- `whole=false`: the workspace stays, so the base clones are left out.
- Without it: as above, by the agent directories.

What is found:

- `dirty`: files that are edited, staged, deleted or new.
- `unpushed`: commits on local branches, in the stash, on a detached HEAD, and those that a checkout moved away from there
  (`reflog`), which no branch and no tag of the origin has. Another remote holds nothing, as it can be anywhere. Before one counts, the origin is asked for its
  branches, its tags and the branches that were given up there, past the node's mirror and within the same 15 seconds. An
  origin that does not answer is named. A branch that an agent has checked out, in whichever
  project, is only reported once, as its own.
- Whatever the filling, the start or a fetch can leave does not count, or no workspace could end: a detached HEAD at a commit
  that was not made here (the reflog tells), a moved gitlink, tags and other refs, the checkout of a submodule that the
  wrapper no longer has, a clone or a checkout that git still makes or was killed in, and what the platform's tools write
  where git does not ignore it (`toolState`).
- A busy agent is refused anyway, and asked about every few seconds, so its check leaves the base clones out.
- A clean workspace starts no network. The checkouts are read 8 at once, the agent's own at the same time.
- Not seen: commits that only a local tag has, clones in ignored directories, and
  stashes below the newest one, which is reported.

The hook that refuses commits on the default branch and on a detached HEAD is in the checkouts of all projects. One that comes
later gets it with the next fetch of the base clone, on the desk with the next look at the projects.

## An agent's worktrees in other projects

An agent can hold items of several projects (qits-5430, `internal/workspacemode/project_worktrees.go`). In a
workspace that was filled before the start it can have a worktree in each: `/workspace/agents/<id>/<slug>-<slug>`,
from the checkout at `/workspace/base/<slug>`, on the same wrapper branch and with the same submodule worktrees as
in the workspace's own project. The desk's agents have none.

A standing agent (a worker, a developer) has no worktree of its own: `qits worktree` makes one for each item, at
`/workspace/base/worktrees/<item>/<repository>`, from the checkout of the item's project (qits-5421). Their branches are
pushed with the agent's token as those of the own project are, and their project is fetched while there is one.
Workers can share a workspace (qits-5553), and the daemon does not know which of them holds an item. The git host does: it
tries the token of each, first of the one that pushed the branch last. A refusal is reported only when no token is let in: to
the one whose commit was refused and not its scope, else, once every token has its answer, to the one that pushed last or to all.

- `projects` on the start names them, and `PUT <base>/agent-worktrees/{agentId}/projects` adds more. Neither removes one.
- The harness starts in the own project's worktree. No harness is confined to it, so nothing is set up for the others.
- When no agent has a worktree of the project yet, its default branches are fetched first, for 8 seconds at most.
- One that cannot be made is a WARN and stops no start. The start waits 10 seconds for all of them, the `PUT` 20; the
  rest is made in the background, and until then the agent counts as busy. Both answers report each requested project
  without a worktree yet in `missing` (`projectSlug`, `code`, `reason`, omitted when empty): `NO_OTHER_PROJECTS`
  (unfilled workspace), `NO_CHECKOUT`, `ORIGIN_NOT_AT_GIT_HOST`, `INVALID_SLUG`, `STANDING_AGENT`, `MAKING` or `FAILED`
  (qits-5735).
- Nothing is recorded: a directory of that name whose `.git` names a worktree of `/workspace/base/<slug>` is one. So
  they are there again after a restart, and the next start of the agent completes one that was cut off.
- Fetching, pushing, the commit guard, the config guard and the cleanup check work as in the own project. Work in any of
  them keeps the agent, also when the checkout it was made from is gone. `projectSlug` tells repositories of one
  name apart; the API leaves it out for the own project, `agentBranchPushed` and `agentPushRefused` always carry it.
- A project whose origin is not at the git host gets none, nor does such a submodule.

## Checkouts of the other projects

The platform has one delivery desk, that of the project `qits`, and it serves every project
(qits-5058). So the container of that project's agents also holds a checkout of each other project:
`/var/tmp/qits-projects/<slug>`, the wrapper with its submodules, read-only
(`internal/workspacemode/other_projects.go`). No other container has them.

- `qits projects list` says which projects there are, at the start and every 5 minutes, so a project
  that is new or gone needs no new container.
- Each checkout has its own `qits checkout-daemon`, which moves it to each release as it comes. A
  wrapper without a release stays at the head of `main`.
- They are on the container's own disk, outside `/workspace`, so they never make that checkout dirty.
  A new container clones them again.
- In a workspace that was filled before the start they are `/workspace/base/<slug>` instead. Those are
  followed the same way, and never deleted.
- A failure is logged and tried again at the next pass; it stops neither the desk nor `/workspace`.
- Only a clone made here is deleted: its `.git/qits-other-project` names the project it was made for.
  A list that cannot be read, or that lacks this container's own project, deletes nothing. Nor is one deleted
  while somebody has a worktree of it.
- The refinement sessions of all projects run in this workspace too (qits-5430). `project` on the start names the
  project of the session's item, and the agent starts in that project's checkout (`internal/workspacemode/room_directory.go`).
  When it is not there, the agent starts in the workspace's own, with a WARN; the next start looks again.
  - Claude Code keeps a session under the directory it ran in. Before each launch the session is hard-linked from
    wherever it is to the directory of this start, so it goes on in either.
  - Its memory is that of the project's folder. What the session remembered in the workspace's own folder stays there.
  - A harness that runs keeps its directory. `agent.json` holds the project's slug, for the file and view routes
    after a restart of the daemon.

## Reading a command's log (qits-5544)

`GET …/commands/{commandId}/log` answers all lines the log has, up to 16 MiB of each channel, with a
`cursor`. A caller that sends it back as `?cursor=` gets only what came since, with `reset: false`; it adds
these lines to what it has. With `reset: true` the lines take the place of what it has. The Chat tab of the
web app reads a running agent's transcript so, every 3 seconds.

- A cursor counts the lines in the order they were appended (`CommandLogBuffer.Read`), not by `sequence`:
  the error lines of a chat's output have lower sequences than its transcript, and an import starts the
  sequences again. It is opaque; do not build or read one.
- It ends, and the next answer is a reset, when the transcript was cleared for an import (at the agent's exit,
  or when its file was replaced), when a chat changes from its plain output to its transcript, for another
  `channel` or `severity`, for another command, and when a line after it was dropped for lack of room.
- Lines dropped after the caller got them need no reset: the caller may have more than the log.
- A line in a log is never changed. A line of the transcript is appended when it is complete, and it is
  redacted before that. A secret learned later masks older lines only with the next import.

## Shipping the transcripts (qits-5659)

The daemon sends the transcripts of its agents to qits-workspaces, which keeps them
(`internal/workspacemode/transcript_shipper.go`). A new container has the old files and knows no position in them,
and the host answers a chunk only when it does not start where its copy ends. So:

- Before any byte of a file the daemon asks for the size the host holds: an empty chunk at the offset 2^63-1, which
  every host answers with a `TranscriptResync`. Without an answer it only asks again, after 5 seconds and then ever
  more seldom, up to every 5 minutes. No time limit leads to sending.
- After 1 MiB of a file it asks again and waits. When less has arrived than was sent, it asks once more after a
  pause, since that answer may be an old one, and goes back only then. So a lost chunk costs at most that 1 MiB again.
- Over all files it sends at most 2 MiB in 3 seconds, and no data while 16 frames wait for the line. It goes on when
  that queue is empty. The file with the least to send goes first, so a live session's new lines pass the old files.
- The goroutine that reads the control socket only puts an answer in a list, in the order of arrival. One other
  goroutine takes all that wait and then looks at the files once. So the host's other messages do not wait, also
  when thousands of files are missing. A new connection empties the list.
- After a new connection it asks only for files with bytes the host has not confirmed.

`internal/workspacemode/testdata/transcript-host.json` states the host's answers and is the same file in
qits-workspaces-goservice: change it, and what it states, only in both.

## Memory files

Claude Code keeps its memory in `<claude mount>/.claude/projects/<folder>/memory/*.md`, on the sessions volume
of one project on one machine. qits-workspaces carries the files to the project's other machines (qits-5408):
`GET <base>/memory-files` lists them, and `GET`, `PUT` and `DELETE <base>/memory-files/content` work on one
(`internal/workspacemode/memory_files.go`). The doors need no agent, as the files must be there before one starts.

- A write or delete names the `sha256` the file must still have, else it is a `409` and nothing changes. The
  hash is of the text with its platform tokens masked, as it is sent.
- The volume has a random id in `.claude/projects/.qits-volume-id`, made with the first list. So what a new or
  emptied volume lacks is never taken for deleted. A broken id is a `503`, and nobody replaces it.
- What cannot be copied is listed as `skipped`: a file over 1 MiB, not UTF-8, unreadable or no regular file.
  With more than 1000 files, or a folder that is a symlink or cannot be read, the list is not `complete`.
- No symlink below `.claude/projects` is followed.
- Every 2 seconds the daemon compares names, sizes and times. Once a change has been still for 2 seconds, it
  sends `workspaceChanged` with the topic `memory`; without a connection it sends it later. A change in the last
  seconds before the daemon stops is not told.

## The placeholders of qits-egress on the credential volume (qits-5828)

`/claude-home` is one volume for all agents of a node, and it holds no real login: qits-egress has it, and the files
are placeholders. The runner of `qits-system` writes them, and so does the daemon (`internal/workspacemode/egress_placeholders.go`),
in the same form byte for byte, so that the two never rewrite each other's. Both forms change only together.

It works only with `QITS_EGRESS_PROXY` (from the image's hook), `QITS_TOKEN` and a domain. Without one of them it asks and writes
nothing. It runs once before the first harness probe, and at each login check:
`GET https://egress.qits.<domain>/egress/api/{claude,agy}-credential`, for at most 3 seconds.

| `qits-egress` says | The login check |
| --- | --- |
| `held` and `usable` | heals the files, then the local probe decides |
| none held, or not `usable` | with a real login in the file the local probe decides, else signed out |
| nothing, or no 200 | the local probe decides; the harness is asked for again after 30 seconds |

- **Written:** only a missing file, or a placeholder that somebody wrote over, and only in the first case of the table.
  A placeholder of Antigravity is also written again when it names another account than qits-egress, or when the marker
  `antigravity-oauth-token-unified-session` keeps `agy` from reading it.
- **Never changed:** a file with any token that is not the placeholder, one that cannot be read or parsed, a link, and a whole
  placeholder. A real `antigravity-oauth-token-unified` stays too; with its marker `agy` reads that one, so then nothing is written.
  The logins of MCP servers beside Claude's placeholder are kept.
- **How:** a new file comes by `link(2)`, which fails if somebody else was first. A replacement comes by a rename, if the
  file is still the one that was read.
- `.claude/.claude.json` and `.claude/settings.json` are made with the first-run keys when they are **missing**. In an existing
  one nothing is changed, as every running Claude writes there; its missing keys are logged once.

`QITS_LIVE_EGRESS=1 go test ./internal/workspacemode -run TestLiveEgressPlaceholders` asks the real qits-egress and has
`claude` and `agy` accept the result, all in a temporary directory.

## The sign-in mode (qits-5828)

With `QITS_AGENT_DAEMON_MODE=sign-in` the daemon is no workspace: it signs in to one harness and ends (`internal/signinmode`).
[docs/sign-in-socket.md](docs/sign-in-socket.md) is its contract with qits-workspaces: the variables, the frames and the exit codes.

- **It touches no credential volume and exports no telemetry.** The CLI's home is a new directory of mode 0700 below `/tmp`. It is
  removed on every way out, after all processes that the CLI started: the daemon is their subreaper, so none gets out of sight.
- **The CLI gets its own few variables** (`commandOf`), not the daemon's: no token and no proxy. It dials the vendor directly, as in the
  runner of `qits-system`, whose parsing code this is.
- **The login, the code, the token and the sign-in URL are in no log line, error or detail.** So a log line here has constant words
  and never what the CLI, the service or the network said. Only the `detail` of a failure quotes the CLI, through `scrubbed`.

The tests use a fake service and fake CLIs. For the real ones, run `python3 docs/sign-in-check.py claude` and `... agy` in a workspace on
the image: it is the service on a loopback address, goes until `AWAITING_CODE`, sends `cancel`, and looks at what is left. No code is
entered, so no login is made.

## Session names

An ad-hoc agent's Claude session shows the work it has (`internal/workspacemode/session_name.go`,
qits-5063). qits-workspaces works the name out and sends it with
`POST <base>/agent-worktrees/{agentId}/session-name`, or as `sessionName` on the start. The session gets it
in one of two ways, whichever comes first:

- **With the next prompt** (qits-5632): the daemon answers Claude Code's `UserPromptSubmit` hook with
  `{"hookSpecificOutput":{"hookEventName":"UserPromptSubmit","sessionTitle":"<name>"}}`. Nothing is typed, so
  it works beside a draft and behind a message that the session never took, and also for a turn that Claude
  Code starts itself. The next such hook tells the title: is it still the one from before, the name is given
  again, and after two lost answers it is typed as well. Every other hook gets an empty answer.
- **Typed** as `/rename <name>`, when no turn starts, under the rules for a notice to a person: only at an
  idle, empty prompt, after a notice that waits, and not behind a message that is typed but not taken.

A name that the person gives with `/rename` stays until qits-workspaces sends another one. An Antigravity launch carries no name, so there the first one is typed too, and also a
work agent's (qits-5312): after the first hook, which comes with the first prompt. A chat has no such command.

A standing agent gets a name by the same two ways (qits-5619); qits-workspaces sends one for a worker, as `1/12 worker-5`.
Its launch service types it, as a work agent's name: at the end of a turn or while it is idle, never into a draft or
a dialog. After a resume it is typed once more, as the session may have kept its old name. With an opening prompt
that is at the end of its turn: a `/rename` typed while the prompt is taken in can be lost.

## A new conversation in place

An agent that is never done, as the delivery desk's, gets a new, empty session without a new agent (qits-5513).
qits-workspaces calls two doors, one after the other:

1. `POST <base>/agent-worktrees/{agentId}/yield-idle` with the `sessionId` that is to end stops the harness, but
   only at rest (`internal/workspacemode/yield_idle.go`). Else it is a `409` with a `reason`, and nothing changes.
   - The daemon holds the input line from the check until the harness has ended. A key that is pressed meanwhile
     waits: after a `409` the terminal gets it. A turn or message of the platform is refused with a `503`.
   - What is not known counts as not at rest. `BACKGROUND_WORK` goes by the lists of the last `Stop`, so a shell
     counts for as long as it is listed, also after the grace time after which the agent is shown as waiting. After
     a `StopFailure`, or a turn that an Esc ended, nothing tells what runs; the next `Stop` does.
   - A turn that ended, or a text that was typed, less than 3 seconds ago is `WORKING`: a queued prompt starts
     right after a `Stop`, and the hook of a typed one comes a moment after its Enter.
   - A key that may have opened a menu is `DIALOG` until the next turn ends, or until the person says that the
     prompt is free.
2. `POST <base>/agent-worktrees` with `newSession: true` starts it without a history. The old session is forgotten in
   memory and in `agent.json` before the launch, so a later start resumes the new one. Its files stay where they
   are, and so does the memory. A harness that runs is left alone, and its session is answered.

Only the hooks of an agent's present command set its session, so a late one of the old harness does not bring the
old session back. Antigravity names a new session with its first hook; until then the agent has none.

**Kimi is gone** (qits-5828), and what still names it stops nothing. A surface set to `KIMI` runs as `CLAUDE` without
its model and effort, an agent whose `agent.json` has it starts as the default harness with a new session, both with a
warning. A request that names it is a `400`. Nothing below `.kimi-code` on the shared volume is read or changed.

## Platform messages and open dialogs

The daemon types the platform's text into an agent's terminal. Text typed into a dialog could answer it, so
nothing is typed while one is open: no message, no turn, no `/rename` and no lone Enter (qits-5172, qits-5186).
The hooks tell of the dialogs (`internal/workspacemode/person_turns.go`). For every agent:

- Claude Code asks nothing, for any agent (qits-5596, qits-5903): its setting
  `permissions.denyInsteadOfPrompting` denies the call at once, also a subagent's and also a removal that it
  finds dangerous in spite of `--dangerously-skip-permissions`. The agent reads why and goes on. The setting
  never allows a call. A person who wants a denied command runs it themselves.
  - Such a session has no `AskUserQuestion`, `EnterPlanMode` and `ExitPlanMode`, and questions of MCP servers
    are cancelled.
  - It has no `PermissionRequest` hook, which would tell of a dialog that never opens. If a dialog comes all
    the same, the `Notification` hook tells of it, 6 seconds late. Nothing says whose it is, also not a call that
    was announced and still runs. So messages stay held until an Esc or Ctrl-C, a `Stop` that lists no subagent,
    a new session or the end of the harness (qits-5604).
- Each interactive Claude session has the hooks of `withDialogHooks` (`internal/codingagents/claude.go`).
  Claude Code opens a subagent's permission dialog only once the `PermissionRequest` hook was answered, and
  the daemon does not answer while it writes. So nothing is typed into a dialog that has just opened.
  The `Notification` hook is too late for this: it comes 6 seconds after the dialog.
- Some dialogs of MCP tools and of `WebFetch` have no `PermissionRequest`, and a dialog of the main
  conversation, such as `AskUserQuestion`, does not wait for it. Those calls hold a message from their
  `PreToolUse` on. Known rest: a permission dialog of the main conversation from an ask rule is open for about
  0.1 seconds before the daemon knows.
- The dialog has ended with the `PostToolBatch` or `SubagentStop` of the conversation that opened it, the main
  one's also with its `Stop`, and all with a `Stop` that lists no subagent. A turn that starts or ends beside a
  subagent's dialog says nothing: a background shell that ends starts one while the dialog stays open.
- Since when a dialog is open is on the `agentActivity` frames (`dialogSince`, see below).
- An Esc or Ctrl-C closes the main conversation's dialog, and no hook follows. So the daemon looks for these keys
  in the person's input, and at its own interrupt. Beside a subagent's dialog the key belongs to that one.
- A dialog that opens between a text and its Enter gets no Enter. The text left in the input line is erased
  before the next one is typed.
- Antigravity has no hook for a dialog, only `PreToolUse` and `PostToolUse` (`agy_dialogs.go`, qits-5303). A
  call that may open one holds a message until the call has ended: a question, a permission request and an MCP
  tool, and every call of a session that does not skip permissions. A subagent's hooks count for its own
  dialogs only, never for the turn of the main conversation.
  - On the surfaces of `deniesPrompts` (`internal/workspacemode/agent_runtime.go`: `ticket.dispatch`,
    `project.agent` and `epic.chat`, but never an ad-hoc agent) a hook refuses `ask_question` and
    `ask_permission` (qits-5626), and the
    agent reads why, and that it asks the desk or files an issue instead. An MCP server's question can still open a
    dialog there.
  - A `Stop` with `fullyIdle: false` leaves background work, as one of Claude Code that lists some (qits-5626): the
    agent counts as at work until a later `Stop`, or until its last subagent has ended: often the main
    conversation's last `Stop` comes just before that, and no other follows. Then it counts as idle 2 seconds
    later, if no turn has begun. If no subagent works, as its own hooks tell, it is a command, which counts for
    the grace time of a shell only.
- A login that Antigravity does not read counts as none, so nothing is started on it (`agyLogin`, qits-5626): a token
  that is not nested, no `auth_method`, or in a stand-in of qits-egress another one than `consumer`. The same goes for one
  beside `antigravity-oauth-token-unified-session`, an empty file of the newer sign-in: while it is there, `agy` does not
  look at `antigravity-oauth-token`. When the file looks right, `agy models` is asked too, before each start, for at most
  5 seconds: signed out it says so at once, and then nothing is started. No answer in time leaves it at the file.
- Antigravity's first start on a credential volume asks for the colours and then for its terms (`agy_first_start.go`,
  qits-5626). It asks until `cache/onboarding.json` has `onboardingComplete` or `consumerOnboardingComplete` as true.
  - With `agyTermsAccepted` on the start (the owner has accepted the terms) the daemon writes both, and leaves the other keys.
  - Without it nothing is written, and a start that nobody watches is a `409` that names the terms. A person's starts, and shows them.
  - The answer about the data use is not in that file: `agy` sends it to the Google account.
- A harness may show a sign-in or trust dialog at its start, and no hook tells of that. So nothing is typed
  before the first hook of the harness, however long that takes (qits-5269).
  - Claude Code runs no hook while the folder is not trusted, so its `SessionStart` comes after that dialog.
  - Antigravity sends its first hook with its first turn. The `SessionStart` that the daemon makes up for it
    2 seconds after the first output (`watchAgyReady`) changes only the state that is shown.
  - So for an Antigravity terminal that was opened without a first prompt, its input line on the screen counts
    as the first hook (`awaitAgyPrompt`). `internal/termscreen` draws the output, and `ReadAgyScreen` /
    `ReadAgyResumedScreen` have the rule: on a fresh start, the banner's four lines with the agent's own
    directory and below them only an empty input line with the cursor in it; on a `--conversation` resumed
    session (qits-6146), the same empty input line with the cursor in it once prior turns have scrolled or
    sit above it, while still refusing startup, sign-in, onboarding, trust, permission, and menu dialogs —
    all of that for 2 seconds without a key of the person. Anything else holds: another text, a window too
    narrow for the banner, a control that is not drawn.
  - The rule is made from what a person saw of 1.6.4. The bytes, and the sign-in and trust dialogs, are not
    recorded. If the line is not seen after 60 seconds, the log names the part that did not fit in `result`,
    never the screen's text, which has the person's address.

A work agent gets a message also while it works: Claude Code queues it. A message with an id that a dialog holds
is typed at a later call, a `/rename` soon after the dialog, and a turn without an id is refused with a `503`
beside an open dialog or while a person's draft is in the line.
While the harness starts, a turn without an id is held (`held: true`); after 60 seconds without a hook
(`QITS_WORKSPACE_DAEMON_AGENT_READY_TIMEOUT`) further ones are refused with a `503`.

**A goal** (qits-5415). `POST …/turn` with `goal: true` and a `messageId` types the text behind `/goal ` into a
running Claude Code or Antigravity terminal. A chat and a harness that has to be started get the text as an
ordinary message. Seen with Claude Code 2.1.356: the prompt hook reports `/goal <text>`, but `Goal set: <text>` for a
goal that is typed in the middle of a turn, and the session file has the text between `<command-args>` tags. So a goal
counts as taken by its text without the command. Antigravity 1.6.4 joins a goal and a message that both wait for the
end of a turn into one broken prompt: send a goal only to an agent that is idle and has heard everything else.

A goal is outdated soon, so one that cannot be typed at once is not kept: the answer is `HELD` with `dropped: true`,
and the caller sends a new one later. A person's own `/goal` is not replaced: while the session works on one, ours are
ordinary messages. No hook tells that a goal was met or cleared, but Claude Code's session file has an attachment
`goal_status` with the goal's text for each: set, checked (`met: false`), met, and cleared. The daemon keeps the text of
its last goal in `agent.json`, so it knows whose goal a resumed session restores. Without a session file the prompt hook
decides, until the harness ends.

**The end of a goal** (qits-5771, `internal/workspacemode/clear_goal.go`). Claude Code does not let an agent stop while its
goal is unmet. `POST …/clear-goal` with the goal's `text` types `/goal clear`, if the session works on just that goal. It
starts no turn, and no hook tells of it. The caller asks again until the answer is not `WAITING`; for an ad-hoc agent the
daemon types it by itself at the next idle, empty prompt. Antigravity has no such command (`UNSUPPORTED`): its agent
cancels the goal, as the goal's text tells it to.

**Work without a prompt** (qits-5771). After a check of the goal that says "not yet", Claude Code goes on without a
`UserPromptSubmit`. So after a `Stop`, a tool call of the main conversation makes the agent `BUSY` again: the end of its
calls (`PostToolBatch`), and the start of a Bash command, which may run for minutes (`PreToolUse`).

**Idle after an interrupt** (qits-5793, `internal/workspacemode/interrupt_idle.go`). When a Claude Code turn is aborted
by `POST …/interrupt` or by a person's Esc or Ctrl-C in the browser terminal, Claude Code emits no `Stop` hook, so the
agent would otherwise count as `BUSY` until the host's launch window expires. For a busy Claude Code terminal the daemon
starts a short post-interrupt watcher (150 ms poll, 400 ms settle, 5 s timeout) that observes both the terminal's OSC 0/2
title (`✳ ` idle prefix vs. spinner) and the main-chain session file (`[Request interrupted by user`, ignoring sidechains
and metadata). Once either signal shows the turn ended without a spinner, queued prompt, new hook, or open dialog, the
daemon atomically transitions the command to `IDLE` (`hookEvent: "Interrupt"`, `awaitingInput: true`,
`backgroundWork: false`), ships the interrupted transcript entries, and marks the prompt ready while keeping
`background: true` (so `YieldIdle` still refuses with `BACKGROUND_WORK`) and leaving `DraftTracker` untouched so person
drafts stay protected. Duplicate interrupts during the settle window keep the pre-interrupt title sequence and emit at
most one `IDLE` frame; Antigravity and `CHAT` harnesses are unchanged.

A person works in an ad-hoc agent's terminal, so text is typed there only while Claude Code is idle at an empty
prompt (qits-4756), and then without another call. Running background work does not hold it, but:

- Background work other than subagents, shells and monitors holds a message, and so does a `Stop` hook without
  its lists of background work.

**A message that misses the main conversation** (qits-5649, `internal/workspacemode/hand_over.go`). While a subagent's
view is open in Claude Code, a typed message goes to that subagent, and no hook tells of it. `/goal` and `/rename` reach
the main conversation all the same.

- The answer to the main conversation's next `UserPromptSubmit` hands the message over: `additionalContext` has the text,
  `systemMessage` one line for the person. A waiting session name goes into the same answer. Nothing is typed for it, so
  it works beside a draft, and for a turn that Claude Code starts itself.
- Only a message that was typed at least 5 seconds ago, and that the session file shows neither taken nor queued. If the
  file cannot be read within a second, the hook gets its answer without the message.
- It is `TAKEN` once the session file has the attachment `hook_additional_context` with the text. Until then the next
  prompt gets it again.
- Claude Code cuts such a text at 10,000 characters. A longer message, and a goal, are only typed again.
- For 10 minutes after a miss no other message is typed into an ad-hoc agent's terminal: it is `HELD` with `MENU` and
  goes out with the next prompt. The person can end that with `freePrompt`.
- Without any turn, an ad-hoc agent's message is typed three times, and then again every 10 minutes.
- What typing may have left in an ad-hoc agent's input line is erased before the next text. No `/rename` is typed only
  for that.
- The hooks of Antigravity are not known to take text. There an ad-hoc agent's message counts as `TAKEN` when
  the third typing was not taken either, with a warning in the log.
- Work, desk and standing agents get the handover too. They stay at three typings, and qits-workspaces raises
  `MESSAGE_UNHEARD`.

**A message that the person took back** (qits-5741, `internal/workspacemode/taken_back.go`). On an Esc before the first
answer Claude Code takes the whole prompt back into the input line. The model never gets it, and no hook tells of it.
The message stays `TAKEN` for qits-workspaces, and later ones do not wait for it.

- The next prompt of the main conversation gets it with the answer to its `UserPromptSubmit`, as above, and the person
  sees one line. If that prompt is taken back too, the one after it gets the message. It is never typed again.
- The session file tells (`internal/transcript/look_back.go`). **The model has the message** when an `assistant` entry or
  a `[Request interrupted by user` hangs below its entry in the chain of `parentUuid`, also across a compaction. What the
  person does after taking a prompt back hangs beside it, also where no hook tells of it, as with a shell line (`! ls`) or
  a `/rename`. So any later answer does not count, and neither does the `No response requested.` of a `/branch`.
- **Only the first prompt of a conversation is different:** when it is taken back, the next one still hangs below it. So
  there the next prompt or shell line ends what belongs to the message. The unopened state is carried across repeated
  take-backs until an answer appears (qits-5831).
- Prompts that waited in Claude Code's queue begin one turn together. Each has its own `promptId` in the file, and the
  hooks name only the last one. So the turn of a message is that of the last prompt in the chain before the answer. A
  hook with that `prompt_id` is a prompt that waits behind the running turn, and it gets nothing.
- A message that is not in the file was taken back while its own hook ran. It counts as read only when its prompt was
  answered, or when it had waited in the queue and an answer follows after it left the queue (not before or while it
  was still queued, qits-5831): then the person took it out there.
- One message is given again at most 5 times; on the next take-back it is dropped with a `WARN` (`taken_back_limit`),
  bounding any unknown transcript form (qits-5831).
- Claude Code writes the file up to 80 ms late, and the hook of a background task can be faster than the answer before
  it. So a `Stop` with the message's `prompt_id` counts as an answer too, and before a message is given the file is read
  once more after 300 ms.
- A prompt that has the whole text itself gets nothing more: the person pressed Enter on what came back.
- `/compact`, `/clear` and `/branch` leave the message owed. After a resume it is not given: that conversation has its
  prompts again, or it is another one. A new harness gets nothing either, since the daemon keeps the messages in memory
  only, the last 20 of an agent.
- Everything in one answer has 10,000 characters at most. What does not fit goes with a later prompt, and of a longer
  message the prompt gets the session file and the `uuid` of the entry where the text is.
- Without a `prompt_id` in the hook, or without a session file, `TAKEN` is final. So it is for a goal, which stays in
  spite of the Esc, and for Antigravity.
- `internal/workspacemode/real_claude_test.go` drives the real Claude Code with a stand-in for the model, in single
  courses and in random ones by seed. The release gate does not run it (build tag `realclaude`); its head says how to
  start it. Run it when a new Claude Code is pinned, or when this rule changes.

**The daemon's own Esc** (qits-5775, `internal/workspacemode/came_back.go`). `POST …/interrupt` before the first answer
puts the prompt back into the input line too. For a work agent's Claude Code the daemon keeps what may be there:

- **A text of the platform**: the whole prompt is a message that the daemon typed, its `/compact`, or the opening prompt of the
  session. The next text erases it first. The message goes with the next prompt, as above. `/compact` does not.
- **Anything else** is a person's draft, also a message to which they added a word, or one that Claude Code sent together
  with a prompt of theirs. It is neither erased nor sent, and messages are `HELD` with `DRAFT` until the person's next Enter.
- The daemon takes this mark away again if nobody has pressed a key and the prompt stayed in the conversation: the session file
  has an answer or `[Request interrupted by user` behind it, or its turn ended with a `Stop`.
- Nothing changes at an idle prompt, at an open dialog of a call, for a `/goal`, which stays, and when a draft was in the line.
- A prompt that waited in Claude Code's queue begins without a hook, also after the `Stop` of the turn before. All that wait
  there are sent as one prompt, and come back as one text.
- **The Esc goes alone**: not into a text that is being typed (it waits 3 seconds at most), at least 1.5 seconds after the last
  Esc or Ctrl-C, and with 300 ms before the next text or key. A second Esc after half a second clears the input line or opens
  the Rewind menu, and a text glued to an Esc is lost.
- An Esc of the person, ad-hoc agents and Antigravity: as before.

**The person can hold every message** (qits-5759, `internal/workspacemode/notification_block.go`): `blockNotifications`
on the socket of an ad-hoc agent's terminal.

- Only the person's own unblocking ends it. It is in the agent's metadata file, so it outlasts a restart of the harness
  and of the daemon, and a new container on the same volume.
- Nothing is typed, handed over with a hook, or given to a harness as its opening message, and no message starts a
  harness that is stopped. What waits is typed after the unblocking.
- The session's name, and a first turn without an id, which tells a new session what it is, are no messages. A message
  that Claude Code has already, such as one in its own queue, stays there.

A held message with an id names its `reason`: `STARTING`, `WORKING`, `DIALOG`, `DRAFT`, `MENU`,
`BACKGROUND_WORK`, `LINE_BUSY` or `NOTIFICATIONS_BLOCKED` (`docs/openapi.yml`, `AgentTurnResult`).

All of this was seen in Claude Code 2.1.337 and 2.1.356. Check it again when hooks or dialogs change there.

### Since when a dialog is open

While a dialog is open, every `agentActivity` frame of its harness ends with `dialogSince`, in epoch milliseconds
(`internal/workspacemode/shown_dialogs.go`, qits-5596). Without one the field is absent. The host makes the attention
`DIALOG_OPEN` of it after 5 minutes, so it is left out where it is not sure that a dialog is still open.

- It is the time of the oldest open dialog. When that one ends beside a younger one, the value changes.
- When a dialog opens or ends, the command's last frame is sent again, because no hook may come that makes one.
- Its end is the end described above, or earlier an Enter, a digit or an Esc of the person: an allowed command may run
  for long before its `PostToolBatch`. Messages stay held until that hook.
- **A dialog that only a `Notification` told of** counts from that hook on, and nothing says whose it is. So the next
  `PostToolBatch` or `SubagentStop` ends the field, except the main conversation's once that has begun or ended a turn
  since. If the dialog was another one's and is still open, the field is missing until the next `Notification`, and the
  messages stay held all the same.
- A `Notification` that is sent again after its dialog has ended has no `awaitingInput`: to a new connection it would
  read as an open dialog.
- Known rest: an answer over remote control presses no key here, so such a dialog ends with its hook only. A subagent
  that is stopped at its dialog sends none: the field ends with the next `Stop` that lists no subagent.

### A usage limit (qits-5718)

A harness that stops at a usage limit of its provider waits for the reset (`internal/workspacemode/usage_limit.go`).
Until then each `agentActivity` frame of it has `"usageLimit":{"since":…,"resetsAt":…,"window":"WEEKLY"}` (epoch
milliseconds; `window` is `FIVE_HOUR` or `WEEKLY`; `resetsAt` and `window` are absent when they are not known). For typing it
is an open dialog: Claude Code may show a menu, one row of which spends credits. A message is `HELD` with `DIALOG`.

- **Claude Code**: a `StopFailure` with `rate_limit` whose turn has a line with `isApiErrorMessage` and
  `apiError: usage_limit_reached` at the end of the session file. Its `quotaLimits` has the reset and the window.
- **Antigravity**: a `Stop` with the `terminationReason` `ERROR` whose `error` names a quota. It has no reset time here.
  Any other error is `"stoppedOnError":true` on the frame: qits-workspaces compares it with the limits it knows. The text
  of each error is once in the container's own log, without addresses, paths and long words: no real one is known yet.
- **After such another error** nothing is typed for 90 seconds (`errorRest`), as in qits-workspaces: a message, a goal and a
  `/rename` that wait here stay, and are typed after that. The next turn ends the rest, and a person types as ever. If the error
  was a limit, qits-workspaces says so with `{"type":"agentUsageLimit","commandId":…,"usageLimit":{…}}`, `since` being the
  `at` of the error's frame. From then on it is as if the harness had named the limit. A word that comes after the
  next turn began changes nothing, and without one (an older qits-workspaces) the rest is all.
- **While the control socket is away** the rest does not end, as nobody can say that it was a limit. It begins anew with the
  next connection, and ends an hour after the error in any case (`restBound`).
- **It ends** with a `Stop` that ended well, a prompt hook at or after the reset, the `Notification`
  `quota_auto_resume_fired`, and the end of the harness. A prompt before the reset is a notice of background work.
- `quota_auto_resume_fired`, `_stale` and `_disabled` are no dialog and no wait for input. The first one makes a BUSY frame when
  it ends the wait; the others make none.

## Pushing the agents' commits

`internal/workspacemode/origin_sync.go` pushes what the agents commit. A push that succeeds is reported
to qits-workspaces as `agentBranchPushed`; one that the git host refuses for good as `agentPushRefused`
(qits-5113), and qits-workspaces tells the agent.

- `kind` is `REFUSED` (a `[remote rejected]` line, or a 403) or `DIVERGED` (a `[rejected]` line).
  `internal/workspacemode/push_refusal.go` reads git's own lines only: what the host says on its
  `remote:` lines quotes commit subjects, so it never decides the class.
- It is sent once per head commit. The head is tried again after 30 seconds, and at most every 10
  minutes in the end, as the rule at the host may change. A diverged head is not tried again.
- A network fault, a timeout, any other HTTP status and a hook of the host that broke are no refusals:
  they are logged and tried again.
- `reason` is what the host and git wrote, at most 1000 characters and without a credential.
