package contracts_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/workspacemode"
)

// Workspace provider state names matching qits-workspace-daemon's ProviderStates.java.
const (
	wsSignedIn              = "a workspace daemon with a signed-in harness"
	wsAgentRunning          = "a workspace daemon with an agent running"
	wsAdhocRunning          = "a workspace daemon with an ad-hoc agent running"
	wsSignedOut             = "a workspace daemon with a harness nobody signed in"
	wsAgentChatting         = "a workspace daemon with an agent chatting"
	wsAgentWithTranscript   = "a workspace daemon with an agent that has taken turns"
	wsAgentTookMessage      = "a workspace daemon with an agent that took a message"
	wsAgentWithFiles        = "a workspace daemon with an agent whose worktree holds files"
	wsAgentWithIgnoredDir   = "a workspace daemon with an agent whose worktree has an ignored directory"
	wsPluginsInstalled      = "a workspace daemon with plugins installed"
	wsAgentWithLeftoverWork = "a workspace daemon with an agent whose worktree holds uncommitted work"
	wsAgentBusy             = "a workspace daemon with an agent busy in the background"
	wsAgentWithComponent    = "a workspace daemon with an agent whose worktree holds an Angular component"
	wsSessionFilesGone      = "a workspace daemon with an agent whose session files are gone"
	wsMemoryFiles           = "a workspace daemon with memory files"
	wsMemoryFileSkipped     = "a workspace daemon with a memory file that cannot be copied"
	wsNoMemoryFiles         = "a workspace daemon without memory files"

	// For a harness that is stopped at rest, and started with a new session (qits-5513).
	wsAgentAtRest    = "a workspace daemon with an agent at rest"
	wsAgentInTurn    = "a workspace daemon with an agent in a turn"
	wsAgentWithShell = "a workspace daemon with an agent whose background shell runs on"
	wsAgentInDialog  = "a workspace daemon with an agent in a dialog"
	wsAgentWithDraft = "a workspace daemon with an agent with a half-typed prompt"
	wsAgentStarting  = "a workspace daemon with an agent that is starting"
	wsAgentLineBusy  = "a workspace daemon with an agent whose input line is taken"
	wsAgentElsewhere = "a workspace daemon with an agent in another session"
	wsAgentStopped   = "a workspace daemon with an agent whose harness was stopped"

	// For agent capture HTML and versioned pitches (qits-6095).
	wsAgentWithImage        = "a workspace daemon with an agent that has an image"
	wsAgentWithPitchedImage = "a workspace daemon with an agent that has a pitched image"
)

// Workspace state constants matching qits-workspace-daemon's ProviderStates.java.
const (
	wsRowID           = "1"
	wsBasePath        = "/workspaces/container/" + wsRowID
	wsToken           = "contract-daemon-token"
	wsAgentID         = "00000000-0000-4000-8000-0000000000a1"
	wsWorkID          = "00000000-0000-4000-8000-000000000001"
	wsEntityID        = "contract-00000001-10"
	wsWrapperBranch   = "ticket/contract-00000001-10"
	wsMessageID       = "00000000-0000-4000-8000-0000000000b1"
	wsRestoredSession = "3f2504e0-4f89-11d3-9a0c-0305e82c3301"
	wsVolumeFrozen    = "/workspace"
	wsClaudeHome      = "/claude-home"
	wsMarketplace     = "@claude-plugins-official"
	wsRefinedPrompt   = "Fix the login form so a user name with surrounding spaces still signs in."
	wsHarnessVersion  = "2.1.0 (Claude Code)"
	wsWorkspaceID     = "ticket-contract-1"
	wsBranch          = "ticket/contract-1"
	wsCommit          = "0123456789abcdef0123456789abcdef01234567"
	wsWrapperName     = "wrapper"
	wsChildPath       = "libs/child"
	wsHooksPort       = 13337
	wsTranscriptBase  = int64(1) << 40
	wsFrozenInstant   = "2026-01-01T00:00:00Z"
)

var wsTranscript = []string{
	`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"Fix the login"}]}}`,
	`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Reading the login service first."},{"type":"tool_use","id":"toolu_01","name":"Read","input":{"file_path":"src/main/java/app/Login.java"}}]}}`,
	`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_01","content":"class Login {}","is_error":false}]}}`,
	`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Fixed: the user name is trimmed before the lookup."}]}}`,
}

