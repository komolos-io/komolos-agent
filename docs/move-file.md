# The screen and the move's file

## Keys

| Key | What it does |
| --- | --- |
| `↑` `↓`, `enter`, or a number | pick |
| `ctrl+o` | every step, or one line for each stage that is done |
| `ctrl+r` | hosts and users in full. Passwords are never shown |
| `l` | on the start screen: the cloud logins on this machine |
| `esc` | back to the start; what runs keeps running |
| `tab` | the next move, when there is more than one |
| `q`, `ctrl+c` | quit; asks again while something runs |

The full screen needs a terminal of 72 by 20. A smaller one, a pipe,
`--plain`, `NO_COLOR` or `TERM=dumb` give numbered lines and typed answers
instead. A typed password is not hidden there, so leave it out of the address
and use `PGPASSWORD` or `~/.pgpass`.

## komolos.yaml

One file holds one move: `komolos.yaml` in this folder, or in the folder you
name with `init DIR`. Each source you pick is a part of it, saved after each
stage: the addresses, the answers, the checks with what to do about each, the
plan with every statement and its undo, and how the run went. Never a
password, token or key.

Start again in the same folder to add to the move. Two windows can work on one
file at the same time: each save takes a lock, changes only its own part and
replaces the file in one step.
