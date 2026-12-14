package store

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"
)

// Runs against a throwaway MongoDB only: STORE_TEST_URI=mongodb://127.0.0.1:27099
func confessTestStore(t *testing.T) *Store {
	t.Helper()
	uri := os.Getenv("STORE_TEST_URI")
	if uri == "" {
		t.Skip("set STORE_TEST_URI to a throwaway MongoDB to run store tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	st, err := Connect(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close(context.Background()) })
	if err := st.EnsureConfessIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestConfessStoreFlow(t *testing.T) {
	st := confessTestStore(t)
	ctx := context.Background()
	guild := "g-" + time.Now().Format("150405.000000")

	if _, err := st.ConfessConfigFor(ctx, guild); err != ErrNotFound {
		t.Fatalf("missing config err = %v", err)
	}
	cfg := ConfessConfig{GuildID: guild, ChannelID: "c1", LogChannelID: "c2", RevealRoleID: "r1", CooldownMin: 10, MinDays: 7}
	if err := st.SaveConfessConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}

	// Numbers are unique even when handed out concurrently.
	var mu sync.Mutex
	seen := map[int]bool{}
	var wg sync.WaitGroup
	for n := 0; n < 20; n++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			num, err := st.NextConfessionNum(ctx, guild)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			seen[num] = true
			mu.Unlock()
		}()
	}
	wg.Wait()
	if len(seen) != 20 || !seen[1] || !seen[20] {
		t.Fatalf("numbers = %v", seen)
	}
	// Re-running setup keeps the counter.
	cfg.CooldownMin = 5
	if err := st.SaveConfessConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if num, _ := st.NextConfessionNum(ctx, guild); num != 21 {
		t.Fatalf("after re-setup next = %d, want 21", num)
	}

	post := &Confession{GuildID: guild, Kind: ConfessKindPost, AuthorID: "alice", Text: "hello", Status: ConfessHeld}
	if err := st.InsertConfession(ctx, post); err != nil {
		t.Fatal(err)
	}
	if last, _ := st.LastConfessionAt(ctx, guild, "alice"); last.IsZero() {
		t.Fatal("cooldown time not recorded")
	}
	if last, _ := st.LastConfessionAt(ctx, guild, "bob"); !last.IsZero() {
		t.Fatal("bob never confessed")
	}

	// Only one of two racing mods can claim a held item.
	wins := 0
	for n := 0; n < 2; n++ {
		if _, ok, err := st.ClaimHeld(ctx, post.ID, ConfessPosted); err != nil {
			t.Fatal(err)
		} else if ok {
			wins++
		}
	}
	if wins != 1 {
		t.Fatalf("claims won = %d, want 1", wins)
	}
	if err := st.UpdateConfession(ctx, post.ID, map[string]any{"num": 21}); err != nil {
		t.Fatal(err)
	}

	// Stable anonymous numbers; the confessor is OP (0).
	for _, tc := range []struct {
		user string
		want int
	}{{"bob", 1}, {"cara", 2}, {"bob", 1}, {"alice", 0}, {"dan", 3}} {
		got, err := st.ReplierNumber(ctx, post.ID, tc.user)
		if err != nil || got != tc.want {
			t.Fatalf("ReplierNumber(%s) = %d, %v; want %d", tc.user, got, err, tc.want)
		}
	}
	reply := &Confession{GuildID: guild, Kind: ConfessKindReply, Num: 21, Anon: 2, AuthorID: "cara", Text: "same", Status: ConfessPosted}
	if err := st.InsertConfession(ctx, reply); err != nil {
		t.Fatal(err)
	}
	if got, err := st.ConfessionByNum(ctx, guild, 21, 2); err != nil || got.AuthorID != "cara" {
		t.Fatalf("reply lookup = %+v, %v", got, err)
	}
	if got, err := st.ConfessionByNum(ctx, guild, 21, 0); err != nil || got.AuthorID != "alice" {
		t.Fatalf("post lookup = %+v, %v", got, err)
	}

	// Reports count once per person.
	if n, isNew, _ := st.AddReporter(ctx, post.ID, "bob"); !isNew || n != 1 {
		t.Fatalf("first report = %d %v", n, isNew)
	}
	if _, isNew, _ := st.AddReporter(ctx, post.ID, "bob"); isNew {
		t.Fatal("duplicate report counted")
	}
	if n, isNew, _ := st.AddReporter(ctx, post.ID, "cara"); !isNew || n != 2 {
		t.Fatalf("second reporter = %d %v", n, isNew)
	}

	// Blocks.
	if err := st.SetConfessBlock(ctx, guild, "alice", true); err != nil {
		t.Fatal(err)
	}
	if b, _ := st.ConfessBlocked(ctx, guild, "alice"); !b {
		t.Fatal("alice should be blocked")
	}
	if err := st.SetConfessBlock(ctx, guild, "alice", false); err != nil {
		t.Fatal(err)
	}
	if b, _ := st.ConfessBlocked(ctx, guild, "alice"); b {
		t.Fatal("alice should be unblocked")
	}
}
