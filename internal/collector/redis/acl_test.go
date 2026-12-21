package redis

import (
	"os"
	"sort"
	"strings"
	"testing"
)

// shippedACLPath is deploy/redis-acl.txt relative to this package.
const shippedACLPath = "../../../deploy/redis-acl.txt"

// shippedACL returns the tokens of the active (uncommented) ACL SETUSER line
// of deploy/redis-acl.txt, without the leading "ACL".
func shippedACL(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(shippedACLPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "ACL SETUSER ") {
			return strings.Fields(line)[1:]
		}
	}
	t.Fatal("no active ACL SETUSER line in " + shippedACLPath)
	return nil
}

// A representative call per granted command, as the collector (or the
// go-redis handshake) sends it.
var aclSample = map[string][]any{
	"ping":        {"PING"},
	"info":        {"INFO"},
	"slowlog|get": {"SLOWLOG", "GET", 32},
	"slowlog|len": {"SLOWLOG", "LEN"},
	"scan":        {"SCAN", "0", "COUNT", 100},
	"pttl":        {"PTTL", "k"},
	"select":      {"SELECT", 0},
	"hello":       {"HELLO", "3"},
	"auth":        {"AUTH", "u", "p"},
}

// The shipped ACL grants exactly the client-side allowlist: every granted
// command passes checkAllowed and nothing else is granted.
func TestShippedACLMatchesAllowlist(t *testing.T) {
	var granted []string
	for _, tok := range shippedACL(t) {
		if strings.HasPrefix(tok, "+") {
			granted = append(granted, tok[1:])
		}
	}
	var want []string
	for k := range aclSample {
		want = append(want, k)
	}
	sort.Strings(granted)
	sort.Strings(want)
	if strings.Join(granted, " ") != strings.Join(want, " ") {
		t.Fatalf("ACL grants %v, allowlist sample covers %v", granted, want)
	}
	for cmd, args := range aclSample {
		if err := checkAllowed(args); err != nil {
			t.Errorf("ACL grants %s but the guard refuses %v: %v", cmd, args, err)
		}
	}
	if !strings.Contains(strings.Join(shippedACL(t), " "), "-@all") {
		t.Error("ACL must start from -@all")
	}
}
