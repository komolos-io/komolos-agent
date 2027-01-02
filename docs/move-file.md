# The screen and the move's file

## Keys

On the start screen, the databases found:

| Key | What it does |
| --- | --- |
| `↑` `↓` | the next database |
| `enter`, `c` | connect: a form with every detail, then the database's own numbers, live |
| `←` `→`, `1` to `4` | Overview, Metrics, How found, Live |
| `tab` | the places read; `enter` on one shows only its databases, or signs in |
| `/` | filter by any word: name, engine, cluster, region |
| `s` | sort by what moves, size, name or place |
| `r` | read every place again |
| `m` | start a move of that database |
| `x` | close its connection |

Everywhere:

| Key | What it does |
| --- | --- |
| `↑` `↓`, `enter`, or a number | pick |
| `ctrl+o` | every step, or one line for each stage that is done |
| `ctrl+r` | hosts and users in full. Passwords are never shown |
| `l` | on the start screen: the cloud logins on this machine |
| `esc` | back to the start; what runs keeps running |
| `tab` | the next move, when there is more than one |
| `pgup` `pgdn` | earlier and newer lines |
| `q`, `ctrl+c` | quit; asks again while something runs, then waits until a move has put the source back |
| `ctrl+k`, or `?` when no answer is being typed | what can be done from here, with its key. Type a few letters to find one |

The Komolos cloud shows what the work is doing: it rains while Komolos reads
and checks, pours while data moves, and storms when a job fails or a move is
being put back.

The full screen needs a terminal of 72 by 20. Made smaller than 40 by 12 while
it is open, it says so until the window is larger; nothing stops. A smaller one, a pipe,
`--plain`, `NO_COLOR` or `TERM=dumb` give numbered lines and typed answers
instead. A typed password is not hidden there, so leave it out of the address
and use `PGPASSWORD` or `~/.pgpass`.

The font and its size are your terminal's. The colours follow its light or dark
background. `KOMOLOS_REDUCE_MOTION=1` keeps everything still.

If the screen itself has a fault, it recovers and the moves go on. It writes
the details to `komolos-fault-PID.txt` in your temporary folder and sends them
nowhere.

## Terms

The first time, Komolos asks you to accept the [terms of use](../TERMS.md) and
the [privacy notice](../PRIVACY.md), before it reads anything. The answer is
kept in `komolos/accepted-terms.json` in your user settings folder, and it asks
again when either text changes. `--terms` and `--privacy` print them. Commands
for scripts don't ask.

Before a move changes anything it asks whether you are allowed to move that
system and have a backup you can restore. When you said yes is kept in
`komolos.yaml`.

## komolos.yaml

One file holds one move: `komolos.yaml` in this folder, or in the folder you
name with `init DIR`. Each source you pick is a part of it, saved after each
stage: the addresses, the answers, the checks with what to do about each, the
plan with every statement and its undo, and how the run went. Never a
password, token or key.

Start again in the same folder to add to the move. Two windows can work on one
file at the same time: each save takes a lock, changes only its own part and
replaces the file in one step.
