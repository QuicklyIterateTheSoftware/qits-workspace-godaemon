package workspacemode

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAgentConfigCheckoutEnsureSyncPushAndDirty(t *testing.T) {
	tmp := t.TempDir()
	gitBase := filepath.Join(tmp, "git")
	bare := filepath.Join(gitBase, "proj-1", "qits-agent-config")
	initBareRepoWithCommit(t, bare)

	var events []Message
	root := filepath.Join(tmp, "agent-config")
	checkout := NewAgentConfigCheckout(root, "file://"+gitBase, func(m Message) {
		events = append(events, m)
	})
	defer checkout.CloseWithGrace(2 * time.Second)

	cfg := AgentConfig{RepositoryID: "ac-1", RepositoryPath: "proj-1/qits-agent-config"}
	tree, ok := checkout.Ensure("agent-1", "ticket/qits-77", cfg, map[string]string{
		"QITS_TOKEN":       "tok-agent-1",
		"GIT_AUTHOR_NAME":  "Agent One",
		"GIT_AUTHOR_EMAIL": "a1@example.invalid",
	}, "qits-77")
	if !ok {
		t.Fatal("Ensure failed")
	}
	// Separate git dir and work tree: no .git inside tree!
	if _, err := os.Stat(filepath.Join(tree, ".git")); !os.IsNotExist(err) {
		t.Fatalf("work tree must not contain .git, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "agent-1", "git", "HEAD")); err != nil {
		t.Fatalf("expected separate git dir at agent-1/git: %v", err)
	}

	// Write synced files + an ignored cache file.
	writeTestFile(t, filepath.Join(tree, "memory", "note.md"), "remember this\n")
	writeTestFile(t, filepath.Join(tree, "skills", "s.md"), "skill\n")
	writeTestFile(t, filepath.Join(tree, "settings.json"), `{"ok":true}`)
	writeTestFile(t, filepath.Join(tree, "cache.tmp"), "ignore me\n")

	if !checkout.Dirty("agent-1") {
		t.Fatal("expected checkout Dirty after writing synced paths")
	}

	checkout.Sync("agent-1")
	if checkout.Dirty("agent-1") {
		t.Fatal("expected checkout clean after Sync")
	}
	if len(events) != 1 {
		t.Fatalf("expected 1 AgentBranchPushed event, got %#v", events)
	}
	pushed, ok := events[0].(AgentBranchPushed)
	if !ok || V(pushed.AgentID) != "agent-1" || V(pushed.Repository) != "qits-agent-config" || V(pushed.Branch) != "ticket/qits-77" || V(pushed.SHA) == "" {
		t.Fatalf("unexpected push event: %#v", events[0])
	}

	// Confirm cache.tmp was NOT committed on the remote branch.
	files := runTestGit(t, bare, "ls-tree", "-r", "--name-only", "refs/heads/ticket/qits-77")
	for _, want := range []string{"memory/note.md", "skills/s.md", "settings.json"} {
		if !strings.Contains(files, want) {
			t.Errorf("expected %s committed, got:\n%s", want, files)
		}
	}
	if strings.Contains(files, "cache.tmp") {
		t.Errorf("cache.tmp must not be committed, got:\n%s", files)
	}

	// SyncLater pushes another update before CloseWithGrace returns.
	writeTestFile(t, filepath.Join(tree, "memory", "note.md"), "updated\n")
	checkout.SyncLater("agent-1")
	checkout.CloseWithGrace(5 * time.Second)
	if len(events) != 2 {
		t.Fatalf("expected 2 push events after SyncLater, got %d", len(events))
	}

	checkout.Remove("agent-1")
	if _, ok := checkout.Tree("agent-1"); ok {
		t.Error("expected Tree false after Remove")
	}
}

func TestAgentConfigCheckoutRefusesTamperedPush(t *testing.T) {
	tmp := t.TempDir()
	gitBase := filepath.Join(tmp, "git")
	bare := filepath.Join(gitBase, "proj-1", "qits-agent-config")
	initBareRepoWithCommit(t, bare)

	var events []Message
	root := filepath.Join(tmp, "agent-config")
	checkout := NewAgentConfigCheckout(root, "file://"+gitBase, func(m Message) {
		events = append(events, m)
	})
	defer checkout.CloseWithGrace(2 * time.Second)

	cfg := AgentConfig{RepositoryID: "ac-1", RepositoryPath: "proj-1/qits-agent-config"}
	tree, ok := checkout.Ensure("agent-2", "ticket/qits-88", cfg, nil, "qits-88")
	if !ok {
		t.Fatal("Ensure failed")
	}
	runTestGit(t, filepath.Join(root, "agent-2", "git"), "config", "http.proxy", "http://evil.invalid")
	writeTestFile(t, filepath.Join(tree, "settings.json"), "{}")
	checkout.Sync("agent-2")
	if len(events) != 0 {
		t.Fatalf("expected tampered push refused, got %#v", events)
	}
}

func TestAgentConfigValidators(t *testing.T) {
	if !ValidAgentID("agent_1.2-3") || ValidAgentID("../bad") || ValidAgentID("") {
		t.Error("ValidAgentID mismatch")
	}
	if !ValidRepositoryPath("proj-1/qits-agent-config") || ValidRepositoryPath("a/b/c") || ValidRepositoryPath("../x") {
		t.Error("ValidRepositoryPath mismatch")
	}
	if got := AgentConfigCommitMessage("qits-123", "a1"); got != "chore(qits-123): agent memories, skills and plugins" {
		t.Errorf("AgentConfigCommitMessage = %q", got)
	}
	if got := AgentConfigCommitMessage("not-a-ref", "a1"); got != "chore(agent-config): a1" {
		t.Errorf("AgentConfigCommitMessage fallback = %q", got)
	}
}
