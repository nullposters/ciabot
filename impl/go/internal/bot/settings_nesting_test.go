package bot

import (
	"errors"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

func TestNestingLimit(t *testing.T) {
	const max = maxSettingsDepth
	dotted := func(n int) string { return "a" + strings.Repeat(".a", n-1) }
	inline := func(n int) string { return "a = " + strings.Repeat("{ a = ", n-1) + "1" + strings.Repeat(" }", n-1) }
	list := func(n int) string { return "a = " + strings.Repeat("[", n-1) + strings.Repeat("]", n-1) }
	deep := inline(max + 1)
	for name, tt := range map[string]struct {
		file string
		want bool
	}{
		"dotted key":            {dotted(max) + " = 1", false},
		"dotted key, over":      {dotted(max+1) + " = 1", true},
		"spaced dotted key":     {strings.ReplaceAll(dotted(max+1), ".", " . ") + " = 1", true},
		"quoted dotted key":     {strings.ReplaceAll(dotted(max+1), "a", `"a"`) + " = 1", true},
		"header":                {"[" + dotted(max) + "]", false},
		"header, over":          {"[" + dotted(max+1) + "]", true},
		"list header, over":     {"[[" + dotted(max+1) + "]]", true},
		"header and key":        {"[" + dotted(max-1) + "]\nb = 1", false},
		"header and key, over":  {"[" + dotted(max) + "] # comment\nb = 1", true},
		"list header and key":   {"[[" + dotted(max) + "]]\nb = 1", true},
		"inline tables":         {inline(max), false},
		"inline tables, over":   {deep, true},
		"lists":                 {list(max), false},
		"lists, over":           {list(max + 1), true},
		"unclosed lists":        {"a = " + strings.Repeat("[", 1000), true},
		"tables in lists, over": {"a = " + strings.Repeat("[{ a = ", max), true},
		"long name":             {"[" + strings.Repeat("a", maxSettingsPath+1) + "]\nb = 1", true},
		"long names together":   {"[" + strings.Repeat("a", maxSettingsPath/2) + "]\n" + strings.Repeat("b", maxSettingsPath/2+1) + " = 1", true},

		// Depth is about nesting, not about how much there is.
		"many keys":            {strings.Repeat("[a.b]\nc = { d = [[1.5, 2.5], [3.5]] }\n", 1000), false},
		"many list items":      {"a = [" + strings.Repeat("{ a.b = 1.5, c = [1] }, ", 1000) + "]", false},
		"long lines of a list": {"a = [\n" + strings.Repeat("  \"x\", # [[\n", 1000) + "]", false},
		"long string":          {`a = "` + strings.Repeat("x", 5000) + `"`, false},

		// What looks like nesting in strings and comments isn't, and what comes after them still is.
		"in a comment":          {"# " + strings.Repeat("[", 1000) + "\na = 1", false},
		"in strings":            {`a = "` + strings.Repeat("[", 1000) + "\"\nb = '" + strings.Repeat("a.", 1000) + "'", false},
		"in long strings":       {"a = \"\"\"\n" + strings.Repeat("[\n", 1000) + "\"\"\"\nb = '''\n" + strings.Repeat("{ '", 1000) + "'''", false},
		"after a comment":       {"# \"\"\" '\n" + deep, true},
		"after a string":        {`b = "\" # \\"` + "\n" + deep, true},
		"after a raw string":    {`b = 'c:\'` + "\n" + deep, true},
		"after an empty string": {"b = \"\"\n" + deep, true},
		"after a long string":   {"b = \"\"\"\n\"quotes\" \\\"\"\"\"\"\"\n" + deep, true},
		"after more quotes":     {"b = \"\"\"\\\\\"\"\"\"\"\"\n" + deep, true},
		"after a long raw one":  {"b = '''\n\"\"\" \\'''''\n" + deep, true},
		"after a quoted key":    {"\"b.'\" = 1\n" + deep, true},
		"after CRLF":            {"b = 1 # x\r\n[c]\r\n" + deep, true},
		"in a list":             {"b = [ # ]\n'x',\n" + strings.Repeat("[", max) + "]", true},
	} {
		t.Run(name, func(t *testing.T) {
			if got := nestedTooDeep(tt.file); got != tt.want {
				t.Errorf("nestedTooDeep = %v, want %v", got, tt.want)
			}
			if strings.Contains(name, "unclosed") || strings.Contains(name, "tables in lists") || strings.HasPrefix(name, "in a list") ||
				strings.Contains(name, "many keys") {
				return // not TOML, only the start of it
			}
			var raw map[string]any
			if _, err := toml.Decode(tt.file, &raw); err != nil {
				t.Errorf("the test's file isn't TOML: %v", err)
			}
		})
	}
}

// Imports and sync events both refuse it, before the file is parsed.
func TestNestedSettingsFileIsRefused(t *testing.T) {
	file := "format = 1\nx" + strings.Repeat(".x", 100_000) + " = 1\n"
	_, err := readSettingsFile([]byte(file))
	if !errors.As(err, new(fileProblems)) || !strings.Contains(err.Error(), "nested more than") {
		t.Errorf("import: err = %.200v, want it refused for its nesting", err)
	}
	s, _, _, _ := newTestSyncer(t)
	var skip syncSkip
	if _, err := s.settingsFile(t.Context(), file, "file"); !errors.As(err, &skip) || !strings.Contains(err.Error(), "nested more than") {
		t.Errorf("sync: err = %.200v, want the event skipped for its nesting", err)
	}
}
