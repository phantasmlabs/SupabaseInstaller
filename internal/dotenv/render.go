// Package dotenv renders the exact bytes of managed runtime environment files.
package dotenv

import (
	"sort"
	"strconv"
	"strings"
	"unicode"
)

func escapeDotEnv(value string) string {
	needsQuote := value == "" || strings.TrimSpace(value) != value
	for _, r := range value {
		if unicode.IsControl(r) || (r >= 0x80 && r <= 0x9f) || strings.ContainsRune("\\\"#$'", r) {
			needsQuote = true
			break
		}
	}
	if !needsQuote {
		return value
	}
	return strconv.Quote(strings.ReplaceAll(value, "$", "$$"))
}

func Render(template string, overrides map[string]string) string {
	if template == "" && len(overrides) == 0 {
		return ""
	}
	seen := make(map[string]bool, len(overrides))
	var b strings.Builder
	for _, line := range strings.Split(template, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
			if key, _, ok := strings.Cut(line, "="); ok {
				key = strings.TrimSpace(key)
				if value, replace := overrides[key]; replace {
					line = key + "=" + escapeDotEnv(value)
					seen[key] = true
				}
			}
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	missing := make([]string, 0)
	for key := range overrides {
		if !seen[key] {
			missing = append(missing, key)
		}
	}
	sort.Strings(missing)
	for _, key := range missing {
		b.WriteString(key + "=" + escapeDotEnv(overrides[key]) + "\n")
	}
	return b.String()
}
