package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// eventBridge is a connected bridge with an offline whatsmeow client whose
// store holds a device identity: enough for handleEvent, and nothing in it can
// reach the network. Its root context is already cancelled, so handlers that
// start goroutines (a 405 looks for a later version, a logout re-enters
// pairing) return at once.
func eventBridge(t *testing.T) *Bridge {
	t.Helper()
	jid := types.JID{User: "15551234567", Server: types.DefaultUserServer, Device: 3}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return &Bridge{
		client:        whatsmeow.NewClient(&store.Device{ID: &jid}, nil),
		rootCtx:       ctx,
		connected:     true,
		authenticated: true,
	}
}

// TestEveryDropSaysWhy pins the reason each connection event leaves behind. On
// 2026-12-07 the bridge handled three of these events, every tool said "not
// connected", and the cause of a 14-hour outage was only in the journal.
func TestEveryDropSaysWhy(t *testing.T) {
	cases := []struct {
		name   string
		evt    any
		kind   dropKind
		detail string // a part of the detail that has to be there
	}{
		{"socket closed", &events.Disconnected{}, dropSocketClosed, "reconnects by itself"},
		{"client outdated", &events.ClientOutdated{}, dropClientOutdated, "(405)"},
		{"temporary ban", &events.TemporaryBan{Code: events.TempBanSentToTooManyPeople, Expire: time.Hour}, dropTemporaryBan, "101"},
		{"session replaced", &events.StreamReplaced{}, dropStreamReplaced, "another client"},
		{"logged out", &events.LoggedOut{Reason: events.ConnectFailureLoggedOut}, dropLoggedOut, "401"},
		{"connect failure", &events.ConnectFailure{Reason: events.ConnectFailureBadUserAgent, Message: "example"}, dropConnectFailure, "409"},
		{"unknown stream error", &events.StreamError{Code: "999"}, dropStreamError, `"999"`},
		{"any other permanent disconnect", &events.CATRefreshError{Error: errors.New("example")}, dropOther, "CAT refresh failed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b := eventBridge(t)
			b.handleEvent(c.evt)

			got := b.LastDrop()
			if got.Kind != c.kind {
				t.Fatalf("kind = %q, want %q", got.Kind, c.kind)
			}
			if !strings.Contains(got.Detail, c.detail) {
				t.Fatalf("detail %q does not mention %q", got.Detail, c.detail)
			}
			if got.At.IsZero() {
				t.Fatal("no time recorded")
			}
			// whatsmeow sends no events.Disconnected after a refusal, so the
			// event itself has to mark the outage or the watchdog never looks.
			if b.IsConnected() {
				t.Fatal("still connected after the connection ended")
			}
			b.mu.RLock()
			since := b.disconnectedSince
			b.mu.RUnlock()
			if since.IsZero() {
				t.Fatal("the outage clock did not start")
			}
		})
	}
}

func TestClassifyDrop(t *testing.T) {
	cases := map[dropKind]dropClass{
		"":                 dropClassTransient, // never connected yet: exactly what retrying is for
		dropSocketClosed:   dropClassTransient,
		dropConnectError:   dropClassTransient,
		dropConnectFailure: dropClassRefused,
		dropStreamError:    dropClassTransient,
		dropSessionLost:    dropClassTransient,
		dropOther:          dropClassRefused,
		dropClientOutdated: dropClassRefused,
		dropTemporaryBan:   dropClassBanned,
		dropStreamReplaced: dropClassStop,
		dropLoggedOut:      dropClassStop,
	}
	for kind, want := range cases {
		if got := classifyDrop(kind); got != want {
			t.Errorf("classifyDrop(%q) = %d, want %d", kind, got, want)
		}
	}
}

// TestTemporaryBanRecordsWhenItEnds: the watchdog waits a ban out, so it needs
// the end WhatsApp announced, and nothing to wait for when there was none.
func TestTemporaryBanRecordsWhenItEnds(t *testing.T) {
	b := eventBridge(t)
	before := time.Now()
	b.handleEvent(&events.TemporaryBan{Code: events.TempBanSentToTooManyPeople, Expire: 2 * time.Hour})
	until := b.LastDrop().Until
	if until.Before(before.Add(2*time.Hour)) || until.After(time.Now().Add(2*time.Hour)) {
		t.Fatalf("ban ends %s, want two hours from now", until)
	}

	b = eventBridge(t)
	b.handleEvent(&events.TemporaryBan{Code: events.TempBanSentToTooManyPeople})
	if until := b.LastDrop().Until; !until.IsZero() {
		t.Fatalf("a ban with no announced end recorded one: %s", until)
	}
}

