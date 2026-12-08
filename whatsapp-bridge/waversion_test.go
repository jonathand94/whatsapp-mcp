package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types/events"
)

func TestNewerWAVersion(t *testing.T) {
	cur := store.WAVersionContainer{2, 3000, 1045649367}
	cases := []struct {
		name   string
		latest store.WAVersionContainer
		want   bool
	}{
		{"later build", store.WAVersionContainer{2, 3000, 1057904940}, true},
		{"same build", cur, false},
		// A page that briefly serves an older build must not roll the client
		// back: an older number can only be refused sooner.
		{"older build", store.WAVersionContainer{2, 3000, 1031716404}, false},
		{"later minor with a lower build", store.WAVersionContainer{2, 3001, 1}, true},
		{"older major", store.WAVersionContainer{1, 9999, 4000000000}, false},
		// SetWAVersion ignores a zero version; treating it as "not newer" keeps
		// the caller from logging a switch that never happened.
		{"zero", store.WAVersionContainer{}, false},
	}
	for _, c := range cases {
		if got := newerWAVersion(cur, c.latest); got != c.want {
			t.Errorf("%s: newerWAVersion(%s, %s) = %t, want %t", c.name, cur, c.latest, got, c.want)
		}
	}
}

// TestWAVersionCheckDue pins the request budget. Every 405 asks for a read, and
// the watchdog keeps reconnecting through a refusal that never clears, so the
// limit here is what keeps that from becoming a request per attempt.
func TestWAVersionCheckDue(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		last   time.Time
		lastOK bool
		want   bool
	}{
		{"never read", time.Time{}, false, true},
		{"read 59m ago", now.Add(-59 * time.Minute), true, false},
		{"read an hour ago", now.Add(-time.Hour), true, true},
		// A failed read is usually the network not being up yet after a power
		// cut or a reboot: retried sooner, or a refused bridge would stay down
		// an hour for nothing.
		{"failed 9m ago", now.Add(-9 * time.Minute), false, false},
		{"failed 10m ago", now.Add(-10 * time.Minute), false, true},
	}
	for _, c := range cases {
		if got := waVersionCheckDue(c.last, c.lastOK, now); got != c.want {
			t.Errorf("%s: waVersionCheckDue = %t, want %t", c.name, got, c.want)
		}
	}
}

// fakeWAVersion is a waVersionSource whose page, announced version and clock
// are under the test's control. It never touches whatsmeow's global version.
type fakeWAVersion struct {
	*waVersionSource
	announced store.WAVersionContainer
	page      store.WAVersionContainer
	pageErr   error
	reads     int
	sets      int
	clock     time.Time
}

func newFakeWAVersion(announced, page store.WAVersionContainer) *fakeWAVersion {
	f := &fakeWAVersion{
		announced: announced,
		page:      page,
		clock:     time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC),
	}
	f.waVersionSource = &waVersionSource{
		fetch: func(context.Context) (*store.WAVersionContainer, error) {
			f.reads++
			if f.pageErr != nil {
				return nil, f.pageErr
			}
			v := f.page
			return &v, nil
		},
		get: func() store.WAVersionContainer { return f.announced },
		set: func(v store.WAVersionContainer) {
			f.sets++
			f.announced = v
		},
		now: func() time.Time { return f.clock },
	}
	return f
}

func TestWAVersionRefreshAdoptsALaterVersion(t *testing.T) {
	old := store.WAVersionContainer{2, 3000, 1045649367}
	current := store.WAVersionContainer{2, 3000, 1057904940}
	f := newFakeWAVersion(old, current)

	if got := f.refresh(context.Background(), "test"); got != waVersionUpdated {
		t.Fatalf("refresh = %d, want waVersionUpdated", got)
	}
	if f.announced != current || f.sets != 1 {
		t.Fatalf("announced %s after %d set(s), want %s after 1", f.announced, f.sets, current)
	}
	if !f.announcingLatest() {
		t.Fatal("announcingLatest = false right after adopting the page's version")
	}

	// A second 405 inside the hour must not send a second request.
	f.clock = f.clock.Add(30 * time.Minute)
	if got := f.refresh(context.Background(), "test"); got != waVersionSkipped {
		t.Fatalf("refresh 30m later = %d, want waVersionSkipped", got)
	}
	if f.reads != 1 {
		t.Fatalf("%d reads of the page, want 1", f.reads)
	}

	// An hour on, the page is read again; nothing newer means nothing changes,
	// and the bridge now knows a new number will not help.
	f.clock = f.clock.Add(31 * time.Minute)
	if got := f.refresh(context.Background(), "test"); got != waVersionUnchanged {
		t.Fatalf("refresh 61m later = %d, want waVersionUnchanged", got)
	}
	if f.reads != 2 || f.sets != 1 {
		t.Fatalf("reads=%d sets=%d, want 2 and 1", f.reads, f.sets)
	}
	if !f.announcingLatest() {
		t.Fatal("announcingLatest = false while announcing the page's version")
	}
}

// TestWAVersionAnnouncingLatestNeedsTheLastReadToWork: once a later read
// failed, an older one that worked says nothing about what the page serves
// now, and blaming whatsmeow for a 405 would send someone to upgrade it for
// nothing.
func TestWAVersionAnnouncingLatestNeedsTheLastReadToWork(t *testing.T) {
	v := store.WAVersionContainer{2, 3000, 1057904940}
	f := newFakeWAVersion(v, v)
	if got := f.refresh(context.Background(), "test"); got != waVersionUnchanged {
		t.Fatalf("refresh = %d, want waVersionUnchanged", got)
	}
	if !f.announcingLatest() {
		t.Fatal("announcingLatest = false right after a read that found the announced version")
	}

	f.clock = f.clock.Add(2 * time.Hour)
	f.pageErr = errors.New("dial tcp: lookup web.whatsapp.com: no such host")
	if got := f.refresh(context.Background(), "test"); got != waVersionFailed {
		t.Fatalf("refresh = %d, want waVersionFailed", got)
	}
	if f.announcingLatest() {
		t.Fatal("announcingLatest = true from a read two hours old, after the last read failed")
	}
}

