package ai

import (
	"context"
	"sync"
	"testing"
)

func TestReviewCachedEmbedderConcurrentHits(t *testing.T) {
	c := NewCachedEmbedder(MockEmbedder{}, 16, 0)
	ctx := context.Background()
	for _, key := range []string{"a", "b", "c", "d"} {
		if _, err := c.Embed(ctx, key); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				_, _ = c.Embed(ctx, []string{"a", "b", "c", "d"}[(i+j)%4])
			}
		}(i)
	}
	wg.Wait()
}
