package store

import (
	"context"
	"crypto/rand"
	"errors"
	"testing"
	"time"
)

func TestAccounts(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	random := func() []byte {
		b := make([]byte, 32)
		_, _ = rand.Read(b)
		return b
	}
	index, token := random(), random()
	a, err := s.CreateAccount(ctx, index, []byte("sealed"), "hash")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateAccount(ctx, index, []byte("x"), "y"); !errors.Is(err, ErrEmailTaken) {
		t.Fatalf("duplicate = %v", err)
	}
	b, _ := s.CreateAccount(ctx, random(), []byte("sealed"), "hash")
	if n, err := s.CountAccountsToday(ctx); err != nil || n < 2 {
		t.Fatal(n, err)
	}

	for i := 0; i < 5; i++ {
		if err := s.LoginFailed(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.AccountByEmail(ctx, index)
	if err != nil || !got.LockedUntil.After(time.Now()) {
		t.Fatalf("not locked: %+v %v", got, err)
	}
	for i := 0; i < 40; i++ { // the delay must stay capped, never overflow
		if err := s.LoginFailed(ctx, a); err != nil {
			t.Fatal(err)
		}
	}

	if err := s.CreateSession(ctx, a, token, time.Hour); err != nil {
		t.Fatal(err)
	}
	if got, err = s.SessionAccount(ctx, token); err != nil || got.ID != a || got.LockedUntil.After(time.Now().Add(time.Second)) {
		t.Fatalf("session: %+v %v", got, err)
	}
	old := random()
	if err := s.CreateSession(ctx, a, old, -time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SessionAccount(ctx, old); !errors.Is(err, ErrNotFound) {
		t.Error("expired session accepted")
	}

	// linked at creation, claimed later, and never taken over
	suffix := time.Now().Format("150405.000000")
	first, second, anon := "A1-"+suffix, "A2-"+suffix, "A3-"+suffix
	for _, q := range []NewQuery{{ID: first, IPHash: "h", Body: "one", AccountID: a}, {ID: second, IPHash: "h", Body: "two"}, {ID: anon, IPHash: "h", Body: "three"}} {
		if err := s.CreateQuery(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ClaimQuery(ctx, a, second); err != nil {
		t.Fatal(err)
	}
	if err := s.ClaimQuery(ctx, b, second); !errors.Is(err, ErrNotFound) {
		t.Error("another account took the query")
	}
	list, err := s.AccountQueries(ctx, a, "", 1)
	if err != nil || len(list) != 1 || list[0].ID != second || list[0].Replied {
		t.Fatalf("page 1 = %+v %v", list, err)
	}
	if _, err := s.AddReply(ctx, NewReply{QueryID: first, SlackTS: suffix, At: time.Now(), Body: "answer"}); err != nil {
		t.Fatal(err)
	}
	list, err = s.AccountQueries(ctx, a, second, 5)
	if err != nil || len(list) != 1 || list[0].ID != first || !list[0].Replied {
		t.Fatalf("page 2 = %+v %v", list, err)
	}
	if list, _ := s.AccountQueries(ctx, b, "", 5); len(list) != 0 {
		t.Error("other account sees queries")
	}

	if err := s.SetPassword(ctx, a, "new"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SessionAccount(ctx, token); !errors.Is(err, ErrNotFound) {
		t.Error("session survived a password change")
	}
	if err := s.DeleteAccount(ctx, a); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetThread(ctx, first); err != nil {
		t.Error("query must survive account deletion:", err)
	}
	if err := s.ClaimQuery(ctx, b, first); err != nil {
		t.Error("unlinked query cannot be claimed:", err)
	}
	if err := s.PurgeAccounts(ctx); err != nil {
		t.Fatal(err)
	}
}
