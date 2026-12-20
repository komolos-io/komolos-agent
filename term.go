package main

import (
	"bufio"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/komolos-io/komolos-agent/internal/ui"
)

// term is what the guided flow shows and asks through. Line mode prints rows
// and reads typed answers (lineTerm); the full-screen interface gives each
// source its own job view (tui.Job), with arrow-key lists and live status.
type term interface {
	Section(title string)
	Row(mark ui.Mark, label, value string)
	Line(label, value string)
	Note(mark ui.Mark, text string)
	Text(s string)
	Blank()
	// Ask reads a free answer; "" when none was given.
	Ask(q, hint string) string
	// Pick offers opts and returns the one picked, from 1, or 0 with what
	// was typed instead.
	Pick(q, hint string, opts []ui.Option) (int, string)
	// Start shows a step under way.
	Start(label, status string) ui.Progress
}

// lineTerm is the guided flow on a plain terminal, a pipe or with NO_COLOR:
// numbered choices and typed answers.
type lineTerm struct {
	u   *ui.UI
	in  *bufio.Reader
	eof bool
}

func newLineTerm(u *ui.UI, in io.Reader) *lineTerm {
	b, ok := in.(*bufio.Reader)
	if !ok {
		b = bufio.NewReader(in)
	}
	return &lineTerm{u: u, in: b}
}

func (l *lineTerm) Section(t string)                  { l.u.Section(t) }
func (l *lineTerm) Row(m ui.Mark, label, v string)    { l.u.Row(m, label, v) }
func (l *lineTerm) Line(label, v string)              { l.u.Line(label, v) }
func (l *lineTerm) Note(m ui.Mark, s string)          { l.u.Note(m, s) }
func (l *lineTerm) Text(s string)                     { l.u.Text(s) }
func (l *lineTerm) Blank()                            { l.u.Blank() }
func (l *lineTerm) Start(label, s string) ui.Progress { return l.u.StartFlow(label, s) }

func (l *lineTerm) Ask(q, hint string) string {
	l.u.Ask(q, hint)
	line, err := l.in.ReadString('\n')
	if err != nil {
		l.eof = true
	}
	return strings.TrimSpace(line)
}

// Closed reports whether the answers ran out: input ended, so a question
// asked again would get no answer.
func (l *lineTerm) Closed() bool { return l.eof }

// Pick prints the options numbered and reads a number or an option's label.
func (l *lineTerm) Pick(q, hint string, opts []ui.Option) (int, string) {
	width := 0
	for _, o := range opts {
		width = max(width, utf8.RuneCountInString(o.Label))
	}
	width = min(width, 40)
	for i, o := range opts {
		l.u.Choice(strconv.Itoa(i+1), o.Mark, o.Label, width, o.Detail)
	}
	answer := l.Ask(q, hint)
	if n, err := strconv.Atoi(answer); err == nil && n >= 1 && n <= len(opts) {
		return n, opts[n-1].Label
	}
	for i, o := range opts {
		if strings.EqualFold(o.Label, answer) {
			return i + 1, o.Label
		}
	}
	return 0, answer
}
