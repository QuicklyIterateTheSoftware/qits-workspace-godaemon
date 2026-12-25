package codingagents

import (
	"regexp"
	"slices"
	"strings"
)

// appendSettings renders this launch's settings.json keys into one --settings object, which agy
// (1.6.4) never saves. Only keys of its schema may stand in it: agy refuses to start on another.
func (a *AgyCodeAgent) appendSettings(cmd *strings.Builder) {
	settings := newOrderedObject()
	// The list replaces the saved allow rules for the session; saved deny and ask rules still hold.
	if allow := a.permissionRules(); len(allow) > 0 {
		settings.set("permissions", newOrderedObject().set("allow", allow))
	}
	if settings.len() > 0 {
		cmd.WriteString(" --settings ")
		cmd.WriteString(shellQuote(settings.encode()))
	}
}

// permissionRules are the allowed tools as agy's permission rules: Claude's mcp__<server>__<tool>
// is mcp(<server>/<tool>), where the tool is a full name or *. What has no such rule is noted, not
// widened: agy asks for it.
func (a *AgyCodeAgent) permissionRules() []string {
	var rules, unmatched []string
	for _, tool := range a.allowedTools {
		rule, ok := a.permissionRule(strings.TrimSpace(tool))
		switch {
		case !ok:
			unmatched = append(unmatched, tool)
		case !slices.Contains(rules, rule):
			rules = append(rules, rule)
		}
	}
	if len(unmatched) > 0 {
		a.note("Antigravity CLI has no permission rule for these allowed tools, so it asks for them: " + strings.Join(unmatched, ", "))
	}
	return rules
}

func (a *AgyCodeAgent) permissionRule(tool string) (string, bool) {
	// The attached servers name the split, the longest key first: a key may hold "__" itself.
	server, name := "", ""
	for _, entry := range a.mcpServers {
		if len(entry.key) <= len(server) {
			continue
		}
		if tool == "mcp__"+entry.key {
			server, name = entry.key, "*"
		} else if rest, ok := strings.CutPrefix(tool, "mcp__"+entry.key+"__"); ok {
			server, name = entry.key, rest
		}
	}
	if server == "" || name != "*" && !agyToolName.MatchString(name) {
		return "", false
	}
	return "mcp(" + server + "/" + name + ")", true
}

var agyToolName = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
