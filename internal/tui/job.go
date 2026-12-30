// Package tui is komolos-agent's full-screen interface: Choose source as a
// list you move through with the arrow keys, and each source worked on as a
// job with its own live view. Jobs run side by side: reading one database
// while answering another's questions, a check of every login in the
// background, the server inventory streaming in. The jobs panel shows each
// job's state, and Tab moves between them without stopping any.
//
// A job is the guided flow for one source, run in its own goroutine. The flow
// writes rows and asks questions through the Job; a question parks the job
// as "needs you" until the engineer opens it and answers.
package tui

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/komolos-io/komolos-agent/internal/dbcheck"
	"github.com/komolos-io/komolos-agent/internal/ui"
	"github.com/komolos-io/komolos-agent/internal/workspace"
)

// State is where a job stands.
type State int

const (
	Running State = iota
	Waiting       // a question is waiting for the engineer
	Done
	Failed
)

// Kinds of job.
const (
	KindFlow     = "flow"     // the guided flow for one source
	KindDiscover = "discover" // reading the logins on this machine
	KindCheck    = "check"    // checking each login with its provider
	KindSignIn   = "signin"   // a provider's own sign-in
)

type lineKind int

const (
	kSection lineKind = iota
	kRow
	kLine
	kNote
	kText
	kBlank
	kAnswer
	kLive
	kGone // a step that came and went
)

type line struct {
	kind         lineKind
	mark         ui.Mark
	label, value string
	// folded, on a section, is the one line that stands for all of it.
	folded *line
}

type answer struct {
	k    int
	text string
}

type prompt struct {
	question, hint string
	// final marks the question that cannot be taken back, drawn in the
	// colour nothing else uses.
	final   bool
	options []ui.Option
	reply   chan answer
	seq     int
}

// Job is one piece of work in its own view. Its methods are called from the
// job's goroutine; the interface reads it under the lock to draw.
type Job struct {
	ID   int
	Kind string

	mu        sync.Mutex
	title     string
	state     State
	stage     string
	result    string // of a move that ran: moved, moved-not-fully-checked, ...
	partID    string
	run       string
	lines     []line
	prompt    *prompt
	asked     int
	status    string
	started   time.Time
	ended     time.Time
	celebrate time.Time
	err       string

	ctx    context.Context
	cancel context.CancelFunc
	// send passes a message to the screen, in order; changed asks it to
	// draw again.
	send    func(tea.Msg)
	changed func()
}

func newJob(parent context.Context, id int, kind, title string, send func(tea.Msg)) *Job {
	ctx, cancel := context.WithCancel(parent)
	return &Job{ID: id, Kind: kind, title: title, started: time.Now(), ctx: ctx, cancel: cancel, send: send, changed: func() {}}
}

// NewJob makes a job outside the interface, for tests of what runs in one.
func NewJob(ctx context.Context, title string) *Job {
	return newJob(ctx, 1, KindFlow, title, func(tea.Msg) {})
}

// run1 runs the job's work. A fault in it fails this job and no other; the
// work has undone what it must by the time the fault gets here.
func (j *Job) run1(f func() error) {
	defer func() {
		if v := recover(); v != nil {
			j.finish(fmt.Errorf("stopped by a fault in komolos: %s", MaskSecrets(fmt.Sprint(v))))
		}
	}()
	j.finish(f())
}

func (j *Job) add(l line) int {
	defer j.changed()
	j.mu.Lock()
	defer j.mu.Unlock()
	j.lines = append(j.lines, l)
	return len(j.lines) - 1
}

// Section starts a part of the job's view.
func (j *Job) Section(t string) { j.add(line{kind: kSection, label: t}) }

// Fold closes a section: from now on it is one line, its title and value,
// unless the engineer asks for every step (ctrl+o).
func (j *Job) Fold(m ui.Mark, section, value string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	for i := len(j.lines) - 1; i >= 0; i-- {
		if j.lines[i].kind == kSection && j.lines[i].label == section {
			j.lines[i].folded = &line{kind: kRow, mark: m, label: section, value: value}
			return
		}
	}
}

// Row is one result: a mark, a label and a value.
func (j *Job) Row(m ui.Mark, label, v string) {
	j.add(line{kind: kRow, mark: m, label: label, value: v})
}

