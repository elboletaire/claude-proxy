package creds

import (
	"context"
	"testing"
	"time"
)

const testKind = "403:permission_error"

func TestRecordErrorSuspendsOnlyAfterCountAndSpan(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	c := insertCred(t, db, "a")
	pol := SuspendPolicy{After: 3, MinSpan: time.Minute}
	reason := "repeated upstream errors (" + testKind + ")"
	t0 := time.Now()

	// Three errors reach the count, but the run is younger than MinSpan.
	for i := range 3 {
		tripped, err := RecordError(ctx, db, c.ID, testKind, false, reason, pol, t0.Add(time.Duration(i)*time.Second))
		if err != nil || tripped {
			t.Fatalf("error %d: tripped=%v err=%v, want no trip before the span", i, tripped, err)
		}
	}
	tripped, err := RecordError(ctx, db, c.ID, testKind, false, reason, pol, t0.Add(2*time.Minute))
	if err != nil || !tripped {
		t.Fatalf("fourth error after the span: tripped=%v err=%v, want a trip", tripped, err)
	}
	got, _ := Get(ctx, db, c.ID)
	if got.Status != StatusSuspended || got.StatusReason != reason || got.StatusSince.Unix() != t0.Add(2*time.Minute).Unix() {
		t.Fatalf("suspended credential = %+v", got)
	}
	if got.ErrorCount != 4 {
		t.Fatalf("error_count = %d, want 4", got.ErrorCount)
	}
}

func TestRecordErrorKindChangeRestartsStreak(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	c := insertCred(t, db, "a")
	pol := SuspendPolicy{After: 3}
	now := time.Now()
	for _, kind := range []string{"403:permission_error", "403:permission_error", "401:authentication_error", "401:authentication_error"} {
		if tripped, err := RecordError(ctx, db, c.ID, kind, false, "r", pol, now); err != nil || tripped {
			t.Fatalf("kind %q: tripped=%v err=%v, want no trip", kind, tripped, err)
		}
	}
	if tripped, _ := RecordError(ctx, db, c.ID, "401:authentication_error", false, "r", pol, now); !tripped {
		t.Fatal("third consecutive 401 should trip")
	}
}

func TestRecordErrorEmptyKindLeavesStreakAlone(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	c := insertCred(t, db, "a")
	pol := SuspendPolicy{After: 2}
	now := time.Now()
	if _, err := RecordError(ctx, db, c.ID, testKind, false, "r", pol, now); err != nil {
		t.Fatal(err)
	}
	if tripped, err := RecordError(ctx, db, c.ID, "", false, "", pol, now); err != nil || tripped {
		t.Fatalf("uncounted error: tripped=%v err=%v", tripped, err)
	}
	if tripped, _ := RecordError(ctx, db, c.ID, testKind, false, "r", pol, now); !tripped {
		t.Fatal("an uncounted error between two counted ones must not break the streak")
	}
	got, _ := Get(ctx, db, c.ID)
	if got.ErrorCount != 3 {
		t.Fatalf("error_count = %d, want 3 (uncounted errors still count)", got.ErrorCount)
	}
}

func TestRecordErrorImmediateSuspendsAtOnce(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	c := insertCred(t, db, "a")
	reason := "Anthropic: organization does not allow Claude subscription (OAuth) access"
	tripped, err := RecordError(ctx, db, c.ID, "", true, reason, SuspendPolicy{After: 5}, time.Now())
	if err != nil || !tripped {
		t.Fatalf("immediate: tripped=%v err=%v", tripped, err)
	}
	got, _ := Get(ctx, db, c.ID)
	if got.Status != StatusSuspended || got.StatusReason != reason {
		t.Fatalf("credential = %+v", got)
	}
}

func TestRecordErrorNeverSuspendsDisabledOrRevoked(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	for _, s := range []Status{StatusDisabled, StatusRevoked} {
		c := insertCred(t, db, string(s))
		if err := SetStatus(ctx, db, c.ID, s); err != nil {
			t.Fatal(err)
		}
		tripped, err := RecordError(ctx, db, c.ID, testKind, true, "r", SuspendPolicy{After: 1}, time.Now())
		if err != nil || tripped {
			t.Fatalf("%s: tripped=%v err=%v", s, tripped, err)
		}
		got, _ := Get(ctx, db, c.ID)
		if got.Status != s {
			t.Fatalf("%s overwritten to %q", s, got.Status)
		}
	}
}

