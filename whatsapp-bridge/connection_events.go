// connection_events.go — why the WhatsApp connection went down, said by the
// bridge itself.
//
// The bridge used to handle three connection events (Connected, Disconnected,
// LoggedOut) and drop the rest, so the cause of an outage lived only in
// whatsmeow's own log, which this bridge prints at WARN and above. Part of it
// never got there at all: a session taken over by another client
// (StreamReplaced) is logged at INFO. On 2026-12-07 the cause of a 14-hour
// outage (WhatsApp refusing the client as outdated) was only found by reading
// the journal on the machine; every tool said "not connected" and nothing more.
//
// Every event that ends or refuses a connection now records a dropReason —
// what happened, when, and for a temporary ban until when — logs it, and marks
// the outage. The watchdog decides on that reason (watchdog.go), and
// /api/status and /healthcheck report it as last_disconnect_reason and
// last_disconnect_at, so whoever reads the connector can say why it is down.

package main

import (
	"fmt"
	"log"
	"time"

	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types/events"
)

// dropKind is what ended or refused a connection.
type dropKind string

const (
	dropSocketClosed   dropKind = "socket_closed"   // the socket closed; whatsmeow reconnects by itself
	dropClientOutdated dropKind = "client_outdated" // 405: the announced WhatsApp Web version is retired
	dropTemporaryBan   dropKind = "temporary_ban"   // 402: WhatsApp suspended the account for a while
	dropStreamReplaced dropKind = "stream_replaced" // another client opened this same session
	dropLoggedOut      dropKind = "logged_out"      // WhatsApp revoked the session; pairing is the way back
	dropConnectFailure dropKind = "connect_failure" // WhatsApp refused the connection for another reason
	dropStreamError    dropKind = "stream_error"    // WhatsApp ended the stream with a code whatsmeow does not know
	dropConnectError   dropKind = "connect_error"   // a reconnect attempt did not reach WhatsApp at all
	dropSessionLost    dropKind = "session_lost"    // the bridge counted itself connected, whatsmeow had no session
	dropOther          dropKind = "other"           // any other permanent disconnect whatsmeow reports
)

// dropClass is how the watchdog treats the reason for an outage. Every class
// but the first is a refusal: WhatsApp said no, and a fresh socket or a fresh
// process would hear the same answer.
type dropClass int

const (
	dropClassTransient dropClass = iota // retried; escalated to a full reset and, last, a restart
	dropClassRefused                    // retried on schedule, never escalated
	dropClassBanned                     // nothing until the ban ends; never escalated
	dropClassStop                       // never retried automatically
)

func classifyDrop(k dropKind) dropClass {
	switch k {
	case dropClientOutdated, dropConnectFailure, dropOther:
		// A 405 can clear with a later WhatsApp Web version (waversion.go).
		// whatsmeow reports a connect failure only for a reason it does not
		// know, and any other permanent disconnect is one it does not retry by
		// design: WhatsApp said no, for a reason the bridge cannot act on.
		return dropClassRefused
	case dropTemporaryBan:
		return dropClassBanned
	case dropStreamReplaced, dropLoggedOut:
		return dropClassStop
	default:
		// Including no reason at all: a bridge whose first connection never
		// happened (DNS not up at startup, 2026-08-28) has nothing recorded,
		// and is exactly the case retrying is for.
		return dropClassTransient
	}
}

// dropReason is one recorded reason for an outage.
type dropReason struct {
	Kind   dropKind
	Detail string
	At     time.Time
	// Until is when a temporary ban ends, when WhatsApp said; zero otherwise.
	Until time.Time
}

func (r dropReason) String() string {
	switch {
	case r.Kind == "":
		return "none recorded"
	case r.Detail == "":
		return string(r.Kind)
	default:
		return string(r.Kind) + ": " + r.Detail
	}
}

// dropMergeWindow is how soon after a more specific reason a socket_closed
// counts as the same drop rather than a new one.
const dropMergeWindow = 10 * time.Second

// mergeDrop returns the reason to keep when next is reported after prev. An
// unknown stream error, for one, is followed by the socket closing a moment
// later; keeping the second would replace "stream_error: code 999" with a bare
// "socket_closed" and lose the only useful part.
func mergeDrop(prev, next dropReason) dropReason {
	if next.Kind == dropSocketClosed && prev.Kind != "" && prev.Kind != dropSocketClosed &&
		!prev.At.IsZero() && next.At.Sub(prev.At) < dropMergeWindow {
		return prev
	}
	return next
}

