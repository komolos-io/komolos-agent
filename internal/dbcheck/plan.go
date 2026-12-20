package dbcheck

// Step is one step of a move plan. Where says where it runs: "source"
// (a change the engineer makes on the source; komolos only shows it),
// "destination" (runs on the destination, which pulls from the source), or
// "you" (a decision only the engineer makes).
type Step struct {
	Where string `json:"where"`
	Text  string `json:"text"`
}

// DatabasePlan is the plan for moving src's scope to a database. Data goes
// from the source to the destination directly: the destination subscribes
// to the source, so nothing passes through the machine running komolos.
// whole is true for the whole server, false for src.Target.Database alone.
func DatabasePlan(src, dst Side, whole bool) []Step {
	return DatabasePlanTo(src, dst.Target.String(), whole)
}

// DatabasePlanTo is DatabasePlan for a destination named in words, such as a
// database that does not exist yet.
func DatabasePlanTo(src Side, dst string, whole bool) []Step {
	what := "database " + src.Target.Database
	if whole {
		what = "every database on the server"
	}
	switch src.Target.Engine {
	case PostgreSQL:
		return []Step{
			{"source", "Create the role komolos_repl (LOGIN REPLICATION, read access to the tables) with a password made for this run and never shown or saved. The destination's address must be allowed for it in pg_hba.conf. Undo: DROP ROLE komolos_repl (done at the end)."},
			{"source", "Publish the tables: CREATE PUBLICATION komolos_pub FOR ALL TABLES (in " + what + "). Undo: DROP PUBLICATION komolos_pub (done at the end)."},
			{"destination", "Create the schema on " + dst + " from the source's schema (no rows; it passes through this machine, the rows do not)."},
			{"destination", "Subscribe to the source: CREATE SUBSCRIPTION komolos_sub, signed in as komolos_repl. The destination copies every row, then streams each change, straight from the source. This makes a replication slot on the source, removed with the subscription."},
			{"destination", "Watch the lag until it stays near zero."},
			{"you", "Pre-flight checks (lag, sessions, sequences, a test write, TLS, versions), then cut over only when you type cutover and the database name: set the source database read-only and end its other sessions, wait for lag 0, copy sequence values, stop the subscription, compare row counts table by table."},
			{"source", "The source stays read-only as the fallback; point the app at the destination. Undo: ALTER DATABASE <name> RESET default_transaction_read_only."},
		}
	case MySQL, MariaDB:
		return []Step{
			{"source", "Create a dedicated replication user and allow the destination's address."},
			{"destination", "Clone " + what + " from the source (MySQL clone plugin, or a consistent snapshot), straight from source to destination."},
			{"destination", "Start replication from the snapshot's position (GTID where on) and watch the lag."},
			{"you", "Cut over when you type yes: set the source read-only, wait for lag 0, point the app at the destination."},
			{"source", "Keep the source as the fallback."},
		}
	}
	return []Step{{"you", src.Target.Engine.Name() + " moves are not planned by this build."}}
}

// NotBuilt says what of a database plan this build does not run.
func NotBuilt(e Engine) string {
	switch e {
	case PostgreSQL:
		return "Running this plan needs another PostgreSQL database as the destination and one database as the scope; this build runs those, and the copy inside Kubernetes (komolos-agent --migrate k8s). Starting a new destination database and moving a whole server at once are not in this build yet."
	case MySQL, MariaDB:
		return "MySQL and MariaDB live sync are outside v0.4. This plan is saved for later."
	}
	return "Moves of " + e.Name() + " are not in this build."
}
