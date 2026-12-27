package controlplane

import (
	"slices"
	"strings"
)

// configFileWithSettings is a config file's content with each setting of
// values on one line, NAME=value; an empty value leaves the setting without a
// line, so it has its default. Every other line stays byte for byte: the file
// is the administrator's. Only the platform's own header from an earlier
// release is replaced (withCurrentHeader): it says that no page writes the file. A setting's line is replaced where it stands, also
// one with an earlier name of the setting; a new line goes below the
// setting's commented example, or to the end of the file.
func configFileWithSettings(content string, values map[string]string) string {
	newline := "\n"
	if strings.Contains(content, "\r\n") {
		newline = "\r\n"
	}
	var lines []string
	if content != "" {
		lines = strings.Split(strings.TrimSuffix(withCurrentHeader(strings.ReplaceAll(content, "\r\n", "\n")), "\n"), "\n")
	}
	var kept []string
	written := map[string]bool{}
	example := map[string]int{} // the setting to the place below its commented example
	for index := 0; index < len(lines); index++ {
		first := index
		// A trailing backslash continues the line (ParseAdministratorConfig).
		for strings.HasSuffix(lines[index], "\\") && index+1 < len(lines) {
			index++
		}
		name, _, isSetting := strings.Cut(strings.TrimSpace(lines[first]), "=")
		name = strings.TrimSpace(name)
		if commented, isComment := strings.CutPrefix(name, "#"); isComment {
			kept = append(kept, lines[first:index+1]...)
			if isSetting {
				example[settingOf(strings.TrimSpace(commented))] = len(kept)
			}
			continue
		}
		value, change := values[settingOf(name)]
		if !isSetting || !change {
			kept = append(kept, lines[first:index+1]...)
			continue
		}
		if value != "" && !written[settingOf(name)] {
			kept = append(kept, settingOf(name)+"="+value)
			written[settingOf(name)] = true
		}
	}
	type addition struct {
		at   int
		line string
	}
	var additions []addition
	for _, name := range slices.Backward(SortedNames(values)) {
		if values[name] == "" || written[name] {
			continue
		}
		at, shown := example[name]
		if !shown {
			at = len(kept)
		}
		additions = append(additions, addition{at, name + "=" + values[name]})
	}
	// From the last place to the first, so a place found above stays right, and
	// from the last name to the first, so names at one place are in order.
	slices.SortStableFunc(additions, func(a, b addition) int { return b.at - a.at })
	for _, added := range additions {
		kept = slices.Insert(kept, added.at, added.line)
	}
	if len(kept) == 0 {
		return ""
	}
	return strings.Join(kept, newline) + newline
}
