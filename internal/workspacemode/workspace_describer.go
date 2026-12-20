package workspacemode

import (
	"os"
	"strings"
	"time"
)

const describeTimeout = 10 * time.Second

// DescribeWorkspace inspects ProvisionBaseDir and builds a WorkspaceInfo frame.
func DescribeWorkspace(workspaceID, repoID, branch, parent string) WorkspaceInfo {
	return DescribeWorkspaceDir(ProvisionBaseDir, workspaceID, repoID, branch, parent)
}

// DescribeWorkspaceDir inspects dir with `git status --porcelain=v2 --branch`
// and builds a WorkspaceInfo frame. Unreadable git yields blank head and dirty=false.
//
// 1:1 port of Java's WorkspaceDescriber.
func DescribeWorkspaceDir(dir, workspaceID, repoID, branch, parent string) WorkspaceInfo {
	var statusV2 string
	if info, err := os.Stat(dir); err == nil && info.IsDir() {
		out := GitRun(dir, nil, describeTimeout, "status", "--porcelain=v2", "--branch")
		if out.OK() {
			statusV2 = out.Stdout
		}
	}
	return ParseWorkspaceInfo(workspaceID, repoID, branch, parent, statusV2)
}

// ParseWorkspaceInfo derives head and dirty from `git status --porcelain=v2 --branch` output.
func ParseWorkspaceInfo(workspaceID, repoID, branch, parent, statusV2 string) WorkspaceInfo {
	head := ""
	dirty := false
	for _, line := range strings.Split(statusV2, "\n") {
		if strings.HasPrefix(line, "# branch.oid ") {
			oid := strings.TrimSpace(strings.TrimPrefix(line, "# branch.oid "))
			if oid == "(initial)" {
				head = ""
			} else {
				head = oid
			}
		} else if !isJavaBlank(line) && !strings.HasPrefix(line, "#") {
			dirty = true
		}
	}
	var branchPtr, parentPtr *string
	if branch != "" {
		branchPtr = S(branch)
	}
	if parent != "" {
		parentPtr = S(parent)
	}
	return WorkspaceInfo{
		WorkspaceID: S(workspaceID),
		RepoID:      S(repoID),
		Branch:      branchPtr,
		Parent:      parentPtr,
		Head:        S(head),
		Dirty:       dirty,
	}
}
