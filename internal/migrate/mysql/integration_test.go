//go:build mysqlintegration

package mysql

// Moves a real database under steady writes. It needs two servers of one
// engine and an account with admin rights on both; it creates and drops the
// database shop_ng on each. The destination must be local to the test.
//
//	KOMOLOS_IT_SOURCE='mysql://mover:PASS@127.0.0.1:3301/shop_ng' \
//	KOMOLOS_IT_DEST='mysql://mover:PASS@127.0.0.1:3302' KOMOLOS_IT_ROWS=1000000 \
//	go test -tags mysqlintegration -run TestLiveMove -v -timeout 30m ./internal/migrate/mysql

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/komolos-io/komolos-agent/internal/dbcheck"
	"github.com/komolos-io/komolos-agent/internal/ui"
)

const seed = `
DROP DATABASE IF EXISTS shop_ng; CREATE DATABASE shop_ng CHARACTER SET utf8mb4; USE shop_ng;
CREATE TABLE customers (id INT PRIMARY KEY AUTO_INCREMENT, name VARCHAR(80), city VARCHAR(40), photo VARBINARY(64), KEY (city));
CREATE TABLE orders (id BIGINT PRIMARY KEY AUTO_INCREMENT, customer_id INT NOT NULL, total DECIMAL(12,2), vat DECIMAL(12,2) AS (total * 0.075) STORED,
  note TEXT, created_at TIMESTAMP(3) DEFAULT CURRENT_TIMESTAMP(3), KEY (customer_id), FOREIGN KEY (customer_id) REFERENCES customers (id));
CREATE TABLE order_count (id INT PRIMARY KEY, n BIGINT);
CREATE TABLE audit_events (at DATETIME, what VARCHAR(200));
CREATE TABLE ` + "`odd-name $x`" + ` (id INT PRIMARY KEY, v VARCHAR(20));
INSERT INTO order_count VALUES (1, 0); INSERT INTO ` + "`odd-name $x`" + ` VALUES (1, 'naïve ₦ 🙂');
INSERT INTO customers (name, city, photo) SELECT CONCAT('Customer ', a.n * 1000 + b.n), ELT(1 + b.n %% 3, 'Lagos', 'Ìbàdàn', 'Kano'), UNHEX(SHA2(CONCAT(a.n, b.n), 256))
  FROM (%[1]s) a JOIN (%[2]s) b;
INSERT INTO orders (customer_id, total, note) SELECT 1 + (a.n * 1000 + b.n) %% 10000, (a.n + b.n) / 7, REPEAT(MD5(a.n * 1000 + b.n), 8)
  FROM (%[3]s) a JOIN (%[2]s) b;
CREATE VIEW big_orders AS SELECT * FROM orders WHERE total > 100;
DELIMITER //
CREATE TRIGGER count_orders AFTER INSERT ON orders FOR EACH ROW UPDATE order_count SET n = n + 1 WHERE id = 1//
CREATE PROCEDURE city_total(IN c VARCHAR(40)) SELECT SUM(total) FROM orders o JOIN customers k ON k.id = o.customer_id WHERE k.city = c//
CREATE EVENT tidy ON SCHEDULE EVERY 1 DAY DO DELETE FROM audit_events WHERE at < NOW() - INTERVAL 1 YEAR//
DELIMITER ;
`

func series(n int) string {
	d := "(SELECT 0 d UNION ALL SELECT 1 UNION ALL SELECT 2 UNION ALL SELECT 3 UNION ALL SELECT 4 UNION ALL SELECT 5 UNION ALL SELECT 6 UNION ALL SELECT 7 UNION ALL SELECT 8 UNION ALL SELECT 9)"
	return fmt.Sprintf("SELECT * FROM (SELECT p.d + 10 * q.d + 100 * r.d + 1000 * s.d AS n FROM %[1]s p JOIN %[1]s q JOIN %[1]s r JOIN %[1]s s) z WHERE n < %[2]d", d, n)
}

