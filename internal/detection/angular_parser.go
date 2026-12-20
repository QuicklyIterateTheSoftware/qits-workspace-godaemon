package detection

import (
	"regexp"
	"strings"
)

var (
	decoratorRe           = regexp.MustCompile(`@Component\s*\(\s*\{`)
	selectorRe            = keyPattern("selector")
	templateURLRe         = keyPattern("templateUrl")
	styleURLRe            = keyPattern("styleUrl")
	styleURLsRe           = regexp.MustCompile(`styleUrls\s*:\s*\[([^\]]*)\]`)
	quotedRe              = regexp.MustCompile(`['"` + "`" + `]([^'"` + "`" + `]+)['"` + "`" + `]`)
	exportedClassRe       = regexp.MustCompile(`export\s+(?:default\s+)?(?:abstract\s+)?class\s+([A-Za-z_$][\w$]*)`)
	selectorAlternativeRe = regexp.MustCompile(`^([A-Za-z][\w-]*)?(?:\[([^\]]+)\])?$`)
)

func keyPattern(key string) *regexp.Regexp {
	return regexp.MustCompile(key + `\s*:\s*['"` + "`" + `]([^'"` + "`" + `]+)['"` + "`" + `]`)
}

// ParseAngularComponents extracts Angular @Component metadata from a TypeScript source
// using windowed regex scanning (not brace-balancing).
func ParseAngularComponents(componentFile, source string) []ComponentMapEntry {
	locs := decoratorRe.FindAllStringIndex(source, -1)
	if len(locs) == 0 {
		return []ComponentMapEntry{}
	}

	components := make([]ComponentMapEntry, 0, len(locs))
	for i, loc := range locs {
		end := len(source)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		window := source[loc[0]:end]

		exported := exportedClassRe.FindStringSubmatch(window)
		if exported == nil {
			continue
		}

		var templateFile *string
		if raw, ok := firstGroup(templateURLRe, window); ok {
			if resolved, valid := resolveRelative(componentFile, raw); valid {
				templateFile = &resolved
			}
		}

		styleFiles := make([]string, 0)
		for _, ref := range styleRefs(window) {
			if resolved, valid := resolveRelative(componentFile, ref); valid {
				styleFiles = append(styleFiles, resolved)
			}
		}

		selectors := make([]ComponentSelector, 0)
		if rawSel, ok := firstGroup(selectorRe, window); ok {
			selectors = parseSelectors(rawSel)
		}

		components = append(components, ComponentMapEntry{
			ClassName:     exported[1],
			ComponentFile: componentFile,
			TemplateFile:  templateFile,
			StyleFiles:    styleFiles,
			Selectors:     selectors,
		})
	}
	return components
}

func firstGroup(re *regexp.Regexp, window string) (string, bool) {
	m := re.FindStringSubmatch(window)
	if m == nil {
		return "", false
	}
	return m[1], true
}

func styleRefs(window string) []string {
	if plural := styleURLsRe.FindStringSubmatch(window); plural != nil {
		matches := quotedRe.FindAllStringSubmatch(plural[1], -1)
		refs := make([]string, 0, len(matches))
		for _, m := range matches {
			refs = append(refs, m[1])
		}
		return refs
	}
	if single, ok := firstGroup(styleURLRe, window); ok {
		return []string{single}
	}
	return nil
}

func parseSelectors(raw string) []ComponentSelector {
	selectors := make([]ComponentSelector, 0)
	for _, alt := range strings.Split(raw, ",") {
		m := selectorAlternativeRe.FindStringSubmatch(strings.TrimSpace(alt))
		if m == nil {
			continue
		}
		elem := m[1]
		attr := m[2]
		if elem == "" && attr == "" {
			continue
		}
		var elemPtr *string
		if elem != "" {
			lower := strings.ToLower(elem)
			elemPtr = &lower
		}
		var attrPtr *string
		if attr != "" {
			name, _, _ := strings.Cut(attr, "=")
			name = strings.TrimSpace(name)
			attrPtr = &name
		}
		selectors = append(selectors, ComponentSelector{
			Element:   elemPtr,
			Attribute: attrPtr,
		})
	}
	return selectors
}

func resolveRelative(componentFile, ref string) (string, bool) {
	if strings.TrimSpace(ref) == "" || strings.HasPrefix(ref, "/") {
		return "", false
	}
	dir := ""
	if lastSlash := strings.LastIndexByte(componentFile, '/'); lastSlash >= 0 {
		dir = componentFile[:lastSlash]
	}
	joined := ref
	if dir != "" {
		joined = dir + "/" + ref
	}
	parts := make([]string, 0)
	for _, seg := range strings.Split(joined, "/") {
		switch seg {
		case "", ".":
		case "..":
			if len(parts) == 0 {
				return "", false
			}
			parts = parts[:len(parts)-1]
		default:
			parts = append(parts, seg)
		}
	}
	if len(parts) == 0 {
		return "", false
	}
	return strings.Join(parts, "/"), true
}
