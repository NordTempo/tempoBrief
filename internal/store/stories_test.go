package store

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestListStoriesSortsByScoreAgeOrOutlets(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.DB.ExecContext(ctx, "INSERT INTO feeds(id, url, created_at) VALUES(1, 'https://example.com/feed', 0)"); err != nil {
		t.Fatal(err)
	}

	// best: high score, seen 3 h ago, 1 outlet. fresh: seen just now, 1
	// outlet and 3 aggregators, which do not count. covered: 3 outlets.
	// linked: only an aggregator, which then names it.
	now := time.Now()
	seed := []struct {
		title   string
		score   float64
		age     time.Duration
		outlets []string
		relays  []string
	}{
		{"best", 9, 3 * time.Hour, []string{"A"}, nil},
		{"fresh", 6, 0, []string{"A"}, []string{"Hacker News", "Lobsters", "Reddit"}},
		{"covered", 7, 2 * time.Hour, []string{"A", "B", "C"}, nil},
		{"linked", 5, 4 * time.Hour, nil, []string{"Hacker News"}},
	}
	for i, s := range seed {
		id, err := db.CreateStory(ctx, PendingItem{Topic: "Tech", Title: s.title, URL: "https://example.com/" + s.title}, []float32{1})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.SaveScores(ctx, []Scored{{ID: id, LLMScore: int(s.score), Score: s.score}}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.DB.ExecContext(ctx, "UPDATE stories SET first_seen = ? WHERE id = ?", now.Add(-s.age).Unix(), id); err != nil {
			t.Fatal(err)
		}
		for j, src := range append(s.outlets, s.relays...) {
			if _, err := db.DB.ExecContext(ctx, `INSERT INTO items(feed_id, guid, url, title, snippet, source, published_at, seen_at, story_id, relay)
				VALUES(1, ?, '', '', '', ?, 0, 0, ?, ?)`, i*10+j, src, id, j >= len(s.outlets)); err != nil {
				t.Fatal(err)
			}
		}
	}

	for sort, want := range map[string][]string{
		"":          {"best", "covered", "fresh", "linked"},
		SortNewest:  {"fresh", "covered", "best", "linked"},
		SortOutlets: {"covered", "best", "fresh", "linked"},
	} {
		list, err := db.ListStories(ctx, StoryFilter{Since: now.Add(-24 * time.Hour), Sort: sort})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, s := range list {
			got = append(got, s.Title)
		}
		if !slices.Equal(got, want) {
			t.Errorf("sort %q: got %v, want %v", sort, got, want)
		}
		for _, s := range list {
			if s.Title == "fresh" && !slices.Equal(s.Sources, []string{"A"}) || s.Title == "linked" && !slices.Equal(s.Sources, []string{"Hacker News"}) {
				t.Errorf("%s: sources %v", s.Title, s.Sources)
			}
		}
	}
}
