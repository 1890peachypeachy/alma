package localworker

import (
	"strings"
	"unicode"
)

// agentWords are what a user calls each coding agent.
var agentWords = map[string][]string{
	"claude": {"claude code", "claude"}, "codex": {"codex"}, "agy": {"antigravity", "agy"}, "hermes": {"hermes"},
	"pi": {"pi"}, "omp": {"omp"}, "amp": {"amp"}, "opencode": {"opencode", "open code"}, "devin": {"devin"}, "grok": {"grok"},
}

// words is s as lower-case runs of letters and runs of digits: "GPT-6.3
// astra", "gpt 6.3-Astra" and "gpt6.3 astra" are the same words.
func words(s string) []string {
	var out []string
	var cur strings.Builder
	digit := false
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for _, r := range strings.ToLower(s) {
		switch {
		case r == '\'' || r == '’': // don't: dont
		case unicode.IsDigit(r):
			if !digit {
				flush()
			}
			digit = true
			cur.WriteRune(r)
		case unicode.IsLetter(r):
			if digit {
				flush()
			}
			digit = false
			cur.WriteRune(r)
		default:
			flush()
		}
	}
	flush()
	return out
}

// refusals before a name make it one the user does not want.
var refusals = map[string]bool{"not": true, "dont": true, "never": true, "without": true, "no": true, "avoid": true, "stop": true, "except": true, "instead": true}

// names is whether text asks for name: its words are there in a row, not
// inside a longer version number, and not turned down just before.
func names(text, name string) bool {
	t, n := words(text), words(name)
	if len(n) == 0 {
		return false
	}
	isNum := func(s string) bool { return s != "" && unicode.IsDigit(rune(s[0])) }
next:
	for i := 0; i+len(n) <= len(t); i++ {
		for j := range n {
			if t[i+j] != n[j] {
				continue next
			}
		}
		if end := i + len(n); isNum(n[len(n)-1]) && end < len(t) && isNum(t[end]) {
			continue // "gpt 6" of "gpt 6.3"
		}
		for k := max(0, i-4); k < i; k++ {
			if refusals[t[k]] {
				continue next
			}
		}
		return true
	}
	return false
}

// NamesAgent is whether the user's words ask for a coding agent by name.
func NamesAgent(text, agent string) bool {
	for _, w := range agentWords[agent] {
		if names(text, w) {
			return true
		}
	}
	return false
}

// NamesModel is whether the user's words ask for a model by its id, with or
// without the provider in front.
func NamesModel(text, model string) bool {
	if i := strings.LastIndexByte(model, ':'); i >= 0 {
		model = model[i+1:]
	}
	if FamilyAgent(model) == "" && names(text, model) {
		return true
	}
	// Only a bare family authorizes a different spelling. A version or
	// effort in the request must match the full model.
	for _, f := range words(model) {
		if FamilyAgent(f) == "" || !names(text, f) {
			continue
		}
		t := words(text)
		for i, w := range t {
			if w != f {
				continue
			}
			if i > 0 && unicode.IsDigit(rune(t[i-1][0])) {
				return false
			}
			if i+1 < len(t) {
				switch t[i+1] {
				case "low", "medium", "high", "xhigh", "max":
					return false
				}
				if unicode.IsDigit(rune(t[i+1][0])) {
					return false
				}
			}
		}
		return true
	}
	return false
}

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

// NamedFamily is for agent-only requests. Never guess between two choices.
func NamedFamily(text string) (string, bool) {
	found := ""
	for f := range families {
		if names(text, f) {
			if found != "" {
				return "", false
			}
			found = f
		}
	}
	return found, true
}

// ExactModel excludes a family shorthand in a versioned request.
func ExactModel(text, id string) bool {
	return FamilyAgent(id) == "" && names(text, id)
}

func InFamily(id, family string) bool {
	return FamilyAgent(family) != "" && names(id, family)
}
