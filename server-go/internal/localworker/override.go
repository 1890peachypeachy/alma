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
	if names(text, model) {
		return true
	}
	if i := strings.LastIndexByte(model, ':'); i >= 0 {
		return names(text, model[i+1:])
	}
	return false
}
