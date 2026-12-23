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

## Pasted images

`POST <base>/agent-worktrees/{agentId}/images` stores a PNG or JPEG that a person pastes into an
agent's terminal, and answers its path (`internal/workspacemode/agent_images.go`, qits-5041). The
images are in `/var/tmp/qits-agent-images/<agentId>/`, on the container's own disk, so no commit can
hold one. One image is at most 20 MB. An agent keeps its 50 newest, and removing the agent removes
them.
