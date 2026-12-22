package crossmem

import (
	"fmt"
	"os"
	"regexp"
	"strings"
)

// replaceSeparator splits a rule into FROM and TO. A backslash in front of it,
// as in `a\=>b`, makes it part of FROM; the regular expression reads `\=` as
// a plain "=".
const replaceSeparator = "=>"

// ConvReplaceCount is how many replacements one rule made in what was written.
type ConvReplaceCount struct {
	Rule  string `json:"rule"`
	Count int    `json:"count"`
}

// replaceRule is one compiled FROM=>TO rule.
type replaceRule struct {
	from *regexp.Regexp
	to   string
}

// templateRef finds $1, ${1}, $name and ${name} in TO, as Regexp.Expand reads
// them; "$$" is matched first because it is a literal dollar.
var templateRef = regexp.MustCompile(`\$\$|\$\{(\w+)\}|\$(\w+)`)

func parseReplaceRule(rule string) (replaceRule, error) {
	from, to, ok := cutReplaceRule(rule)
	if !ok {
		return replaceRule{}, fmt.Errorf("invalid replace rule %q (want FROM=>TO)", rule)
	}
	from, to = strings.TrimSpace(from), strings.TrimSpace(to)
	if from == "" {
		return replaceRule{}, fmt.Errorf("invalid replace rule %q: FROM is empty", rule)
	}
	re, err := regexp.Compile("(?i)" + from)
	if err != nil {
		return replaceRule{}, fmt.Errorf("invalid replace rule %q: %w", rule, err)
	}
	if re.MatchString("") {
		return replaceRule{}, fmt.Errorf("invalid replace rule %q: FROM matches empty text", rule)
	}
	// Expand turns an unknown group into nothing, which would silently delete
	// text: "$1st" means a group named "1st", not group 1 and then "st".
	for _, ref := range templateRef.FindAllStringSubmatch(to, -1) {
		name := ref[1] + ref[2]
		if name != "" && !hasGroup(re, name) {
			return replaceRule{}, fmt.Errorf("invalid replace rule %q: TO uses %s, which is not a group in FROM (write ${1} before a letter or digit, $$ for a dollar sign)", rule, ref[0])
		}
	}
	return replaceRule{from: re, to: to}, nil
}

// cutReplaceRule splits at the first separator with no backslash escaping it.
func cutReplaceRule(rule string) (from, to string, ok bool) {
	for i := 0; i < len(rule); i++ {
		if rule[i] == '\\' {
			i++ // the escaped byte cannot start a separator
			continue
		}
		if strings.HasPrefix(rule[i:], replaceSeparator) {
			return rule[:i], rule[i+len(replaceSeparator):], true
		}
	}
	return "", "", false
}

func hasGroup(re *regexp.Regexp, name string) bool {
	for i, group := range re.SubexpNames() {
		if name == group || name == fmt.Sprint(i) {
			return true
		}
	}
	return false
}

// apply rewrites every match in text and reports how many there were.
func (r replaceRule) apply(text string) (string, int) {
	matches := r.from.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return text, 0
	}
	out := make([]byte, 0, len(text))
	last := 0
	for _, m := range matches {
		out = append(out, text[last:m[0]]...)
		out = r.from.ExpandString(out, r.to, text, m)
		last = m[1]
	}
	return string(append(out, text[last:]...)), len(matches)
}

// rewrite applies the rules, in order, to every text field the export writes,
// and returns the count per rule. sessionId and time are left alone: they group
// and order the pairs.
func (f convFilter) rewrite(pair *QARecord) []int {
	if len(f.replace) == 0 {
		return nil
	}
	fields := []*string{&pair.Q, &pair.A}
	if !f.chat {
		fields = append(fields, &pair.Folder)
		for i := range pair.Messages {
			fields = append(fields, &pair.Messages[i].Name, &pair.Messages[i].Content)
		}
	}
	counts := make([]int, len(f.replace))
	for i, rule := range f.replace {
		for _, field := range fields {
			var n int
			*field, n = rule.apply(*field)
			counts[i] += n
		}
	}
	return counts
}

// ReadReplaceFile reads replace rules for ConvExportOptions.Replace from a file:
// one FROM=>TO per line. Blank lines and lines starting with # are skipped.
func ReadReplaceFile(path string) ([]string, error) {
	data, err := os.ReadFile(expandPath(path))
	if err != nil {
		return nil, err
	}
	var rules []string
	for i, line := range strings.Split(strings.TrimPrefix(string(data), "\ufeff"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if _, err := parseReplaceRule(line); err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, i+1, err)
		}
		rules = append(rules, line)
	}
	return rules, nil
}
