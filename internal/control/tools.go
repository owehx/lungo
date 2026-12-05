package control

// Tools are the tools every agent gets.
func Tools() []Tool {
	str := func(d string) map[string]any { return map[string]any{"type": "string", "description": d} }
	num := func(d string) map[string]any { return map[string]any{"type": "number", "description": d} }
	boo := func(d string) map[string]any { return map[string]any{"type": "boolean", "description": d} }
	strs := func(d string) map[string]any {
		return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": d}
	}
	obj := func(p map[string]any, req ...string) map[string]any {
		m := map[string]any{"type": "object", "properties": p}
		if len(req) > 0 {
			m["required"] = req
		}
		return m
	}
	device := str(`Which computer: "mac" for the person's Mac, or a machine's name (devices lists them). Default: the one you run on.`)
	session := str("The session: its id from sessions (device/name, like heaven/claude-api or mac/shell-ab12), its name, or words from its title.")
	enum := func(d string, vals ...string) map[string]any {
		return map[string]any{"type": "string", "enum": vals, "description": d}
	}
	pane := str(`The pane: its id from panes (main:t3), its session (heaven/claude-api, a name, words from its title), or "me" for the pane you run in.`)
	paneWindow := str(`A Lungo window's id from panes (like main), or "new" for a new window.`)
	paneTab := str("Into this tab (its id from panes, like main:g2), beside its focused pane.")
	nextTo := str(`Beside this pane: an id from panes (main:t3), a session, or "me" (yours).`)
	side := enum("Which side of next_to (or of the tab's focused pane): right (default), left, below or above.", "right", "left", "below", "above")
	focus := boo("Make it the pane in front and bring its window forward. Default: placed quietly, the person's focus stays where it is.")
	t := func(name, desc string, schema map[string]any) Tool {
		return Tool{Name: name, Description: desc, InputSchema: schema}
	}
	return []Tool{
		t("devices", "List the person's computers: their Mac and their cloud machines, whether each is up, what runs there, and which folders are kept in sync between them. Start here when a task involves another device.",
			obj(map[string]any{})),
		t("run", "Run a shell command on any device (the Mac or a machine) as if in a terminal there, and get its output and exit code. For servers, builds or anything long, set background: it then runs in a session of its own that outlives this call (the person sees it in Lungo); follow it with session_read.",
			obj(map[string]any{
				"device":          device,
				"command":         str("The command, as typed into a shell there (the person's login shell)."),
				"folder":          str("Where to run it (default: home). ~ is that device's home."),
				"timeout_seconds": num("Stop it after this long (default 120, at most 1800). Not for background."),
				"background":      boo("Start it in a session of its own and return at once."),
				"name":            str("For background: the session's name (default run-<program>)."),
			}, "command")),
		t("read_file", "Read a file on any device: text with line numbers, pictures (png, jpg, gif, webp) to look at. A folder lists what's in it.",
			obj(map[string]any{
				"device": device,
				"path":   str("The file or folder. ~ is that device's home."),
				"offset": num("First line to read (default 1)."),
				"limit":  num("How many lines (default 2000)."),
			}, "path")),
		t("write_file", "Write a text file on any device (its folders are made as needed), or add to its end.",
			obj(map[string]any{
				"device":  device,
				"path":    str("The file. ~ is that device's home."),
				"content": str("What to write."),
				"append":  boo("Add to the end instead of replacing it."),
			}, "path", "content")),
		t("copy", "Copy a file or a folder from one device into a folder on another (the Mac to a machine, a machine to the Mac, or one machine to another): it lands as <to_folder>/<its name>. On the same device it copies in place.",
			obj(map[string]any{
				"from_device": str(`Where it is: "mac" or a machine's name (default: where you run).`),
				"path":        str("The file or folder to copy."),
				"to_device":   str(`Where it goes: "mac" or a machine's name (default: where you run).`),
				"to_folder":   str("The folder it goes into (made if missing; default: home)."),
			}, "path")),
		t("sessions", "List the sessions on every device: terminals and Claude agents, with what each is doing (working, waiting for the person, idle), its folder and git branch, and whether it's open in Lungo.",
			obj(map[string]any{
				"device": str(`Only this device ("mac" or a machine's name).`),
				"all":    boo("Also old shells nobody has looked at in a day."),
			})),
		t("session_start", "Start a session on any device, in any folder, which the person sees in Lungo: a new Claude agent (with a first message), a conversation picked up again (resume), or a shell (with a command). A new agent sees nothing of this conversation: make prompt a complete instruction.",
			obj(map[string]any{
				"device":  device,
				"folder":  str("Where it works (default: your own folder on your device, else home)."),
				"prompt":  str("Claude's first message."),
				"resume":  str(`A conversation to pick up again: its id (session_read and session_stop show it), or "continue" for the latest one in the folder.`),
				"claude":  boo("Claude (default) or, false, a plain shell."),
				"command": str("For a shell: a command to type into it once it starts (a server, a build)."),
				"mode":    str("Claude's permission mode: default, acceptEdits, plan, auto or bypassPermissions (default: the person's setting)."),
				"name":    str("The session's name (default claude-<folder> or shell-<folder>)."),
			})),
		t("session_read", "See what a session is doing: what's on its screen now (and scrolled back), and for a Claude agent its latest messages and actions.",
			obj(map[string]any{
				"session":  session,
				"lines":    num("Screen lines to show, counting back from the bottom (default 60)."),
				"messages": num("For Claude: how many of its latest messages and actions to show (default none: only the screen)."),
			}, "session")),
		t("session_send", "Type into a session: a message to a Claude agent (sent with Enter), a command into a shell, or keys (Enter, Escape, C-c, Up, Down, Tab, 1…9 to answer a question on its screen).",
			obj(map[string]any{
				"session": session,
				"text":    str("What to type."),
				"keys":    strs("Keys to press after it, in tmux's names (Enter, Escape, C-c, Up, BTab…)."),
				"enter":   boo("Press Enter after text (default true)."),
			}, "session")),
		t("session_pause", "Pause a session: a Claude agent stops what it's doing and waits (Esc); a shell's running command is interrupted (Ctrl-C). session_send carries on.",
			obj(map[string]any{"session": session}, "session")),
		t("contacts", "Look someone up in the person's contacts (on their Mac): by name, number or email. Gives their numbers and emails.",
			obj(map[string]any{"query": str("A name (or part of one), a number or an email.")}, "query")),
		t("messages_read", "Read the person's messages (iMessage and SMS, from Messages on their Mac). With no one named: the latest conversations, each with its last message and whether it's unread. With someone (or a group's name): that conversation.",
			obj(map[string]any{
				"with":  str("Who: a name from contacts, a number, an email, or a group chat's name. Leave out for the latest conversations."),
				"limit": num("How many conversations, or messages in one (default 20, at most 200)."),
			})),
		t("messages_send", "Text someone from the person's own iMessage (or SMS through their iPhone), via Messages on their Mac. It's a real message from them: send only what they asked you to send, to whom they named. A name is looked up in their contacts; if it could be more than one person nothing is sent and you get the choices. Says whether it was delivered.",
			obj(map[string]any{
				"to":      str("Who: a name from the person's contacts, a phone number, or an email (Apple ID)."),
				"text":    str("The message."),
				"service": str(`"imessage" or "sms" (default: what that conversation has used, else iMessage).`),
			}, "to", "text")),
		t("clipboard", "What's on the person's clipboard on their Mac: text, a picture (to look at), or files copied in Finder (their paths).",
			obj(map[string]any{})),
		t("clipboard_set", "Put text, or a picture from any device, on the person's clipboard on their Mac, ready for them to paste (it replaces what's there). Only when they asked for it, or it's plainly what they want.",
			obj(map[string]any{
				"text":       str("The text to put there."),
				"image_path": str("Instead: a picture file to put there (png, jpg, gif…), on device."),
				"device":     str(`Where image_path is: "mac" or a machine's name (default: where you run).`),
			})),
		t("screenshot", "Look at the person's Mac screen right now: a picture of what they see (their main display, or another).",
			obj(map[string]any{"display": num("Which display, from 1 (default: the main one).")})),
		t("notify", "Show the person a notification on their Mac (with a sound): something they wait for is done, or you need them.",
			obj(map[string]any{
				"text":  str("What to tell them, in a line or two."),
				"title": str("Its title (default: which device and session it's from)."),
			}, "text")),
		t("session_stop", "End a session: its program quits and its terminal closes. A Claude agent's conversation stays, to be picked up again with session_start resume.",
			obj(map[string]any{"session": session}, "session")),
		t("panes", "List Lungo's windows on the Mac and what they show: each window's tabs, how a tab is split (row: side by side, col: stacked), its panes with their sessions, titles and folders, which pane is in front, and which is yours. Pane ids (main:t3) and tab ids (main:g2) are what the other pane tools take.",
			obj(map[string]any{})),
		t("pane_open", "Show a session in Lungo as a pane: a new tab (default), beside a pane (next_to, side), in a tab, in a given window, or in a new window. A session shown already moves there (with no place given it stays where it is). With new instead of session, a session is started first (Claude or a shell, on device, in folder) and shown.",
			obj(map[string]any{
				"session": str("The session: its id (device/name, like heaven/claude-api), its name, or words from its title."),
				"new":     enum(`Instead of session: start a new one, "claude" or "shell".`, "claude", "shell"),
				"device":  str(`For new: which computer ("mac" or a machine's name; default: the one you run on).`),
				"folder":  str("For new: where it works (default: your own folder)."),
				"prompt":  str("For new: Claude's first message, or the command a shell runs."),
				"window":  paneWindow,
				"next_to": nextTo,
				"tab":     paneTab,
				"side":    side,
				"focus":   focus,
			})),
		t("pane_move", "Move a pane in Lungo: beside another pane (next_to, side), into a tab, to another window, or into a new window; with none of those, out of its split into a tab of its own. Its session keeps running throughout.",
			obj(map[string]any{"pane": pane, "next_to": nextTo, "tab": paneTab, "side": side, "window": paneWindow, "focus": focus}, "pane")),
		t("pane_group", "Put sessions side by side in one new Lungo tab (up to 3 in a row, 4 as 2 by 2, more in rows of 3): their panes move there from other tabs or windows, and sessions not shown yet get panes.",
			obj(map[string]any{
				"panes":  strs("The panes or sessions, in order: ids from panes (main:t3), sessions (heaven/claude-api), or \"me\". At least two."),
				"window": str("The window that gets the tab (default: where the first one is)."),
				"focus":  focus,
			}, "panes")),
		t("pane_close", "Close a pane in Lungo. Only the pane goes: its session, and a Claude in it, keeps running; pane_open shows it again.",
			obj(map[string]any{"pane": pane}, "pane")),
		t("pane_focus", "Bring a pane to the front: it becomes the pane in front of its Lungo window, and that window comes forward on the Mac.",
			obj(map[string]any{"pane": pane}, "pane")),
	}
}
