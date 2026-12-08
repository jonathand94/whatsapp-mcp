package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
)

// TestNextNudgeDelayEscalates pins the retry schedule. The risk being bounded
// here is not the outage — it is the fix: an earlier review of the supervisor
// calculated that ~109k authentication attempts per week from a single device
// risks an account-level block, which would be far worse than the disconnection
// this recovers from.
func TestNextNudgeDelayEscalates(t *testing.T) {
	// The first half hour is where a transient cause (DNS blip, TLS timeout, a
	// laptop resuming from sleep) actually clears, so attempts are close
	// together.
	for n := 0; n < 6; n++ {
		if got := nextNudgeDelay(n); got != 5*time.Minute {
			t.Fatalf("nudge %d: delay = %s, want 5m", n, got)
		}
	}
	// After that the cause is probably structural and no retry rate will fix
	// it, so back off hard and stay there.
	for _, n := range []int{6, 7, 20, 500} {
		if got := nextNudgeDelay(n); got != 30*time.Minute {
			t.Fatalf("nudge %d: delay = %s, want 30m", n, got)
		}
	}

	// The budget that keeps this safe to leave running for months.
	var firstHour time.Duration
	attempts := 0
	for firstHour < time.Hour {
		firstHour += nextNudgeDelay(attempts)
		attempts++
	}
	if attempts > 12 {
		t.Fatalf("%d attempts in the first hour is too many; the schedule must stay conservative", attempts)
	}
	// A day of a permanently-rejected client must stay in the tens, not thousands.
	perDayAfterBackoff := int(24 * time.Hour / nextNudgeDelay(99))
	if perDayAfterBackoff > 60 {
		t.Fatalf("%d attempts/day once backed off is too many", perDayAfterBackoff)
	}
}

// TestDisconnectedForReportsDuration covers the state the watchdog reads and
// /api/status reports. `connected: false` alone cannot distinguish a two-second
// blip from the 24-hour outage that motivated this, which is exactly why the
// outage went unnoticed.
func TestDisconnectedForReportsDuration(t *testing.T) {
	b := &Bridge{}

	// Never connected: not an outage to report. Startup and pairing have their
	// own states, and reporting "down forever" before the first connection
	// would fire on every cold start.
	if got := b.DisconnectedFor(); got != 0 {
		t.Fatalf("fresh bridge: DisconnectedFor = %s, want 0", got)
	}

	// Connected: nothing to report even if a stale timestamp lingers.
	b.connected = true
	b.disconnectedSince = time.Now().Add(-time.Hour)
	if got := b.DisconnectedFor(); got != 0 {
		t.Fatalf("connected bridge: DisconnectedFor = %s, want 0", got)
	}

	// Down: the duration has to be real, not a boolean in disguise.
	b.connected = false
	b.disconnectedSince = time.Now().Add(-90 * time.Minute)
	got := b.DisconnectedFor()
	if got < 89*time.Minute || got > 91*time.Minute {
		t.Fatalf("DisconnectedFor = %s, want ~90m", got)
	}
	if got < watchdogGrace {
		t.Fatal("a 90-minute outage must be past the grace period")
	}
}

// TestNeverConnectedCountsAsAnOutage covers the case the first version of this
// watchdog missed entirely, found the hard way on 2026-08-28.
//
// The logon-triggered task fired before DNS was up, so RunAuth's first connect
// failed with "no such host". No events.Disconnected ever arrived — you cannot
// disconnect from something you never connected to — so disconnectedSince stayed
// zero, DisconnectedFor reported 0, and the watchdog skipped the bridge for the
// next 50 minutes. A bridge with valid credentials that has never once connected
// is the state most in need of a nudge, and it was the one state excluded.
func TestNeverConnectedCountsAsAnOutage(t *testing.T) {
	// What NewBridge now does: the clock starts at construction, not at the
	// first disconnect event.
	b := &Bridge{disconnectedSince: time.Now().Add(-10 * time.Minute)}

	got := b.DisconnectedFor()
	if got == 0 {
		t.Fatal("a bridge that never connected must report an outage, not 0")
	}
	if got < 9*time.Minute {
		t.Fatalf("DisconnectedFor = %s, want ~10m since startup", got)
	}
	if got < watchdogGrace {
		t.Fatal("ten minutes without a first connection must be past the grace period")
	}

	// And the first successful connect clears it, so a healthy start reports
	// nothing rather than "down since boot" forever.
	b.connected = true
	b.disconnectedSince = time.Time{}
	if got := b.DisconnectedFor(); got != 0 {
		t.Fatalf("after the first connect: DisconnectedFor = %s, want 0", got)
	}
}

