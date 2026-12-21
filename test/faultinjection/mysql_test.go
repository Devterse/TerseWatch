//go:build integration

package faultinjection

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	toxiclient "github.com/Shopify/toxiproxy/v2/client"

	"github.com/Devterse/TerseWatch/internal/domain"
)

// mysqlTargets is the main-db target (read-only account through Toxiproxy)
// plus an "app" HTTP target that depends_on it.
const mysqlTargets = `  - name: main-db
    type: mysql
    mysql:
      dsn_env: FI_MAIN_DB_DSN
      max_conns: 2
  - name: app
    type: http
    depends_on: [main-db]
    http:
      url: %s
`

// Scenario 1: the database becomes unreachable (Toxiproxy timeout toxic: a
// half-dead network where packets are swallowed, not refused). TerseWatch
// must raise one incident whose root cause is main-db and whose impact is
// the app that depends on it (the app returns 500 while it cannot reach the
// DB), then announce recovery once the toxic is removed.
func TestMySQLDownGroupsAppAsImpact(t *testing.T) {
	nw := newNetwork(t)
	startMySQL(t, nw)
	tx := startToxiproxy(t, nw, [2]string{"mysql", mysqlAlias + ":3306"})
	proxied := tx.endpoints["mysql"]

	app := dbHealthApp(t, rootDSN(proxied))
	p := startPipeline(t, scenario{
		Targets: fmt.Sprintf(mysqlTargets, app.URL+"/health"),
		Rules: `  - name: target_down
    target: "*"
    metric: up
    op: "=="
    value: 0
    for: 3s
`,
		Env: map[string]string{"FI_MAIN_DB_DSN": monitorDSN(proxied)},
	})

	// Healthy first: give the collectors a few rounds, nothing may fire.
	time.Sleep(5 * time.Second)
	if n := len(p.texts()); n != 0 {
		t.Fatalf("messages before any fault:\n%s", p.dump())
	}

	tx.addToxic(t, "mysql", "db-down", "timeout", toxiclient.Attributes{"timeout": 0})

	// The app can fire before or after main-db; either way the incident
	// ends up rooted at main-db with the app as impact (attach or re-root),
	// and its message is edited to say so.
	id, alert := p.waitAlert(t, "root cause: main-db / impact: app")
	t.Logf("alert #%d:\n%s", id, alert)

	tx.removeToxic(t, "mysql", "db-down")
	rec := p.waitRecovery(t, id, "root cause: main-db", "impact: app", "지속 시간:")
	t.Logf("recovery:\n%s", rec)

	// Grouping means one incident, so exactly one recovery (a merged
	// incident never gets its own).
	time.Sleep(3 * time.Second)
	if n := p.countRecoveries(); n != 1 {
		t.Errorf("recoveries = %d, want 1:\n%s", n, p.dump())
	}
	p.assertSilentAbout(t, unrelatedTarget)
}

// Scenario 2: a 3s latency toxic on the application's DB path stretches
// every transaction while k6 drives concurrent orders that all lock the
// same row. Row lock waits pile up, the threshold rule fires, and the
// evidence snapshot taken at detection contains the running (blocked)
// queries. Draining the load and removing the toxic recovers it.
func TestMySQLLockContentionUnderLoad(t *testing.T) {
	nw := newNetwork(t)
	db := startMySQL(t, nw)
	tx := startToxiproxy(t, nw, [2]string{"app-db", mysqlAlias + ":3306"})

	app := newLockingApp(t, rootDSN(tx.endpoints["app-db"]))
	// TerseWatch reads the DB directly: only the application path is slow.
	p := startPipeline(t, scenario{
		Targets: fmt.Sprintf(mysqlTargets, app.srv.URL+"/health"),
		Rules: `  - name: db_lock_waits
    target: main-db
    metric: mysql.innodb_row_lock_current_waits
    op: ">="
    value: 2
    for: 3s
`,
		Env: map[string]string{"FI_MAIN_DB_DSN": monitorDSN(db.endpoint)},
	})

	tx.addToxic(t, "app-db", "slow-db", "latency", toxiclient.Attributes{"latency": 3000})
	k6 := startK6(t, "db_lock.js", app.srv.URL, map[string]string{"VUS": "8", "DURATION": "60s"})
	waitUntil(t, startTimeout, "k6 traffic to reach the app", func() bool { return app.requests.Load() > 0 })

	id, alert := p.waitAlert(t, "root cause: main-db", "db_lock_waits")
	t.Logf("alert #%d:\n%s", id, alert)

	// Running queries captured at detection: the blocked SELECT ... FOR UPDATE.
	q := p.waitEvidence(t, id, domain.EvidenceQuery, "mysql running query", "orders")
	t.Logf("running-query evidence: %s", q.Summary)

	app.drain.Store(true)
	tx.removeToxic(t, "app-db", "slow-db")
	rec := p.waitRecovery(t, id, "root cause: main-db")
	t.Logf("recovery:\n%s", rec)

	k6.wait(t, 2*time.Minute)
	p.assertSilentAbout(t, unrelatedTarget)
}

// dbHealthApp is a tiny application whose /health pings MySQL (through the
// same proxy TerseWatch uses) and answers 500 when the DB is unreachable.
func dbHealthApp(t *testing.T, dsn string) *httptest.Server {
	t.Helper()
	db := openSQL(t, dsn, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if err := db.PingContext(ctx); err != nil {
			http.Error(w, "db unavailable", http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(srv.Close)
	return srv
}

// lockingApp serves /order: a transaction that locks order 1 and updates
// it, so concurrent requests queue on the same row lock. With drain set it
// answers immediately without touching the DB.
type lockingApp struct {
	srv      *httptest.Server
	requests atomic.Int64
	drain    atomic.Bool
}

func newLockingApp(t *testing.T, dsn string) *lockingApp {
	t.Helper()
	db := openSQL(t, dsn, 16)
	a := &lockingApp{}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	mux.HandleFunc("/order", func(w http.ResponseWriter, r *http.Request) {
		a.requests.Add(1)
		if a.drain.Load() {
			_, _ = io.WriteString(w, "drained")
			return
		}
		if err := lockOrder(r.Context(), db); err != nil {
			http.Error(w, "order failed", http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, "ok")
	})
	a.srv = httptest.NewServer(mux)
	t.Cleanup(a.srv.Close)
	return a
}

func lockOrder(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, "SELECT id FROM test.orders WHERE id = 1 FOR UPDATE"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE test.orders SET status = 'paid' WHERE id = 1"); err != nil {
		return err
	}
	return tx.Commit()
}
