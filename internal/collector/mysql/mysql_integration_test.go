//go:build integration

package mysql

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/testcontainers/testcontainers-go"
	tcmysql "github.com/testcontainers/testcontainers-go/modules/mysql"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
)

// initSQL creates the read-only monitoring account TerseWatch expects:
// PROCESS (processlist, INNODB_TRX), REPLICATION CLIENT and SELECT on
// performance_schema only. No privilege on application schemas.
const initSQL = `
CREATE USER 'ro'@'%' IDENTIFIED BY 'ropw';
GRANT PROCESS, REPLICATION CLIENT ON *.* TO 'ro'@'%';
GRANT SELECT ON performance_schema.* TO 'ro'@'%';
CREATE TABLE test.orders (id INT PRIMARY KEY, status VARCHAR(16)) ENGINE=InnoDB;
INSERT INTO test.orders VALUES (1,'new'),(2,'new');
`

func TestIntegrationMySQL8(t *testing.T) {
	runIntegration(t, "mysql:8.4", nil)
}

func TestIntegrationMariaDB11(t *testing.T) {
	runIntegration(t, "mariadb:11.4", wait.ForLog("ready for connections").WithOccurrence(2).WithStartupTimeout(2*time.Minute))
}

func runIntegration(t *testing.T, image string, waitFor wait.Strategy) {
	ctx := context.Background()
	dir := t.TempDir()
	script := filepath.Join(dir, "init.sql")
	if err := os.WriteFile(script, []byte(initSQL), 0o644); err != nil {
		t.Fatal(err)
	}
	opts := []testcontainers.ContainerCustomizer{tcmysql.WithScripts(script)}
	if waitFor != nil {
		opts = append(opts, testcontainers.WithWaitStrategy(waitFor))
	}
	ctr, err := tcmysql.Run(ctx, image, opts...)
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Fatal(err)
	}
	endpoint, err := ctr.PortEndpoint(ctx, "3306/tcp", "")
	if err != nil {
		t.Fatal(err)
	}
	rootDSN := "root:test@tcp(" + endpoint + ")/test"
	roDSN := "ro:ropw@tcp(" + endpoint + ")/"

	root, err := sql.Open("mysql", rootDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	waitPing(t, root)

	tg := config.Target{Name: "main-db", Type: config.TypeMySQL, MySQL: &config.MySQLTarget{DSNEnv: "TW_DSN", MaxConns: 2}}
	iv := config.Intervals{Timeout: config.Duration(5 * time.Second)}
	ts, err := New(tg, iv, func(k string) string {
		if k == "TW_DSN" {
			return roDSN
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()

	collect := func(i int) domain.CollectResult {
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		r, err := ts.Collectors[i].Collector.Collect(cctx)
		if err != nil {
			t.Fatalf("%s: %v", ts.Collectors[i].Collector.Name(), err)
		}
		return r
	}

	if r := collect(0); r.Up == nil || !*r.Up {
		t.Fatal("liveness: expected up")
	}
	collect(1)
	time.Sleep(time.Second)
	r := collect(1)
	names := map[string]bool{}
	for _, m := range r.Metrics {
		names[m.Name] = true
	}
	for _, want := range []string{"mysql.threads_connected", "mysql.connections_usage_percent", "mysql.qps", "mysql.uptime"} {
		if !names[want] {
			t.Errorf("metric %s missing: %v", want, names)
		}
	}
	h := collect(2)
	if len(h.Metrics) == 0 {
		t.Error("heavy tier produced no metrics")
	}

	// Build a real InnoDB lock wait: tx1 holds row 1, tx2 blocks on it.
	tx1, err := root.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx1.Rollback()
	if _, err := tx1.ExecContext(ctx, "UPDATE orders SET status='hold' WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	blockCtx, cancelBlock := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = root.ExecContext(blockCtx, "UPDATE orders SET status='wait' WHERE id=1")
	}()
	time.Sleep(2 * time.Second)

	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	ev, err := ts.Snapshotter.Snapshot(sctx)
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	var lockSeen, querySeen bool
	for _, it := range ev.Items {
		if it.Kind == domain.EvidenceLock && strings.Contains(it.Summary, "blocked by thread") {
			lockSeen = true
		}
		if it.Kind == domain.EvidenceQuery && strings.Contains(it.Summary, "UPDATE orders SET status='wait'") {
			querySeen = true
		}
	}
	if !lockSeen || !querySeen {
		t.Errorf("snapshot lock=%v query=%v items=%+v", lockSeen, querySeen, ev.Items)
	}
	_ = tx1.Rollback()
	cancelBlock()
	wg.Wait()

	// Writes are impossible for the monitoring account, and the guard refuses
	// them before they reach the server.
	ro, err := sql.Open("mysql", roDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	for _, q := range []string{"CREATE TABLE test.x (i INT)", "INSERT INTO test.orders VALUES (9,'x')", "SET GLOBAL max_connections=10"} {
		if _, err := ro.ExecContext(ctx, q); err == nil {
			t.Errorf("read-only account could run %q", q)
		}
	}
	src := ts.Snapshotter.(*snapshotter).inst.src
	if _, err := src.Query(ctx, "DELETE FROM test.orders", 1); !errors.Is(err, ErrNotReadOnly) {
		t.Errorf("guard: %v", err)
	}
	ro.Close()

	// Hammer every tier concurrently, then count the account's connections.
	// Like the scheduler, each tier's collector runs sequentially in its own
	// goroutine (domain.Collector: never concurrently with itself); the tiers
	// overlap each other and several concurrent Snapshot calls.
	var hw sync.WaitGroup
	for _, sc := range ts.Collectors {
		hw.Add(1)
		go func(c domain.Collector) {
			defer hw.Done()
			for range 3 {
				cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				_, _ = c.Collect(cctx)
				cancel()
			}
		}(sc.Collector)
	}
	for range 5 {
		hw.Add(1)
		go func() {
			defer hw.Done()
			cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			_, _ = ts.Snapshotter.Snapshot(cctx)
		}()
	}
	hw.Wait()
	var n int
	if err := root.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.PROCESSLIST WHERE USER='ro'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n > 2 {
		t.Fatalf("monitoring account holds %d connections, want <= 2", n)
	}
}

func waitPing(t *testing.T, db *sql.DB) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := db.PingContext(ctx)
		cancel()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("database not ready: %v", err)
		}
		time.Sleep(time.Second)
	}
}
