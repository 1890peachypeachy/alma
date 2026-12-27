package localworker

import (
	"slices"
	"strings"
	"unicode"
)

// families maps a shorthand to its native CLI. Model IDs and versions
// always come from that account's picker.
var families = map[string]string{
	"neon": "agy", "carbon": "agy", "helium": "agy", "hydrogen": "agy",
	"astra": "codex", "sol": "codex", "luna": "codex", "terra": "codex",
	"sonnet": "claude", "opus": "claude", "haiku": "claude", "fable": "claude",
}

func FamilyAgent(name string) string { return families[strings.ToLower(name)] }

func ModelAgent(id string) string {
	if a := FamilyAgent(id); a != "" {
		return a
	}
	switch strings.Split(strings.ToLower(id), "-")[0] {
	case "gemini":
		return "agy"
	case "gpt":
		return "codex"
	case "claude":
		return "claude"
	}
	return ""
}

// InFamily is whether a model id is one of a shorthand's family.
func InFamily(id, family string) bool {
	parts := strings.FieldsFunc(strings.ToLower(id), func(r rune) bool { return !unicode.IsLetter(r) })
	return FamilyAgent(family) != "" && slices.Contains(parts, strings.ToLower(family))
}
