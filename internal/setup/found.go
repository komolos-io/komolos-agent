package setup

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// Env is what Found reads on this machine. Tests replace it.
type Env struct {
	Getenv   func(string) string
	ReadFile func(string) ([]byte, error)
	Mode     func(string) (os.FileMode, error)
	Home     string
	AppData  string
	Windows  bool
}

// SystemEnv is this machine.
func SystemEnv() Env {
	home, _ := os.UserHomeDir()
	return Env{Getenv: os.Getenv, ReadFile: os.ReadFile, Home: home, AppData: os.Getenv("APPDATA"), Windows: runtime.GOOS == "windows",
		Mode: func(p string) (os.FileMode, error) {
			st, err := os.Stat(p)
			if err != nil {
				return 0, err
			}
			return st.Mode(), nil
		}}
}

// Found is the values PostgreSQL's own tools would use on this machine
// ($PGHOST and the like). They are offered, never used unseen.
func (e Env) Found() (c Conn) {
	c.Host, c.Database, c.User = e.Getenv("PGHOST"), e.Getenv("PGDATABASE"), e.Getenv("PGUSER")
	c.Port, _ = strconv.Atoi(e.Getenv("PGPORT"))
	if strings.HasPrefix(c.Host, "/") {
		c.Host = "" // a local socket: no other machine can use it
	}
	return c
}

// Password looks for c's password where PostgreSQL's own tools would:
// $PGPASSWORD, then the password file. where names the place; the password
// itself is only ever kept in memory.
func (e Env) Password(c Conn) (password, where string) {
	if p := e.Getenv("PGPASSWORD"); p != "" {
		return p, "$PGPASSWORD"
	}
	path := e.Getenv("PGPASSFILE")
	switch {
	case path != "":
	case e.Windows:
		path = filepath.Join(e.AppData, "postgresql", "pgpass.conf")
	default:
		path = filepath.Join(e.Home, ".pgpass")
	}
	if !e.Windows {
		// psql ignores a password file others can read; so does this.
		if m, err := e.Mode(path); err != nil || m.Perm()&0o077 != 0 {
			return "", ""
		}
	}
	b, err := e.ReadFile(path)
	if err != nil {
		return "", ""
	}
	want := []string{c.Host, strconv.Itoa(c.Port), c.Database, c.User}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" || line[0] == '#' {
			continue
		}
		f := passFields(line)
		if len(f) != 5 {
			continue
		}
		match := true
		for i, w := range want {
			match = match && (f[i] == "*" || f[i] == w)
		}
		if match && f[4] != "" {
			return f[4], filepath.Base(path)
		}
	}
	return "", ""
}

// passFields splits host:port:database:user:password, where \: and \\ stand
// for themselves.
func passFields(s string) []string {
	var out []string
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '\\' && i+1 < len(s):
			i++
			b.WriteByte(s[i])
		case s[i] == ':' && len(out) < 4:
			out = append(out, b.String())
			b.Reset()
		default:
			b.WriteByte(s[i])
		}
	}
	return append(out, b.String())
}