func TestWAVersionRefreshNeverRollsBack(t *testing.T) {
	announced := store.WAVersionContainer{2, 3000, 1057904940}
	f := newFakeWAVersion(announced, store.WAVersionContainer{2, 3000, 1054751086})

	if got := f.refresh(context.Background(), "test"); got != waVersionUnchanged {
		t.Fatalf("refresh = %d, want waVersionUnchanged", got)
	}
	if f.sets != 0 || f.announced != announced {
		t.Fatalf("an older page version was adopted: announced %s", f.announced)
	}
}

func TestWAVersionRefreshRetriesAFailedReadSooner(t *testing.T) {
	f := newFakeWAVersion(store.WAVersionContainer{2, 3000, 1045649367}, store.WAVersionContainer{2, 3000, 1057904940})
	f.pageErr = errors.New("dial tcp: lookup web.whatsapp.com: no such host")

	if got := f.refresh(context.Background(), "test"); got != waVersionFailed {
		t.Fatalf("refresh = %d, want waVersionFailed", got)
	}
	if f.announcingLatest() {
		t.Fatal("announcingLatest = true with no successful read; a refusal would be blamed on whatsmeow too early")
	}

	f.clock = f.clock.Add(5 * time.Minute)
	if got := f.refresh(context.Background(), "test"); got != waVersionSkipped || f.reads != 1 {
		t.Fatalf("5m after a failure: refresh = %d with %d reads, want waVersionSkipped and 1", got, f.reads)
	}

	f.pageErr = nil
	f.clock = f.clock.Add(6 * time.Minute)
	if got := f.refresh(context.Background(), "test"); got != waVersionUpdated {
		t.Fatalf("11m after a failure: refresh = %d, want waVersionUpdated", got)
	}
}

func TestWAVersionRefreshTreatsAnEmptyAnswerAsAFailure(t *testing.T) {
	f := newFakeWAVersion(store.WAVersionContainer{2, 3000, 1045649367}, store.WAVersionContainer{})
	f.fetch = func(context.Context) (*store.WAVersionContainer, error) { return nil, nil }

	if got := f.refresh(context.Background(), "test"); got != waVersionFailed {
		t.Fatalf("refresh = %d, want waVersionFailed", got)
	}
	if f.sets != 0 {
		t.Fatal("an empty answer changed the announced version")
	}
}

// TestClientOutdatedMarksTheOutage pins the state a 405 leaves behind. whatsmeow
// sends no events.Disconnected after one (the disconnect is "expected"), so a
// refusal on the first connection of a run used to leave `connected` true: the
// bridge claimed a live connection and the watchdog never looked at it.
func TestClientOutdatedMarksTheOutage(t *testing.T) {
	b := &Bridge{connected: true, authenticated: true}

	b.handleEvent(&events.ClientOutdated{})

	if b.IsConnected() {
		t.Fatal("still connected after WhatsApp refused the client")
	}
	if b.disconnectedSince.IsZero() {
		t.Fatal("the outage clock did not start, so the watchdog would skip this bridge")
	}

	// Every later refusal is the same outage: the clock keeps its start.
	start := time.Now().Add(-time.Hour)
	b.disconnectedSince = start
	b.handleEvent(&events.ClientOutdated{})
	if !b.disconnectedSince.Equal(start) {
		t.Fatalf("a repeated 405 restarted the outage clock at %s", b.disconnectedSince)
	}
}

// TestRecoverFromClientOutdatedDoesNotReconnectWithoutANewVersion: a reconnect
// is only worth making with a version WhatsApp has not refused yet. The bridge
// here has no client, so any reconnect attempt would panic the test.
func TestRecoverFromClientOutdatedDoesNotReconnectWithoutANewVersion(t *testing.T) {
	v := store.WAVersionContainer{2, 3000, 1057904940}

	t.Run("page serves what is announced", func(t *testing.T) {
		f := newFakeWAVersion(v, v)
		b := &Bridge{waVersion: f.waVersionSource}
		b.recoverFromClientOutdated(context.Background())
		if f.reads != 1 {
			t.Fatalf("%d reads, want 1", f.reads)
		}
	})

	t.Run("page cannot be read", func(t *testing.T) {
		f := newFakeWAVersion(store.WAVersionContainer{2, 3000, 1045649367}, v)
		f.pageErr = errors.New("unexpected response with status 429")
		b := &Bridge{waVersion: f.waVersionSource}
		b.recoverFromClientOutdated(context.Background())
	})

	t.Run("read too recently", func(t *testing.T) {
		f := newFakeWAVersion(v, v)
		f.refresh(context.Background(), "startup")
		b := &Bridge{waVersion: f.waVersionSource}
		b.recoverFromClientOutdated(context.Background())
		if f.reads != 1 {
			t.Fatalf("%d reads, want 1: the startup read should cover this 405", f.reads)
		}
	})

	t.Run("no version source", func(t *testing.T) {
		(&Bridge{}).recoverFromClientOutdated(context.Background())
	})
}
