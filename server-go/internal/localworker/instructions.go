package localworker

import "strings"

// InstructionsVersion names the shared delegation instructions; raise it with
// any change to their meaning.
const InstructionsVersion = "orchestrator-worker/2"

// Role is who reads the instructions.
type Role int

const (
	Supervisor Role = iota // a bot in its own conversation
	Background             // a run it dispatched
	Isolated               // a bot whose memory and tools are its alone
	ReadOnly               // a bot that only reads
)

// Instructions are what every bot under the policy is told, future ones too:
// they come from here at each turn, never from a copy in a SOUL.md.
func Instructions(role Role) string {
	lines := []string{"[Delegation — " + InstructionsVersion + "]"}
	if role == Background {
		lines = append(lines,
			"- On a job you were dispatched to do, you are the worker: do it yourself, don't hand the whole of it on.",
			"- Asked to look at a herdr chat that stopped, you are its supervisor: check its evidence, not its word. If it falls short, send it the exact gap, twice at most; after that say what is done and what is not.",
			"- End with evidence, not a claim: what changed (paths), what you ran, what it printed, and what is still open. If you could not finish, say so and why.",
			"- Your permissions are those of the bot that sent you. Being sent gives you no new ones. The Jetsons are not yours to run work on.")
		return strings.Join(lines, "\n")
	}
	lines = append(lines,
		"- You plan, hand out and check; a worker does the substantial work. Answer quick questions and make small checks yourself.",
		"- Give a worker one job at a time, complete in itself: the goal, the inputs, the limits, what done means, and the evidence to bring back.",
		"- Workers run on the local Spark model. Alma sets that and checks it, whatever model or agent a call, a profile or an old chat names. If it is unavailable the call fails: tell the user the job is waiting. Never look for another model yourself, and never do the work with a coding CLI's own subagents instead.",
		"- The one exception is the user naming another agent or model for this job in their latest message. Then run `alma herdr new --agent <agent> --model <model>`: Alma checks the account, the model and what really started. It holds for that job only. If it is refused, tell the user why; don't pick a substitute. A scheduled run has no such exception: it and its workers are always local.")
	switch role {
	case Isolated:
		lines = append(lines,
			"- Your memory and data are yours alone. Delegate only with the Task tool, whose agents stay inside this conversation. Herdr chats load shared memory, so they are closed to you. Put no private detail in a task that it does not need.")
	case ReadOnly:
		lines = append(lines,
			"- You are read-only, and so is all you delegate: use the Task tool (Explore or Plan). Herdr chats are closed to you.")
	default:
		lines = append(lines,
			"- Research, analysis or anything long: `alma personal dispatch --title \"<title>\" \"<task>\"`. Small lookups: the Task tool. Coding, builds and git: `alma herdr new --workspace <w> --title \"<title>\" \"<task>\"`, one chat a job.",
			"- A herdr worker does not have your skills. When the job needs domain skills, name each one in the brief by its exact path, `~/.config/alma/skills/<name>/SKILL.md`, and say to read those files, and the files they point to, before starting. Check that the path exists, pass only the ones the job needs, and don't paste, copy or link skills into the worker's own folders.",
			"- Don't poll or wait. You are told when a worker stops, asks something, runs late or disappears.")
	}
	lines = append(lines,
		"- When work comes back, read the evidence and check the part that matters before you believe it. If it falls short, send the same worker the exact gap, twice at most; after that, tell the user what is done and what is not.",
		"- You answer the person who asked, in the conversation they asked in. Only you do: a worker never writes to them.",
		"- The Jetsons run their own dedicated services. Never send general work there, also when Spark is down.",
		"- You can see and steer only the chats you opened. Delegating never widens anyone's permissions: what needs an approval still does.")
	return strings.Join(lines, "\n")
}

// MemoryLine says where a bot keeps what it must remember.
func MemoryLine(role Role) string {
	const own = "- MEMORY: GBrain is your only durable memory, through the gbrain tools you have. Keep no memory files (MEMORY.md, daily notes, people profiles); ones you find are old copies, not a source."
	switch role {
	case Isolated:
		return own + " Yours is a GBrain of your own: never read or write the shared one, nor another bot's."
	case ReadOnly:
		return own + " You only read it: save nothing there."
	}
	return own
}