// Line is a detail under a row.
func (j *Job) Line(label, v string) { j.add(line{kind: kLine, label: label, value: v}) }

// Note is a short message with a mark.
func (j *Job) Note(m ui.Mark, s string) { j.add(line{kind: kNote, mark: m, value: s}) }

// Text is a quiet sentence.
func (j *Job) Text(s string) { j.add(line{kind: kText, value: s}) }

// Blank is an empty line.
func (j *Job) Blank() { j.add(line{kind: kBlank}) }

// Ask parks the job until the engineer types an answer in its view.
func (j *Job) Ask(q, hint string) string {
	a := j.ask(&prompt{question: q, hint: hint})
	if a.text != "" {
		j.add(line{kind: kAnswer, label: q, value: MaskSecrets(a.text)})
	}
	return a.text
}

// AskFinal is Ask for the question that cannot be taken back, such as
// cutting over.
func (j *Job) AskFinal(q, hint string) string {
	a := j.ask(&prompt{question: q, hint: hint, final: true})
	if a.text != "" {
		j.add(line{kind: kAnswer, label: q, value: MaskSecrets(a.text)})
	}
	return a.text
}

// SetRun names the run under way, with who runs it, for the status line.
func (j *Job) SetRun(s string) {
	j.mu.Lock()
	j.run = s
	j.mu.Unlock()
}

// Pick parks the job until the engineer picks one of opts in its view.
func (j *Job) Pick(q, hint string, opts []ui.Option) (int, string) {
	a := j.ask(&prompt{question: q, hint: hint, options: opts})
	if a.k > 0 {
		j.add(line{kind: kAnswer, label: q, value: opts[a.k-1].Label})
	}
	return a.k, a.text
}

func (j *Job) ask(p *prompt) answer {
	p.reply = make(chan answer, 1)
	j.mu.Lock()
	j.asked++
	p.seq = j.asked
	j.prompt, j.state = p, Waiting
	j.mu.Unlock()
	j.changed()
	var a answer
	select {
	case a = <-p.reply:
	case <-j.ctx.Done():
	}
	j.mu.Lock()
	j.prompt = nil
	if j.state == Waiting {
		j.state = Running
	}
	j.mu.Unlock()
	j.changed()
	return a
}

// Start shows a step under way, with the job's spinner.
func (j *Job) Start(label, status string) ui.Progress {
	i := j.add(line{kind: kLive, label: label, value: status})
	j.mu.Lock()
	j.status = status
	j.mu.Unlock()
	return &progress{j: j, i: i}
}

type progress struct {
	j *Job
	i int
}

func (p *progress) Set(s string) {
	defer p.j.changed()
	p.j.mu.Lock()
	defer p.j.mu.Unlock()
	p.j.lines[p.i].value = s
	p.j.status = s
}

func (p *progress) Done(m ui.Mark, v string) {
	defer p.j.changed()
	p.j.mu.Lock()
	defer p.j.mu.Unlock()
	l := &p.j.lines[p.i]
	l.kind, l.mark, l.value = kRow, m, v
	p.j.status = ""
}

// Clear takes the step off the screen: it went well and there is nothing to
// read in it.
func (p *progress) Clear() {
	defer p.j.changed()
	p.j.mu.Lock()
	defer p.j.mu.Unlock()
	p.j.lines[p.i].kind = kGone
	p.j.status = ""
}

// Saved is told each time the flow saves its part of the move: the stage
// tracker moves on and the job is named after its source.
func (j *Job) Saved(p *workspace.Part) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.stage, j.partID = p.Stage, p.ID
	if p.Run != nil {
		j.result = p.Run.Result
	} else if _, _, fail, _ := dbcheck.Counts(p.Checks); fail > 0 {
		j.result = "blocked"
	} else {
		j.result = ""
	}
	if t := Title(p.Source); t != "" {
		j.title = t
	}
	if p.Stage == workspace.StagePlan && j.celebrate.IsZero() {
		j.celebrate = time.Now()
	}
}

// Exec hands the whole terminal to cmd (a provider's sign-in, the
// Kubernetes copy) and returns when it exits. The interface comes back after.
func (j *Job) Exec(cmd *exec.Cmd) error {
	done := make(chan error, 1)
	j.send(execMsg{job: j, cmd: cmd, done: done})
	select {
	case err := <-done:
		return err
	case <-j.ctx.Done():
		return j.ctx.Err()
	}
}

