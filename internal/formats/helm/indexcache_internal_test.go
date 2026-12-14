package helm

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// A parsed index nobody asked for in parsedIndexIdle is dropped, on any call
// but at most once a minute; the one being asked for, and any in use, stay.
func TestChartIndexCache_DropsIdleSlots(t *testing.T) {
	c := newChartIndexCache()
	a := c.slot("a")
	for _, k := range []string{"b", "c", "d"} {
		c.slot(k)
	}
	assert.Len(t, c.entries, 4)
	assert.Same(t, a, c.slot("a"))

	idle := time.Now().Add(-parsedIndexIdle - time.Minute)
	c.entries["a"].lastUsed = idle
	c.entries["b"].lastUsed = idle
	c.slot("c")
	assert.Contains(t, c.entries, "b", "pruned at most once a minute")

	c.prunedAt = time.Now().Add(-2 * time.Minute)
	assert.Same(t, a, c.slot("a"), "the slot being asked for is never pruned")
	assert.NotContains(t, c.entries, "b")
	assert.Len(t, c.entries, 3)
}
