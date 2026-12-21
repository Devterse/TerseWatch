package ai

import (
	"strings"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/collector/mysql"
	"github.com/Devterse/TerseWatch/internal/collector/redis"
)

// Regression tests for the fix-round masking defects (verify report D,
// defects 1, 4 and 5). Inputs use the exact Summary formats the collectors
// produce, rendered by the collectors' exported formatters.

type maskCase struct {
	name    string
	in      string
	gone    []string // must not appear in output
	want    []string // must appear in output
	noTouch bool     // output must equal input
}

func runMaskCases(t *testing.T, m *Masker, cases []maskCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := m.Mask(tc.in)
			if tc.noTouch && got != tc.in {
				t.Fatalf("expected unchanged\n in: %s\nout: %s", tc.in, got)
			}
			for _, g := range tc.gone {
				if strings.Contains(got, g) {
					t.Errorf("leaked %q\n in: %s\nout: %s", g, tc.in, got)
				}
			}
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("want %q\n in: %s\nout: %s", w, tc.in, got)
				}
			}
		})
	}
}

// Defect 1: SQL structure and numbers survive; only string literals inside
// SQL are masked; key=number metric pairs outside SQL are never touched.
func TestMaskSQLKeepsStructure(t *testing.T) {
	m, _ := NewMasker(nil)
	lock := mysql.LockWaitSummary("812", "790", "38", "shop", "orders",
		"UPDATE orders SET status = 'paid', buyer_email = 'kim@example.com' WHERE id = 5512",
		"UPDATE orders SET qty = qty - 1 WHERE id = 5512 AND memo = 'call 010-1234-5678'")
	running := mysql.RunningQuerySummary("790", "app", "shop", "Query", "412", "updating",
		"SELECT o.id, o.total FROM orders o JOIN items i ON i.order_id = o.id WHERE o.created_at > '2026-01-01' AND o.total >= 1500 AND o.status IN ('paid','shipped') LIMIT 100")
	dq := mysql.RunningQuerySummary("791", "app", "shop", "Query", "3", "Sending data",
		`SELECT * FROM users WHERE name = "Hong Gildong" AND age > 30`)
	runMaskCases(t, m, []maskCase{
		{name: "lock wait keeps statements", in: lock,
			gone: []string{"paid", "kim@example.com", "010-1234-5678", "call"},
			want: []string{
				"mysql lock wait: thread 812 waiting 38s blocked by thread 790 on shop.orders",
				`waiting_sql="UPDATE orders SET status = '?', buyer_email = '?' WHERE id = 5512"`,
				`blocking_sql="UPDATE orders SET qty = qty - 1 WHERE id = 5512 AND memo = '?'"`,
			}},
		{name: "running query keeps join and numbers", in: running,
			gone: []string{"2026-01-01", "'paid'", "shipped"},
			want: []string{
				`mysql running query id=790 user=app db=shop cmd=Query time=412s state="updating"`,
				"SELECT o.id, o.total FROM orders o JOIN items i ON i.order_id = o.id WHERE o.created_at > '?' AND o.total >= 1500 AND o.status IN ('?','?') LIMIT 100",
			}},
		{name: "escaped double-quoted literal inside %q", in: dq,
			gone: []string{"Hong", "Gildong"},
			want: []string{`state="Sending data"`, `WHERE name = '?' AND age > 30"`}},
		{name: "mysql status untouched", in: "mysql status: threads_connected=148 threads_running=57 max_used_connections=151 innodb_row_lock_current_waits=37 slow_queries=1204 uptime=86400", noTouch: true},
		{name: "redis INFO with set untouched", in: "maxmemory_policy=noeviction set; used_memory=1048576 evicted_keys=1532", noTouch: true},
		{name: "redis info memory untouched", in: redis.InfoSummaries(map[string]string{"used_memory_human": "2.00G", "maxmemory_human": "2.00G", "maxmemory_policy": "allkeys-lru", "mem_fragmentation_ratio": "1.08"})[0], noTouch: true},
		{name: "SET GLOBAL line numbers kept", in: "SET GLOBAL max_connections = 151 observed; threads_connected=150", noTouch: true},
		{name: "english update/where log kept", in: "ERROR failed to update order where total > 1500 and retries = 3", noTouch: true},
		{name: "deploy where p95 kept", in: "deploy v1.4.2 commit abc123; where p95 > 1800 ms", noTouch: true},
		{name: "plain log sql literal masked", in: "WARN slow query 3.2s: select * from members where email='lee@corp.kr' and grade = 'gold' and id = 77",
			gone: []string{"lee@corp.kr", "gold"},
			want: []string{"select * from members where email='?' and grade = '?' and id = 77", "WARN slow query 3.2s:"}},
		{name: "plain log double-quoted literal masked", in: `ERROR query failed: UPDATE users SET nickname="secret nick" WHERE id=9`,
			gone: []string{"secret nick"}, want: []string{`UPDATE users SET nickname='?' WHERE id=9`}},
		{name: "insert values masked", in: `mysql running query id=5 user=app db=shop cmd=Query time=2s state="update" sql="INSERT INTO payments (order_id, card_holder, amount) VALUES (5512, 'KIM MINSU', 30000)"`,
			gone: []string{"KIM MINSU"}, want: []string{"INSERT INTO payments (order_id, card_holder, amount) VALUES (5512, '?', 30000)"}},
		{name: "sensitive column number masked", in: `sql="SELECT * FROM users WHERE phone_no = 1012345678 AND u.card_number=4111111111111111 AND password = 1234 AND id = 42"`,
			gone: []string{"1012345678", "4111111111111111", "1234 "},
			want: []string{"phone_no = ?", "u.card_number=?", "password = ", "id = 42"}},
		{name: "doubled quote escape", in: `sql="UPDATE notes SET body = 'it''s mine' WHERE id = 1"`,
			gone: []string{"mine"}, want: []string{"SET body = '?' WHERE id = 1"}},
		{name: "truncated literal masked to end", in: `waiting_sql="UPDATE orders SET memo = 'very long private memo that was cut…"`,
			gone: []string{"private memo"}, want: []string{`UPDATE orders SET memo = '?`}},
		{name: "unterminated %q value (cut by truncation)", in: `mysql lock wait: thread 1 waiting 9s waiting_sql="UPDATE orders SET status = 'paid' WHERE id = 7" blocking_sql="DELETE FROM carts WHERE owner = 'Kim Min`,
			gone: []string{"paid", "Kim Min"}, want: []string{`waiting_sql="UPDATE orders SET status = '?' WHERE id = 7"`, `blocking_sql="DELETE FROM carts WHERE owner = '?'`}},
		{name: "redis slowlog untouched", in: redis.SlowlogSummary(17, time.Date(2026, 11, 20, 8, 58, 12, 0, time.UTC), 212*time.Millisecond, []string{"KEYS", "session:*"}), noTouch: true},
	})
}

