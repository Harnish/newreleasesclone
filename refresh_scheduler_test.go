package main

import (
	"testing"
	"time"
)

func TestCheckStaleReposStampsEvenOnFailure(t *testing.T) {
	orig := store
	defer func() { store = orig }()
	store = newTestStore(t)
	userID, _ := newTestAuth(t, store)
	// Unknown platform: the refresh fails without touching the network.
	if _, err := store.AddRepo(userID, Project{Name: "x", Platform: "bogus", RepoURL: "https://example.com/x"}); err != nil {
		t.Fatal(err)
	}
	if n := len(store.GetStaleRepos()); n != 1 {
		t.Fatalf("stale before check = %d, want 1", n)
	}
	checkStaleRepos()
	if n := len(store.GetStaleRepos()); n != 0 {
		t.Fatalf("failed check not recorded: %d still stale", n)
	}
}

func TestEnvDurationAndJitter(t *testing.T) {
	t.Setenv("X_DUR", "90m")
	if d := envDuration("X_DUR", time.Hour); d != 90*time.Minute {
		t.Errorf("90m parsed as %s", d)
	}
	for _, bad := range []string{"", "soon", "10s"} {
		t.Setenv("X_DUR", bad)
		if d := envDuration("X_DUR", time.Hour); d != time.Hour {
			t.Errorf("%q gave %s, want default", bad, d)
		}
	}
	for i := 0; i < 1000; i++ {
		if j := jitter(5 * time.Minute); j < 150*time.Second || j >= 450*time.Second {
			t.Fatalf("jitter out of range: %s", j)
		}
	}
}
