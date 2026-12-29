package codingagents

import (
	"maps"
	"regexp"
	"slices"
	"strings"
)

// appendSettings renders this launch's settings.json keys into one --settings object, which agy
// (1.6.4) never saves. Only keys of its schema may stand in it: agy refuses to start on another.
func (a *AgyCodeAgent) appendSettings(cmd *strings.Builder, interactive bool) {
	settings := newOrderedObject()
	// The list replaces the saved allow rules for the session; saved deny and ask rules still hold.
	if allow := a.permissionRules(); len(allow) > 0 {
		settings.set("permissions", newOrderedObject().set("allow", allow))
	}
	if interactive && a.workLinks {
		// The CLI reads agy's transcript as it does Claude's. agy runs it when the agent's state
		// changes; its schema has no refresh interval.
		settings.set("statusLine", newOrderedObject().
			set("type", "command").
			set("command", WorkItemsStatusLineCommand).
			set("stack_with_default", true))
		a.note("Antigravity CLI cannot turn text of a message into a link, so work ids are links in its status line only.")
	}
	if interactive {
		settings.set("trustedWorkspaces", []string{agyDirMarker})
	}
	if settings.len() > 0 {
		cmd.WriteString(" --settings ")
		cmd.WriteString(strings.Replace(shellQuote(settings.encode()), agyDirMarkerJSON, `'"$QITS_AGY_DIR"'`, 1))
	}
}

// A terminal asks the person whether to trust its folder, unless trustedWorkspaces names exactly
// that folder (qits-5328). The launch does not know it, so the script puts it in, as a JSON string.
const (
	agyDirMarker     = "\x01dir\x01"
	agyDirMarkerJSON = `"\u0001dir\u0001"`
	agyDirScript     = agyJSONStringFunction + "\n" + `QITS_AGY_DIR="$(qits_mcp_json "$PWD")"` + "\nunset -f qits_mcp_json"
)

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

// appendDisabledPlugins switches the plugins off that the surface disables, in the per-launch home. agy
// has no flag for it: it reads config.json there.
func (a *AgyCodeAgent) appendDisabledPlugins(script *strings.Builder) {
	names := map[string]bool{}
	for _, id := range a.disabledPlugins {
		names[agyPluginName(id)] = true
	}
	plugins := newOrderedObject()
	for _, name := range slices.Sorted(maps.Keys(names)) {
		plugins.set(name, newOrderedObject().set("enabled", false))
	}
	if plugins.len() == 0 {
		return
	}
	// A copy of the volume's config.json with these states, in place of the link: they are this
	// launch's. A file that cannot be read counts as empty, as it does for agy.
	states := shellQuote(plugins.encode())
	script.WriteString("\nrm -f \"$HOME/.gemini/config/config.json\"\n")
	script.WriteString("( umask 077; jq -n --argjson qits " + states + " '(first(inputs) // {}) | .plugins = ((.plugins // {}) + $qits)' " +
		"\"$QITS_AGY_HOME/.gemini/config/config.json\" 2>/dev/null > \"$HOME/.gemini/config/config.json\" ||\n")
	script.WriteString("  printf '{\"plugins\":%s}\\n' " + states + " > \"$HOME/.gemini/config/config.json\" )")
}

// agyPluginName is what agy keys a plugin by: its folder, without the marketplace.
func agyPluginName(id string) string {
	name, _, _ := strings.Cut(id, "@")
	return name
}
