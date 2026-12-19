// Package e2e drives one issue through the whole loop with nothing faked
// but the outside world: chuck's engine, store and run API are the real
// ones, workers are the real chuck-worker binary started by worker.Local,
// and only GitHub (fakegithub_test.go) and claude (a shell script that
// prints a verdict the test wrote) are stand-ins. The tests sit behind the
// `e2e` build tag so `make test` stays fast; `make e2e` runs them.
//
// The path is intake, approval, a builder assigned, the builder's pull
// request handed off, a clean review that merges with no human, the dev
// deploy, validate, a human's prod approval, the prod deploy, done, and the
// ratchet issue chuck opens on done going through intake itself.
package e2e