// recordDrop records why the connection is down and marks the outage, without
// logging. The outage clock starts only on the FIRST report of an outage:
// whatsmeow reports a drop repeatedly while it retries, and restarting the
// clock each time would make a day-long outage look like a fresh one forever.
//
// Reasons merge only within one outage. A drop reported while the bridge
// counts itself connected starts a new outage, whose reason is its own: a
// refusal that ended seconds earlier with a reconnect must not become the
// reason for a plain socket close after it, or the watchdog would never
// escalate the new outage.
func (b *Bridge) recordDrop(r dropReason) dropReason {
	if r.At.IsZero() {
		r.At = time.Now()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.connected {
		b.lastDrop = r
	} else {
		b.lastDrop = mergeDrop(b.lastDrop, r)
	}
	if classifyDrop(r.Kind) != dropClassTransient {
		b.outageRefusal = r.Kind
	}
	b.connected = false
	if b.disconnectedSince.IsZero() {
		b.disconnectedSince = r.At
	}
	return b.lastDrop
}

// noteDrop is recordDrop plus a log line in the bridge's own words, which do
// not depend on whatsmeow's log level.
func (b *Bridge) noteDrop(r dropReason) {
	b.recordDrop(r)
	log.Printf("whatsmeow: disconnected — %s", r)
}

// LastDrop is the last recorded reason for an outage. It is kept after a
// reconnect: it answers "why did it drop", and it is what the watchdog decides
// on while the connection is down.
func (b *Bridge) LastDrop() dropReason {
	if b == nil {
		return dropReason{}
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.lastDrop
}

// outage is what the watchdog decides on: the last recorded reason, and the
// last refusal of the current outage ("" when nothing refused the client).
func (b *Bridge) outage() (last dropReason, refusal dropKind) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.lastDrop, b.outageRefusal
}

// announcedWAVersion is the WhatsApp Web version the client announces now.
func (b *Bridge) announcedWAVersion() store.WAVersionContainer {
	if b.waVersion != nil {
		return b.waVersion.get()
	}
	return store.GetWAVersion()
}

// The handlers below are called from handleEvent. Each event that ends or
// refuses a connection must mark the outage itself: whatsmeow treats the
// disconnect after a refusal (405, ban, replaced session, unknown failure) as
// expected and sends NO events.Disconnected, so without this the bridge kept
// claiming a live connection and the watchdog never looked at it.

func (b *Bridge) onDisconnected() {
	b.mu.RLock()
	pings := b.keepAliveFailures
	b.mu.RUnlock()
	detail := "the socket closed; whatsmeow reconnects by itself"
	if pings > 0 {
		detail = fmt.Sprintf("the socket closed after %d unanswered keepalive ping(s); whatsmeow reconnects by itself", pings)
	}
	b.noteDrop(dropReason{Kind: dropSocketClosed, Detail: detail})
}

func (b *Bridge) onClientOutdated() {
	b.noteDrop(dropReason{
		Kind:   dropClientOutdated,
		Detail: fmt.Sprintf("WhatsApp refused WhatsApp Web %s as outdated (405); looking for a later version", b.announcedWAVersion()),
	})
	go b.recoverFromClientOutdated(b.rootCtx)
}

func (b *Bridge) onTemporaryBan(evt *events.TemporaryBan) {
	r := dropReason{
		Kind:   dropTemporaryBan,
		Detail: fmt.Sprintf("%s; the bridge does not reconnect until it ends, retrying during a ban can extend it", evt),
	}
	if evt.Expire > 0 {
		r.Until = time.Now().Add(evt.Expire)
	}
	b.noteDrop(r)
}

func (b *Bridge) onStreamReplaced() {
	b.noteDrop(dropReason{
		Kind:   dropStreamReplaced,
		Detail: "another client opened this same session (a second bridge, or WhatsApp Web on the same linked device); the bridge does not reconnect by itself, because two clients fighting over one session is what makes WhatsApp close it",
	})
}

func (b *Bridge) onConnectFailure(evt *events.ConnectFailure) {
	detail := fmt.Sprintf("WhatsApp refused the connection: %s", evt.Reason)
	if evt.Message != "" {
		detail += " (" + evt.Message + ")"
	}
	b.noteDrop(dropReason{Kind: dropConnectFailure, Detail: detail})
}

func (b *Bridge) onStreamError(evt *events.StreamError) {
	b.noteDrop(dropReason{
		Kind:   dropStreamError,
		Detail: fmt.Sprintf("WhatsApp ended the stream with code %q", evt.Code),
	})
}

func (b *Bridge) onKeepAliveTimeout(evt *events.KeepAliveTimeout) {
	b.mu.Lock()
	b.keepAliveFailures = evt.ErrorCount
	b.mu.Unlock()
	// whatsmeow sends one of these per unanswered ping, every 20-30 s, until
	// the pings come back or it drops the socket. The first says it started.
	if evt.ErrorCount == 1 {
		since := "never"
		if !evt.LastSuccess.IsZero() {
			since = time.Since(evt.LastSuccess).Round(time.Second).String() + " ago"
		}
		log.Printf("whatsmeow: a keepalive ping went unanswered (last answer %s); whatsmeow drops the socket if this goes on", since)
	}
}

func (b *Bridge) onKeepAliveRestored() {
	b.mu.Lock()
	pings := b.keepAliveFailures
	b.keepAliveFailures = 0
	b.mu.Unlock()
	log.Printf("whatsmeow: keepalive pings answered again after %d unanswered", pings)
}

func (b *Bridge) onPermanentDisconnect(evt events.PermanentDisconnect) {
	b.noteDrop(dropReason{Kind: dropOther, Detail: evt.PermanentDisconnectDescription()})
}
