package report

import (
	"context"
	"errors"
	"testing"
)

func TestReviewBinding(t *testing.T) {
	ctx := context.Background()
	if _, err := WithReview(ctx, "abc", false); err == nil {
		t.Fatal("approved malformed ID")
	}
	a := "postgres://alice:secret@localhost:5432/main?sslmode=require"
	b := "postgres://alice:changed@localhost:5432/main?sslmode=verify-full"
	schema := map[string]int{"b": 2, "a": 1}
	result := New("plan")
	if err := Review(ctx, result, "plan", "postgresql", a, []byte("yaml"), schema, false); err != nil {
		t.Fatal(err)
	}
	if len(result.PlanID) != 64 {
		t.Fatal(result)
	}
	approved, err := WithReview(ctx, result.PlanID, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := Review(approved, result, "apply", "postgresql", b, []byte("yaml"), map[string]int{"a": 1, "b": 2}, false); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"postgres://alice@localhost:5432/new", "postgres://alice@localhost:5432/main?host=remote", "postgres://alice@new:5432/main"} {
		if err := Review(approved, result, "apply", "postgresql", target, []byte("yaml"), schema, false); !errors.Is(err, ErrStale) {
			t.Error(target, err)
		}
	}
}