// TestASocketClosingRightAfterAStreamErrorKeepsTheCode: an unknown stream
// error is followed by the socket closing a moment later. Keeping the second
// would replace the only useful part, the code, with "socket_closed".
func TestASocketClosingRightAfterAStreamErrorKeepsTheCode(t *testing.T) {
	b := eventBridge(t)
	b.handleEvent(&events.StreamError{Code: "999"})
	b.handleEvent(&events.Disconnected{})
	if got := b.LastDrop(); got.Kind != dropStreamError || !strings.Contains(got.Detail, `"999"`) {
		t.Fatalf("last drop = %s, want the stream error", got)
	}
}

func TestMergeDrop(t *testing.T) {
	t0 := time.Date(2026, 12, 7, 17, 37, 28, 0, time.UTC)
	streamErr := dropReason{Kind: dropStreamError, Detail: `WhatsApp ended the stream with code "999"`, At: t0}
	closed := func(after time.Duration) dropReason {
		return dropReason{Kind: dropSocketClosed, Detail: "the socket closed", At: t0.Add(after)}
	}
	cases := []struct {
		name       string
		prev, next dropReason
		want       dropReason
	}{
		{"socket closes right after a stream error", streamErr, closed(2 * time.Second), streamErr},
		{"socket closes long after a stream error", streamErr, closed(time.Minute), closed(time.Minute)},
		{"nothing before", dropReason{}, closed(0), closed(0)},
		{"socket closes twice", closed(0), closed(time.Second), closed(time.Second)},
		{"a refusal after a closed socket", closed(0), dropReason{Kind: dropClientOutdated, At: t0.Add(4 * time.Second)},
			dropReason{Kind: dropClientOutdated, At: t0.Add(4 * time.Second)}},
	}
	for _, c := range cases {
		if got := mergeDrop(c.prev, c.next); got != c.want {
			t.Errorf("%s: mergeDrop = %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestDropReasonString(t *testing.T) {
	cases := []struct {
		r    dropReason
		want string
	}{
		{dropReason{}, "none recorded"},
		{dropReason{Kind: dropStreamReplaced}, "stream_replaced"},
		{dropReason{Kind: dropConnectError, Detail: "no route to host"}, "connect_error: no route to host"},
	}
	for _, c := range cases {
		if got := c.r.String(); got != c.want {
			t.Errorf("%+v: String() = %q, want %q", c.r, got, c.want)
		}
	}
}

// TestKeepAliveTimeoutsAreCountedIntoTheDrop: whatsmeow drops a socket whose
// keepalive pings go unanswered, and the drop should say that was why.
func TestKeepAliveTimeoutsAreCountedIntoTheDrop(t *testing.T) {
	b := eventBridge(t)
	for i := 1; i <= 3; i++ {
		b.handleEvent(&events.KeepAliveTimeout{ErrorCount: i, LastSuccess: time.Now().Add(-time.Minute)})
	}
	if !b.IsConnected() {
		t.Fatal("unanswered pings alone are not an outage: whatsmeow often gets them back")
	}
	b.handleEvent(&events.Disconnected{})
	if got := b.LastDrop().Detail; !strings.Contains(got, "3 unanswered keepalive") {
		t.Fatalf("detail %q does not count the unanswered pings", got)
	}

	// Answered again: the count starts over.
	b = eventBridge(t)
	b.handleEvent(&events.KeepAliveTimeout{ErrorCount: 2})
	b.handleEvent(&events.KeepAliveRestored{})
	b.handleEvent(&events.Disconnected{})
	if got := b.LastDrop().Detail; strings.Contains(got, "keepalive") {
		t.Fatalf("detail %q blames pings that were answered again", got)
	}
}

// TestANewOutageHasItsOwnReason: a refusal, a reconnect and a socket close a
// few seconds later are two outages. Merging the close into the refusal kept
// client_outdated as the reason for the second one, which the watchdog never
// escalates, and showed it in /api/status.
func TestANewOutageHasItsOwnReason(t *testing.T) {
	b := eventBridge(t)
	b.handleEvent(&events.ClientOutdated{})
	b.handleEvent(&events.Connected{})
	b.handleEvent(&events.Disconnected{})

	last, refusal := b.outage()
	if last.Kind != dropSocketClosed {
		t.Fatalf("last drop = %s, want socket_closed: the 405 belonged to the outage before", last)
	}
	if refusal != "" || classifyDrop(last.Kind) != dropClassTransient {
		t.Fatalf("the new outage counts as refused (%q, %s); the watchdog would never escalate it", refusal, last)
	}
}

// TestReconnectingKeepsTheReasonAndClearsTheRefusal: the reason answers "why
// did it drop" and outlives the outage; the refusal belongs to its outage.
func TestReconnectingKeepsTheReasonAndClearsTheRefusal(t *testing.T) {
	b := eventBridge(t)
	b.handleEvent(&events.ClientOutdated{})
	if _, refusal := b.outage(); refusal != dropClientOutdated {
		t.Fatalf("refusal = %q, want client_outdated", refusal)
	}

	b.handleEvent(&events.Connected{})
	if !b.IsConnected() || b.DisconnectedFor() != 0 {
		t.Fatal("not connected after events.Connected")
	}
	last, refusal := b.outage()
	if last.Kind != dropClientOutdated {
		t.Fatalf("last drop = %s after reconnecting; /api/status would forget why the outage happened", last)
	}
	if refusal != "" {
		t.Fatalf("refusal %q outlived its outage; the next one would never be escalated", refusal)
	}
}

// TestARefusalOutlivesLaterFailuresInTheSameOutage: an attempt during an
// outage WhatsApp refused can fail for an unrelated reason (the network, at
// night). The status reports that latest failure, and the watchdog still knows
// WhatsApp refused the client, so it does not escalate to a process restart.
func TestARefusalOutlivesLaterFailuresInTheSameOutage(t *testing.T) {
	refusals := []struct {
		kind dropKind
		evt  any
	}{
		{dropClientOutdated, &events.ClientOutdated{}},
		{dropConnectFailure, &events.ConnectFailure{Reason: events.ConnectFailureBadUserAgent}},
		{dropOther, &events.CATRefreshError{Error: errors.New("example")}},
	}
	for _, r := range refusals {
		b := eventBridge(t)
		b.handleEvent(r.evt)
		b.recordDrop(dropReason{Kind: dropConnectError, Detail: "dial tcp: lookup example.invalid: no such host"})

		last, refusal := b.outage()
		if last.Kind != dropConnectError {
			t.Fatalf("%s: last drop = %s, want the latest failure", r.kind, last)
		}
		if refusal != r.kind {
			t.Fatalf("refusal = %q, want %s", refusal, r.kind)
		}
	}
}

// TestStatusSaysWhyTheConnectionDropped covers what the connector reads.
func TestStatusSaysWhyTheConnectionDropped(t *testing.T) {
	b := eventBridge(t)
	s := &Server{cfg: &Config{}, bridge: b}
	status := func() map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		s.handleStatus(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body
	}

	if body := status(); body["last_disconnect_reason"] != nil || body["last_disconnect_at"] != nil {
		t.Fatalf("nothing recorded yet, but status reports a disconnect: %v", body)
	}

	b.handleEvent(&events.ClientOutdated{})
	body := status()
	if reason, _ := body["last_disconnect_reason"].(string); !strings.HasPrefix(reason, "client_outdated: ") {
		t.Fatalf("last_disconnect_reason = %q", reason)
	}
	if at, _ := body["last_disconnect_at"].(float64); int64(at) != b.LastDrop().At.Unix() {
		t.Fatalf("last_disconnect_at = %v, want %d", body["last_disconnect_at"], b.LastDrop().At.Unix())
	}
	if body["connected"] != false {
		t.Fatalf("connected = %v after a refusal", body["connected"])
	}

	b.handleEvent(&events.Connected{})
	body = status()
	if body["connected"] != true || body["last_disconnect_reason"] == nil {
		t.Fatalf("after reconnecting: connected = %v, last_disconnect_reason = %v", body["connected"], body["last_disconnect_reason"])
	}
}

func TestHealthcheckSaysWhyTheConnectionDropped(t *testing.T) {
	b := eventBridge(t)
	s := &Server{cfg: &Config{}, db: newCallsTestDB(t), bridge: b}
	b.handleEvent(&events.StreamReplaced{})

	rec := httptest.NewRecorder()
	s.handleHealthcheck(rec, httptest.NewRequest(http.MethodGet, "/healthcheck", nil))
	var body healthcheckResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(body.LastDisconnectReason, "stream_replaced: ") || body.LastDisconnectAt == 0 {
		t.Fatalf("last_disconnect_reason = %q, last_disconnect_at = %d", body.LastDisconnectReason, body.LastDisconnectAt)
	}
}
