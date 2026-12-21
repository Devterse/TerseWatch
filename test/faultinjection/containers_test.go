//go:build integration

package faultinjection

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	toxiclient "github.com/Shopify/toxiproxy/v2/client"
	_ "github.com/go-sql-driver/mysql"
	goredis "github.com/redis/go-redis/v9"
	"github.com/testcontainers/testcontainers-go"
	tcmysql "github.com/testcontainers/testcontainers-go/modules/mysql"
	tcredis "github.com/testcontainers/testcontainers-go/modules/redis"
	tctoxiproxy "github.com/testcontainers/testcontainers-go/modules/toxiproxy"
	"github.com/testcontainers/testcontainers-go/network"
)

// Images; each can be overridden with an environment variable (e.g. to use
// a registry mirror).
var (
	mysqlImage     = imageFromEnv("FI_MYSQL_IMAGE", "mysql:8.4")
	redisImage     = imageFromEnv("FI_REDIS_IMAGE", "redis:7.4")
	toxiproxyImage = imageFromEnv("FI_TOXIPROXY_IMAGE", "ghcr.io/shopify/toxiproxy:2.12.0")
	k6Image        = imageFromEnv("FI_K6_IMAGE", "grafana/k6:1.3.0")
)

func imageFromEnv(env, def string) string {
	if v := os.Getenv(env); v != "" {
		return v
	}
	return def
}

const startTimeout = 3 * time.Minute // image pull + boot

// newNetwork creates a Docker network so Toxiproxy can reach its upstreams
// by alias.
func newNetwork(t *testing.T) *testcontainers.DockerNetwork {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	nw, err := network.New(ctx)
	if err != nil {
		t.Fatalf("docker network: %v", err)
	}
	testcontainers.CleanupNetwork(t, nw)
	return nw
}

// ---------------------------------------------------------------------------
// MySQL
// ---------------------------------------------------------------------------

// mysqlInitSQL creates the read-only monitoring account TerseWatch expects
// (PROCESS, REPLICATION CLIENT, SELECT on performance_schema; nothing on
// application schemas) and the table the test apps lock.
const mysqlInitSQL = `
CREATE USER 'ro'@'%' IDENTIFIED BY 'ropw';
GRANT PROCESS, REPLICATION CLIENT ON *.* TO 'ro'@'%';
GRANT SELECT ON performance_schema.* TO 'ro'@'%';
CREATE TABLE test.orders (id INT PRIMARY KEY, status VARCHAR(16)) ENGINE=InnoDB;
INSERT INTO test.orders VALUES (1,'new'),(2,'new');
`

const mysqlAlias = "mysql"

// mysqlDB is a MySQL container on nw (alias "mysql").
type mysqlDB struct {
	endpoint string // host:port mapped on the Docker host
}

// rootDSN is the application (read-write) DSN for addr.
func rootDSN(addr string) string { return "root:test@tcp(" + addr + ")/test?timeout=2s" }

// monitorDSN is TerseWatch's read-only DSN for addr.
func monitorDSN(addr string) string { return "ro:ropw@tcp(" + addr + ")/?timeout=2s" }

func startMySQL(t *testing.T, nw *testcontainers.DockerNetwork) mysqlDB {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), startTimeout)
	defer cancel()
	script := filepath.Join(t.TempDir(), "init.sql")
	if err := os.WriteFile(script, []byte(mysqlInitSQL), 0o644); err != nil {
		t.Fatal(err)
	}
	ctr, err := tcmysql.Run(ctx, mysqlImage,
		tcmysql.WithScripts(script),
		network.WithNetwork([]string{mysqlAlias}, nw),
	)
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Fatalf("mysql container: %v", err)
	}
	ep, err := ctr.PortEndpoint(ctx, "3306/tcp", "")
	if err != nil {
		t.Fatal(err)
	}
	db := openSQL(t, rootDSN(ep), 1)
	waitUntil(t, time.Minute, "mysql ping", func() bool {
		pctx, pcancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer pcancel()
		return db.PingContext(pctx) == nil
	})
	return mysqlDB{endpoint: ep}
}

