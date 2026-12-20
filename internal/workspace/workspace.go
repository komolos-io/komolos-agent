// Package workspace keeps a move's state in komolos.yaml, the one file the
// guided flow leaves on the engineer's machine. It holds names, addresses,
// choices, check results and the plan: never a password, token or key.
// State is saved after each stage, so the file shows how far a move got.
package workspace

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/komolos-io/komolos-agent/internal/dbcheck"
)

// FileName is the workspace file.
const FileName = "komolos.yaml"

// SchemaVersion changes whenever a field is added, removed or changes meaning.
const SchemaVersion = "0.1"

// Stages, in order.
const (
	StageSource      = "choose-source"
	StageScope       = "scope"
	StageDestination = "destination"
	StageChecks      = "checks"
	StagePlan        = "plan"
)

type State struct {
	SchemaVersion string    `json:"schema_version"`
	Agent         string    `json:"agent"`
	Created       time.Time `json:"created"`
	Updated       time.Time `json:"updated"`
	// Stage is the last stage completed.
	Stage       string          `json:"stage"`
	Source      Source          `json:"source"`
	Scope       *Scope          `json:"scope,omitempty"`
	Destination *Destination    `json:"destination,omitempty"`
	Checks      []dbcheck.Check `json:"checks,omitempty"`
	Plan        []dbcheck.Step  `json:"plan,omitempty"`
	// Next says what comes next, or what this build does not do yet.
	Next string `json:"next,omitempty"`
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
	return &State{SchemaVersion: SchemaVersion, Agent: agentVersion, Created: now.UTC(), Updated: now.UTC()}
}

// Path is the workspace file in dir.
func Path(dir string) string { return filepath.Join(dir, FileName) }

// Exists reports whether dir already holds a move.
func Exists(dir string) bool {
	_, err := os.Stat(Path(dir))
	return err == nil
}

// Save writes the state to dir/komolos.yaml, creating dir if needed. The file
// is written whole to a temporary name first, so a crash never leaves half a
// file.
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
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), Path(dir))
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

// Describe is the existing move in dir in a few words, for the question
// whether to replace it. It reads only the source lines it wrote itself.
func Describe(dir string) string {
	b, err := os.ReadFile(Path(dir))
	if err != nil {
		return ""
	}
	var kind, name string
	inSource := false
	for _, line := range strings.Split(string(b), "\n") {
		switch {
		case line == "source:":
			inSource = true
		case inSource && !strings.HasPrefix(line, "  "):
			inSource = false
		case inSource && strings.HasPrefix(line, "  kind: "):
			kind, _ = strconv.Unquote(strings.TrimPrefix(line, "  kind: "))
		case inSource && (strings.HasPrefix(line, "  name: ") || strings.HasPrefix(line, "  database: ")):
			_, v, _ := strings.Cut(line, ": ")
			name, _ = strconv.Unquote(v)
		}
	}
	return strings.TrimSpace(kind + " " + name)
}