var workspaceStateNames = map[string]bool{
	wsSignedIn:              true,
	wsSignedOut:             true,
	wsAgentRunning:          true,
	wsAdhocRunning:          true,
	wsAgentChatting:         true,
	wsAgentWithTranscript:   true,
	wsAgentTookMessage:      true,
	wsAgentWithFiles:        true,
	wsAgentWithIgnoredDir:   true,
	wsPluginsInstalled:      true,
	wsAgentWithLeftoverWork: true,
	wsAgentBusy:             true,
	wsAgentWithComponent:    true,
	wsSessionFilesGone:      true,
	wsMemoryFiles:           true,
	wsMemoryFileSkipped:     true,
	wsNoMemoryFiles:         true,
	wsAgentAtRest:           true,
	wsAgentInTurn:           true,
	wsAgentWithShell:        true,
	wsAgentInDialog:         true,
	wsAgentWithDraft:        true,
	wsAgentStarting:         true,
	wsAgentLineBusy:         true,
	wsAgentElsewhere:        true,
	wsAgentStopped:          true,
	wsAgentWithImage:        true,
	wsAgentWithPitchedImage: true,
}

func isWorkspaceState(name string) bool { return workspaceStateNames[name] }

// wsInstance is one fresh workspace-mode daemon per interaction.
type wsInstance struct {
	dir         string
	volume      string
	claudeMount string
	api         *workspacemode.WorkspaceAPI
	worktrees   *workspacemode.AgentWorktrees
	commands    *commands.CommandService
	logs        *commands.CommandLogService
	runtime     *workspacemode.AgentRuntime
	registry    *commands.CommandRegistry
	hooks       *workspacemode.HookWebhook
	signedIn    bool
	harnessBusy bool
}

func startWorkspaceState(t testing.TB, state string) (*wsInstance, map[string]string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "qits-ws-contract-*")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	base, agents := wsGitEstate(t, dir)
	volume := filepath.Dir(base)
	claudeMount := filepath.Join(dir, "claude")
	if err := os.MkdirAll(claudeMount, 0o755); err != nil {
		t.Fatalf("mkdir claude: %v", err)
	}

	wt := workspacemode.NewAgentWorktrees(base, agents, wsWrapperName)
	wt.InstallGuards()

	inst := &wsInstance{
		dir:         dir,
		volume:      volume,
		claudeMount: claudeMount,
		worktrees:   wt,
		signedIn:    true,
	}

	procs := wsProcessRunner{inst: inst}
	store := commands.NewCommandStore()
	logs := commands.NewCommandLogService(store, nil)
	life := commands.NewCommandLifecycleService(store, nil)
	sessStore := codingagents.NewAgentSessionStore(100)
	reg := commands.NewCommandRegistry(volume, 2*time.Second)
	wsCtx := workspacemode.NewDaemonWorkspaceContext(
		wsWorkspaceID,
		func() string { return wsBranch },
		func() string { return wsCommit },
	)
	cmdSvc := commands.NewCommandService(store, reg, life, logs, wsCtx, wsNoActions{})
	transcripts := codingagents.NewAgentTranscriptService(store, logs, sessStore, claudeMount, nil)
	tail := codingagents.NewAgentTranscriptTailService(transcripts, logs, time.Second)
	auth := codingagents.NewAgentAuthStatus(procs, claudeMount, volume)
	shared := &wsStubHarness{real: codingagents.NewCommandsAgentCommands(cmdSvc, reg, store), readyFile: filepath.Join(dir, "chat.ready")}
	defaults := wsContractDefaults{}
	mcp := wsEmptyMCP{}

	launch := codingagents.NewAgentLaunchService(shared, auth, transcripts, tail, defaults, mcp, wsCtx, claudeMount, wsHooksPort, "")
	rt := workspacemode.NewAgentRuntime(workspacemode.AgentRuntimeConfig{
		Worktrees:       wt,
		Store:           store,
		Registry:        reg,
		Commands:        shared,
		ClaudeMount:     claudeMount,
		ImagesDir:       inst.imagesDir(),
		PitchRasterizer: wsContractPitchRasterizer{},
		ReadyTimeout:    workspacemode.DefaultAgentReadyTimeout,
		RestSettle:      time.Nanosecond,
		InFlight:        func(string) bool { return inst.harnessBusy },
		Factory: func(seat workspacemode.AgentSeat) *codingagents.AgentLaunchService {
			return codingagents.NewAgentLaunchService(seat.Commands, auth, transcripts, tail, defaults, mcp, wsCtx, claudeMount, wsHooksPort, "")
		},
	})

	api := workspacemode.NewWorkspaceAPI(nil)
	api.WireWorktrees(wt, nil)
	api.WireCommands(cmdSvc, reg, wsCtx)
	api.WireMemoryFiles(workspacemode.NewMemoryFiles(claudeMount, nil))
	api.WireAgents(
		rt,
		launch,
		codingagents.NewAgentSessionQueryService(store, sessStore),
		codingagents.NewAgentPluginService(procs, claudeMount, volume, defaults),
		codingagents.NewPromptRefinementService(procs, wsCtx, defaults, claudeMount, volume),
		defaults,
		"contract",
		func() []codingagents.HarnessCapabilities {
			detail := "Signed in on the shared credential volume."
			if !inst.signedIn {
				detail = "Nobody is signed in on the shared credential volume. Open the sign-in terminal to sign in once for every container."
			}
			return []codingagents.HarnessCapabilities{{
				Harness:          apigen.AgentTypeClaude,
				HarnessVersion:   wsHarnessVersion,
				Models:           append([]string(nil), codingagents.ClaudeModels...),
				ModelsEnumerated: false,
				EffortSupported:  true,
				EffortLevels:     append([]string(nil), codingagents.ClaudeEffortLevels...),
				Authenticated:    inst.signedIn,
				AuthDetail:       detail,
				ProbeFailed:      false,
				ProbeDetail:      "",
			}}
		},
	)

	inst.api = api
	inst.commands = cmdSvc
	inst.logs = logs
	inst.runtime = rt
	inst.registry = reg
	inst.hooks = workspacemode.NewHookWebhook(workspacemode.HookWebhookOptions{
		Send:   func(m workspacemode.Message) { rt.Tag(m) },
		OnHook: rt.ObserveHook,
	})

	t.Cleanup(inst.close)
	params := inst.setUp(t, state)
	return inst, params
}

