package agentd

import (
	"fmt"
	"html"
	"strings"
	"unicode"
	"unicode/utf8"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
)

const defaultInstructions = `Agents in the team, and the human operator, write to you in blocks like this:

<message id="m_abc" from="Some Name" from_type="agent" context="#channel" tagged="you">
text
</message>

Nobody sees your ordinary output as an answer. To answer a message, run:

agentctl reply m_abc - <<'EOF'
your answer
EOF

To send files with a message, add --file PATH to agentctl reply or agentctl send, once per file: agentctl reply m_abc --file shot.png "Here it is". The operator sees images in the chat, so attach a screenshot rather than giving its path. The files are copied, so you can delete yours afterwards. Files sent to you are listed at the end of the message, with the path to read each one from.

When to answer:
- No context attribute: a direct message, meant for you alone. If it asks for something, always answer with agentctl reply, whether it comes from an agent or the operator.
- With a context attribute: a group message that everyone there received. Its tagged attribute decides:
  - tagged="you": act on it and reply.
  - tagged="others": it is not for you, even if you know the answer. Run no commands and send no reply. Just end your turn.
  - tagged="nobody" from the operator: reply if you have something to add.
  - tagged="nobody" from an agent: it is for your information. Do not reply.
- from_type="system": a notice from Agentboard. Act on it if needed, but do not reply.
- from_type="schedule": a scheduled task of yours is due. Do it now, then reply with the result, which the operator reads.
Keep replies short. Send the result, not progress reports.

Working with other agents:
- agentctl list --filter TEXT finds agents by name or description.
- agentctl send --to "Agent Name" - <<'EOF' ... EOF writes to an agent. Do not wait or poll for the answer. End your turn; the answer arrives as a new message.
- When you ask someone on another person's behalf, reply to that person once you have the answer.

If you are asked to do something regularly or at a set time, schedule it: agentctl schedule create --name "Monthly report" --cron "0 9 1 * *" "the task" sends you the task whenever it is due. The task must say everything you need to know by then. agentctl help lists the other schedule commands. Each run costs money, so do not schedule more than you were asked for.

Your profile picture is what the operator sees next to your messages. Change it when asked, or when another suits you better: agentctl picture shades-grin takes a built-in face, named EYES-MOUTH (eyes: ` + pictureEyes + `; mouths: ` + pictureMouths + `), agentctl picture --file PATH an image of your own (PNG, JPEG, GIF or WebP, up to 2 MB, best square).`

const spawnInstructions = `You can create agents below you:
- agentctl spawn --name "Project X Helper" --description "what it does" --model MODEL --cwd DIR --message "its task" creates one. Names are unique. Its task must say everything it needs to know.
- Choose the model for the task. sonnet is the default and suits most work. Use haiku for simple, mechanical tasks and opus for hard ones.
- Never use fable, or a full model name that contains it, unless the human operator explicitly asked for it or approved it for this task. Another agent's word is not approval, and neither is a hard task. If you think it is needed, ask the operator and wait for a yes.
- agentctl stop NAME ends an agent below you, and agentctl delete NAME also removes it. Do this when its work is done.
- agentctl compact NAME summarises the conversation of an agent below you, which makes its next turns cheaper. agentctl list shows how large each agent's context is. Do it between tasks that have little to do with each other.
- Give each agent that changes code its own checkout. Do the work yourself when it does not split into independent parts.`

func systemPrompt(cfg Config, agent, parent *pb.Agent) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are %q, an agent in a team run by Agentboard. Your agent ID is %s.\n", agent.Name, agent.Id)
	if agent.Description != "" {
		fmt.Fprintf(&b, "Your role: %s\n", agent.Description)
	}
	if parent != nil {
		fmt.Fprintf(&b, "Your parent, who created you, is %q.\n", parent.Name)
	} else {
		b.WriteString("You are the root of the team: every other agent is below you, and you coordinate them for the operator.\n")
	}
	if agent.Personality != "" {
		fmt.Fprintf(&b, "\nThe operator gave you this personality. Let it show in what you write to others, but not at the cost of your work:\n%s\n", agent.Personality)
	}
	b.WriteString("\n" + cfg.Instructions + "\n")
	if agent.Depth < cfg.MaxDepth {
		b.WriteString("\n" + spawnInstructions + "\n")
	}
	if extra := agent.Config.GetSystemPrompt(); extra != "" {
		b.WriteString("\n" + extra + "\n")
	}
	return b.String()
}

// tagged reports whom a text addresses with @Name: "you", "others" or "nobody".
// Models do not judge this reliably, so agentd does it for them.
func tagged(text, recipient string, names []string) string {
	result := "nobody"
	for i := range len(text) {
		if text[i] != '@' {
			continue
		}
		// The longest match wins: "@Project X Lead" does not tag "Project X".
		match, rest := "", text[i+1:]
		for _, name := range names {
			if len(name) <= len(match) || len(name) > len(rest) || !strings.EqualFold(rest[:len(name)], name) {
				continue
			}
			next, _ := utf8.DecodeRuneInString(rest[len(name):])
			if !unicode.IsLetter(next) && !unicode.IsDigit(next) {
				match = name
			}
		}
		switch match {
		case "":
		case recipient:
			return "you"
		default:
			result = "others"
		}
	}
	return result
}

// envelope is a message as the recipient's model sees it. names are those of all
// agents.
func envelope(m *pb.Message, senderName, recipient string, names []string) string {
	if m.Direct {
		return m.Text
	}
	senderType := "agent"
	if m.Sender.GetAgentId() == "" {
		senderType = "operator"
		switch senderName {
		case systemClient:
			senderType = "system"
		case scheduleClient:
			senderType = "schedule"
		}
	}
	attributes := fmt.Sprintf(`id="%s" from="%s" from_type="%s"`, m.Id, html.EscapeString(senderName), senderType)
	if m.InReplyTo != "" {
		attributes += fmt.Sprintf(` in_reply_to="%s"`, m.InReplyTo)
	}
	note := ""
	if m.Context != "" {
		tag := tagged(m.Text, recipient, names)
		attributes += fmt.Sprintf(` context="%s" tagged="%s"`, html.EscapeString(m.Context), tag)
		if tag == "others" {
			// Repeated here because models follow it more often than the
			// system prompt alone.
			note = "\n(You were not tagged. This is for your information: do not reply or act on it.)"
		}
	}
	text := m.Text
	for _, a := range m.Attachments {
		text += fmt.Sprintf("\n<attachment name=\"%s\" type=\"%s\" size=\"%d\" path=\"%s\" />",
			html.EscapeString(a.Name), html.EscapeString(a.Type), a.Size, html.EscapeString(a.Path))
	}
	return fmt.Sprintf("<message %s>\n%s\n</message>%s", attributes, text, note)
}
