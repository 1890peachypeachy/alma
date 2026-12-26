// Package nooutput is shared/lib/noOutputReply.ts: the "(no output)"
// sentinel a background run replies with when it has nothing to say, and
// the notices posted with it.
package nooutput

import (
	"strings"

	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/lazyre"
)

// jsWS is the JS regex \s class.
const jsWS = `\t\n\v\f\r \x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}\x{feff}`

const (
	words = `(?:no output|nothing to report|无输出|無輸出|没有输出|沒有輸出|无内容|出力なし)`
	lead  = `[` + jsWS + `"'` + "`" + `*_“”「」『』]*`
	trail = `[` + jsWS + `"'` + "`" + `*_“”「」『』。.]*`

	// The machine markers ("[SILENT]", "NO_REPLY", "SILENT_REPLY"): case
	// counts, as "Silent." is also an ordinary answer.
	markBare      = `SILENT|NO_REPLY|no_reply|SILENT_REPLY|silent_reply`
	markBracketed = `[\[【(（][ \t]*(?:Silent|silent|` + markBare + `)[ \t]*[\]】)）]`
)

var (
	bare    = lazyre.New(`(?i)^` + lead + words + trail + `$`)
	tail    = lazyre.New(`(?i)[(（][` + jsWS + `]*` + words + `[` + jsWS + `]*[)）]` + trail + `$`)
	bracket = lazyre.New(`(?i)^` + lead + `[(（][` + jsWS + `]*` + words + `[^()（）\n]{0,16}[)）]` + trail + `$`)

	markWhole = lazyre.New(`^` + lead + `(?:` + markBracketed + `|` + markBare + `)` + trail + `$`)
	// After narration a marker counts only bracketed and alone on the last
	// line: "Three jobs answered [SILENT]" is a real reply.
	markLastLine = lazyre.New(`\n` + lead + markBracketed + trail + `$`)
)

// IsSentinel is isNoOutputSentinel: the reply says it has nothing to say
// ("(no output)", "（无输出）", "[SILENT]", …), alone or at the end.
func IsSentinel(text string) bool {
	t := jsonx.TrimJS(text)
	if t == "" {
		return false
	}
	return bare.MatchString(t) || bracket.MatchString(t) || tail.MatchString(t) ||
		markWhole.MatchString(t) || markLastLine.MatchString(t)
}

// IsWholeSentinel is isWholeNoOutputSentinel: the sentinel and nothing
// else, no narration before it (a real reply may end in "(no output)").
func IsWholeSentinel(text string) bool {
	t := jsonx.TrimJS(text)
	if t == "" {
		return false
	}
	return bare.MatchString(t) || bracket.MatchString(t) || markWhole.MatchString(t)
}

// IsNotice is isNoOutputNotice: an assistant message the personal agent or
// a routine posted (metadata.personal) whose parts are all text and say
// nothing but the sentinel.
func IsNotice(message, metadata any) bool {
	m, ok := jsonx.AsObject(message)
	if !ok || m.Val("role") != "assistant" {
		return false
	}
	md, ok := jsonx.AsObject(metadata)
	if !ok || !jsonx.Truthy(md.Val("personal")) {
		return false
	}
	parts, _ := m.Val("parts").([]any)
	if len(parts) == 0 {
		return false
	}
	var texts []string
	for _, p := range parts {
		po, ok := jsonx.AsObject(p)
		if !ok || po.Val("type") != "text" {
			return false
		}
		if s, ok := po.Val("text").(string); ok {
			texts = append(texts, s)
		}
	}
	return IsSentinel(jsonx.TrimJS(strings.Join(texts, "\n")))
}

// IsSilentReply is isSilentReply for a finished reply: an assistant message
// that says nothing but the sentinel — a posted notice (IsNotice), or a
// turn the model answered with just "（无输出）". A tool call, a file, an
// image or handed-over resources (metadata.endResources) make it a real
// reply. The clients show it as nothing, so nobody is notified of it.
func IsSilentReply(message, metadata any) bool {
	m, ok := jsonx.AsObject(message)
	if !ok || m.Val("role") != "assistant" {
		return false
	}
	if IsNotice(message, metadata) {
		return true
	}
	parts, _ := m.Val("parts").([]any)
	if len(parts) == 0 {
		return false
	}
	var texts []string
	for _, p := range parts {
		po, ok := jsonx.AsObject(p)
		if !ok {
			return false
		}
		switch po.Val("type") {
		case "text":
			if s, ok := po.Val("text").(string); ok {
				texts = append(texts, s)
			}
		case "step-start", "reasoning":
		default:
			return false
		}
	}
	if md, ok := jsonx.AsObject(metadata); ok {
		if res, ok := md.Val("endResources").([]any); ok && len(res) > 0 {
			return false
		}
	}
	return IsWholeSentinel(strings.Join(texts, "\n"))
}
