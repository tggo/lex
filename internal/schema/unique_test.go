package schema

import (
	"slices"
	"testing"
)

func TestUniqueArticleNumbers(t *testing.T) {
	e := &Expression{}
	for _, n := range []string{"1", "2", "1", "1 (2)", "1", "3"} {
		e.Articles = append(e.Articles, Article{Number: n})
	}
	want := []string{"1", "2", "1 (3)", "1 (2)", "1 (4)", "3"}
	for range 2 { // the second pass must change nothing
		e.UniqueArticleNumbers()
		var got []string
		for _, a := range e.Articles {
			got = append(got, a.Number)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
}
