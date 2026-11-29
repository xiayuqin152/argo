package server

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/sessions"
)

func TestExternalPublicationOrder(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{ExternalEvery: time.Hour})
	b := e.s.external
	first := sessions.ExternalReport{Observation: 1, Supported: true, Sessions: []sessions.External{{Engine: "claude", ID: "s", PID: 1, Home: "/private", Live: true, Status: "waiting", WaitingFor: "q1", StatusAt: time.Unix(1, 0)}}}
	newer := first
	newer.Observation = 2
	newer.Sessions = append([]sessions.External(nil), first.Sessions...)
	newer.Sessions[0].Status = "idle"
	newer.Sessions[0].WaitingFor = ""
	newer.Sessions[0].StatusAt = time.Unix(2, 0)

	for _, status := range []string{"idle", "busy", "waiting"} {
		t.Run(status, func(t *testing.T) {
			newer.Sessions[0].Status = status
			newer.Sessions[0].WaitingFor = "q2"
			b.mu.Lock()
			b.report = sessions.ExternalReport{}
			b.mu.Unlock()
			blocked, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer func() { unblock(); <-done }()
			b.mu.Lock()
			b.subs[make(chan struct{}, 1)] = "fixture"
			b.mu.Unlock()
			// These report fixtures hold their original observation tokens while
			// the publication boundary is delayed; callback timing cannot reorder them.
			go func() { defer close(done); close(blocked); <-release; b.publishLive(first) }()
			<-blocked
			b.publishLive(newer)
			unblock()
			<-done
			b.mu.Lock()
			got := b.report
			b.mu.Unlock()
			if got.Observation != 2 || got.Sessions[0].Status != status || !got.Sessions[0].StatusAt.Equal(time.Unix(2, 0)) {
				t.Fatalf("older first callback overwrote newer episode: %+v", got)
			}
			final := first
			final.Sessions = append([]sessions.External(nil), first.Sessions...)
			final.Sessions[0].Title = "cold title"
			final.Sessions[0].MetadataVersion = 1
			b.mu.Lock()
			b.publishLocked(final, "")
			got = b.report
			b.mu.Unlock()
			if got.Sessions[0].Title != "cold title" || got.Sessions[0].Status != status || !got.Sessions[0].StatusAt.Equal(time.Unix(2, 0)) {
				t.Fatalf("cold metadata lost or state regressed: %+v", got)
			}
			// A later metadata revision wins over delayed enrichment too.
			newer.Observation = 3
			newer.Sessions[0].Title = "new title"
			newer.Sessions[0].MetadataVersion = 3
			b.publishLive(newer)
			b.mu.Lock()
			b.publishLocked(final, "")
			got = b.report
			b.mu.Unlock()
			if got.Sessions[0].Title != "new title" {
				t.Fatalf("old metadata overwrote new title: %+v", got)
			}
			for _, change := range []func(*sessions.External){func(e *sessions.External) { e.ID = "other" }, func(e *sessions.External) { e.Home = "/another-private-home" }, func(e *sessions.External) { e.ProcessStart = "new-process" }} {
				other := newer
				other.Observation = 4
				other.Sessions = append([]sessions.External(nil), newer.Sessions...)
				other.Sessions[0].Title = ""
				other.Sessions[0].MetadataVersion = 0
				change(&other.Sessions[0])
				b.publishLive(other)
				b.mu.Lock()
				b.publishLocked(final, "")
				got = b.report
				b.mu.Unlock()
				if got.Sessions[0].Title != "" {
					t.Fatalf("cold metadata crossed native owner/session identity: %+v", got)
				}
				b.mu.Lock()
				b.report = newer
				b.mu.Unlock()
			}
			newer.Observation = 2
			newer.Sessions[0].Title = ""
			newer.Sessions[0].MetadataVersion = 0
		})
	}
}

func TestServerClosesNativeOwners(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	path := filepath.Join(e.home, "record.jsonl")
	write(t, path, `{"type":"user","message":{"role":"user","content":"hi"}}`+"\n")
	session := providers.ManualSession{Engine: "claude", ID: "s", Transcript: path}
	e.s.manualTails.Snapshot(session)
	if err := e.s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, ready := e.s.manualTails.Snapshot(session); ready {
		t.Fatal("Server.Close did not close native owner")
	}
	if _, err := e.s.external.observe(context.Background()); err == nil {
		t.Fatal("Server.Close did not close external Live")
	}
}
