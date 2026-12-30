// Package workspace keeps a move's state in komolos.yaml, the one file the
// guided flow leaves on the engineer's machine. It holds names, addresses,
// choices, check results and the plan: never a password, token or key.
// A move can have several sources, each a part, worked on at once by jobs in
// one terminal or by several terminals. Each part is saved after each stage,
// under a lock, so the file shows how far every source got.
package workspace

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/komolos-io/komolos-agent/internal/dbcheck"
	"github.com/komolos-io/komolos-agent/internal/pgverify"
)

// FileName is the workspace file.
const FileName = "komolos.yaml"

// SchemaVersion changes whenever a field is added, removed or changes meaning.
// 0.3 adds when a run was confirmed, and says before a change what may be left
// on the source. 0.2 holds several sources (parts) in one move; 0.1 files, with one source
// at the top level, are read as a move with one part.
const SchemaVersion = "0.3"

// Stages, in order.
const (
	StageSource      = "choose-source"
	StageScope       = "scope"
	StageDestination = "destination"
	StageChecks      = "checks"
	StagePlan        = "plan"
	// StageSync: the destination holds a live copy that keeps up with the
	// source. StageCutover: writes moved to the destination.
	StageSync    = "sync"
	StageCutover = "cutover"
)

// Stages lists the stages in order.
var Stages = []string{StageSource, StageScope, StageDestination, StageChecks, StagePlan, StageSync, StageCutover}

// State is a whole move: every source being moved, each its own part. Parts
// are written by different jobs and different terminals; Update changes one
// part at a time under a lock.
type State struct {
	SchemaVersion string    `json:"schema_version"`
	Agent         string    `json:"agent"`
	Created       time.Time `json:"created"`
	Updated       time.Time `json:"updated"`
	Parts         []Part    `json:"parts"`
}

// Part is one source of a move and how far it got.
type Part struct {
	ID      string    `json:"id"`
	Updated time.Time `json:"updated"`
	// Stage is the last stage completed.
	Stage       string          `json:"stage"`
	Source      Source          `json:"source"`
	Scope       *Scope          `json:"scope,omitempty"`
	Destination *Destination    `json:"destination,omitempty"`
	Checks      []dbcheck.Check `json:"checks,omitempty"`
	Plan        []dbcheck.Step  `json:"plan,omitempty"`
	// Next says what comes next, or what this build does not do yet.
	Next string `json:"next,omitempty"`
	// Run is what running the plan did, once it ran.
	Run *Run `json:"run,omitempty"`
}

// Run is one run of a database plan: what it measured, what it left on the
// source, and how to undo that. Never a password.
type Run struct {
	// ID names this run; Owner is who ran it, where: "timi@laptop pid 4242".
	// The same two are written on the source's publication while the copy
	// runs, so a second run against the database sees whose copy it is.
	ID    string `json:"id,omitempty"`
	Owner string `json:"owner,omitempty"`
	// Confirmed is when whoever ran it said they may move this database and
	// have a backup they can restore.
	Confirmed time.Time `json:"confirmed,omitempty"`
	Started   time.Time `json:"started"`
	Finished  time.Time `json:"finished,omitempty"`
	// Result is "moved", "moved-not-fully-checked", "stopped" or "failed".
	Result string `json:"result"`
	Error  string `json:"error,omitempty"`
	// Endpoint is the source address the destination connected to.
	Endpoint      string  `json:"endpoint,omitempty"`
	SourceBytes   int64   `json:"source_bytes,omitempty"`
	CopySeconds   float64 `json:"copy_seconds,omitempty"`
	ChangesDuring int64   `json:"changes_during_copy,omitempty"`
	PauseSeconds  float64 `json:"pause_seconds,omitempty"`
	Sequences     int     `json:"sequences,omitempty"`
	// Verified is "match", "mismatch" or "not-checked": the row counts.
	Verified string `json:"verified,omitempty"`
	// Verdict is the outcome of the independent check: PASS, WARNING, FAIL
	// or NOT CHECKED. Checks is what it looked at, and Report the file that
	// holds all of it.
	Verdict string           `json:"verdict,omitempty"`
	Checks  []pgverify.Check `json:"checks,omitempty"`
	Report  string           `json:"report,omitempty"`
	// Fingerprints of the source's structure when the copy began and at
	// cutover.
	StructureAtStart   string `json:"structure_at_start,omitempty"`
	StructureAtCutover string `json:"structure_at_cutover,omitempty"`
	// SourceLeft lists what stays changed on the source, each with its undo.
	SourceLeft []string `json:"source_left,omitempty"`
}

