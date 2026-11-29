package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types/events"
)

// whatsmeow reconnects by itself after an ordinary network drop, but it gives up for good
// in several cases: the first connection at startup fails (say the Pi booted before its
// network was up), the server sends a "replaced" stream error or an unknown connect
// failure, or a reconnect after a 515 code fails. The device then stays linked but offline
// until the process restarts, and after about two weeks WhatsApp logs it out. The watchdog
// below notices a linked client that has been offline for a while and connects it again.
const (
	watchdogInterval = 15 * time.Second
	// reconnectGrace leaves whatsmeow time to recover on its own before the watchdog steps in.
	reconnectGrace    = 45 * time.Second
	reconnectMinDelay = 15 * time.Second
	reconnectMaxDelay = 5 * time.Minute
	// After a "replaced" error another client is probably using this session; wait longer
	// so the two don't keep kicking each other off.
	replacedDelay = 10 * time.Minute
)

// connEvent records a connection change for get_status.
type connEvent struct {
	Reason string
	At     time.Time
}

// backoff decides when the watchdog should try to reconnect. It holds no locks; the
// caller serializes access.
type backoff struct {
	offlineSince time.Time // zero while healthy
	next         time.Time // earliest time for the next attempt
	delay        time.Duration
	attempts     int // attempts in the current outage
}

// due reports whether to try reconnecting now, given whether the client is healthy.
func (b *backoff) due(healthy bool, now time.Time) bool {
	if healthy {
		*b = backoff{}
		return false
	}
	if b.offlineSince.IsZero() {
		b.offlineSince = now
		b.next = now.Add(reconnectGrace)
	}
	return !now.Before(b.next)
}

// tried records an attempt and schedules the next one, doubling the delay up to the cap.
func (b *backoff) tried(now time.Time) {
	b.attempts++
	switch {
	case b.delay == 0:
		b.delay = reconnectMinDelay
	case b.delay < reconnectMaxDelay:
		b.delay = min(b.delay*2, reconnectMaxDelay)
	}
	b.next = now.Add(b.delay)
}

// holdOff pushes the next attempt out to at least d from now.
func (b *backoff) holdOff(now time.Time, d time.Duration) {
	if b.offlineSince.IsZero() {
		b.offlineSince = now
	}
	if t := now.Add(d); t.After(b.next) {
		b.next = t
	}
}

// connState is the connection bookkeeping of a WhatsApp account.
type connState struct {
	mu            sync.Mutex
	lastConnected time.Time
	lastDrop      *connEvent
	backoff       backoff
	stop          chan struct{}
	stopOnce      sync.Once
}

// Healthy reports whether the client is connected and authenticated.
func (wa *WhatsApp) Healthy() bool {
	c := wa.Client()
	return c.IsConnected() && c.IsLoggedIn()
}

// ConnectionInfo returns when the client last connected and the last reason it dropped.
func (wa *WhatsApp) ConnectionInfo() (lastConnected time.Time, lastDrop *connEvent, attempts int) {
	wa.conn.mu.Lock()
	defer wa.conn.mu.Unlock()
	return wa.conn.lastConnected, wa.conn.lastDrop, wa.conn.backoff.attempts
}

func (wa *WhatsApp) recordDrop(reason string, holdOff time.Duration) {
	wa.conn.mu.Lock()
	defer wa.conn.mu.Unlock()
	wa.conn.lastDrop = &connEvent{Reason: reason, At: time.Now()}
	if holdOff > 0 {
		wa.conn.backoff.holdOff(time.Now(), holdOff)
	}
}

