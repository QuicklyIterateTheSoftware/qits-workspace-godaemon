package workspacemode

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/redact"
)

// A push that the git host refuses for good is told to the agent, through qits-workspaces
// (qits-5113). git's output tells it from a fault: a ref the host refused has a line of its own,
//
//	remote: refs/heads/x: commit message matches no accepted form; …
//	To http://githost/git/qits/qits-ci-service
//	 ! [remote rejected] x -> x (pre-receive hook declined)
//
// where git itself writes " ! [rejected] x -> x (fetch first)" for a branch that has diverged. What
// the host says on its "remote:" lines quotes commit subjects, so it never decides the class.

// maxPushReason is the most characters of a refusal that are reported.
const maxPushReason = 1000

type pushRejection int

const (
	rejectionNonFastForward pushRejection = iota
	rejectionTransient
	// rejectionFatal is any failure that is no answer about the push: it is retried, and only logged.
	rejectionFatal
	// rejectionRefused is the git host's own refusal.
	rejectionRefused
)

const (
	remotePrefix        = "remote:"
	remoteRejectedMark  = "[remote rejected]"
	localRejectedMark   = "[rejected]"
	forbiddenAnswerMark = "The requested URL returned error: 403"
)

// The host's words, on a remote: line of their own, for a check that broke or was cut short.
var hostFaultLine = regexp.MustCompile(`^qits-githost: \S+ hook failed: |^refs/\S+: refused: this push's checks left no verdict$`)

// The reasons in a "[remote rejected]" line that are trouble at the host and no refusal.
var hostTroubles = []string{"lock", "failed", "unpacker error", "missing necessary objects", "incorrect old value"}

// classifyPushRejection reads git's output, with its line breaks.
func classifyPushRejection(output string) pushRejection {
	host, own := pushOutputLines(output)
	for _, line := range own {
		if _, status, ok := strings.Cut(line, remoteRejectedMark); ok {
			return classifyRemoteRejection(status, host)
		}
	}
	o := strings.ToLower(strings.Join(own, "\n"))
	if strings.Contains(o, "fetch first") ||
		strings.Contains(o, "non-fast-forward") ||
		strings.Contains(o, localRejectedMark) {
		return rejectionNonFastForward
	}
	if strings.Contains(o, strings.ToLower(forbiddenAnswerMark)) {
		return rejectionRefused
	}
	if strings.Contains(o, "cannot lock ref") ||
		strings.Contains(o, "failed to lock") ||
		strings.Contains(o, "unable to create") ||
		strings.Contains(o, "index.lock") ||
		strings.Contains(o, "could not read from remote") ||
		strings.Contains(o, "hung up") ||
		strings.Contains(o, "connection") ||
		strings.Contains(o, "timed out") {
		return rejectionTransient
	}
	return rejectionFatal
}

// classifyRemoteRejection: status is what follows the mark, " x -> x (<reason>)".
func classifyRemoteRejection(status string, host []string) pushRejection {
	for _, line := range host {
		if hostFaultLine.MatchString(line) {
			return rejectionTransient
		}
	}
	// The branch's name may hold any of the words, and has no " (".
	_, reason, _ := strings.Cut(strings.ToLower(status), " (")
	if strings.Contains(reason, "non-fast-forward") {
		return rejectionNonFastForward
	}
	for _, trouble := range hostTroubles {
		if strings.Contains(reason, trouble) {
			return rejectionTransient
		}
	}
	return rejectionRefused
}

// The host's words for a branch that is not the agent's. A commit subject in a refusal cannot begin like it.
var outOfScopeLine = regexp.MustCompile(`(?m)^(refs/\S+: )?(refused with the whole push, because )?refs/\S+ is outside the push scope`)

// isOutOfScope: the refusal, as pushRefusalReason has it, is of the token and not of what was pushed.
func isOutOfScope(reason string) bool {
	return outOfScopeLine.MatchString(reason) || strings.Contains(reason, forbiddenAnswerMark)
}

// pushOutputLines parts what the host wrote ("remote:" taken off) from git's own lines. Blank lines
// are left out.
func pushOutputLines(output string) (host, own []string) {
	for _, line := range strings.FieldsFunc(output, func(r rune) bool { return r == '\n' || r == '\r' }) {
		text, remote := strings.CutPrefix(line, remotePrefix)
		if remote {
			text = strings.TrimPrefix(text, " ")
		}
		text = strings.TrimRightFunc(text, unicode.IsSpace)
		switch {
		case strings.TrimSpace(text) == "":
		case remote:
			host = append(host, text)
		default:
			own = append(own, text)
		}
	}
	return host, own
}

// pushRefusalReason is what an agent is told of a refused or diverged push: the host's lines, then
// git's line for the ref, without a credential and at most maxPushReason characters. git's line is
// always whole; the host's lines are cut.
func pushRefusalReason(output, token string) string {
	// Before anything is cut: half a credential matches no pattern.
	host, own := pushOutputLines(redactPushOutput(output, token))
	verdict := ""
	for _, line := range own {
		if strings.Contains(line, remoteRejectedMark) || strings.Contains(line, localRejectedMark) ||
			strings.Contains(line, forbiddenAnswerMark) {
			verdict = cutRunes(strings.TrimSpace(printable(line)), maxPushReason/2)
			break
		}
	}
	said := printable(strings.Join(host, "\n"))
	if said == "" {
		return verdict
	}
	if verdict != "" {
		verdict = "\n" + verdict
	}
	return cutRunes(said, maxPushReason-utf8.RuneCountInString(verdict)) + verdict
}

// redactPushOutput takes the credentials out of git's output.
func redactPushOutput(output, token string) string {
	return redact.New(token).String(RedactURLUserInfo(output))
}

// printable drops control characters, such as the colours a host may send, but keeps line breaks.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, "�"))
}

// cutRunes is s, or its first characters and an ellipsis, n in all.
func cutRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}