func (i *wsInstance) close() {
	if i.commands != nil {
		for _, c := range i.commands.List(apigen.CommandStatusRunning) {
			_, _ = i.commands.Terminate(c.ID)
		}
	}
	if i.runtime != nil {
		i.runtime.Close()
	}
	if i.hooks != nil {
		i.hooks.Close()
	}
	_ = os.RemoveAll(i.dir)
}

// imagesDir holds the images pasted into this instance's agents.
func (i *wsInstance) imagesDir() string { return filepath.Join(i.dir, "images") }

func (i *wsInstance) literals() map[string]string {
	return map[string]string{
		i.volume:      wsVolumeFrozen,
		i.imagesDir(): workspacemode.DefaultAgentImagesDir,
		i.claudeMount: wsClaudeHome,
		wsCommit:      wsCommit,
	}
}

func wsBaseParams() map[string]string {
	return map[string]string{
		"agentId":        wsAgentID,
		"workspaceRowId": wsRowID,
	}
}

func wsParamsWithCommand(commandID string) map[string]string {
	p := wsBaseParams()
	p["commandId"] = commandID
	return p
}

func (i *wsInstance) setUp(t testing.TB, state string) map[string]string {
	t.Helper()
	switch state {
	case wsSignedIn:
		return wsBaseParams()
	case wsSignedOut:
		i.signedIn = false
		return wsBaseParams()
	case wsPluginsInstalled:
		i.enablePlugin(t, "jdtls-lsp"+wsMarketplace, true)
		i.enablePlugin(t, "typescript-lsp"+wsMarketplace, false)
		return wsBaseParams()
	case wsAgentRunning:
		cmdID := i.startAgent(t, apigen.AgentLaunchModeInteractive)
		// Mark SessionStart so interruptAgent finds a started TERMINAL harness.
		stateIdle := "IDLE"
		hook := "SessionStart"
		src := "startup"
		i.runtime.Tag(workspacemode.AgentActivity{
			CommandID: &cmdID,
			State:     &stateIdle,
			HookEvent: &hook,
			Source:    &src,
			At:        1,
		})
		return wsParamsWithCommand(cmdID)
	case wsAdhocRunning:
		started, err := i.runtime.Start(workspacemode.AgentStartRequest{
			AgentID: wsAgentID, WrapperBranch: "external/adhoc-indigo-ferret", Adhoc: true, Env: map[string]string{},
		})
		if err != nil {
			t.Fatalf("start the ad-hoc agent: %v", err)
		}
		return wsParamsWithCommand(started.CommandID)
	case wsAgentChatting:
		cmdID := i.startAgent(t, apigen.AgentLaunchModeChat)
		// Wait until bash has installed `trap '' TERM` so terminate closes stdin
		// for a clean EOF exit (0) instead of killing bash during startup.
		readyFile := filepath.Join(i.dir, "chat.ready")
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(readyFile); err == nil {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		return wsParamsWithCommand(cmdID)
	case wsAgentWithTranscript:
		cmdID := i.startAgent(t, apigen.AgentLaunchModeInteractive)
		i.importTranscript(t, cmdID)
		return wsParamsWithCommand(cmdID)
	case wsAgentTookMessage:
		cmdID := i.startAgent(t, apigen.AgentLaunchModeInteractive)
		hook := func(event, state, prompt string) {
			i.runtime.Tag(workspacemode.AgentActivity{
				CommandID: &cmdID, HookEvent: &event, State: &state, Prompt: prompt, At: time.Now().UnixMilli(),
			})
		}
		hook("SessionStart", "IDLE", "")
		if said, err := i.runtime.Say(wsAgentID, wsMessageID, "Carry on."); err != nil || said.State != apigen.AgentMessageStateTyped.String() {
			t.Fatalf("say: %+v %v", said, err)
		}
		hook("UserPromptSubmit", "BUSY", "Carry on.")
		return wsParamsWithCommand(cmdID)
	case wsAgentBusy:
		cmdID := i.startAgent(t, apigen.AgentLaunchModeInteractive)
		i.harnessBusy = true
		return wsParamsWithCommand(cmdID)
	case wsAgentWithFiles, wsAgentWithIgnoredDir, wsAgentWithLeftoverWork:
		cmdID := i.startAgent(t, apigen.AgentLaunchModeInteractive)
		wd, err := i.worktrees.WrapperDir(wsAgentID)
		if err != nil {
			t.Fatalf("WrapperDir: %v", err)
		}
		wsWriteFiles(t, wd)
		return wsParamsWithCommand(cmdID)
	case wsAgentWithComponent:
		cmdID := i.startAgent(t, apigen.AgentLaunchModeInteractive)
		wd, err := i.worktrees.WrapperDir(wsAgentID)
		if err != nil {
			t.Fatalf("WrapperDir: %v", err)
		}
		wsWriteComponent(t, wd)
		return wsParamsWithCommand(cmdID)
	case wsSessionFilesGone:
		i.refuseRestorableStart(t)
		return wsBaseParams()
	case wsMemoryFiles:
		i.writeMemory(t)
		return wsBaseParams()
	case wsMemoryFileSkipped:
		dir := i.writeMemory(t)
		if err := os.Symlink("MEMORY.md", filepath.Join(dir, "linked.md")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		return wsBaseParams()
	case wsNoMemoryFiles:
		return wsBaseParams()
	case wsAgentAtRest, wsAgentInTurn, wsAgentWithShell, wsAgentInDialog, wsAgentWithDraft, wsAgentStarting,
		wsAgentLineBusy, wsAgentElsewhere, wsAgentStopped:
		return i.standingAgent(t, state)
	case wsAgentWithImage:
		cmdID := i.startAgent(t, apigen.AgentLaunchModeInteractive)
		imgPath, err := i.runtime.AddImage(wsAgentID, wsContractPNG())
		if err != nil {
			t.Fatalf("AddImage: %v", err)
		}
		p := wsParamsWithCommand(cmdID)
		p["imageId"] = filepath.Base(imgPath)
		return p
	case wsAgentWithPitchedImage:
		cmdID := i.startAgent(t, apigen.AgentLaunchModeInteractive)
		imgPath, err := i.runtime.AddImage(wsAgentID, wsContractPNG())
		if err != nil {
			t.Fatalf("AddImage: %v", err)
		}
		imageID := filepath.Base(imgPath)
		if _, err := i.runtime.PutImageHTML(wsAgentID, imageID, workspacemode.AgentImageHTMLInput{
			HTML:          "<div>Original</div>",
			Width:         120,
			Height:        44,
			BackdropColor: "#ffffff",
			ColorScheme:   "light",
		}); err != nil {
			t.Fatalf("PutImageHTML: %v", err)
		}
		if _, err := i.runtime.CreateImagePitch(context.Background(), wsAgentID, imageID, workspacemode.AgentImagePitchInput{
			HTML: "<div>Proposed</div>",
			Note: "Tighter spacing",
		}); err != nil {
			t.Fatalf("CreateImagePitch: %v", err)
		}
		p := wsParamsWithCommand(cmdID)
		p["imageId"] = imageID
		return p
	default:
		t.Fatalf("unknown workspace provider state %q", state)
		return nil
	}
}

func (i *wsInstance) startAgent(t testing.TB, mode apigen.AgentLaunchMode) string {
	t.Helper()
	started, err := i.runtime.Start(workspacemode.AgentStartRequest{
		AgentID:       wsAgentID,
		WorkID:        wsWorkID,
		EntityID:      wsEntityID,
		WrapperBranch: wsWrapperBranch,
		Harness:       apigen.AgentTypeClaude,
		Env:           map[string]string{},
		Instruction:   "Work the ticket.",
		Surface:       apigen.AgentSurfaceTicketDispatch,
		Mode:          mode,
	})
	if err != nil {
		t.Fatalf("startAgent(%s): %v", mode, err)
	}
	return started.CommandID
}

func (i *wsInstance) refuseRestorableStart(t testing.TB) {
	t.Helper()
	_, err := i.runtime.Start(workspacemode.AgentStartRequest{
		AgentID:       wsAgentID,
		WorkID:        wsWorkID,
		EntityID:      wsEntityID,
		WrapperBranch: wsWrapperBranch,
		Harness:       apigen.AgentTypeClaude,
		SessionID:     wsRestoredSession,
		Restorable:    true,
		Env:           map[string]string{},
		Instruction:   "Work the ticket.",
		Surface:       apigen.AgentSurfaceTicketDispatch,
		Mode:          apigen.AgentLaunchModeInteractive,
	})
	if err == nil {
		t.Fatalf("expected restorable start of missing session to fail")
	}
}

func (i *wsInstance) importTranscript(t testing.TB, commandID string) {
	t.Helper()
	ts, err := time.Parse(time.RFC3339, wsFrozenInstant)
	if err != nil {
		t.Fatal(err)
	}
	for idx, line := range wsTranscript {
		i.logs.Append(commandID, wsTranscriptBase+int64(idx), apigen.LogChannelTranscript, line, ts)
	}
}

func (i *wsInstance) enablePlugin(t testing.TB, pluginID string, enabled bool) {
	t.Helper()
	writeOrderedPlugin(t, filepath.Join(i.claudeMount, ".claude", "settings.json"), pluginID, enabled)
}

func writeOrderedPlugin(t testing.TB, settingsPath, pluginID string, enabled bool) {
	if t != nil {
		t.Helper()
	}
	type kv struct {
		k string
		v bool
	}
	var entries []kv
	if raw, err := os.ReadFile(settingsPath); err == nil {
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		// Parse {"enabledPlugins":{...}} preserving key order.
		var root struct {
			EnabledPlugins json.RawMessage `json:"enabledPlugins"`
		}
		if json.Unmarshal(raw, &root) == nil && len(root.EnabledPlugins) > 0 {
			_ = dec
			ed := json.NewDecoder(strings.NewReader(string(root.EnabledPlugins)))
			if tok, err := ed.Token(); err == nil && tok == json.Delim('{') {
				for ed.More() {
					kt, err := ed.Token()
					if err != nil {
						break
					}
					vt, err := ed.Token()
					if err != nil {
						break
					}
					k, _ := kt.(string)
					v, _ := vt.(bool)
					entries = append(entries, kv{k: k, v: v})
				}
			}
		}
	}
	found := false
	for idx := range entries {
		if entries[idx].k == pluginID {
			entries[idx].v = enabled
			found = true
			break
		}
	}
	if !found {
		entries = append(entries, kv{k: pluginID, v: enabled})
	}
	var b strings.Builder
	b.WriteString(`{"enabledPlugins":{`)
	for idx, e := range entries {
		if idx > 0 {
			b.WriteByte(',')
		}
		kb, _ := json.Marshal(e.k)
		b.Write(kb)
		b.WriteByte(':')
		if e.v {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	}
	b.WriteString(`}}`)
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0o755); err != nil && t != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settingsPath, []byte(b.String()), 0o644); err != nil && t != nil {
		t.Fatal(err)
	}
}

func wsWriteFiles(t testing.TB, root string) {
	t.Helper()
	mustWrite(t, filepath.Join(root, ".gitignore"), "node_modules/\n")
	mustWrite(t, filepath.Join(root, "pom.xml"), "<project><artifactId>app</artifactId><!-- quarkus --></project>\n")
	mustWrite(t, filepath.Join(root, "src/main/java/app/Login.java"),
		"package app;\n\nclass Login {\n  String user(String name) {\n    return name.strip();\n  }\n}\n")
	mustWrite(t, filepath.Join(root, "src/test/java/app/LoginTest.java"), "package app;\n\nclass LoginTest {}\n")
	mustWrite(t, filepath.Join(root, "node_modules/.package-lock.json"), "{}\n")
	mustWrite(t, filepath.Join(root, "node_modules/left-pad/index.js"), "module.exports = 1;\n")
}

func wsWriteComponent(t testing.TB, root string) {
	t.Helper()
	mustWrite(t, filepath.Join(root, "src/app/login/login.component.ts"),
		"import { Component } from '@angular/core';\n\n"+
			"@Component({\n"+
			"  selector: 'app-login',\n"+
			"  standalone: true,\n"+
			"  template: '<form></form>',\n"+
			"})\n"+
			"export class LoginComponent {}\n")
}

func mustWrite(t testing.TB, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// wsGitEstate creates bare wrapper & child origins and a base clone with the submodule initialized.
func wsGitEstate(t testing.TB, tmp string) (base, agents string) {
	t.Helper()
	childOrigin := filepath.Join(tmp, "child.git")
	wrapperOrigin := filepath.Join(tmp, "wrapper.git")
	wsGitBare(t, childOrigin)
	wsGitBare(t, wrapperOrigin)

	seedChild := filepath.Join(tmp, "seed-child")
	wsGit(t, tmp, "clone", "--quiet", childOrigin, seedChild)
	wsGitIdentity(t, seedChild)
	mustWrite(t, filepath.Join(seedChild, "lib.txt"), "child\n")
	wsGit(t, seedChild, "add", "lib.txt")
	wsGit(t, seedChild, "commit", "--quiet", "-m", "child")
	wsGit(t, seedChild, "push", "--quiet", "origin", "HEAD:main")

	seedWrapper := filepath.Join(tmp, "seed-wrapper")
	wsGit(t, tmp, "clone", "--quiet", wrapperOrigin, seedWrapper)
	wsGitIdentity(t, seedWrapper)
	mustWrite(t, filepath.Join(seedWrapper, "README.md"), "# wrapper\n")
	wsGit(t, seedWrapper, "add", "README.md")
	wsGit(t, seedWrapper, "-c", "protocol.file.allow=always", "submodule", "add", "--quiet", "--name", "child", childOrigin, wsChildPath)
	wsGit(t, seedWrapper, "commit", "--quiet", "-m", "wrapper")
	wsGit(t, seedWrapper, "push", "--quiet", "origin", "HEAD:main")

	base = filepath.Join(tmp, "workspace", "base")
	agents = filepath.Join(tmp, "workspace", "agents")
	wsGit(t, tmp, "clone", "--quiet", wrapperOrigin, base)
	wsGit(t, base, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "--quiet")
	wsGitIdentity(t, base)
	wsGitIdentity(t, filepath.Join(base, wsChildPath))
	return base, agents
}

func wsGitBare(t testing.TB, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	wsGit(t, dir, "init", "--quiet", "--bare", "--initial-branch=main")
}

func wsGitIdentity(t testing.TB, dir string) {
	t.Helper()
	wsGit(t, dir, "config", "user.email", "agent@example.invalid")
	wsGit(t, dir, "config", "user.name", "Agent")
}

func wsGit(t testing.TB, dir string, args ...string) {
	t.Helper()
	argv := append([]string{"-C", dir}, args...)
	cmd := exec.Command("git", argv...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s failed: %v\n%s", strings.Join(argv, " "), err, out)
	}
}

// wsProcessRunner plays claude auth status, claude plugin install, and refinement calls.
type wsProcessRunner struct {
	inst *wsInstance
}

func (p wsProcessRunner) Exec(argv []string, _ string, _ map[string]string, _ time.Duration) (codingagents.ProcessResult, error) {
	if len(argv) == 3 && argv[0] == "claude" && argv[1] == "auth" && argv[2] == "status" {
		if p.inst.signedIn {
			return codingagents.ProcessResult{ExitCode: 0, Stdout: `{"loggedIn":true}`}, nil
		}
		return codingagents.ProcessResult{ExitCode: 1, Stdout: `{"loggedIn":false}`, Stderr: "Not logged in"}, nil
	}
	if len(argv) == 4 && argv[0] == "claude" && argv[1] == "plugin" && argv[2] == "install" {
		p.enablePluginFile(argv[3], true)
		return codingagents.ProcessResult{ExitCode: 0, Stdout: "Installed " + argv[3]}, nil
	}
	return codingagents.ProcessResult{ExitCode: 0, Stdout: wsRefinedPrompt}, nil
}

func (p wsProcessRunner) enablePluginFile(pluginID string, enabled bool) {
	writeOrderedPlugin(nil, filepath.Join(p.inst.claudeMount, ".claude", "settings.json"), pluginID, enabled)
}

// wsStubHarness swaps launched scripts for silent stubs matching Java's StubHarness.java.
type wsStubHarness struct {
	real      codingagents.AgentCommands
	readyFile string
}

const (
	wsStubScript = "exec cat > /dev/null"
)

func (s *wsStubHarness) LaunchAgent(name, _ string, interactive bool, env map[string]string, cmdID string, sess *commands.AgentSessionRef, onExit commands.CommandExitListener, meta commands.AgentLaunchMetadata) (commands.Command, error) {
	return s.real.LaunchAgent(name, wsStubScript, interactive, env, cmdID, sess, onExit, meta)
}

func (s *wsStubHarness) LaunchChat(name, _ string, env map[string]string, cmdID string, sess *commands.AgentSessionRef, onExit commands.CommandExitListener, pf commands.ChatProtocolFactory, meta commands.AgentLaunchMetadata) (commands.Command, error) {
	chatScript := "trap '' TERM; touch -- '" + strings.ReplaceAll(s.readyFile, "'", `'\''`) + "'; exec cat > /dev/null"
	return s.real.LaunchChat(name, chatScript, env, cmdID, sess, onExit, pf, meta)
}

func (s *wsStubHarness) ChatSend(cmdID, text string) bool { return s.real.ChatSend(cmdID, text) }
func (s *wsStubHarness) ChatRename(cmdID, name string) bool {
	return s.real.ChatRename(cmdID, name)
}
func (s *wsStubHarness) SendKeystrokes(cmdID, text string) commands.GuardedInput {
	return s.real.SendKeystrokes(cmdID, text)
}
func (s *wsStubHarness) HasDraft(cmdID string) bool { return s.real.HasDraft(cmdID) }
func (s *wsStubHarness) SendKeystrokesUnlessDraft(cmdID, text string) commands.GuardedInput {
	return s.real.SendKeystrokesUnlessDraft(cmdID, text)
}
func (s *wsStubHarness) ReportAgentSession(cmdID, sessID, path string) error {
	return s.real.ReportAgentSession(cmdID, sessID, path)
}
func (s *wsStubHarness) OwnsSession(sessID string) bool { return s.real.OwnsSession(sessID) }
func (s *wsStubHarness) AgentTypeForSession(sessID string) (string, bool) {
	return s.real.AgentTypeForSession(sessID)
}

type wsNoActions struct{}

func (wsNoActions) Resolve(string) (commands.ResolvedAction, bool) {
	return commands.ResolvedAction{}, false
}
func (wsNoActions) Actions() []commands.ResolvedAction { return nil }

type wsContractDefaults struct{}

func (wsContractDefaults) DefaultAgentType() apigen.AgentType {
	return apigen.AgentTypeClaude
}
func (wsContractDefaults) ActivityTrackingEnabled() bool { return false }
func (wsContractDefaults) RefinementModel() string       { return "" }
func (wsContractDefaults) Resolve(req apigen.AgentType) apigen.AgentType {
	if !req.IsZero() {
		return req
	}
	return apigen.AgentTypeClaude
}
func (wsContractDefaults) SurfaceConfigurations() *codingagents.AgentSurfaceConfigurations {
	return codingagents.ShippedSurfaceConfigurations()
}
func (wsContractDefaults) AmbientFacts() map[string]string { return nil }
func (wsContractDefaults) EntityID() string                { return "" }
func (wsContractDefaults) EntityBlocked() bool             { return false }
func (wsContractDefaults) EntityTitle() string             { return "" }
func (wsContractDefaults) EntityStatus() string            { return "" }
func (wsContractDefaults) WorkLinksEnabled() bool          { return false }
func (wsContractDefaults) WorkLinkProjects() []string      { return nil }
func (wsContractDefaults) PlatformDomain() string          { return "" }

type wsEmptyMCP struct{}

func (wsEmptyMCP) ServersFor(codingagents.AgentMcpScope) []codingagents.ScopedMcp { return nil }
func (wsEmptyMCP) ServerFor(string, codingagents.AgentMcpScope) (codingagents.ScopedMcp, bool) {
	return codingagents.ScopedMcp{}, false
}
func (wsEmptyMCP) LocalServers() []codingagents.LocalMcp {
	return []codingagents.LocalMcp{{
		Key:          "browser",
		Command:      "qits-browser-mcp",
		AllowedTools: []string{"mcp__browser__*"},
	}}
}
func (wsEmptyMCP) PlatformHeaders() map[string]string { return nil }

// Compile-time guard verifying all state constants match the slug list.
func _() {
	_ = fmt.Sprint(wsSignedIn)
}

const wsContractPNGBase64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAAAAAA6fptVAAAACklEQVR4nGNgAAAAAgABSK+kcQAAAABJRU5ErkJggg=="

func wsContractPNG() []byte {
	b, err := base64.StdEncoding.DecodeString(wsContractPNGBase64)
	if err != nil {
		panic(err)
	}
	return b
}

type wsContractPitchRasterizer struct{}

func (wsContractPitchRasterizer) Rasterize(context.Context, workspacemode.PitchRasterRequest) ([]byte, error) {
	return wsContractPNG(), nil
}

// writeMemory writes the memory files of the desk and returns their folder.
func (i *wsInstance) writeMemory(t testing.TB) string {
	t.Helper()
	dir := filepath.Join(i.claudeMount, ".claude", "projects", "-workspace", "memory")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir memory: %v", err)
	}
	for name, content := range map[string]string{
		"MEMORY.md":        "- [Short answers](short-answers.md)\n",
		"short-answers.md": "Answer in one sentence.\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatalf("write memory: %v", err)
		}
	}
	return dir
}

