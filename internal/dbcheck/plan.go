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
			{"source", "Create a dedicated user for the move with REPLICATION and read access, and allow the destination's address in pg_hba.conf."},
			{"source", "Publish the tables: CREATE PUBLICATION komolos_move FOR ALL TABLES (in " + what + ")."},
			{"destination", "Create the schema on " + dst + " from the source's schema (no rows)."},
			{"destination", "Subscribe to the source: CREATE SUBSCRIPTION komolos_move CONNECTION '<source, as the move user>' PUBLICATION komolos_move. The destination copies every row, then streams each change, straight from the source."},
			{"destination", "Watch the lag until it stays near zero, and compare row counts table by table."},
			{"you", "Cut over when you type yes: stop writes on the source, wait for lag 0, copy sequence values, point the app at the destination."},
			{"source", "Keep the source as it is as the fallback until you remove the subscription and publication."},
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
		return "Running this plan is not in this build yet. The live PostgreSQL copy runs today for databases inside Kubernetes (komolos-agent --migrate k8s); running it from a server or a database address comes next."
	case MySQL, MariaDB:
		return "Running this plan from init is not in this build yet. The live " + e.Name() + " move runs from the command line today: komolos-agent --migrate db."
	}
	return "Moves of " + e.Name() + " are not in this build."
}