// openSQL opens a pool closed at test end.
func openSQL(t *testing.T, dsn string, maxOpen int) *sql.DB {
	t.Helper()
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(maxOpen)
	db.SetConnMaxLifetime(30 * time.Second)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// ---------------------------------------------------------------------------
// Redis
// ---------------------------------------------------------------------------

const redisAlias = "redis"

// redisServer is a Redis container on nw (alias "redis") with a read-only
// ACL user for TerseWatch and an admin client for the test.
type redisServer struct {
	endpoint string
	admin    *goredis.Client
}

const (
	redisUser = "tersewatch" // the user of the shipped ACL line
	redisPass = "twpw"

	// shippedRedisACL is the ACL file deploy/ ships, relative to this package.
	shippedRedisACL = "../../deploy/redis-acl.txt"
)

// shippedRedisACLArgs returns the active (uncommented) ACL SETUSER line of
// deploy/redis-acl.txt as ACL command arguments, with the CHANGE_ME
// placeholder password replaced by redisPass, so the scenarios run with
// exactly the grant operators install.
func shippedRedisACLArgs(t *testing.T) []any {
	t.Helper()
	b, err := os.ReadFile(shippedRedisACL)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "ACL SETUSER ") {
			continue
		}
		var args []any
		for _, tok := range strings.Fields(line) {
			if tok == ">CHANGE_ME" {
				tok = ">" + redisPass
			}
			args = append(args, tok)
		}
		if len(args) < 3 || args[2] != redisUser {
			t.Fatalf("unexpected shipped ACL line: %s", line)
		}
		return args
	}
	t.Fatalf("no active ACL SETUSER line in %s", shippedRedisACL)
	return nil
}

func startRedis(t *testing.T, nw *testcontainers.DockerNetwork) redisServer {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), startTimeout)
	defer cancel()
	ctr, err := tcredis.Run(ctx, redisImage, network.WithNetwork([]string{redisAlias}, nw))
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Fatalf("redis container: %v", err)
	}
	ep, err := ctr.PortEndpoint(ctx, "6379/tcp", "")
	if err != nil {
		t.Fatal(err)
	}
	admin := goredis.NewClient(&goredis.Options{Addr: ep})
	t.Cleanup(func() { _ = admin.Close() })
	// Read-only ACL: the exact line shipped in deploy/redis-acl.txt.
	if err := admin.Do(ctx, shippedRedisACLArgs(t)...).Err(); err != nil {
		t.Fatalf("redis ACL: %v", err)
	}
	// At the end, nothing TerseWatch sent may have been denied by the
	// shipped ACL (the client-side guard refuses anything else before the
	// network, so ACL LOG stays empty unless the ACL is too narrow). Runs
	// before the container is removed (cleanups are LIFO).
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer ccancel()
		entries, err := admin.Do(cctx, "ACL", "LOG").Slice()
		if err != nil {
			t.Errorf("redis ACL LOG: %v", err)
			return
		}
		if len(entries) != 0 {
			t.Errorf("shipped ACL denied a TerseWatch command (ACL LOG): %v", entries)
		}
	})
	return redisServer{endpoint: ep, admin: admin}
}

// redisEnv is the env the redis target's username_env/password_env name.
func redisEnv() map[string]string {
	return map[string]string{"FI_REDIS_USER": redisUser, "FI_REDIS_PASS": redisPass}
}

// ---------------------------------------------------------------------------
// Toxiproxy
// ---------------------------------------------------------------------------

// toxi is a Toxiproxy container with named proxies.
type toxi struct {
	cli       *toxiclient.Client
	endpoints map[string]string // proxy name → host:port on the Docker host
}

// startToxiproxy starts Toxiproxy on nw with one proxy per name → upstream
// (upstream uses Docker network aliases, e.g. "mysql:3306").
func startToxiproxy(t *testing.T, nw *testcontainers.DockerNetwork, proxies ...[2]string) *toxi {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), startTimeout)
	defer cancel()
	opts := []testcontainers.ContainerCustomizer{network.WithNetwork([]string{"toxiproxy"}, nw)}
	for _, p := range proxies {
		opts = append(opts, tctoxiproxy.WithProxy(p[0], p[1]))
	}
	ctr, err := tctoxiproxy.Run(ctx, toxiproxyImage, opts...)
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Fatalf("toxiproxy container: %v", err)
	}
	uri, err := ctr.URI(ctx)
	if err != nil {
		t.Fatal(err)
	}
	x := &toxi{cli: toxiclient.NewClient(uri), endpoints: map[string]string{}}
	// The module listens on 8666, 8667, ... in WithProxy order.
	for i, p := range proxies {
		host, port, err := ctr.ProxiedEndpoint(8666 + i)
		if err != nil {
			t.Fatalf("proxied endpoint %s: %v", p[0], err)
		}
		x.endpoints[p[0]] = net.JoinHostPort(host, port)
	}
	return x
}

