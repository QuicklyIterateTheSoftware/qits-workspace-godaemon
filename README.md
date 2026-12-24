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

`openapigen` makes `internal/apigen`, the types and the operations of both modes, from `docs/openapi.yml`.
Run it after a change there and commit what it writes:
`go run qits.wohlben.eu/qits-integrations-golib/openapigen generate`. The release's gate runs its `check`.
A status, a field or an enum value the document lacks does not compile. A refusal of a status the
operation does not name there is a 500, so a new one goes into the document first. `ServeHTTP` of each
mode tells the paths apart, since what is not wired yet or not allowed is answered before an operation is
reached: a new operation needs its line there too. The hook webhook and the web sockets are no operations.

## The daemon's log

A log line is a constant message with key and value pairs; what varies goes into the attributes, never into
the message (qits-5124). A warning or an error also names a `reason`, one of the codes in
`internal/daemonlog/vocabulary.go`. The same file lists every attribute key as exported or local: a key whose
value can quote a program, a file, an error or a person is local. `go test ./internal/daemonlog` checks all
of this. The logger masks credentials it can tell and cuts long texts, but it cannot tell a prompt: never log
one, nor an error that holds one.

## Pasted images

`POST <base>/agent-worktrees/{agentId}/images` stores a PNG or JPEG that a person pastes into an
agent's terminal, and answers its path (`internal/workspacemode/agent_images.go`, qits-5041). The
images are in `/var/tmp/qits-agent-images/<agentId>/`, on the container's own disk, so no commit can
hold one. One image is at most 20 MB. An agent keeps its 50 newest, and removing the agent removes
them.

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
- A failure is logged and tried again at the next pass; it stops neither the desk nor `/workspace`.
- Only a clone made here is deleted: its `.git/qits-other-project` names the project it was made for.
  A list that cannot be read, or that lacks this container's own project, deletes nothing.

## Session names

An ad-hoc agent's Claude session shows the work it has (`internal/workspacemode/session_name.go`,
qits-5063). qits-workspaces works the name out and sends it with
`POST <base>/agent-worktrees/{agentId}/session-name`, or as `sessionName` on the start. The daemon types
it as `/rename <name>`, under the rules for a notice to a person: only at an idle, empty prompt, and
after a notice that waits.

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
