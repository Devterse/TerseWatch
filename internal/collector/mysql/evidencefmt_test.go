package mysql

import (
	"strings"
	"testing"
)

func TestEvidenceFormatters(t *testing.T) {
	long := strings.Repeat("x", 310)
	cases := []struct{ got, want string }{
		{RunningQuerySummary("12", "app", "", "Query", "41", "Sending data", "SELECT *\n  FROM orders  WHERE id = 1"),
			`mysql running query id=12 user=app db=- cmd=Query time=41s state="Sending data" sql="SELECT * FROM orders WHERE id = 1"`},
		{RunningQuerySummary("1", "u", "shop", "Query", "1", strings.Repeat("s", 70), long),
			`mysql running query id=1 user=u db=shop cmd=Query time=1s state="` + strings.Repeat("s", 64) + `…" sql="` + strings.Repeat("x", 300) + `…"`},
		{LockWaitSummary("7", "5", "30", "shop", "orders", "UPDATE orders SET a=1", "SELECT 1 FOR UPDATE"),
			`mysql lock wait: thread 7 waiting 30s blocked by thread 5 on shop.orders waiting_sql="UPDATE orders SET a=1" blocking_sql="SELECT 1 FOR UPDATE"`},
		{LockWaitSummary("7", "", "3", "", "", "UPDATE t", ""), `mysql lock wait: thread 7 waiting 3s waiting_sql="UPDATE t"`},
		{StatusSummary(map[string]float64{"uptime": 86400, "threads_running": 9, "threads_connected": 80, "questions": 5}),
			"mysql status: threads_connected=80 threads_running=9 uptime=86400"},
		{NoLockWaitsSummary, "mysql innodb lock waits: none"},
	}
	for i, c := range cases {
		if c.got != c.want {
			t.Errorf("case %d:\n got %q\nwant %q", i, c.got, c.want)
		}
	}
	// The Snapshot items use exactly these formatters.
	rows := [][]string{{"12", "app", "", "Query", "41", "Sending data", "SELECT 1"}}
	if it := runningQueryItems("db", rows)[0]; it.Summary != RunningQuerySummary("12", "app", "", "Query", "41", "Sending data", "SELECT 1") {
		t.Fatalf("running query item %q", it.Summary)
	}
	lw := [][]string{{"7", "5", "30", "UPDATE t", "SELECT 1", "shop", "orders"}}
	if it := lockWaitItems("db", lw)[0]; it.Summary != LockWaitSummary("7", "5", "30", "shop", "orders", "UPDATE t", "SELECT 1") {
		t.Fatalf("lock wait item %q", it.Summary)
	}
}