func (x *toxi) proxy(t *testing.T, name string) *toxiclient.Proxy {
	t.Helper()
	p, err := x.cli.Proxy(name)
	if err != nil {
		t.Fatalf("toxiproxy %s: %v", name, err)
	}
	return p
}

// addToxic adds a downstream toxic to proxy and removes it at test end if
// the test has not done so.
func (x *toxi) addToxic(t *testing.T, proxy, name, typ string, attrs toxiclient.Attributes) {
	t.Helper()
	if _, err := x.proxy(t, proxy).AddToxic(name, typ, "downstream", 1, attrs); err != nil {
		t.Fatalf("add toxic %s/%s: %v", proxy, name, err)
	}
	t.Logf("toxic %s added to %s: %s %v", name, proxy, typ, attrs)
}

func (x *toxi) removeToxic(t *testing.T, proxy, name string) {
	t.Helper()
	if err := x.proxy(t, proxy).RemoveToxic(name); err != nil {
		t.Fatalf("remove toxic %s/%s: %v", proxy, name, err)
	}
	t.Logf("toxic %s removed from %s", name, proxy)
}

// setEnabled enables or disables a proxy (disabled = upstream down: new
// connections are refused and existing ones are closed).
func (x *toxi) setEnabled(t *testing.T, proxy string, on bool) {
	t.Helper()
	p := x.proxy(t, proxy)
	var err error
	if on {
		err = p.Enable()
	} else {
		err = p.Disable()
	}
	if err != nil {
		t.Fatalf("toxiproxy %s enabled=%v: %v", proxy, on, err)
	}
	t.Logf("proxy %s enabled=%v", proxy, on)
}

// ---------------------------------------------------------------------------
// k6
// ---------------------------------------------------------------------------

// k6Run is a running k6 container.
type k6Run struct {
	ctr testcontainers.Container
}

// startK6 runs k6/<script> in the grafana/k6 image against appURL (an
// httptest server on this host, reached through testcontainers' host port
// forwarding). env is passed to the script as __ENV (BASE_URL is set).
func startK6(t *testing.T, script, appURL string, env map[string]string) *k6Run {
	t.Helper()
	abs, err := filepath.Abs(filepath.Join("k6", script))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(abs); err != nil {
		t.Fatalf("k6 script: %v", err)
	}
	u, err := url.Parse(appURL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatalf("app port: %v", err)
	}
	all := map[string]string{"BASE_URL": fmt.Sprintf("http://%s:%d", testcontainers.HostInternal, port)}
	for k, v := range env {
		all[k] = v
	}
	ctx, cancel := context.WithTimeout(context.Background(), startTimeout)
	defer cancel()
	ctr, err := testcontainers.Run(ctx, k6Image,
		testcontainers.WithCmd("run", "--quiet", "/scripts/"+script),
		testcontainers.WithEnv(all),
		testcontainers.WithFiles(testcontainers.ContainerFile{HostFilePath: abs, ContainerFilePath: "/scripts/" + script, FileMode: 0o644}),
		testcontainers.WithHostPortAccess(port),
	)
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Fatalf("k6 container: %v", err)
	}
	return &k6Run{ctr: ctr}
}

// wait waits for k6 to exit and fails the test on a non-zero exit code
// (the scripts define no failing thresholds, so non-zero means k6 itself
// broke, e.g. the script could not reach the app).
func (k *k6Run) wait(t *testing.T, timeout time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout+10*time.Second)
	defer cancel()
	var code int
	waitUntil(t, timeout, "k6 to exit", func() bool {
		st, err := k.ctr.State(ctx)
		if err != nil {
			t.Fatalf("k6 state: %v", err)
		}
		code = st.ExitCode
		return !st.Running
	})
	if code != 0 {
		t.Errorf("k6 exited with code %d", code)
	}
}
