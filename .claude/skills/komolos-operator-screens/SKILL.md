---
name: komolos-operator-screens
description: Use when adding or changing any Komolos terminal screen, prompt, command output, help text or report. Keeps screens short, truthful and calm.
---

# Komolos: operator screens

One rule above the others: too much information is prohibited.

## 1. The terminal comes first

It is the main operator console. It is not replaced by a dashboard. It looks and moves like Claude's terminal: quiet text, one accent colour, a question box at the bottom, finished work folded away.

Flow: **Source → Scope → Destination → Network → Plan → Execute → Verify → Cutover → Report**

## 2. How much to show

1. **A finished stage is one line.** `ctrl+o` brings every step back.
2. **What passed is a count.** Only what needs a decision is spelled out: what is wrong, and the fix as a command.
3. **A step that worked and says nothing leaves no line.** One that failed stays.
4. **One question at a time**, with one short hint. The hint says what Enter does, or how to stop.
5. **Say it once.** Not in the row, the note and the title.
6. The full list goes in `komolos.yaml` and the report, and the screen says so in a few words.
7. A side panel shows only when there is more than one thing to switch between.
8. Aim for under 100 words on any screen. Count them. If a screen grew, cut something.

Good: `✗ Tables  missing: public.audit`
Bad: `The table public.audit, which exists on the source database, could not be found on the destination database.`

## 3. What each screen must still answer

| Screen | It answers |
| --- | --- |
| Source | which account or server, signed in how (never the secret), what it may do, why a sign-in failed |
| Scope | what is included, what was not looked at |
| Destination | where it is, what it can and cannot do, whether it is ready |
| Network | tested from where to where, name, port, TLS, protocol, and what blocks |
| Plan | what changes on which side, the undo, the pause to expect, what will not be brought |
| Execute | the stage, rate and lag only when measured, where it runs, the last thing that worked |
| Verify | same, look, failed or not checked |
| Cutover | what stops, how long, how to stop now, what cannot be undone after |
| Report | the outcome, the pause, both sides' state, what is left to do, the file |

## 4. Truth on screen

- Every line comes from something the engine read or did. No invented progress, speed or time left.
- `!` can go on. `✗` cannot. Never use one for the other.
- "Not checked" is shown, never hidden under a tick.
- An option that moves nothing says **plan only** beside it.
- Say where it runs. Never suggest it goes on with the laptop closed unless a worker does it.
- After a cutover, say when going back stops being free.

## 5. Questions that change something

- Typed, not pressed: the database's name to start, `cutover NAME` to switch. `yes`, `y` and Enter do nothing there.
- The one that cannot be taken back has its own colour and border, used nowhere else.
- When something has to be fixed, offer **Check again**. Never make someone type everything twice.
- Hosts and users are shortened on screen (`ctrl+r` shows them). Passwords never appear.

## 6. Keyboard and other terminals

Keyboard only. The same keys everywhere: arrows and Enter, numbers, `esc` home, `tab` next, `ctrl+o` all steps, `ctrl+r` hosts, `q` quit. Show only the keys that work now.

It must also work at 80 by 24, with `--plain`, `NO_COLOR`, in a pipe and in Windows Git Bash. Scripts get JSON and fixed exit codes.

## 7. Words

- Short, plain, British spelling. Sentence case. No jargon, no exclamation marks, no marketing in the tool.
- Say **source** and **destination**.
- Commands are shown whole, ready to paste.

## 8. Before it ships

- [ ] The real program was run in a terminal and every changed screen was looked at, not imagined
- [ ] Also at 80 by 24, and in plain mode
- [ ] Words counted before and after
- [ ] A failure and a warning were seen on screen, not only success
- [ ] No secret, and no name that looks like a real customer
