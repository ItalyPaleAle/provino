// Package integration holds the tests that run provino's components together, in one process, the way cmd/provino wires them
//
// The package tests of internal/server replace the jobs with fakes, and those of internal/actors start jobs without going through HTTP, so neither of them checks the contract between the two
// These tests send requests with the public client package over a real listener, to a real actor host backed by SQLite, and receive the webhooks and authorizer calls with the public webhook package, as an application does
package integration