func TestLiveMove(t *testing.T) {
	if os.Getenv("KOMOLOS_IT_SOURCE") == "" {
		t.Skip("KOMOLOS_IT_SOURCE not set")
	}
	ctx := context.Background()
	server := func(v string) *Server {
		tg, err := dbcheck.Parse(os.Getenv(v))
		if err != nil {
			t.Fatal(err)
		}
		return &Server{Target: tg, Client: "mysql", Exec: SystemExec}
	}
	src, dst := server("KOMOLOS_IT_SOURCE"), server("KOMOLOS_IT_DEST")
	rows := 100000
	fmt.Sscan(os.Getenv("KOMOLOS_IT_ROWS"), &rows)
	must := func(s *Server, sql string) string {
		t.Helper()
		out, err := s.run(ctx, sql)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if err := src.Load(ctx); err != nil {
		t.Fatal(err)
	}
	m := &Move{Source: src, Dest: dst, Host: Host{Exec: SystemExec}, Database: "shop_ng", SourceHost: src.Target.Host, SourcePort: src.Target.Port,
		Checksum: true, Poll: time.Second, UI: ui.New(os.Stdout)}
	must(src, m.undoReadOnly())
	must(src, fmt.Sprintf(seed, series(10), series(1000), series(rows/1000)))
	must(dst, "DROP DATABASE IF EXISTS shop_ng;")

	// An ordinary account, as the application should have.
	must(src, "DROP USER IF EXISTS shop_app@'%'; CREATE USER shop_app@'%' IDENTIFIED BY 'app'; GRANT ALL ON shop_ng.* TO shop_app@'%';")
	at := src.Target
	at.User = "shop_app"
	at.SetPassword("app")
	app := &Server{Target: at, Client: "mysql", Exec: SystemExec}

	// The application: small transactions, with updates, deletes and a table
	// without a primary key, until the source refuses writes.
	var writes, refused atomic.Int64
	stop := make(chan struct{})
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			var b strings.Builder
			b.WriteString("USE shop_ng;\n")
			for j := 0; j < 20; j++ {
				fmt.Fprintf(&b, "BEGIN; INSERT INTO orders (customer_id, total, note) VALUES (%d, %d.5, 'live ₦ %d'); UPDATE customers SET city = 'Abuja %d' WHERE id = %d; INSERT INTO audit_events VALUES (NOW(), 'w%d'); DELETE FROM orders WHERE id = %d; COMMIT;\n",
					1+i%9999, i, i, i, 1+(i*20+j)%9999, i, i*20+j+1)
			}
			if _, err := app.run(ctx, b.String()); err != nil {
				refused.Add(1)
				time.Sleep(50 * time.Millisecond)
				continue
			}
			writes.Add(20 * 4)
		}
	}()
	defer func() { close(stop); <-ended; must(src, m.undoReadOnly()) }()

	checks, err := m.Check(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range checks {
		if c.Status == dbcheck.Fail {
			t.Fatalf("check failed: %+v", c)
		}
	}
	defer m.Cleanup()
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	during := writes.Load()
	time.Sleep(5 * time.Second)
	if err := m.Cutover(ctx); err != nil {
		t.Fatalf("%v %+v", err, m.Report.Tables)
	}
	if m.Report.Verified != "match" || refused.Load() == 0 || during == 0 {
		t.Fatalf("verified %s, refused %d, writes during copy %d", m.Report.Verified, refused.Load(), during)
	}
	// Everything around the rows came too, and nothing of komolos is left.
	if got := must(dst, "SELECT COUNT(*) FROM information_schema.events WHERE event_schema='shop_ng' AND status='ENABLED'; SELECT COUNT(*) FROM information_schema.triggers WHERE trigger_schema='shop_ng'; SELECT COUNT(*) FROM information_schema.routines WHERE routine_schema='shop_ng'; SELECT COUNT(*) > 0 FROM shop_ng.big_orders; SELECT v FROM shop_ng.`odd-name $x`;"); strings.Join(strings.Fields(got), " ") != "1 1 1 1 naïve ₦ 🙂" {
		t.Errorf("objects on the destination: %q", got)
	}
	if a, b := must(src, "SELECT n FROM shop_ng.order_count;"), must(dst, "SELECT n FROM shop_ng.order_count;"); a != b {
		t.Errorf("the trigger ran twice: %s and %s", a, b)
	}
	if n := must(src, "SELECT COUNT(*) FROM mysql.user WHERE user='komolos_repl';"); n != "0" {
		t.Error("the replication user is still on the source")
	}
	if r, _ := dst.Replica(ctx); r.Configured {
		t.Error("the destination still replicates")
	}
	must(dst, "INSERT INTO shop_ng.orders (customer_id, total) VALUES (1, 5);")
	var total int64
	for _, x := range m.Report.Tables {
		total += x.SourceRows
	}
	t.Logf("%s %s: %s, %d rows in %d tables, %d changes during the copy, copy %.1fs, writes paused %.2fs", m.Report.Engine, m.Report.SourceVersion,
		ui.Bytes(m.Report.SourceBytes), total, len(m.Report.Tables), during, m.Report.CopySeconds, m.Report.PauseSeconds)
}