// TestDisconnectClockStartsOncePerOutage is the subtle one. whatsmeow emits
// events.Disconnected repeatedly while it retries; if each one reset the clock,
// the measured duration would never exceed a single retry interval and a
// day-long outage would look permanently fresh — reproducing the exact blindness
// this change exists to remove.
func TestDisconnectClockStartsOncePerOutage(t *testing.T) {
	b := &Bridge{}

	// The handler's logic: set only when unset.
	markDown := func() {
		b.connected = false
		if b.disconnectedSince.IsZero() {
			b.disconnectedSince = time.Now()
		}
	}
	markUp := func() {
		b.connected = true
		b.disconnectedSince = time.Time{}
	}

	markDown()
	first := b.disconnectedSince
	b.disconnectedSince = first.Add(-30 * time.Minute) // simulate 30m elapsed
	pinned := b.disconnectedSince

	// Several more Disconnected events, as whatsmeow retries.
	for i := 0; i < 5; i++ {
		markDown()
	}
	if !b.disconnectedSince.Equal(pinned) {
		t.Fatal("repeat disconnects reset the clock; a long outage would look fresh forever")
	}
	if got := b.DisconnectedFor(); got < 29*time.Minute {
		t.Fatalf("DisconnectedFor = %s, want ~30m after repeat disconnects", got)
	}

	// Reconnecting clears it, so the next outage is measured from its own start
	// and the watchdog's backoff restarts at the fast end.
	markUp()
	if got := b.DisconnectedFor(); got != 0 {
		t.Fatalf("after reconnect: DisconnectedFor = %s, want 0", got)
	}
	markDown()
	if got := b.DisconnectedFor(); got > time.Minute {
		t.Fatalf("a new outage should start near zero, got %s", got)
	}
}

// TestWatchdogDecides pins the policy, one situation per row.
func TestWatchdogDecides(t *testing.T) {
	const never = time.Duration(-1) // no attempt yet in this outage
	cases := []struct {
		name string
		in   watchdogInput
		want watchdogAction
	}{
		{"inside the grace period",
			watchdogInput{down: time.Minute, sinceNudge: never, reason: dropSocketClosed}, watchdogWait},
		{"first attempt once the grace period is over",
			watchdogInput{down: watchdogGrace, sinceNudge: never, reason: dropSocketClosed}, watchdogReconnect},
		{"too soon after the last attempt",
			watchdogInput{down: 10 * time.Minute, sinceNudge: 4 * time.Minute, nudges: 1, reason: dropSocketClosed}, watchdogWait},
		{"the next attempt on schedule",
			watchdogInput{down: 10 * time.Minute, sinceNudge: 5 * time.Minute, nudges: 1, reason: dropSocketClosed}, watchdogReconnect},
		{"half an hour of a transient outage: a fresh socket",
			watchdogInput{down: 31 * time.Minute, sinceNudge: 30 * time.Minute, nudges: 6, reason: dropConnectError}, watchdogFullReset},
		{"an open socket while down: a fresh socket at once",
			watchdogInput{down: 3 * time.Minute, sinceNudge: never, reason: dropSocketClosed, stuck: true}, watchdogFullReset},
		{"four hours of a transient outage: a fresh process",
			watchdogInput{down: 4 * time.Hour, sinceNudge: 30 * time.Minute, nudges: 12, reason: dropConnectError}, watchdogRestart},
		{"no reason recorded counts as transient",
			watchdogInput{down: 5 * time.Hour, sinceNudge: never, reason: ""}, watchdogRestart},
		{"the schedule holds back a restart too",
			watchdogInput{down: 5 * time.Hour, sinceNudge: 10 * time.Minute, nudges: 12, reason: dropConnectError}, watchdogWait},
		{"405: attempts on schedule, never escalated",
			watchdogInput{down: 10 * time.Hour, sinceNudge: 30 * time.Minute, nudges: 20, reason: dropClientOutdated, refused: true}, watchdogReconnect},
		{"a connect failure whatsmeow does not know: on schedule, never escalated",
			watchdogInput{down: 10 * time.Hour, sinceNudge: 30 * time.Minute, nudges: 20, reason: dropConnectFailure}, watchdogReconnect},
		{"any other permanent disconnect: on schedule, never escalated",
			watchdogInput{down: 10 * time.Hour, sinceNudge: 30 * time.Minute, nudges: 20, reason: dropOther}, watchdogReconnect},
		{"a 405 earlier in the outage still rules out escalating",
			watchdogInput{down: 10 * time.Hour, sinceNudge: 30 * time.Minute, nudges: 20, reason: dropConnectError, refused: true}, watchdogReconnect},
		{"an open socket is reset even after a refusal",
			watchdogInput{down: 3 * time.Hour, sinceNudge: 30 * time.Minute, nudges: 10, reason: dropConnectError, refused: true, stuck: true}, watchdogFullReset},
		{"session taken over by another client",
			watchdogInput{down: 10 * time.Hour, sinceNudge: never, reason: dropStreamReplaced, refused: true}, watchdogHold},
		{"session revoked",
			watchdogInput{down: 10 * time.Hour, sinceNudge: never, reason: dropLoggedOut, refused: true}, watchdogHold},
		{"a ban whose end WhatsApp did not say",
			watchdogInput{down: 30 * time.Hour, sinceNudge: never, reason: dropTemporaryBan, refused: true}, watchdogHold},
		{"a ban not over yet",
			watchdogInput{down: time.Hour, sinceNudge: never, reason: dropTemporaryBan, refused: true, banEnds: true, banLeft: time.Minute}, watchdogHold},
		{"a ban that is over",
			watchdogInput{down: 3 * time.Hour, sinceNudge: never, reason: dropTemporaryBan, refused: true, banEnds: true, banLeft: -time.Second}, watchdogReconnect},
		{"long after a ban: still never escalated",
			watchdogInput{down: 30 * time.Hour, sinceNudge: 30 * time.Minute, nudges: 20, reason: dropTemporaryBan, refused: true, banEnds: true, banLeft: -20 * time.Hour}, watchdogReconnect},
	}
	for _, c := range cases {
		if got := decideWatchdog(c.in); got != c.want {
			t.Errorf("%s: decideWatchdog = %s, want %s", c.name, got, c.want)
		}
	}
}