// handleConnEvent keeps track of connection changes. It returns false for other events.
func (wa *WhatsApp) handleConnEvent(rawEvt any) bool {
	switch evt := rawEvt.(type) {
	case *events.Connected:
		wa.conn.mu.Lock()
		wa.conn.lastConnected = time.Now()
		wa.conn.backoff = backoff{}
		wa.conn.mu.Unlock()
		return false // handleEvent has more to do
	case *events.Disconnected:
		wa.log.Warnf("Disconnected from WhatsApp")
		wa.recordDrop("connection lost", 0)
	case *events.StreamReplaced:
		wa.log.Warnf("WhatsApp closed this connection because another client connected with the same session. "+
			"Make sure only one copy of the server uses this data directory. Retrying in %v", replacedDelay)
		wa.recordDrop("replaced by another client using the same session", replacedDelay)
	case *events.ConnectFailure:
		wa.log.Warnf("WhatsApp refused the connection: %d %s", int(evt.Reason), evt.Message)
		wa.recordDrop(fmt.Sprintf("connect failure %d %s", int(evt.Reason), evt.Message), 0)
	case *events.ClientOutdated:
		wa.log.Errorf("WhatsApp says this client version is outdated; update whatsapp-mcp")
		wa.recordDrop("client outdated: update whatsapp-mcp", reconnectMaxDelay)
	case *events.StreamError:
		wa.log.Warnf("WhatsApp stream error %s", evt.Code)
		wa.recordDrop("stream error "+evt.Code, 0)
	case *events.KeepAliveTimeout:
		wa.log.Warnf("WhatsApp keepalive timed out (%d in a row, last success %s)", evt.ErrorCount, evt.LastSuccess.Format(time.RFC3339))
	case *events.KeepAliveRestored:
		wa.log.Infof("WhatsApp keepalive restored")
	default:
		return false
	}
	return true
}

// StartWatchdog keeps a linked client connected until Close is called.
func (wa *WhatsApp) StartWatchdog() {
	go func() {
		ticker := time.NewTicker(watchdogInterval)
		defer ticker.Stop()
		for {
			select {
			case <-wa.conn.stop:
				return
			case <-ticker.C:
				wa.checkConnection(time.Now())
			}
		}
	}()
}

// checkConnection reconnects a linked client that has been offline past the grace period.
func (wa *WhatsApp) checkConnection(now time.Time) {
	if !wa.LoggedIn() || wa.Client().Store.Deleted {
		return // nothing to reconnect; pairing is the way back
	}
	if _, _, _, pairing, _ := wa.PairingState(); pairing {
		return
	}
	healthy := wa.Healthy()
	wa.conn.mu.Lock()
	due := wa.conn.backoff.due(healthy, now)
	if due {
		wa.conn.backoff.tried(now)
	}
	attempt, offline := wa.conn.backoff.attempts, wa.conn.backoff.offlineSince
	wa.conn.mu.Unlock()
	if !due {
		return
	}
	wa.log.Infof("WhatsApp has been offline since %s; reconnecting (attempt %d)", offline.Format(time.RFC3339), attempt)
	if err := wa.reconnect(); err != nil {
		wa.log.Warnf("Reconnect failed: %v", err)
	}
}

// reconnect drops whatever connection the client has and connects again with the stored session.
func (wa *WhatsApp) reconnect() error {
	if !wa.LoggedIn() {
		return wa.NotLinkedError()
	}
	c := wa.Client()
	if c.IsConnected() && !c.IsLoggedIn() {
		// A socket that never finished logging in won't recover by itself.
		c.Disconnect()
	}
	err := c.Connect()
	if errors.Is(err, whatsmeow.ErrAlreadyConnected) {
		return nil
	}
	return err
}

// Reconnect forces a fresh connection and waits for it to come up.
func (wa *WhatsApp) Reconnect(ctx context.Context) error {
	if !wa.LoggedIn() {
		return wa.NotLinkedError()
	}
	c := wa.Client()
	c.Disconnect()
	if err := c.Connect(); err != nil && !errors.Is(err, whatsmeow.ErrAlreadyConnected) {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	for !wa.Healthy() {
		select {
		case <-ctx.Done():
			if _, drop, _ := wa.ConnectionInfo(); drop != nil && time.Since(drop.At) < time.Minute {
				return fmt.Errorf("connected the socket but WhatsApp didn't accept the session: %s", drop.Reason)
			}
			return errors.New("timed out waiting for WhatsApp to accept the connection; the watchdog keeps retrying")
		case <-time.After(250 * time.Millisecond):
		}
	}
	return nil
}