// Source is what Choose source picked.
type Source struct {
	// Kind is kubernetes, servers or database.
	Kind     string   `json:"kind"`
	Provider string   `json:"provider,omitempty"`
	Name     string   `json:"name,omitempty"` // kubeconfig context
	Account  string   `json:"account,omitempty"`
	Hosts    []string `json:"hosts,omitempty"`
	// Database is a database's address as shown: never with a password.
	Database  string `json:"database,omitempty"`
	Engine    string `json:"engine,omitempty"`
	Version   string `json:"version,omitempty"`
	Inventory string `json:"inventory,omitempty"` // file the server inventory went to
}

// Label is the source in a few words: "database postgresql://app@db1/shop".
func (s Source) Label() string {
	name := s.Name
	switch {
	case s.Database != "":
		name = s.Database
	case len(s.Hosts) == 1:
		name = s.Hosts[0]
	case len(s.Hosts) > 1:
		name = s.Hosts[0] + " and " + strconv.Itoa(len(s.Hosts)-1) + " more"
	}
	return strings.TrimSpace(s.Kind + " " + name)
}

// Scope is how much of the source moves.
type Scope struct {
	// Kind is namespace, estate, host or database (one), or server (every
	// database on a database server).
	Kind  string   `json:"kind"`
	Items []string `json:"items,omitempty"`
}