// TestWatchdogRestartsOnlyAfterHoursOfATransientOutage pins the last resort
// against every combination: never before four hours, never for a refusal.
// The outage clock starts no earlier than the process, so this also keeps two
// restarts at least four hours apart.
func TestWatchdogRestartsOnlyAfterHoursOfATransientOutage(t *testing.T) {
	if watchdogRestartAfter < 4*time.Hour {
		t.Fatalf("restart after %s: a restart has to stay a last resort, hours apart", watchdogRestartAfter)
	}
	reasons := []dropKind{"", dropSocketClosed, dropConnectError, dropConnectFailure, dropStreamError, dropSessionLost,
		dropOther, dropClientOutdated, dropTemporaryBan, dropStreamReplaced, dropLoggedOut}
	for _, reason := range reasons {
		for _, refused := range []bool{false, true} {
			for _, stuck := range []bool{false, true} {
				for down := time.Duration(0); down <= 48*time.Hour; down += 5 * time.Minute {
					in := watchdogInput{down: down, sinceNudge: -1, reason: reason, refused: refused, stuck: stuck,
						banEnds: true, banLeft: -time.Hour}
					if decideWatchdog(in) != watchdogRestart {
						continue
					}
					if down < watchdogRestartAfter {
						t.Fatalf("restart after only %s (%+v)", down, in)
					}
					if refused || classifyDrop(reason) != dropClassTransient {
						t.Fatalf("restart during an outage WhatsApp refused (%+v)", in)
					}
				}
			}
		}
	}
}

// simulateOutage runs the policy over an outage at the watchdog's tick, as the
// loop does, and returns each attempt it made and when it asked for a restart
// (-1 if it did not).
func simulateOutage(base watchdogInput, length time.Duration) (attempts []watchdogAction, restartAt time.Duration) {
	last := time.Duration(-1)
	for down := time.Duration(0); down <= length; down += watchdogTick {
		in := base
		in.down, in.nudges, in.sinceNudge = down, len(attempts), -1
		if last >= 0 {
			in.sinceNudge = down - last
		}
		switch a := decideWatchdog(in); a {
		case watchdogWait, watchdogHold:
		case watchdogRestart:
			return attempts, down
		default:
			attempts = append(attempts, a)
			last = down
		}
	}
	return attempts, -1
}

