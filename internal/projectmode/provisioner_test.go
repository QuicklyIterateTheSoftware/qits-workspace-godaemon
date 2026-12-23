package projectmode

import (
	"qits.wohlben.eu/qits-workspace-godaemon/internal/secrets"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func runGit(t *testing.T, globalCfg, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+globalCfg, "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil && args[0] != "symbolic-ref" {
		t.Fatalf("git %s failed in %s: %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeTestGitConfig(t *testing.T, dir string) string {
	t.Helper()
	cfg := filepath.Join(dir, "gitconfig")
	content := "[user]\n\tname = t\n\temail = t@example.invalid\n" +
		"[init]\n\tdefaultBranch = main\n" +
		"[protocol]\n\tallow = always\n"
	if err := os.WriteFile(cfg, []byte(content), 0o600); err != nil {
		t.Fatalf("write gitconfig: %v", err)
	}
	return cfg
}

func TestProvisionerPureHelpers(t *testing.T) {
	const base = "http://qits-githost:8080/git"

	var msgs []Message
	got, ok := GitBase(ProvisionEnv{ProjectID: "p1", RepoName: "wrap", GitBaseURL: base + "/"}, func(m Message) { msgs = append(msgs, m) })
	if !ok || got != base || len(msgs) != 0 {
		t.Fatalf("GitBase got (%q, %v) msgs=%v", got, ok, msgs)
	}

	got, ok = GitBase(ProvisionEnv{ProjectID: "p1", RepoName: "wrap"}, func(m Message) { msgs = append(msgs, m) })
	if ok || got != "" || len(msgs) != 1 {
		t.Fatalf("expected missing GitBase refusal with 1 WARN, got (%q, %v) msgs=%v", got, ok, msgs)
	}

	if u := RootURL(base, ProvisionEnv{ProjectID: "p1", RepoName: "wrap"}); u != base+"/p1/wrap" {
		t.Fatalf("RootURL scoped = %q", u)
	}
	if u := RootURL(base, ProvisionEnv{RepoName: "wrap"}); u != base+"/wrap" {
		t.Fatalf("RootURL flat = %q", u)
	}
	if u := SiblingURL(base, ProvisionEnv{ProjectID: "p1", RepoName: "wrap"}, "https://github.com/o/qits-idp.git"); u != base+"/p1/qits-idp" {
		t.Fatalf("SiblingURL scoped = %q", u)
	}
	if u := SiblingURL(base, ProvisionEnv{RepoName: "wrap"}, "https://github.com/o/qits-idp.git"); u != base+"/qits-idp" {
		t.Fatalf("SiblingURL flat = %q", u)
	}
	if !SameRemote(base+"/p/r", base+"/p/r/") || !SameRemote(base+"/p/r.git", base+"/p/r") || SameRemote("http://old/git/p/r", base+"/p/r") {
		t.Fatal("SameRemote behavior mismatch")
	}

	subs := ParseSubmodules("submodule.qits-idp.path services/qits-idp\nsubmodule.shared.path libs/shared\n\nnot-a-submodule\n")
	wantSubs := []Submodule{{Name: "qits-idp", Path: "services/qits-idp"}, {Name: "shared", Path: "libs/shared"}}
	if !reflect.DeepEqual(subs, wantSubs) {
		t.Fatalf("ParseSubmodules = %#v, want %#v", subs, wantSubs)
	}

	for in, want := range map[string]string{
		"https://h/o/foo.git": "foo",
		"/abs/foo.git":        "foo",
		"git@host:o/foo.git":  "foo",
		"../foo.git":          "foo",
		"foo":                 "foo",
	} {
		if b := Basename(in); b != want {
			t.Errorf("Basename(%q) = %q, want %q", in, b, want)
		}
	}

	wantAuth := map[string]string{
		"GIT_CONFIG_COUNT":   "2",
		"GIT_CONFIG_KEY_0":   "http.followRedirects",
		"GIT_CONFIG_VALUE_0": "false",
		"GIT_CONFIG_KEY_1":   "fetch.recurseSubmodules",
		"GIT_CONFIG_VALUE_1": "false",
	}
	if env := GitEnvironment(ProvisionEnv{GitBaseURL: base}); !reflect.DeepEqual(env, wantAuth) {
		t.Fatalf("GitEnvironment without a token = %v, want %v", env, wantAuth)
	}
	authEnv := GitEnvironment(ProvisionEnv{GitBaseURL: base + "/", GitAuthorization: "Bearer tok"})
	wantAuth["GIT_CONFIG_COUNT"] = "3"
	wantAuth["GIT_CONFIG_KEY_2"] = "http." + base + "/.extraHeader"
	wantAuth["GIT_CONFIG_VALUE_2"] = "Authorization: Bearer tok"
	if !reflect.DeepEqual(authEnv, wantAuth) {
		t.Fatalf("GitEnvironment = %v, want %v", authEnv, wantAuth)
	}
}

func TestProvisionerRefusesMissingIdentityOrGitBase(t *testing.T) {
	var msgs []Message
	if ProvisionInto(t.TempDir(), ProvisionEnv{ProjectID: "p1"}, func(m Message) { msgs = append(msgs, m) }) {
		t.Fatal("expected failure without repo name")
	}
	if _, ok := msgs[len(msgs)-1].(ProvisionFailed); !ok {
		t.Fatalf("expected ProvisionFailed, got %T", msgs[len(msgs)-1])
	}

	msgs = nil
	if ProvisionInto(t.TempDir(), ProvisionEnv{ProjectID: "p1", RepoName: "wrap"}, func(m Message) { msgs = append(msgs, m) }) {
		t.Fatal("expected failure without git base")
	}
	if pf, ok := msgs[len(msgs)-1].(ProvisionFailed); !ok || !strings.Contains(pf.Message, "git-base") {
		t.Fatalf("expected ProvisionFailed naming git-base, got %#v", msgs[len(msgs)-1])
	}
}

func TestProvisionerSelfCloneWithNestedAndAbsoluteSubmoduleRedirect(t *testing.T) {
	tmp := t.TempDir()
	gitCfg := writeTestGitConfig(t, tmp)
	t.Setenv("GIT_CONFIG_GLOBAL", gitCfg)
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")

	// Layout mirrors <gitBase>/<projectId>/<repoName> using file:// bare repos.
	gitBaseDir := filepath.Join(tmp, "git")
	projDir := filepath.Join(gitBaseDir, "proj-1")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Create leaf repo, mid repo (referencing leaf relatively), and wrapper repo
	// (referencing mid via an absolute bogus URL that MUST be redirected to the project sibling,
	// plus an unfetchable missing submodule that MUST be skipped with a WARN).
	work := filepath.Join(tmp, "build")
	leafWork := filepath.Join(work, "leaf")
	midWork := filepath.Join(work, "mid")
	wrapWork := filepath.Join(work, "wrap")
	for _, d := range []string{leafWork, midWork, wrapWork} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	runGit(t, gitCfg, leafWork, "init", "-q")
	if err := os.WriteFile(filepath.Join(leafWork, "leaf.txt"), []byte("leaf\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, gitCfg, leafWork, "add", "-A")
	runGit(t, gitCfg, leafWork, "commit", "-qm", "leaf init")
	leafBare := filepath.Join(projDir, "leaf")
	runGit(t, gitCfg, tmp, "clone", "--bare", "-q", leafWork, leafBare)

	runGit(t, gitCfg, midWork, "init", "-q")
	if err := os.WriteFile(filepath.Join(midWork, "mid.txt"), []byte("mid\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, gitCfg, midWork, "add", "-A")
	runGit(t, gitCfg, midWork, "commit", "-qm", "mid init")
	runGit(t, gitCfg, midWork, "remote", "add", "origin", "file://"+filepath.Join(projDir, "mid"))
	runGit(t, gitCfg, midWork, "submodule", "add", "-q", "--name", "leaf", "../leaf", "nested/leaf")
	runGit(t, gitCfg, midWork, "commit", "-qm", "add leaf")
	midBare := filepath.Join(projDir, "mid")
	runGit(t, gitCfg, tmp, "clone", "--bare", "-q", midWork, midBare)

	runGit(t, gitCfg, wrapWork, "init", "-q")
	if err := os.WriteFile(filepath.Join(wrapWork, "root.txt"), []byte("root\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, gitCfg, wrapWork, "add", "-A")
	runGit(t, gitCfg, wrapWork, "commit", "-qm", "wrap init")
	runGit(t, gitCfg, wrapWork, "remote", "add", "origin", "file://"+filepath.Join(projDir, "wrap"))
	runGit(t, gitCfg, wrapWork, "submodule", "add", "-q", "--name", "mid", "file://"+midBare, "components/mid")
	// Overwrite .gitmodules url to a bogus absolute URL to force redirect to sibling.
	runGit(t, gitCfg, wrapWork, "config", "-f", ".gitmodules", "submodule.mid.url", "https://example.invalid/org/mid.git")
	// Also add an unfetchable submodule entry pointing to a nonexistent sibling.
	runGit(t, gitCfg, wrapWork, "submodule", "add", "-q", "--name", "missing", "file://"+leafBare, "components/missing")
	runGit(t, gitCfg, wrapWork, "config", "-f", ".gitmodules", "submodule.missing.url", "https://example.invalid/org/missing.git")
	runGit(t, gitCfg, wrapWork, "add", "-A")
	runGit(t, gitCfg, wrapWork, "commit", "-qm", "add submodules")
	wrapBare := filepath.Join(projDir, "wrap")
	runGit(t, gitCfg, tmp, "clone", "--bare", "-q", wrapWork, wrapBare)
	wantHead := runGit(t, gitCfg, wrapWork, "rev-parse", "HEAD")

	target := filepath.Join(tmp, "workspace")
	env := ProvisionEnv{
		ProjectID:  "proj-1",
		RepoName:   "wrap",
		GitBaseURL: "file://" + gitBaseDir,
	}
	var msgs []Message
	if !ProvisionInto(target, env, func(m Message) { msgs = append(msgs, m) }) {
		t.Fatalf("ProvisionInto failed; messages=%#v", msgs)
	}

	// Verify terminal Provisioned with matching HEAD.
	prov, ok := msgs[len(msgs)-1].(Provisioned)
	if !ok || prov.ProjectID != "proj-1" || prov.Head != wantHead {
		t.Fatalf("expected Provisioned(%q), got %#v", wantHead, msgs[len(msgs)-1])
	}

	// Verify nested submodule was materialized through redirect!
	if data, err := os.ReadFile(filepath.Join(target, "components", "mid", "nested", "leaf", "leaf.txt")); err != nil || string(data) != "leaf\n" {
		t.Fatalf("expected nested leaf file, got %q err=%v", data, err)
	}

	// Verify unfetchable submodule emitted a WARN and did not fail provision.
	foundWarn := false
	for _, m := range msgs {
		if log, ok := m.(DaemonLog); ok && log.Level == "WARN" && strings.Contains(log.Message, "missing") {
			foundWarn = true
		}
	}
	if !foundWarn {
		t.Fatalf("expected WARN for skipped missing submodule; messages=%#v", msgs)
	}

	// Restart: realign origin against a new base and ensure existing checkout is not wiped.
	marker := filepath.Join(target, "unpushed.txt")
	if err := os.WriteFile(marker, []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	msgs = nil
	if !ProvisionInto(target, env, func(m Message) { msgs = append(msgs, m) }) {
		t.Fatalf("second ProvisionInto failed; messages=%#v", msgs)
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "keep\n" {
		t.Fatalf("existing checkout was disturbed: %q err=%v", data, err)
	}
}

func TestProvisionerRealignOriginAndCheckoutMode(t *testing.T) {
	tmp := t.TempDir()
	gitCfg := writeTestGitConfig(t, tmp)
	t.Setenv("GIT_CONFIG_GLOBAL", gitCfg)
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")

	child := filepath.Join(tmp, "child")
	super := filepath.Join(tmp, "super")
	_ = os.MkdirAll(child, 0o755)
	_ = os.MkdirAll(super, 0o755)

	runGit(t, gitCfg, child, "init", "-q")
	_ = os.WriteFile(filepath.Join(child, "a"), []byte("a\n"), 0o644)
	runGit(t, gitCfg, child, "add", "-A")
	runGit(t, gitCfg, child, "commit", "-qm", "first")
	first := runGit(t, gitCfg, child, "rev-parse", "HEAD")
	_ = os.WriteFile(filepath.Join(child, "b"), []byte("b\n"), 0o644)
	runGit(t, gitCfg, child, "add", "-A")
	runGit(t, gitCfg, child, "commit", "-qm", "second")
	released := runGit(t, gitCfg, child, "rev-parse", "HEAD")

	runGit(t, gitCfg, super, "init", "-q")
	_ = os.WriteFile(filepath.Join(super, "x"), []byte("x\n"), 0o644)
	runGit(t, gitCfg, super, "add", "-A")
	runGit(t, gitCfg, super, "commit", "-qm", "root")
	runGit(t, gitCfg, super, "remote", "add", "origin", "file://"+super)
	runGit(t, gitCfg, super, "submodule", "add", "-q", "../child", "lib")
	runGit(t, gitCfg, super, "config", "-f", ".gitmodules", "submodule.lib.update", "merge")
	runGit(t, gitCfg, super, "add", "-A")
	runGit(t, gitCfg, super, "commit", "-qm", "add lib")

	lib := filepath.Join(super, "lib")
	runGit(t, gitCfg, lib, "checkout", "-q", "-B", "main", first)

	// Verify --checkout detaches lib at released instead of merging into main.
	MaterializeSubmodules("http://qits-githost:8080/git", ProvisionEnv{ProjectID: "p1", RepoName: "super"}, super, ".", 0, nil)
	if got := runGit(t, gitCfg, lib, "rev-parse", "HEAD"); got != released {
		t.Fatalf("lib HEAD = %s, want %s", got, released)
	}
	if sym := runGit(t, gitCfg, lib, "symbolic-ref", "-q", "HEAD"); sym != "" {
		t.Fatalf("expected detached HEAD, got %q", sym)
	}

	// Verify RealignOrigin updates superproject origin and recursively syncs submodule cached URL.
	newBase := "http://qits-githost:8080/git"
	var msgs []Message
	RealignOrigin(super, newBase, ProvisionEnv{ProjectID: "p1", RepoName: "super"}, func(m Message) { msgs = append(msgs, m) })
	if got := runGit(t, gitCfg, super, "config", "--get", "remote.origin.url"); got != newBase+"/p1/super" {
		t.Fatalf("super origin = %q", got)
	}
	if got := runGit(t, gitCfg, super, "config", "--get", "submodule.lib.url"); got != newBase+"/p1/child" {
		t.Fatalf("super cached submodule url = %q", got)
	}
	if got := runGit(t, gitCfg, lib, "config", "--get", "remote.origin.url"); got != newBase+"/p1/child" {
		t.Fatalf("lib origin = %q", got)
	}
	if len(msgs) == 0 {
		t.Fatal("expected INFO log when origin moved")
	}

	// Calling again when already aligned should emit nothing.
	msgs = nil
	RealignOrigin(super, newBase, ProvisionEnv{ProjectID: "p1", RepoName: "super"}, func(m Message) { msgs = append(msgs, m) })
	if len(msgs) != 0 {
		t.Fatalf("expected no log when origin already matches, got %#v", msgs)
	}

	// Trailing slash / .git suffix is not a move.
	msgs = nil
	RealignOrigin(super, newBase, ProvisionEnv{ProjectID: "p1", RepoName: "super.git/"}, func(m Message) { msgs = append(msgs, m) })
	if len(msgs) != 0 {
		t.Fatalf("expected no log for equivalent remote spelling, got %#v", msgs)
	}
}

func TestScrubDaemonEnv(t *testing.T) {
	in := []string{
		"PATH=/usr/bin",
		"QITS_TOKEN=keep-me",
		"QITS_TOKEN_SUBJECT=keep-sub",
		"QITS_DELIVERY_TOKEN=drop-del",
		"QITS_DELIVERY_TOKEN_SUBJECT=drop-del-sub",
		"QITS_PROJECTS_DAEMON_API_TOKEN=drop-api",
		"QITS_WORKSPACE_DAEMON_API_TOKEN=drop-ws-api",
	}
	got := secrets.ScrubDaemon(in)
	joined := strings.Join(got, "\n")
	for _, keep := range []string{"PATH=/usr/bin", "QITS_TOKEN=keep-me", "QITS_TOKEN_SUBJECT=keep-sub"} {
		if !strings.Contains(joined, keep) {
			t.Errorf("expected %q to be preserved in %v", keep, got)
		}
	}
	for _, drop := range []string{"QITS_DELIVERY_TOKEN=", "QITS_DELIVERY_TOKEN_SUBJECT=", "QITS_PROJECTS_DAEMON_API_TOKEN=", "QITS_WORKSPACE_DAEMON_API_TOKEN="} {
		if strings.Contains(joined, drop) {
			t.Errorf("expected %q to be scrubbed from %v", drop, got)
		}
	}
}

func TestProvisionIntoEdgeCases(t *testing.T) {
	// Missing RepoName fails fast.
	var msgs []Message
	if ProvisionInto(t.TempDir(), ProvisionEnv{ProjectID: "p1", GitBaseURL: "http://git"}, func(m Message) { msgs = append(msgs, m) }) {
		t.Fatal("expected failure without RepoName")
	}
	if _, ok := msgs[len(msgs)-1].(ProvisionFailed); !ok {
		t.Fatalf("expected ProvisionFailed, got %#v", msgs)
	}
	// Missing GitBaseURL fails fast.
	msgs = nil
	if ProvisionInto(t.TempDir(), ProvisionEnv{ProjectID: "p1", RepoName: "r1"}, func(m Message) { msgs = append(msgs, m) }) {
		t.Fatal("expected failure without GitBaseURL")
	}
	// Panic inside emit is recovered and emits ProvisionFailed via nil-safe guard? Use a panic-once emit.
	panicked := false
	ok := ProvisionInto(t.TempDir(), ProvisionEnv{ProjectID: "p1", RepoName: "r1"}, func(m Message) {
		if !panicked {
			panicked = true
			panic("emit boom")
		}
	})
	if ok {
		t.Fatal("expected false on panic")
	}
	// Already-checked-out repo skips clone and emits Provisioned.
	tmp := t.TempDir()
	gitCfg := filepath.Join(tmp, "gitconfig")
	_ = os.WriteFile(gitCfg, []byte("[user]\n\tname = T\n\temail = t@e.com\n[init]\n\tdefaultBranch = main\n"), 0o644)
	repo := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(repo, 0o755)
	runGit(t, gitCfg, repo, "init", "-q")
	_ = os.WriteFile(filepath.Join(repo, "f"), []byte("1"), 0o644)
	runGit(t, gitCfg, repo, "add", "f")
	runGit(t, gitCfg, repo, "commit", "-qm", "init")
	msgs = nil
	if !ProvisionInto(repo, ProvisionEnv{ProjectID: "p1", RepoName: "r1", GitBaseURL: "http://git"}, func(m Message) { msgs = append(msgs, m) }) {
		t.Fatalf("expected ProvisionInto on existing checkout to succeed: %#v", msgs)
	}
	// RealignOrigin on repo with no origin remote emits WARN and returns.
	msgs = nil
	RealignOrigin(repo, "http://git", ProvisionEnv{ProjectID: "p1", RepoName: "r1"}, func(m Message) { msgs = append(msgs, m) })
	if len(msgs) == 0 {
		t.Fatal("expected WARN when origin missing")
	}
	// Clone failure emits ProvisionFailed.
	badDest := filepath.Join(tmp, "bad-clone")
	msgs = nil
	if ProvisionInto(badDest, ProvisionEnv{ProjectID: "p1", RepoName: "missing", GitBaseURL: "file://" + tmp}, func(m Message) { msgs = append(msgs, m) }) {
		t.Fatal("expected clone failure")
	}
	// Depth cap short-circuits MaterializeSubmodules.
	MaterializeSubmodules("http://git", ProvisionEnv{ProjectID: "p1", RepoName: "r1"}, repo, ".", MaxSubmoduleDepth, nil)
	// Helpers: itoa negative, childRel nested, headOf non-repo, runStreaming missing binary.
	if itoa(-42) != "-42" || itoa(0) != "0" {
		t.Fatalf("unexpected itoa")
	}
	if childRel("sub", "nested") != "sub/nested" {
		t.Fatalf("unexpected childRel")
	}
	if headOf(t.TempDir()) != "" {
		t.Fatalf("expected empty headOf for non-repo")
	}
	if code := runStreaming([]string{"/no/such/bin-xyz"}, nil, t.TempDir(), func(Message) {}); code != 127 {
		t.Fatalf("expected 127, got %d", code)
	}
	// ParseSubmodules edge cases.
	if got := ParseSubmodules("badline\nsubmodule..path x\nsubmodule.foo.other x\nsubmodule.a.path lib/a\n"); len(got) != 1 || got[0].Name != "a" {
		t.Fatalf("unexpected ParseSubmodules: %+v", got)
	}
	// SiblingURL flat (no ProjectID) and RootURL flat.
	if got := RootURL("http://git", ProvisionEnv{RepoName: "r"}); got != "http://git/r" {
		t.Fatalf("unexpected flat RootURL: %q", got)
	}
	if got := SiblingURL("http://git", ProvisionEnv{RepoName: "r"}, "https://h/org/sib.git"); got != "http://git/sib" {
		t.Fatalf("unexpected flat SiblingURL: %q", got)
	}
}