// Destination is where it goes.
type Destination struct {
	// Kind is database, namespace or vm.
	Kind      string `json:"kind"`
	Database  string `json:"database,omitempty"`
	Engine    string `json:"engine,omitempty"`
	Version   string `json:"version,omitempty"`
	Context   string `json:"context,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	Host      string `json:"host,omitempty"`
}

// New starts a state.
func New(agentVersion string, now time.Time) *State {
	return &State{SchemaVersion: SchemaVersion, Agent: agentVersion, Created: now.UTC(), Updated: now.UTC(), Parts: []Part{}}
}

// NewPart starts a part with a fresh id, unique enough that two terminals
// starting at once never share one.
func NewPart(now time.Time) *Part {
	var b [3]byte
	if _, err := rand.Read(b[:]); err != nil {
		binary.BigEndian.PutUint16(b[:], uint16(now.UnixNano()))
	}
	return &Part{ID: hex.EncodeToString(b[:]), Updated: now.UTC()}
}

// Path is the workspace file in dir.
func Path(dir string) string { return filepath.Join(dir, FileName) }

// Exists reports whether dir already holds a move.
func Exists(dir string) bool {
	_, err := os.Stat(Path(dir))
	return err == nil
}

// Load reads dir/komolos.yaml. A missing file is an empty move. It takes no
// lock: Save replaces the file whole, so a reader sees either the old file or
// the new one.
func Load(dir string) (*State, error) {
	var b []byte
	err := patiently(func() (err error) {
		b, err = os.ReadFile(Path(dir))
		return err
	})
	if errors.Is(err, fs.ErrNotExist) {
		return &State{SchemaVersion: SchemaVersion, Parts: []Part{}}, nil
	}
	if err != nil {
		return nil, err
	}
	return Read(bytes.NewReader(b))
}

// Update saves one part of the move in dir: it takes the lock, reads the
// file as it is now, puts p in place of the part with the same id (or adds
// it), and writes the whole file back. Other parts, written by other jobs or
// other terminals in the meantime, are kept as they are.
func Update(dir, agentVersion string, p *Part, now time.Time) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	unlock, err := Lock(dir)
	if err != nil {
		return err
	}
	defer unlock()
	s, err := Load(dir)
	if err != nil {
		return fmt.Errorf("reading %s: %w", Path(dir), err)
	}
	if s.Created.IsZero() {
		s.Created = now.UTC()
	}
	s.SchemaVersion, s.Agent = SchemaVersion, agentVersion
	p.Updated = now.UTC()
	found := false
	for i := range s.Parts {
		if s.Parts[i].ID == p.ID {
			s.Parts[i], found = *p, true
		}
	}
	if !found {
		s.Parts = append(s.Parts, *p)
	}
	return Save(dir, s, now)
}

// Save writes the state to dir/komolos.yaml, creating dir if needed. The file
// is written whole to a temporary name first, so a crash never leaves half a
// file. Use Update to change one part of a move others may be writing to.
func Save(dir string, s *State, now time.Time) error {
	s.Updated = now.UTC()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var b bytes.Buffer
	if err := Write(&b, s); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".komolos-*.yaml")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(b.Bytes()); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	// On the disk before it takes the old file's place, so a power cut leaves
	// one of the two whole.
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := patiently(func() error { return os.Rename(tmp.Name(), Path(dir)) }); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}

// Write renders the state as YAML.
func Write(w io.Writer, s *State) error {
	j, err := json.Marshal(s)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "# komolos.yaml: the state of one move, written by komolos-agent %s.\n", s.Agent)
	fmt.Fprintf(w, "# It holds no passwords, tokens or keys. Safe to read, keep and share with your team.\n")
	return toYAML(w, j)
}

// toYAML turns JSON into block-style YAML, keeping the field order. Strings
// are written double-quoted, which YAML reads exactly as JSON does.
func toYAML(w io.Writer, j []byte) error {
	dec := json.NewDecoder(bytes.NewReader(j))
	dec.UseNumber()
	v, err := decodeOrdered(dec)
	if err != nil {
		return err
	}
	var b strings.Builder
	emit(&b, v, 0, false)
	_, err = io.WriteString(w, b.String())
	return err
}

type kv struct {
	k string
	v any
}

func decodeOrdered(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			var m []kv
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				v, err := decodeOrdered(dec)
				if err != nil {
					return nil, err
				}
				m = append(m, kv{kt.(string), v})
			}
			_, err := dec.Token()
			return m, err
		case '[':
			var a []any
			for dec.More() {
				v, err := decodeOrdered(dec)
				if err != nil {
					return nil, err
				}
				a = append(a, v)
			}
			_, err := dec.Token()
			if a == nil {
				a = []any{}
			}
			return a, err
		}
	}
	return tok, nil
}

func scalar(v any) string {
	switch t := v.(type) {
	case nil:
		return "null"
	case string:
		return strconv.Quote(t)
	case bool:
		return strconv.FormatBool(t)
	case json.Number:
		return t.String()
	}
	return fmt.Sprint(v)
}

// emit writes v at indent. inList is true when v is the value of a "- "
// item, so its first key shares that line.
func emit(b *strings.Builder, v any, indent int, inList bool) {
	pad := strings.Repeat("  ", indent)
	switch t := v.(type) {
	case []kv:
		if len(t) == 0 {
			b.WriteString("{}\n")
			return
		}
		for i, e := range t {
			if !(inList && i == 0) {
				b.WriteString(pad)
			}
			b.WriteString(e.k + ":")
			writeValue(b, e.v, indent+1)
		}
	case []any:
		for _, e := range t {
			b.WriteString(pad + "- ")
			switch e.(type) {
			case []kv:
				emit(b, e, indent+1, true)
			case []any:
				b.WriteString("\n")
				emit(b, e, indent+1, false)
			default:
				b.WriteString(scalar(e) + "\n")
			}
		}
	default:
		b.WriteString(pad + scalar(v) + "\n")
	}
}

func writeValue(b *strings.Builder, v any, indent int) {
	switch t := v.(type) {
	case []kv:
		if len(t) == 0 {
			b.WriteString(" {}\n")
			return
		}
		b.WriteString("\n")
		emit(b, t, indent, false)
	case []any:
		if len(t) == 0 {
			b.WriteString(" []\n")
			return
		}
		b.WriteString("\n")
		emit(b, t, indent, false)
	default:
		b.WriteString(" " + scalar(v) + "\n")
	}
}

// Describe is the existing move in dir in a few words: "2 sources:
// database postgresql://app@db1/shop, kubernetes eks-prod".
func Describe(dir string) string {
	s, err := Load(dir)
	if err != nil || len(s.Parts) == 0 {
		return ""
	}
	var labels []string
	for _, p := range s.Parts {
		labels = append(labels, p.Source.Label())
	}
	n := "1 source"
	if len(labels) > 1 {
		n = strconv.Itoa(len(labels)) + " sources"
	}
	return n + ": " + strings.Join(labels, ", ")
}
