package workspace

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/komolos-io/komolos-agent/internal/dbcheck"
)

// Read parses komolos.yaml as Write writes it: block maps and lists, every
// string double-quoted. It is not a general YAML reader; a file edited by
// hand into other YAML forms is refused with the line it stopped at.
func Read(r io.Reader) (*State, error) {
	var lines []yline
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for n := 1; sc.Scan(); n++ {
		t := strings.TrimRight(sc.Text(), " \t\r")
		trimmed := strings.TrimLeft(t, " ")
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		lines = append(lines, yline{n: n, indent: len(t) - len(trimmed), text: trimmed})
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(lines) == 0 {
		return &State{SchemaVersion: SchemaVersion, Parts: []Part{}}, nil
	}
	p := &yparser{lines: lines}
	v, err := p.block(lines[0].indent)
	if err != nil {
		return nil, err
	}
	if p.i < len(lines) {
		return nil, fmt.Errorf("komolos.yaml line %d: unexpected indentation", lines[p.i].n)
	}
	var b bytes.Buffer
	writeJSON(&b, v)
	var head struct {
		SchemaVersion string `json:"schema_version"`
	}
	if err := json.Unmarshal(b.Bytes(), &head); err != nil {
		return nil, err
	}
	if head.SchemaVersion == "0.1" {
		// One source at the top level: read it as a move with one part.
		var old struct {
			Agent       string          `json:"agent"`
			Created     time.Time       `json:"created"`
			Updated     time.Time       `json:"updated"`
			Stage       string          `json:"stage"`
			Source      Source          `json:"source"`
			Scope       *Scope          `json:"scope"`
			Destination *Destination    `json:"destination"`
			Checks      []dbcheck.Check `json:"checks"`
			Plan        []dbcheck.Step  `json:"plan"`
			Next        string          `json:"next"`
		}
		if err := json.Unmarshal(b.Bytes(), &old); err != nil {
			return nil, err
		}
		return &State{SchemaVersion: SchemaVersion, Agent: old.Agent, Created: old.Created, Updated: old.Updated,
			Parts: []Part{{ID: "1", Updated: old.Updated, Stage: old.Stage, Source: old.Source, Scope: old.Scope,
				Destination: old.Destination, Checks: old.Checks, Plan: old.Plan, Next: old.Next}}}, nil
	}
	var s State
	if err := json.Unmarshal(b.Bytes(), &s); err != nil {
		return nil, err
	}
	if s.Parts == nil {
		s.Parts = []Part{}
	}
	return &s, nil
}

type yline struct {
	n, indent int
	text      string
}

type yparser struct {
	lines []yline
	i     int
}

// block reads the map or list that starts at the current line, at indent.
func (p *yparser) block(indent int) (any, error) {
	if p.i >= len(p.lines) {
		return nil, nil
	}
	if isItem(p.lines[p.i].text) {
		return p.list(indent)
	}
	return p.mapping(indent)
}

func isItem(t string) bool { return t == "-" || strings.HasPrefix(t, "- ") }

func (p *yparser) mapping(indent int) (any, error) {
	var m []kv
	for p.i < len(p.lines) {
		l := p.lines[p.i]
		if l.indent < indent {
			break
		}
		if l.indent > indent || isItem(l.text) {
			return nil, fmt.Errorf("komolos.yaml line %d: unexpected indentation", l.n)
		}
		key, rest, ok := strings.Cut(l.text, ":")
		if !ok || key == "" || strings.ContainsAny(key, `"' `) {
			return nil, fmt.Errorf("komolos.yaml line %d: expected key: value", l.n)
		}
		p.i++
		rest = strings.TrimSpace(rest)
		if rest != "" {
			v, err := scalarValue(rest, l.n)
			if err != nil {
				return nil, err
			}
			m = append(m, kv{key, v})
			continue
		}
		// A nested block, or null when nothing is indented under the key.
		// A list may sit at the key's own indent.
		if p.i < len(p.lines) && (p.lines[p.i].indent > indent || (p.lines[p.i].indent == indent && isItem(p.lines[p.i].text))) {
			v, err := p.block(p.lines[p.i].indent)
			if err != nil {
				return nil, err
			}
			m = append(m, kv{key, v})
			continue
		}
		m = append(m, kv{key, nil})
	}
	if m == nil {
		m = []kv{}
	}
	return m, nil
}

func (p *yparser) list(indent int) (any, error) {
	a := []any{}
	for p.i < len(p.lines) {
		l := p.lines[p.i]
		if l.indent != indent || !isItem(l.text) {
			if l.indent > indent {
				return nil, fmt.Errorf("komolos.yaml line %d: unexpected indentation", l.n)
			}
			break
		}
		item := strings.TrimSpace(strings.TrimPrefix(l.text, "-"))
		switch {
		case item == "":
			p.i++
			v, err := p.block(p.lines[min(p.i, len(p.lines)-1)].indent)
			if err != nil {
				return nil, err
			}
			a = append(a, v)
		case strings.HasPrefix(item, `"`) || !strings.Contains(item, ":"):
			p.i++
			v, err := scalarValue(item, l.n)
			if err != nil {
				return nil, err
			}
			a = append(a, v)
		default:
			// "- key: value": a map whose first key shares the dash's line.
			p.lines[p.i] = yline{n: l.n, indent: indent + 2, text: item}
			v, err := p.mapping(indent + 2)
			if err != nil {
				return nil, err
			}
			a = append(a, v)
		}
	}
	return a, nil
}

func scalarValue(s string, n int) (any, error) {
	switch s {
	case "null", "~":
		return nil, nil
	case "true":
		return true, nil
	case "false":
		return false, nil
	case "[]":
		return []any{}, nil
	case "{}":
		return []kv{}, nil
	}
	if strings.HasPrefix(s, `"`) {
		v, err := strconv.Unquote(s)
		if err != nil {
			return nil, fmt.Errorf("komolos.yaml line %d: bad string", n)
		}
		return v, nil
	}
	if _, err := strconv.ParseFloat(s, 64); err == nil {
		return json.Number(s), nil
	}
	// A bare word, as a hand edit might leave it.
	return s, nil
}

func writeJSON(b *bytes.Buffer, v any) {
	switch t := v.(type) {
	case []kv:
		b.WriteByte('{')
		for i, e := range t {
			if i > 0 {
				b.WriteByte(',')
			}
			k, _ := json.Marshal(e.k)
			b.Write(k)
			b.WriteByte(':')
			writeJSON(b, e.v)
		}
		b.WriteByte('}')
	case []any:
		b.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				b.WriteByte(',')
			}
			writeJSON(b, e)
		}
		b.WriteByte(']')
	case json.Number:
		b.WriteString(t.String())
	default:
		j, _ := json.Marshal(t)
		b.Write(j)
	}
}