// Defect 4: redis-cli -a / --pass / -u redis://:pass@ and PEM private keys.
func TestMaskRedisCLIAndPEM(t *testing.T) {
	m, _ := NewMasker(nil)
	pem := "-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA0PemBodyLeak1abcdefghijkl\nmnopqrstuvwxyzPemBodyLeak2==\n-----END RSA PRIVATE KEY-----"
	runMaskCases(t, m, []maskCase{
		{name: "redis-cli -a", in: "redis-cli -h cache -p 6379 -a S3cretPwA ping", gone: []string{"S3cretPwA"}, want: []string{"-a <redacted> ping", "-h cache -p 6379"}},
		{name: "redis-cli --pass", in: "redis-cli --pass S3cretPwB info", gone: []string{"S3cretPwB"}, want: []string{"info"}},
		{name: "redis-cli -u url", in: "redis-cli -u redis://:S3cretPwC@cache:6379/0 ping", gone: []string{"S3cretPwC"}},
		{name: "redis-cli -u url with user", in: "redis-cli -u rediss://default:S3cretPwD@cache:6380 ping", gone: []string{"S3cretPwD"}},
		{name: "REDISCLI_AUTH env", in: "REDISCLI_AUTH=S3cretPwE redis-cli info", gone: []string{"S3cretPwE"}},
		{name: "ls -a untouched", in: "ls -a /var/log", noTouch: true},
		{name: "pem block", in: "config_change key.pem: " + pem + " done", gone: []string{"PemBodyLeak1", "PemBodyLeak2", "MIIEow"}, want: []string{"<private-key>", "done"}},
		{name: "pem one line", in: "-----BEGIN PRIVATE KEY----- MIIEvQPemBodyLeak3xyz -----END PRIVATE KEY----- ok", gone: []string{"PemBodyLeak3"}, want: []string{"<private-key> ok"}},
		{name: "pem openssh", in: "-----BEGIN OPENSSH PRIVATE KEY-----\\nb3BlbnNzaC1rZXktdjEPemBodyLeak4\\n-----END OPENSSH PRIVATE KEY-----", gone: []string{"PemBodyLeak4"}},
		{name: "pem truncated", in: "[E3] (app) -----BEGIN EC PRIVATE KEY----- MHcCAQEEIPemBodyLeak5abc…\n[E4] (app) next item", gone: []string{"PemBodyLeak5"}, want: []string{"[E4] (app) next item"}},
		{name: "pem rendered with ⏎", in: "[E19] (app) key: -----BEGIN RSA PRIVATE KEY----- ⏎ MIIEowPemBodyLeak6 ⏎ abcPemBodyLeak7== ⏎ -----END RSA PRIVATE KEY----- tail", gone: []string{"PemBodyLeak6", "PemBodyLeak7"}, want: []string{"<private-key> tail"}},
		{name: "public cert untouched", in: "-----BEGIN CERTIFICATE----- MIIBszCCAVmg", noTouch: true},
	})
}