func TestMarkSuccessGenerationLiftsSuspensionAndResetsStreak(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	c := insertCred(t, db, "a")
	trip := time.Now()
	if _, err := RecordError(ctx, db, c.ID, "", true, "org", SuspendPolicy{}, trip); err != nil {
		t.Fatal(err)
	}

	// A model listing proves nothing about the account.
	if err := MarkSuccess(ctx, db, c.ID, false, trip.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got, _ := Get(ctx, db, c.ID); got.Status != StatusSuspended {
		t.Fatalf("non-generation success lifted the suspension: %q", got.Status)
	}

	if err := MarkSuccess(ctx, db, c.ID, true, trip.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	got, _ := Get(ctx, db, c.ID)
	if got.Status != StatusActive || got.StatusReason != "" || !got.StatusSince.IsZero() {
		t.Fatalf("generation success should heal, got %+v", got)
	}
}

// A generation request that started before the suspension and succeeds after
// it is no evidence about the account now, so it must not lift the suspension.
func TestInFlightSuccessDoesNotLiftLaterSuspension(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	c := insertCred(t, db, "a")
	trip := time.Now()
	if _, err := RecordError(ctx, db, c.ID, "", true, "org", SuspendPolicy{}, trip); err != nil {
		t.Fatal(err)
	}
	if err := MarkSuccess(ctx, db, c.ID, true, trip.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got, _ := Get(ctx, db, c.ID); got.Status != StatusSuspended || got.StatusReason != "org" {
		t.Fatalf("in-flight success lifted the suspension: %+v", got)
	}
	if err := MarkSuccess(ctx, db, c.ID, true, trip.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got, _ := Get(ctx, db, c.ID); got.Status != StatusActive {
		t.Fatalf("a request started after the suspension should lift it, got %q", got.Status)
	}
}

func TestMarkSuccessGenerationResetsStreak(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	pol := SuspendPolicy{After: 3}
	now := time.Now()

	reset := insertCred(t, db, "reset")
	_, _ = RecordError(ctx, db, reset.ID, testKind, false, "r", pol, now)
	_, _ = RecordError(ctx, db, reset.ID, testKind, false, "r", pol, now)
	if err := MarkSuccess(ctx, db, reset.ID, true, now); err != nil {
		t.Fatal(err)
	}
	if tripped, _ := RecordError(ctx, db, reset.ID, testKind, false, "r", pol, now); tripped {
		t.Fatal("a generation success must reset the streak")
	}

	kept := insertCred(t, db, "kept")
	_, _ = RecordError(ctx, db, kept.ID, testKind, false, "r", pol, now)
	_, _ = RecordError(ctx, db, kept.ID, testKind, false, "r", pol, now)
	if err := MarkSuccess(ctx, db, kept.ID, false, now); err != nil {
		t.Fatal(err)
	}
	if tripped, _ := RecordError(ctx, db, kept.ID, testKind, false, "r", pol, now); !tripped {
		t.Fatal("a model listing success must not reset the streak")
	}
}

func TestSetStatusActiveClearsSuspension(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	c := insertCred(t, db, "a")
	_, _ = RecordError(ctx, db, c.ID, "", true, "org", SuspendPolicy{}, time.Now())
	if err := SetStatus(ctx, db, c.ID, StatusActive); err != nil {
		t.Fatal(err)
	}
	got, _ := Get(ctx, db, c.ID)
	if got.Status != StatusActive || got.StatusReason != "" || !got.StatusSince.IsZero() {
		t.Fatalf("enable left the suspension behind: %+v", got)
	}
}

func TestMarkLimitedDoesNotReviveDisabledOrSuspended(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	disabled := insertCred(t, db, "disabled")
	_ = SetStatus(ctx, db, disabled.ID, StatusDisabled)
	suspended := insertCred(t, db, "suspended")
	_, _ = RecordError(ctx, db, suspended.ID, "", true, "org", SuspendPolicy{}, time.Now())

	for _, c := range []*Credential{disabled, suspended} {
		if err := MarkLimited(ctx, db, c.ID, time.Now().Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		if got, _ := Get(ctx, db, c.ID); got.Status == StatusLimited {
			t.Fatalf("%s credential flipped to limited by a 429", c.Label)
		}
	}
}

func TestUpdateTokensHealsSuspension(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	c := insertCred(t, db, "a")
	_, _ = RecordError(ctx, db, c.ID, "", true, "org", SuspendPolicy{}, time.Now())
	if err := UpdateTokensWithSubscription(ctx, db, c.ID, "sk-ant-oat-new", "rt-new", time.Now().Add(time.Hour), "", "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	got, _ := Get(ctx, db, c.ID)
	if got.Status != StatusActive || got.StatusReason != "" {
		t.Fatalf("reconnect did not clear the suspension: %+v", got)
	}
}

// A token refresh must not heal a suspension: only a generation request is
// evidence that the account serves traffic again.
func TestRefreshDoesNotHealSuspension(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	c := insertCred(t, db, "a")
	_, _ = RecordError(ctx, db, c.ID, "", true, "org", SuspendPolicy{}, time.Now())
	ts := TokenSet{AccessToken: "sk-ant-oat-r", RefreshToken: "rt-r", ExpiresAt: time.Now().Add(time.Hour)}
	if _, err := replaceTokensIfLineage(ctx, db, c.ID, "sk-ant-ort-refresh", ts); err != nil {
		t.Fatal(err)
	}
	if got, _ := Get(ctx, db, c.ID); got.Status != StatusSuspended {
		t.Fatalf("refresh changed a suspended credential to %q", got.Status)
	}
}