// Context is cancelled when the engineer quits.
func (j *Job) Context() context.Context { return j.ctx }

func (j *Job) finish(err error) {
	defer j.changed()
	j.mu.Lock()
	defer j.mu.Unlock()
	j.ended, j.prompt, j.status = time.Now(), nil, ""
	// Any step left spinning is over.
	for i := range j.lines {
		if j.lines[i].kind == kLive {
			j.lines[i].kind, j.lines[i].mark = kRow, ui.Item
		}
	}
	if err != nil && j.ctx.Err() == nil {
		j.state, j.err = Failed, firstLine(err.Error())
		j.lines = append(j.lines, line{kind: kNote, mark: ui.Fail, value: j.err})
		return
	}
	j.state = Done
}

// snapshot is a copy of what the interface draws.
type snapshot struct {
	title, stage, result, partID, status, err, run string
	state                                          State
	lines                                          []line // nil in a brief
	n                                              int    // how many lines
	prompt                                         *prompt
	started, ended, celebrate                      time.Time
}

func (j *Job) snap() snapshot {
	j.mu.Lock()
	defer j.mu.Unlock()
	s := j.head()
	s.lines = append([]line(nil), j.lines...)
	return s
}

// brief is snap without the lines, which can be many: it is read for every
// job on every frame.
func (j *Job) brief() snapshot {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.head()
}

func (j *Job) head() snapshot {
	return snapshot{title: j.title, stage: j.stage, result: j.result, partID: j.partID, status: j.status, err: j.err, run: j.run, state: j.state,
		n: len(j.lines), prompt: j.prompt, started: j.started, ended: j.ended, celebrate: j.celebrate}
}

// summary is the last result row, or "done".
func (j *Job) summary() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	for i := len(j.lines) - 1; i >= 0; i-- {
		if j.lines[i].kind == kRow && j.lines[i].value != "" {
			return j.lines[i].value
		}
	}
	return "done"
}

var (
	urlPassword = regexp.MustCompile(`(://[^/@\s:]*:)[^\s/]*@`)
	kvPassword  = regexp.MustCompile(`(?i)\b(password|pwd)=\S*`)
)

// MaskSecrets hides the password in a connection string as it is typed and
// in the answer shown after: postgresql://app:•••@db1/shop.
func MaskSecrets(s string) string {
	s = urlPassword.ReplaceAllString(s, "${1}•••@")
	return kvPassword.ReplaceAllStringFunc(s, func(m string) string {
		k, _, _ := strings.Cut(m, "=")
		return k + "=•••"
	})
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	return s
}

// Title is a source in the few words the jobs panel has room for:
// "db pg-old.office.local/shop", "k8s eks-prod", "ssh web1 +2".
func Title(s workspace.Source) string {
	switch s.Kind {
	case "database":
		a := s.Database
		if _, rest, ok := strings.Cut(a, "://"); ok {
			a = rest
		}
		if _, rest, ok := strings.Cut(a, "@"); ok {
			a = rest
		}
		for _, port := range []string{":5432", ":3306"} {
			a = strings.Replace(a, port, "", 1)
		}
		return "db " + a
	case "kubernetes":
		return "k8s " + s.Name
	case "servers":
		if len(s.Hosts) == 0 {
			return "servers"
		}
		t := "ssh " + s.Hosts[0]
		if len(s.Hosts) > 1 {
			t += " +" + strconv.Itoa(len(s.Hosts)-1)
		}
		return t
	}
	return s.Label()
}

// Question is what the job is waiting on, if anything: the question, its
// options (none for a typed answer) and its number, counted from 1 over
// the job's life.
func (j *Job) Question() (q string, options []ui.Option, n int) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.prompt == nil {
		return "", nil, 0
	}
	return j.prompt.question, j.prompt.options, j.prompt.seq
}

// Answer answers the job's question as the screen does: option k (from 1),
// or typed text when the question has no options. It reports whether a
// question was waiting.
func (j *Job) Answer(k int, text string) bool {
	j.mu.Lock()
	p := j.prompt
	j.mu.Unlock()
	if p == nil {
		return false
	}
	select {
	case p.reply <- answer{k: k, text: text}:
		return true
	default:
		return false
	}
}