// TestWatchdogScheduleOverLongOutages: a fresh socket changes what an attempt
// is, never how often one is made. A restart starts the schedule over, and the
// last case keeps what that adds in bounds.
func TestWatchdogScheduleOverLongOutages(t *testing.T) {
	t.Run("transient", func(t *testing.T) {
		attempts, restartAt := simulateOutage(watchdogInput{reason: dropConnectError}, 12*time.Hour)
		if restartAt < watchdogRestartAfter || restartAt > watchdogRestartAfter+nextNudgeDelay(99) {
			t.Fatalf("restart at %s, want at the first scheduled attempt after %s", restartAt, watchdogRestartAfter)
		}
		if len(attempts) > 14 {
			t.Fatalf("%d attempts before the restart; the schedule must not tighten", len(attempts))
		}
		for i, a := range attempts {
			want := watchdogReconnect
			if i >= 6 { // past the first half hour
				want = watchdogFullReset
			}
			if a != want {
				t.Fatalf("attempt %d was a %s, want a %s", i+1, a, want)
			}
		}
	})
	t.Run("client outdated", func(t *testing.T) {
		attempts, restartAt := simulateOutage(watchdogInput{reason: dropClientOutdated, refused: true}, 48*time.Hour)
		if restartAt >= 0 {
			t.Fatalf("restarted at %s for a 405", restartAt)
		}
		if len(attempts) > 6+2*48 {
			t.Fatalf("%d attempts in two days of a 405", len(attempts))
		}
		for i, a := range attempts {
			if a != watchdogReconnect {
				t.Fatalf("attempt %d was a %s during a 405", i+1, a)
			}
		}
	})
	t.Run("session replaced", func(t *testing.T) {
		if attempts, restartAt := simulateOutage(watchdogInput{reason: dropStreamReplaced, refused: true}, 48*time.Hour); len(attempts) > 0 || restartAt >= 0 {
			t.Fatalf("%d attempts and a restart at %s while another client holds the session", len(attempts), restartAt)
		}
	})
	t.Run("a day of restarts", func(t *testing.T) {
		// Each process connects as it starts, then runs the schedule from
		// the beginning until its own restart: the outage clock starts no
		// earlier than the process.
		connects, elapsed := 0, time.Duration(0)
		for elapsed < 24*time.Hour {
			attempts, restartAt := simulateOutage(watchdogInput{reason: dropConnectError}, 24*time.Hour)
			if restartAt < 0 {
				t.Fatal("no restart in a day of a transient outage")
			}
			connects += 1 + len(attempts)
			elapsed += restartAt
		}
		perDay := float64(connects) * float64(24*time.Hour) / float64(elapsed)
		without, _ := simulateOutage(watchdogInput{reason: dropConnectError, refused: true}, 24*time.Hour)
		if perDay > 80 || perDay > 1.5*float64(len(without)) {
			t.Fatalf("%.0f connections a day with restarts, %d without; restarts must stay a last resort", perDay, len(without))
		}
		t.Logf("%.1f connections a day with restarts, %d without", perDay, len(without))
	})
}

func TestWaitConnected(t *testing.T) {
	t.Run("sees the connection come up", func(t *testing.T) {
		b := &Bridge{}
		go func() {
			time.Sleep(200 * time.Millisecond)
			b.mu.Lock()
			b.connected, b.authenticated = true, true
			b.mu.Unlock()
		}()
		start := time.Now()
		if !b.waitConnected(context.Background(), 10*time.Second) {
			t.Fatal("missed the connection")
		}
		if waited := time.Since(start); waited > 3*time.Second {
			t.Fatalf("waited %s after the connection came up", waited)
		}
	})
	t.Run("gives up at the deadline", func(t *testing.T) {
		if (&Bridge{}).waitConnected(context.Background(), 1200*time.Millisecond) {
			t.Fatal("reported a connection that never came")
		}
	})
	t.Run("stops on shutdown", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		start := time.Now()
		if (&Bridge{}).waitConnected(ctx, time.Hour) {
			t.Fatal("reported a connection that never came")
		}
		if waited := time.Since(start); waited > time.Second {
			t.Fatalf("kept waiting %s after shutdown", waited)
		}
	})
}

