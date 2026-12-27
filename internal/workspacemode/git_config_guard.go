package workspacemode

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

var deniedGitConfigPrefixes = []string{
	"url.",
	"http.",
	"https.",
	"credential",
	"include.",
	"includeif.",
	"core.sshcommand",
	"core.askpass",
	"core.alternaterefscommand",
	"core.gitproxy",
	"core.hookspath",
	"core.fsmonitor",
	"protocol.",
	"remote.origin.pushurl",
	"remote.origin.proxy",
	"remote.origin.uploadpack",
	"remote.origin.receivepack",
	"remote.origin.vcs",
}

const originRemoteName = "origin"

// GitConfigViolations checks repository's --local and --worktree configs for tampered keys.
// An empty expectedOrigin skips remote.origin.url validation.
func GitConfigViolations(repository, expectedOrigin string) []string {
	if expectedOrigin == "" {
		return GitConfigViolationsMulti(repository, nil)
	}
	return GitConfigViolationsMulti(repository, []string{expectedOrigin})
}

// GitConfigViolationsMulti checks repository's --local and --worktree configs allowing any URL
// in acceptedOrigins for remote.origin.url. A nil acceptedOrigins skips origin URL checking. git takes the work tree from
// the command line, as it reads no config of a repository whose core.worktree is gone.
func GitConfigViolationsMulti(repository string, acceptedOrigins []string) []string {
	var found []string
	for _, scope := range []string{"--local", "--worktree"} {
		out := Git(repository, "--work-tree=.", "config", scope, "--includes", "--null", "--list")
		if out.OK() {
			checkGitConfigList(out.Stdout, acceptedOrigins, &found)
		}
	}
	return uniqueStrings(found)
}

// GitConfigViolationsUnder walks gitDir (up to depth 12) and inspects every config and
// config.worktree file it finds.
func GitConfigViolationsUnder(gitDir string) []string {
	info, err := os.Stat(gitDir)
	if err != nil || !info.IsDir() {
		return []string{}
	}
	var found []string
	err = filepath.WalkDir(gitDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			found = append(found, fmt.Sprintf("could not read %s: %s", gitDir, walkErr.Error()))
			return nil
		}
		rel, _ := filepath.Rel(gitDir, path)
		if rel != "." {
			depth := strings.Count(rel, string(filepath.Separator)) + 1
			if depth > 12 {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
		}
		if d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		name := d.Name()
		if name != "config" && name != "config.worktree" {
			return nil
		}
		out := Git(gitDir, "config", "--file", path, "--includes", "--null", "--list")
		var here []string
		checkGitConfigList(out.Stdout, nil, &here)
		for _, v := range here {
			found = append(found, rel+": "+v)
		}
		return nil
	})
	if err != nil {
		found = append(found, fmt.Sprintf("could not read %s: %s", gitDir, err.Error()))
	}
	if found == nil {
		return []string{}
	}
	return found
}

func checkGitConfigList(list string, acceptedOrigins []string, found *[]string) {
	for _, entry := range strings.Split(list, "\x00") {
		nl := strings.IndexByte(entry, '\n')
		listed := entry
		value := ""
		if nl >= 0 {
			listed = entry[:nl]
			value = entry[nl+1:]
		}
		if isJavaBlank(listed) {
			continue
		}
		key := strings.ToLower(listed)
		if IsDeniedGitConfigKey(key, value) || IsForeignPromisor(listed, value) {
			*found = append(*found, key)
		} else if acceptedOrigins != nil && key == "remote.origin.url" && !slices.Contains(acceptedOrigins, value) {
			*found = append(*found, "remote.origin.url")
		}
	}
}

// IsDeniedGitConfigKey reports whether a lower-cased git config key/value is forbidden.
func IsDeniedGitConfigKey(key, value string) bool {
	for _, prefix := range deniedGitConfigPrefixes {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return strings.HasPrefix(key, "submodule.") &&
		strings.HasSuffix(key, ".update") &&
		strings.HasPrefix(value, "!")
}

// IsForeignPromisor reports whether key (preserving subsection case as git emits it) marks
// any remote other than exact "origin" as a partial-clone promisor.
func IsForeignPromisor(key, value string) bool {
	if strings.EqualFold(key, "extensions.partialclone") {
		return value != originRemoteName
	}
	first := strings.IndexByte(key, '.')
	last := strings.LastIndexByte(key, '.')
	if last <= first || !strings.EqualFold(key[:first], "remote") {
		return false
	}
	variable := strings.ToLower(key[last+1:])
	return (variable == "promisor" || variable == "partialclonefilter") &&
		key[first+1:last] != originRemoteName
}

// gitConfigKeyNames is keys for a log: url.https://user:password@host/.insteadof becomes url.*.insteadof,
// as the middle of a key can be anything.
func gitConfigKeyNames(keys []string) []string {
	names := make([]string, 0, len(keys))
	for _, key := range keys {
		if first, last := strings.IndexByte(key, '.'), strings.LastIndexByte(key, '.'); last > first {
			key = key[:first] + ".*" + key[last:]
		}
		names = append(names, key)
	}
	return uniqueStrings(names)
}

func uniqueStrings(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}
