package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strings"
)

// ConfigurationFile is the configuration file as read. Its syntax is a systemd
// EnvironmentFile's, because the service manager reads the same file.
type ConfigurationFile struct {
	// Path is the file read.
	Path string
	// Exists is false when there is no file: every setting has its default.
	Exists bool
	// Values are the settings it sets, by the names this release uses. Of a
	// name set twice the last line counts, as it does for the service.
	Values map[string]string
	// Lines are the line number of each value.
	Lines map[string]int
	// Skipped name each line that sets nothing the inference node reads.
	Skipped []string
	// Renamed name each line with a setting's earlier name, which works.
	Renamed []string
	// Mistakes are the lines that contradict each other: a setting with two
	// values. The commands that apply the file refuse it.
	Mistakes []string
	// namesConflict is the part of Mistakes every command refuses: a setting
	// with two values under its earlier and its current name.
	namesConflict string
}

// parseConfigurationFile reads a configuration file's content.
func parseConfigurationFile(path, content string) ConfigurationFile {
	file := ConfigurationFile{Path: path, Exists: true, Values: map[string]string{}, Lines: map[string]int{},
		Skipped: []string{}, Renamed: []string{}, Mistakes: []string{}}
	writtenAs := map[string]string{} // the setting, to the name that gave its value
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	for index := 0; index < len(lines); index++ {
		number, line := index+1, lines[index]
		// A trailing backslash continues the line, as in systemd.
		for strings.HasSuffix(line, "\\") && index+1 < len(lines) {
			index++
			line = strings.TrimSuffix(line, "\\") + lines[index]
		}
		name, value, skipped := parseConfigurationLine(line)
		if skipped != "" {
			file.Skipped = append(file.Skipped, fmt.Sprintf("line %d %s", number, skipped))
		}
		if name == "" {
			continue
		}
		setting := SettingOf(name)
		if !isFileSetting(setting) {
			file.Skipped = append(file.Skipped, unusedNameNote(number, name))
		}
		if setting != name {
			file.Renamed = append(file.Renamed, fmt.Sprintf("line %d: %s is named %s now. The line works as it is", number, name, setting))
		}
		if previous, set := file.Values[setting]; set {
			if !sameSettingValue(setting, previous, value) {
				file.addTwoValues(setting, writtenAs[setting], file.Lines[setting], name, number)
			}
			if name != setting && writtenAs[setting] == setting {
				// The current name's line counts, wherever it stands.
				continue
			}
		}
		file.Values[setting], file.Lines[setting], writtenAs[setting] = value, number, name
	}
	return file
}

// parseConfigurationLine is one line's name and value. An empty name is a line
// that sets nothing; skipped says why when the line looks like a setting.
func parseConfigurationLine(line string) (name, value, skipped string) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
		return "", "", ""
	}
	name, value, hasEquals := strings.Cut(trimmed, "=")
	name = strings.TrimSpace(name)
	if exported, found := strings.CutPrefix(name, "export "); found && hasEquals && settingNameShape.MatchString(strings.TrimSpace(exported)) {
		return "", "", fmt.Sprintf("starts with \"export\", which this file does not use: it is skipped. Write %s=... without export",
			strings.TrimSpace(exported))
	}
	if !hasEquals || !settingNameShape.MatchString(name) {
		return "", "", "is not NAME=value and is skipped" + settingNamedBy(trimmed)
	}
	return name, unquote(strings.TrimSpace(value)), ""
}

// settingNameShape is what a name before the equals sign looks like. Anything
// else is a line somebody wrote another way, and it can hold the password of a
// proxy: no message repeats it.
var settingNameShape = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// settingNamedBy says which setting a line that is not NAME=value begins with.
func settingNamedBy(line string) string {
	end := strings.IndexFunc(line, func(r rune) bool {
		return r != '_' && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9')
	})
	if end < 0 {
		end = len(line)
	}
	if name := line[:end]; isFileSetting(SettingOf(name)) {
		return fmt.Sprintf(": write %s=...", name)
	}
	return ""
}

// unquote removes one pair of matching double or single quotes, as systemd
// does.
func unquote(value string) string {
	if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
		return value[1 : len(value)-1]
	}
	return value
}

// addTwoValues records a setting with two values, on two lines.
func (f *ConfigurationFile) addTwoValues(setting, firstName string, firstLine int, secondName string, secondLine int) {
	if firstName == secondName {
		f.Mistakes = append(f.Mistakes, fmt.Sprintf("line %d sets %s again, to another value (first on line %d): remove one of the two lines",
			secondLine, secondName, firstLine))
		return
	}
	earlier := firstName
	if earlier == setting {
		earlier = secondName
	}
	f.namesConflict = fmt.Sprintf("line %d sets %s and line %d sets %s to another value. %s is the earlier name of %s: keep only the line with %s",
		firstLine, firstName, secondLine, secondName, earlier, setting, setting)
	f.Mistakes = append(f.Mistakes, f.namesConflict)
}

// unusedNameNote says that nothing reads a name, and names the closest setting.
func unusedNameNote(number int, name string) string {
	closest, distance := "", -1
	for _, setting := range fileSettings {
		if d := editDistance(strings.ToUpper(name), setting.name); distance < 0 || d < distance {
			closest, distance = setting.name, d
		}
	}
	note := fmt.Sprintf("line %d: %s is not a setting of this file, and the inference node does not use it", number, name)
	if distance <= 3 {
		note += fmt.Sprintf(". Did you mean %s?", closest)
	}
	return note
}

func editDistance(a, b string) int {
	previous := make([]int, len(b)+1)
	for j := range previous {
		previous[j] = j
	}
	for i := 1; i <= len(a); i++ {
		current := make([]int, len(b)+1)
		current[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			current[j] = min(previous[j]+1, current[j-1]+1, previous[j-1]+cost)
		}
		previous = current
	}
	return previous[len(b)]
}

// LoadConfigurationFile reads and parses the file at path. A missing file has
// no values and no error; any other read failure is returned.
func LoadConfigurationFile(path string) (ConfigurationFile, error) {
	content, err := os.ReadFile(path) //nolint:gosec // the installed node's own configuration file, named by the installation layout
	if err != nil {
		file := parseConfigurationFile(path, "")
		file.Exists = false
		if errors.Is(err, fs.ErrNotExist) {
			return file, nil
		}
		return file, err
	}
	return parseConfigurationFile(path, string(content)), nil
}

// notUsable is why the inference node cannot run with this file, each reason
// with its line; empty when it can. The settings that contradict each other
// come first; the checks of the values are the ones every start makes (Load),
// which stops at the first value it refuses.
func (f ConfigurationFile) notUsable() []string {
	if len(f.Mistakes) > 0 {
		return slices.Clone(f.Mistakes)
	}
	getenv := func(name string) string { return f.Values[name] }
	_, err := Load(getenv)
	if err == nil {
		_, err = ResolveContainerEngine(getenv)
	}
	if err == nil {
		return nil
	}
	return []string{f.withLine(err.Error())}
}

// withLine puts the line of the setting a refusal starts with before it.
func (f ConfigurationFile) withLine(refusal string) string {
	name := refusal
	if end := strings.IndexFunc(refusal, func(r rune) bool { return r != '_' && (r < 'A' || r > 'Z') }); end >= 0 {
		name = refusal[:end]
	}
	if line, set := f.Lines[name]; set {
		return fmt.Sprintf("line %d: %s", line, refusal)
	}
	return refusal
}