// Defect 5: version strings are not IPs; real IPs still are.
func TestMaskIPv4VersusVersions(t *testing.T) {
	m, _ := NewMasker(nil)
	runMaskCases(t, m, []maskCase{
		{name: "mariadb four-part version", in: "mariadb 10.11.6.1 restarted", noTouch: true},
		{name: "version keyword", in: "deploy version 1.4.2.10 (abc1234)", noTouch: true},
		{name: "version=", in: "app version=1.4.2.10 ok", noTouch: true},
		{name: "v prefix", in: "terselog 배포 v1.4.2.10 (abc1234)", noTouch: true},
		{name: "=v prefix", in: "tag=v10.0.19041.1", noTouch: true},
		{name: "windows build", in: "os 10.0.19041.1", noTouch: true},
		{name: "five-part dotted", in: "build 1.2.3.4.5 released", noTouch: true},
		{name: "image tag with repo path", in: "container terselog: state=running restarts=0 started_at=2026-11-20T08:52:31Z image=registry.local/terselog:1.4.2.10 (3f2a9c1d0e4b)", noTouch: true},
		{name: "image change", in: "terselog 이미지 terselog:1.4.2.9→terselog:1.4.2.10", noTouch: true},
		{name: "plain ip masked", in: "connect to 10.0.3.15:3306 refused", gone: []string{"10.0.3.15"}, want: []string{"<ip>:3306"}},
		{name: "host= ip masked", in: "host=192.168.1.20 down", gone: []string{"192.168.1.20"}},
		{name: "addr: ip masked", in: "addr:10.1.2.3 refused", gone: []string{"10.1.2.3"}},
		{name: "ip after version word elsewhere masked", in: "version 2 client from 172.16.0.9", gone: []string{"172.16.0.9"}},
		{name: "ip in url masked", in: "GET http://10.20.30.40:8080/actuator/health", gone: []string{"10.20.30.40"}},
		{name: "ip end of sentence masked", in: "peer 203.0.113.9.", gone: []string{"203.0.113.9"}, want: []string{"<ip>."}},
	})
}

// Masked output passes through Mask unchanged (fixtures are stored masked).
func TestMaskIdempotent(t *testing.T) {
	m, _ := NewMasker(nil)
	for _, in := range []string{
		mysql.LockWaitSummary("812", "790", "38", "shop", "orders", "UPDATE orders SET status = 'paid' WHERE id = 5512", "UPDATE orders SET qty = qty - 1 WHERE id = 5512"),
		mysql.RunningQuerySummary("791", "app", "shop", "Query", "3", "Sending data", `SELECT * FROM users WHERE name = "Hong" AND phone = 01012345678 AND password = 77`),
		"redis-cli -a pw -u redis://:pw@10.0.0.1:6379 -----BEGIN RSA PRIVATE KEY----- MIIE -----END RSA PRIVATE KEY-----",
		"mariadb 10.11.6.1 on 10.0.0.8, image=registry.local/app:1.4.2.10",
	} {
		once := m.Mask(in)
		if twice := m.Mask(once); twice != once {
			t.Errorf("not idempotent:\n once: %s\ntwice: %s", once, twice)
		}
	}
}
