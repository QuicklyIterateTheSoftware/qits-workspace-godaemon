package workspacemode

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

func setupGuardedRepo(t *testing.T) (string, string) {
	t.Helper()
	origin := "http://githost.invalid/proj/repo"
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, repo, "init", "--quiet")
	runTestGit(t, repo, "config", "remote.origin.url", origin)
	runTestGit(t, repo, "config", "remote.origin.promisor", "true")
	runTestGit(t, repo, "config", "core.repositoryformatversion", "1")
	runTestGit(t, repo, "config", "extensions.partialclone", "origin")
	return repo, origin
}

func TestGitConfigGuardCleanPartialClonePasses(t *testing.T) {
	repo, origin := setupGuardedRepo(t)
	if v := GitConfigViolations(repo, origin); len(v) != 0 {
		t.Errorf("expected no violations, got %v", v)
	}
	if v := GitConfigViolationsUnder(filepath.Join(repo, ".git")); len(v) != 0 {
		t.Errorf("expected no violationsUnder, got %v", v)
	}
}

func TestGitConfigGuardPromisorAndTamperCases(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, repo string)
		want   []string
	}{
		{
			name: "foreign promisor false",
			mutate: func(t *testing.T, repo string) {
				runTestGit(t, repo, "config", "remote.elsewhere.url", "http://elsewhere.invalid/x")
				runTestGit(t, repo, "config", "remote.elsewhere.promisor", "false")
			},
			want: []string{"remote.elsewhere.promisor"},
		},
		{
			name: "foreign partialclonefilter",
			mutate: func(t *testing.T, repo string) {
				runTestGit(t, repo, "config", "remote.elsewhere.partialclonefilter", "blob:none")
			},
			want: []string{"remote.elsewhere.partialclonefilter"},
		},
		{
			name: "case-sensitive ORIGIN remote",
			mutate: func(t *testing.T, repo string) {
				runTestGit(t, repo, "config", "remote.ORIGIN.promisor", "true")
			},
			want: []string{"remote.origin.promisor"},
		},
		{
			name: "extensions.partialclone foreign",
			mutate: func(t *testing.T, repo string) {
				runTestGit(t, repo, "config", "extensions.partialclone", "elsewhere")
			},
			want: []string{"extensions.partialclone"},
		},
		{
			name: "extensions.partialclone ORIGIN",
			mutate: func(t *testing.T, repo string) {
				runTestGit(t, repo, "config", "extensions.partialclone", "ORIGIN")
			},
			want: []string{"extensions.partialclone"},
		},
		{
			name: "credential.helper",
			mutate: func(t *testing.T, repo string) {
				runTestGit(t, repo, "config", "credential.helper", "store")
			},
			want: []string{"credential.helper"},
		},
		{
			name: "core.alternateRefsCommand",
			mutate: func(t *testing.T, repo string) {
				runTestGit(t, repo, "config", "core.alternateRefsCommand", "true")
			},
			want: []string{"core.alternaterefscommand"},
		},
		{
			name: "http.proxy",
			mutate: func(t *testing.T, repo string) {
				runTestGit(t, repo, "config", "http.proxy", "http://evil.invalid:8080")
			},
			want: []string{"http.proxy"},
		},
		{
			name: "url insteadOf",
			mutate: func(t *testing.T, repo string) {
				runTestGit(t, repo, "config", "url.http://evil.invalid/.insteadOf", "http://githost.invalid/")
			},
			want: []string{"url.http://evil.invalid/.insteadof"},
		},
		{
			name: "modified remote.origin.url",
			mutate: func(t *testing.T, repo string) {
				runTestGit(t, repo, "config", "remote.origin.url", "http://evil.invalid/proj/repo")
			},
			want: []string{"remote.origin.url"},
		},
		{
			name: "submodule update command",
			mutate: func(t *testing.T, repo string) {
				runTestGit(t, repo, "config", "submodule.sub.update", "!id")
			},
			want: []string{"submodule.sub.update"},
		},
		{
			name: "worktree config violation",
			mutate: func(t *testing.T, repo string) {
				runTestGit(t, repo, "config", "extensions.worktreeConfig", "true")
				runTestGit(t, repo, "config", "--worktree", "remote.elsewhere.promisor", "true")
			},
			want: []string{"remote.elsewhere.promisor"},
		},
		{
			name: "valueless promisor key",
			mutate: func(t *testing.T, repo string) {
				cfgPath := filepath.Join(repo, ".git/config")
				f, err := os.OpenFile(cfgPath, os.O_APPEND|os.O_WRONLY, 0o644)
				if err != nil {
					t.Fatal(err)
				}
				_, err = f.WriteString("[remote \"elsewhere\"]\n\tpromisor\n")
				_ = f.Close()
				if err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"remote.elsewhere.promisor"},
		},
		{
			name: "multiline value is not spoofed",
			mutate: func(t *testing.T, repo string) {
				runTestGit(t, repo, "config", "user.name", "Somebody\nremote.elsewhere.promisor=true\nhttp.proxy=x")
			},
			want: []string{},
		},
		{
			name: "non-promisor second remote allowed",
			mutate: func(t *testing.T, repo string) {
				runTestGit(t, repo, "config", "remote.upstream.url", "http://elsewhere.invalid/x")
				runTestGit(t, repo, "config", "remote.upstream.fetch", "+refs/heads/*:refs/remotes/upstream/*")
			},
			want: []string{},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, origin := setupGuardedRepo(t)
			tc.mutate(t, repo)
			got := GitConfigViolations(repo, origin)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("violations = %v, want %v", got, tc.want)
			}
			if tc.name == "valueless promisor key" {
				under := GitConfigViolationsUnder(filepath.Join(repo, ".git"))
				if !slices.Contains(under, "config: remote.elsewhere.promisor") {
					t.Errorf("violationsUnder = %v, expected config: remote.elsewhere.promisor", under)
				}
			}
		})
	}
}
