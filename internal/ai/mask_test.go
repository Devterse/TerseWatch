package ai

import (
	"strings"
	"testing"
)

func TestMaskTable(t *testing.T) {
	m, err := NewMasker([]string{`internal-[a-z]+\.corp`})
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		in      string
		gone    []string // must not appear in output
		want    []string // must appear in output
		noTouch bool     // output must equal input
	}{
		{name: "json secret with separators", in: `{"password":"p&qq,zz;x}y","user":"a"}`, gone: []string{"qq", "zz", "x}y"}, want: []string{`"password":"<redacted>","user":"a"`}},
		{name: "json secret with escaped quote", in: `{"password":"ab\"cdef", "user":"a"}`, gone: []string{"cdef"}, want: []string{`"user":"a"`}},
		{name: "escaped json secret", in: `msg="body {\"password\":\"s3c ret\",\"id\":1}"`, gone: []string{"s3c", "ret\\"}, want: []string{`\"id\":1`}},
		{name: "quoted secret with space", in: `secret="hello world" host=db`, gone: []string{"hello", "world"}, want: []string{"host=db"}},
		{name: "quoted secret cut off", in: "password=\"abc def\nnext line", gone: []string{"abc", "def"}, want: []string{"next line"}},
		{name: "kv secret with quote and separators", in: "password=ab'cd&ef,gh host=db", gone: []string{"ab", "cd", "ef", "gh"}, want: []string{"host=db"}},
		{name: "kv secret starting with bracket", in: "password=<S3cret host=db", gone: []string{"S3cret"}},
		{name: "kv secret around a masked token", in: "password=ghp_abcdefghijklmnopqrstuvwx.tail host=db", gone: []string{"tail"}, want: []string{"host=db"}},
		{name: "cli quoted password", in: `mysql --password "Two Words" -h db`, gone: []string{"Two", "Words"}, want: []string{"-h db"}},
		{name: "cli short quoted password", in: `mysql -p'Two Words' -h db`, gone: []string{"Two", "Words"}, want: []string{"-h db"}},
		{name: "redis url slash in password", in: "redis://:p/w0rd@cache:6379/0", gone: []string{"p/w0rd"}, want: []string{"redis://<redacted>@cache:6379/0"}},
		{name: "url at sign in password", in: "mysql://app:pw@123@db/app", gone: []string{"pw@", "123"}, want: []string{"mysql://<redacted>@db/app"}},
		{name: "http port and path kept", in: "GET http://web:8080/u/kim@example.com 500", gone: []string{"kim@example.com"}, want: []string{"http://web:8080/u/<email>"}},
		{name: "go dsn slash and at in password", in: "u:p/w@x1@tcp(db:3306)/x", gone: []string{"p/w", "x1"}, want: []string{"u:<redacted>@tcp(db:3306)/x"}},
		{name: "duplicate entry value", in: "Duplicate entry '홍'길동' for key 'uk_nickname'", gone: []string{"홍", "길동"}, want: []string{"for key 'uk_nickname'"}},
		{name: "email", in: "user kim.cs@example.co.kr failed login", gone: []string{"kim.cs@example.co.kr"}, want: []string{"<email>"}},
		{name: "ipv4 private", in: "connect to 10.0.3.15:3306 refused", gone: []string{"10.0.3.15"}, want: []string{"<ip>:3306"}},
		{name: "ipv4 public", in: "from 203.0.113.9", gone: []string{"203.0.113.9"}},
		{name: "ipv4 loopback kept", in: "listen 127.0.0.1:6379", noTouch: true},
		{name: "ipv6", in: "peer 2001:db8::8a2e:370:7334 reset", gone: []string{"2001:db8::8a2e:370:7334"}, want: []string{"<ip>"}},
		{name: "ipv6 full", in: "peer fe80:0:0:0:202:b3ff:fe1e:8329.", gone: []string{"fe80:0:0:0:202:b3ff:fe1e:8329"}, want: []string{"<ip>."}},
		{name: "time not ipv6", in: "at 10:23:45 slow", noTouch: true},
		{name: "phone kr", in: "담당자 010-1234-5678 연락", gone: []string{"010-1234-5678"}, want: []string{"<phone>"}},
		{name: "phone intl", in: "call +82 10 1234 5678 now", gone: []string{"1234 5678"}},
		{name: "jwt", in: "token eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NSJ9.SflKxwRJSMeKKF2QT4fwpM", gone: []string{"eyJhbGciOiJIUzI1NiJ9", "SflKxwRJSMeKKF2QT4fwpM"}},
		{name: "bearer", in: "Authorization: Bearer abcdef0123456789xyz", gone: []string{"abcdef0123456789xyz"}},
		{name: "basic", in: "using basic dXNlcjpwYXNzd29yZA== header", gone: []string{"dXNlcjpwYXNzd29yZA=="}},
		{name: "cookie", in: "Cookie: SESSION=abc123def; other=1", gone: []string{"abc123def"}},
		{name: "aws key", in: "key AKIAIOSFODNN7EXAMPLE used", gone: []string{"AKIAIOSFODNN7EXAMPLE"}, want: []string{"<aws-key>"}},
		{name: "aws secret kv", in: "aws_secret_access_key=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", gone: []string{"wJalrXUtnFEMI"}},
		{name: "anthropic key", in: "ANTHROPIC_API_KEY sk-ant-api03-abcdefghijklmnop", gone: []string{"abcdefghijklmnop"}},
		{name: "telegram token", in: "bot123456789:AAHdqTcvCH1vGWJxfSeofSAs0K5PALDsawQ/send", gone: []string{"AAHdqTcvCH1vGWJxfSeofSAs0K5PALDsawQ"}},
		{name: "password kv", in: "DB_PASSWORD=hunter2 host=db", gone: []string{"hunter2"}, want: []string{"DB_PASSWORD=<redacted>"}},
		{name: "json secret", in: `{"password": "p@ssw0rd!", "user":"a"}`, gone: []string{"p@ssw0rd!"}},
		{name: "token kv", in: "token=abc.def.ghi&x=1", gone: []string{"abc.def.ghi"}},
		{name: "api_key kv", in: "api_key: 9f8e7d6c5b", gone: []string{"9f8e7d6c5b"}},
		{name: "secret kv", in: "client_secret=shh-very-secret", gone: []string{"shh-very-secret"}},
		{name: "url creds", in: "redis://default:s3cr3tpass@cache:6379/0", gone: []string{"s3cr3tpass", "default:"}, want: []string{"redis://<redacted>@cache:6379/0"}},
		{name: "mysql dsn url", in: "mysql://app:pw123@db.internal/app", gone: []string{"pw123"}},
		{name: "go mysql dsn", in: "dsn app_user:DsnS3cret!@tcp(db:3306)/app?parseTime=true", gone: []string{"DsnS3cret!"}, want: []string{"app_user:<redacted>@tcp(db:3306)/app"}},
		{name: "go mysql dsn unix", in: "root:pw@unix(/var/run/mysqld.sock)/x", gone: []string{"root:pw@"}},
		{name: "redis url empty user", in: "redis://:R3disPass@cache:6379/0", gone: []string{"R3disPass"}, want: []string{"redis://<redacted>@cache:6379/0"}},
		{name: "alter user identified by", in: "ALTER USER 'app'@'%' IDENTIFIED BY 'AlterS3cret'", gone: []string{"AlterS3cret"}, want: []string{"IDENTIFIED BY <redacted>"}},
		{name: "create user identified by", in: `CREATE USER ro@localhost IDENTIFIED BY "CreateS3cret";`, gone: []string{"CreateS3cret"}},
		{name: "identified with plugin", in: "ALTER USER x IDENTIFIED WITH mysql_native_password BY 'PluginS3cret'", gone: []string{"PluginS3cret"}},
		{name: "cli password space", in: "mysqldump --password FlagS3cret --all-databases", gone: []string{"FlagS3cret"}, want: []string{"--password <redacted>", "--all-databases"}},
		{name: "cli password eq", in: "mysql --password=FlagEqS3cret -h db", gone: []string{"FlagEqS3cret"}},
		{name: "cli short p", in: "mysql -uroot -pShortS3cret -h db", gone: []string{"ShortS3cret"}, want: []string{"-p<redacted>", "-h db"}},
		{name: "cli requirepass flag", in: "redis-server --requirepass FlagRedisS3cret", gone: []string{"FlagRedisS3cret"}},
		{name: "redis auth", in: "cmd: AUTH RedisAuthS3cret", gone: []string{"RedisAuthS3cret"}, want: []string{"AUTH <redacted>"}},
		{name: "redis auth acl", in: `"AUTH" default AclS3cret`, gone: []string{"AclS3cret"}},
		{name: "redis monitor quoted", in: `1700000000.1 [0 <ip>:5555] "AUTH" "MonitorS3cret"`, gone: []string{"MonitorS3cret"}},
		{name: "redis auth acl plain", in: "AUTH default AclPlainS3cret", gone: []string{"AclPlainS3cret"}},
		{name: "requirepass config", in: "requirepass ConfS3cret\nmaxmemory 2gb", gone: []string{"ConfS3cret"}},
		{name: "config set requirepass", in: "CONFIG SET requirepass \"SetS3cret\"", gone: []string{"SetS3cret"}},
		{name: "masterauth", in: "masterauth: MasterS3cret", gone: []string{"MasterS3cret"}},
		{name: "kr mobile unseparated", in: "연락처 01012345678 고객", gone: []string{"01012345678"}, want: []string{"<phone>"}},
		{name: "kr mobile 10 digits", in: "tel 0161234567", gone: []string{"0161234567"}},
		{name: "credit card luhn", in: "card 4111 1111 1111 1111 charged", gone: []string{"4111 1111 1111 1111"}, want: []string{"<card>"}},
		{name: "credit card dashes", in: "card 5500-0000-0000-0004", gone: []string{"5500-0000-0000-0004"}},
		{name: "non luhn kept", in: "order 1234567890123 shipped", noTouch: true},
		{name: "rrn", in: "주민번호 900101-1234567 입력", gone: []string{"900101-1234567"}, want: []string{"<rrn>"}},
		{name: "sql literals", in: "SELECT * FROM users WHERE email = 'a@b.com' AND id = 42", gone: []string{"a@b.com"}, want: []string{"email = '?' AND id = 42"}},
		{name: "sql update", in: "UPDATE accounts SET name='홍길동' WHERE id IN (1,2)", gone: []string{"홍길동"}},
		{name: "sql in list", in: "SELECT a FROM t WHERE id IN (1001, 1002,'x')", gone: []string{"'x'"}, want: []string{"IN (1001, 1002,'?')"}},
		{name: "sql line counts kept", in: "slow log: SELECT ... 최근 1h 1,320회", noTouch: true},
		{name: "non-sql apostrophe kept", in: "can't connect to 'db'", noTouch: true},
		{name: "extra pattern", in: "host internal-billing.corp down", gone: []string{"internal-billing.corp"}, want: []string{"<masked>"}},
		{name: "evidence id kept", in: "[E12] (main-db) p95 1.8s, 평소 0.2s, version v1.4.2", noTouch: true},
		{name: "date kept", in: "2026-12-19 10:00:00 deploy", noTouch: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := m.Mask(tc.in)
			if tc.noTouch && got != tc.in {
				t.Fatalf("expected unchanged\n in: %q\nout: %q", tc.in, got)
			}
			if again := m.Mask(got); again != got {
				t.Errorf("not idempotent:\n once: %q\ntwice: %q", got, again)
			}
			for _, g := range tc.gone {
				if strings.Contains(got, g) {
					t.Errorf("leaked %q in %q", g, got)
				}
			}
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("want %q in %q", w, got)
				}
			}
		})
	}
}

func TestNewMaskerInvalidPattern(t *testing.T) {
	if _, err := NewMasker([]string{"("}); err == nil {
		t.Fatal("expected error for invalid regexp")
	}
}

func TestMaskEmpty(t *testing.T) {
	m, _ := NewMasker(nil)
	if m.Mask("") != "" {
		t.Fatal("empty")
	}
}
