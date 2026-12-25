package mysql

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	sshhost "github.com/komolos-io/komolos-agent/internal/providers/ssh"
)

// Host is the destination server's own shell. The copy runs there, so rows go
// from the source to the destination and never through the machine running
// komolos-agent. SSH carries the script and its status, not the data.
type Host struct {
	SSH    *sshhost.Target // nil: this machine is the destination server
	SSHBin string
	Exec   Exec
}

func (h Host) String() string {
	if h.SSH == nil {
		return "this machine"
	}
	return h.SSH.String()
}

// script runs a shell script given on stdin, so no secret in it reaches a
// command line. secrets are taken out of any error.
func (h Host) script(ctx context.Context, body string, secrets ...string) (string, error) {
	name, args := "sh", []string{"-s"}
	if h.SSH != nil {
		name, args = h.SSHBin, []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=30"}
		if h.SSH.Port != 0 {
			args = append(args, "-p", strconv.Itoa(h.SSH.Port))
		}
		if h.SSH.User != "" {
			args = append(args, "-l", h.SSH.User)
		}
		args = append(args, "--", h.SSH.Host, "sh -s")
	}
	var out bytes.Buffer
	err := h.Exec(ctx, name, args, nil, strings.NewReader(body), &out)
	if err != nil {
		s := err.Error()
		for _, x := range secrets {
			if x != "" {
				s = strings.ReplaceAll(s, x, "•••")
			}
		}
		return "", errors.New(s)
	}
	return strings.TrimSpace(out.String()), nil
}

// Tools are the engine's own dump and client programs on the destination.
type Tools struct {
	Dump, Client string
	MariaDB      bool
	SourceData   bool // the dump takes --source-data (MySQL 8.0.26 and later)
}

// tools finds them.
func (h Host) tools(ctx context.Context, mariadb bool) (Tools, error) {
	names := "mysqldump:mysql"
	if mariadb {
		names = "mariadb-dump:mariadb mysqldump:mysql"
	}
	out, err := h.script(ctx, `for p in `+names+`; do
  d=${p%%:*}; c=${p##*:}
  if command -v "$d" >/dev/null 2>&1 && command -v "$c" >/dev/null 2>&1; then
    echo "$d $c"; "$d" --version; "$d" --help 2>/dev/null | grep -c -- '--source-data' ; exit 0
  fi
done
exit 0
`)
	if err != nil {
		return Tools{}, fmt.Errorf("cannot run commands on %s: %w", h, err)
	}
	l := lines(out)
	if len(l) < 3 {
		return Tools{}, fmt.Errorf("%s has no mysqldump and mysql client; install the client package of the engine it runs", h)
	}
	t := Tools{MariaDB: strings.Contains(l[1], "MariaDB"), SourceData: strings.TrimSpace(l[2]) != "0"}
	t.Dump, t.Client, _ = strings.Cut(l[0], " ")
	if t.MariaDB != mariadb {
		return Tools{}, fmt.Errorf("the dump tool on %s belongs to the other engine (%s)", h, firstLine(l[1]))
	}
	return t, nil
}

// optionFile is a client option file, written on the destination with mode
// 0600 and removed when the script ends.
func optionFile(host string, port int, user, password string, extra ...string) string {
	q := func(s string) string {
		return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
	}
	l := []string{"[client]", "protocol=TCP", "host=" + q(host), "port=" + strconv.Itoa(port)}
	if user != "" {
		l = append(l, "user="+q(user))
	}
	if password != "" {
		l = append(l, "password="+q(password))
	}
	return strings.Join(append(l, extra...), "\n") + "\n"
}

// withFiles wraps body in a script that writes the two option files to a
// private folder ($d) and always removes them.
func withFiles(src, dst, body string) string {
	const eof = "KOMOLOS_OPTION_FILE_END"
	return "set -eu\numask 077\nd=$(mktemp -d)\ntrap 'rm -rf \"$d\"' EXIT\ntrap 'exit 1' HUP INT TERM\n" +
		"cat > \"$d/src.cnf\" <<'" + eof + "'\n" + src + eof + "\n" +
		"cat > \"$d/dst.cnf\" <<'" + eof + "'\n" + dst + eof + "\n" + body
}

func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
