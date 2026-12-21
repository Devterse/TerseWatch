// Package faultinjection holds end-to-end fault-injection scenarios for
// TerseWatch: Toxiproxy cuts or slows MySQL/Redis, k6 drives load against a
// test application, and the real pipeline (collectors → SQLite → rule engine
// → incident manager → notify.Telegram) runs in-process against a fake
// Telegram Bot API. Each scenario asserts that the alert fires with the right
// root cause/impact, that recovery is announced, and that unrelated targets
// stay silent.
//
// Every scenario is behind the `integration` build tag because it needs
// Docker; a plain `go test ./...` compiles this package and runs nothing. See
// README.md for how to run them.
package faultinjection