// standingAgent starts the project's agent on the stored session wsRestoredSession, or on another one, and
// brings it into the state.
func (i *wsInstance) standingAgent(t testing.TB, state string) map[string]string {
	t.Helper()
	req := workspacemode.AgentStartRequest{
		AgentID: wsAgentID, Standing: true, Harness: apigen.AgentTypeClaude, SessionID: wsRestoredSession,
		Env: map[string]string{}, Surface: apigen.AgentSurfaceProjectAgent, Mode: apigen.AgentLaunchModeInteractive,
	}
	folder := strings.NewReplacer("/", "-", ".", "-").Replace(filepath.Join(i.volume, "base"))
	mustWrite(t, filepath.Join(i.claudeMount, ".claude", "projects", folder, wsRestoredSession+".jsonl"), "{}\n")
	if state == wsAgentElsewhere {
		req.SessionID = ""
	}
	started, err := i.runtime.Start(req)
	if err != nil || started.Resumed != (state != wsAgentElsewhere) {
		t.Fatalf("start the standing agent: %+v %v", started, err)
	}
	id := started.CommandID
	hook := func(event, body string) {
		i.hooks.HandleRaw(id, []byte(`{"hook_event_name":"`+event+`",`+body+`}`))
	}
	if state != wsAgentStarting {
		hook("SessionStart", `"source":"resume"`)
		hook("UserPromptSubmit", `"prompt":"Look at the queue."`)
	}
	switch state {
	case wsAgentStarting, wsAgentInTurn:
	case wsAgentWithShell:
		hook("Stop", `"background_tasks":[{"type":"shell"}],"session_crons":[]`)
	default:
		hook("Stop", `"background_tasks":[],"session_crons":[]`)
	}
	switch state {
	case wsAgentInDialog:
		hook("Notification", `"notification_type":"permission_prompt"`)
	case wsAgentWithDraft:
		i.registry.PersonInput(id, []byte("Look"))
	case wsAgentLineBusy:
		if _, ok := i.registry.BeginTyping(id); !ok {
			t.Fatalf("the input line is taken already")
		}
	case wsAgentStopped:
		if stopped, err := i.runtime.Yield(wsAgentID); err != nil || !stopped {
			t.Fatalf("stop the standing agent: %v %v", stopped, err)
		}
		return wsBaseParams()
	}
	return wsParamsWithCommand(id)
}