// TestAFlagWithoutASessionBecomesAnOutage: a keepalive-forced or a 515
// reconnect closes the socket with no event at all. If the reconnect after it
// keeps failing, the flag would claim a live connection forever.
func TestAFlagWithoutASessionBecomesAnOutage(t *testing.T) {
	b := eventBridge(t) // connected flag; the offline client has no socket

	since := b.checkFlagAgainstSession(time.Time{})
	if since.IsZero() {
		t.Fatal("the mismatch went unnoticed")
	}
	if !b.IsConnected() {
		t.Fatal("marked down at once; a reconnect whatsmeow is making by itself deserves the grace period")
	}

	first := time.Now().Add(-watchdogGrace - time.Second)
	if got := b.checkFlagAgainstSession(first); !got.IsZero() {
		t.Fatalf("still tracking the mismatch from %s after marking the outage", got)
	}
	if b.IsConnected() {
		t.Fatal("still connected after two minutes without a session")
	}
	if got := b.LastDrop(); got.Kind != dropSessionLost || !got.At.Equal(first) {
		t.Fatalf("last drop = %+v, want session_lost dated when the mismatch was first seen", got)
	}
	if b.DisconnectedFor() < watchdogGrace {
		t.Fatal("the outage clock started late, so the watchdog would wait another grace period")
	}

	// A bridge that already knows it is down is the loop's business.
	b = eventBridge(t)
	b.connected = false
	if got := b.checkFlagAgainstSession(first); !got.IsZero() || b.LastDrop().Kind != "" {
		t.Fatalf("flagged a bridge that knows it is down: %s", b.LastDrop())
	}

	// Without a client there is nothing to compare.
	b = &Bridge{connected: true, authenticated: true}
	if got := b.checkFlagAgainstSession(first); !got.IsZero() || b.LastDrop().Kind != "" {
		t.Fatalf("flagged a bridge with no client: %s", b.LastDrop())
	}
}

func TestResetConnectionNeedsADevice(t *testing.T) {
	b := eventBridge(t)
	b.client.Store.ID = nil
	if err := b.resetConnection(); err == nil {
		t.Fatal("reset a client with no device; pairing, not reconnecting, is the way back")
	}
}

// TestRestartAllowed: exiting is only a recovery when something starts the
// bridge again, which is what WHATSAPP_WATCHDOG_RESTART says.
func TestRestartAllowed(t *testing.T) {
	if (&Bridge{}).restartAllowed() {
		t.Fatal("a bridge with no configuration may restart")
	}
	if (&Bridge{cfg: &Config{WatchdogRestart: false}}).restartAllowed() {
		t.Fatal("WHATSAPP_WATCHDOG_RESTART=false still allows a restart")
	}
	if !(&Bridge{cfg: &Config{WatchdogRestart: true}}).restartAllowed() {
		t.Fatal("the restart is not allowed with WHATSAPP_WATCHDOG_RESTART on")
	}
}

func TestAttemptFailed(t *testing.T) {
	if attemptFailed(nil) {
		t.Fatal("no error counted as a failure")
	}
	if attemptFailed(fmt.Errorf("reconnect: %w", whatsmeow.ErrAlreadyConnected)) {
		t.Fatal("a socket another path opened counted as a failure, so the watchdog would mark a live connection down")
	}
	if !attemptFailed(errors.New("dial tcp: connect: network is unreachable")) {
		t.Fatal("a failed dial did not count as a failure")
	}
}

// refuseEveryDial points the client at a local listener that accepts every
// connection and closes it at once, so each dial fails as in a network outage,
// without reaching WhatsApp.
func refuseEveryDial(t *testing.T, b *Bridge) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	// MessengerConfig is the only per-client way to change where whatsmeow
	// dials; the URL is all of it that matters before the dial fails.
	b.client.MessengerConfig = &whatsmeow.MessengerConfig{
		WebsocketURL: "ws://" + ln.Addr().String() + "/ws/chat",
		BaseURL:      "http://" + ln.Addr().String(),
	}
}

// TestResetKeepsWhatsmeowsReconnectLoop: after a remote close whatsmeow keeps
// reconnecting by itself, every few seconds at first. A reset that called
// Disconnect with no socket open ended that loop, and its own Connect, failing
// while the network was still down, started none: the watchdog's 30-minute
// schedule became the only retry left.
func TestResetKeepsWhatsmeowsReconnectLoop(t *testing.T) {
	b := eventBridge(t)
	refuseEveryDial(t, b)
	var loopFailures atomic.Int32
	b.client.AutoReconnectHook = func(error) bool { loopFailures.Add(1); return true }
	t.Cleanup(b.client.Disconnect) // ends the loop when the test does

	// Start whatsmeow's loop the way a remote close does.
	b.client.InitialAutoReconnect = true
	if err := b.client.Connect(); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	waitFor := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatal(what)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	waitFor("whatsmeow's loop never retried", func() bool { return loopFailures.Load() >= 2 })
	b.client.InitialAutoReconnect = false // the bridge's own setting

	if err := b.resetConnection(); err == nil {
		t.Fatal("a reset with every dial refused reported success")
	}
	before := loopFailures.Load()
	waitFor("whatsmeow's reconnect loop stopped after the reset", func() bool { return loopFailures.Load() > before })
}
