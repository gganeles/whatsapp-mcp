package main

import (
	"context"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
)

func TestBackoff(t *testing.T) {
	var b backoff
	now := time.Unix(1_700_000_000, 0)
	if b.due(true, now) {
		t.Fatal("healthy client must not reconnect")
	}
	if b.due(false, now) {
		t.Fatal("must leave whatsmeow a grace period first")
	}
	if b.due(false, now.Add(reconnectGrace-time.Second)) {
		t.Fatal("still inside the grace period")
	}
	now = now.Add(reconnectGrace)
	var delays []time.Duration
	for i := 0; i < 8; i++ {
		if !b.due(false, now) {
			t.Fatalf("attempt %d not due", i+1)
		}
		b.tried(now)
		delays = append(delays, b.next.Sub(now))
		if b.due(false, now.Add(b.delay-time.Second)) {
			t.Fatalf("attempt %d retried too early", i+2)
		}
		now = b.next
	}
	if delays[0] != reconnectMinDelay || delays[1] != 2*reconnectMinDelay || delays[len(delays)-1] != reconnectMaxDelay {
		t.Fatalf("unexpected delays %v", delays)
	}
	if b.attempts != 8 {
		t.Fatalf("attempts = %d", b.attempts)
	}
	if b.due(true, now); b.attempts != 0 || !b.offlineSince.IsZero() {
		t.Fatal("recovering must reset the backoff")
	}

	// A "replaced" error holds the next attempt off for longer.
	b.holdOff(now, replacedDelay)
	if b.due(false, now.Add(replacedDelay-time.Second)) || !b.due(false, now.Add(replacedDelay)) {
		t.Fatal("hold-off not respected")
	}
}

func TestConnectionEventsAreTracked(t *testing.T) {
	wa, err := NewWhatsApp(context.Background(), t.TempDir(), "15550001111", waLog.Noop)
	if err != nil {
		t.Fatal(err)
	}
	defer wa.Close()
	c := wa.Client()

	wa.handleEvent(c, &events.StreamReplaced{})
	_, drop, _ := wa.ConnectionInfo()
	if drop == nil || drop.Reason == "" {
		t.Fatal("stream replaced not recorded")
	}
	wa.conn.mu.Lock()
	next := wa.conn.backoff.next
	wa.conn.mu.Unlock()
	if time.Until(next) < replacedDelay-time.Minute {
		t.Fatalf("replaced should hold off reconnecting, next attempt at %v", next)
	}

	wa.handleEvent(c, &events.Connected{})
	last, _, attempts := wa.ConnectionInfo()
	if last.IsZero() || attempts != 0 {
		t.Fatal("connected not recorded")
	}

	// An unlinked account has nothing to reconnect.
	wa.checkConnection(time.Now().Add(time.Hour))
	if _, _, attempts = wa.ConnectionInfo(); attempts != 0 {
		t.Fatal("watchdog tried to reconnect an unlinked device")
	}
	// Close must be safe to call twice (the watchdog stop channel).
	wa.Close()
}
