package headroom

import "time"

// buckets of a sliding window.
const buckets = 10

// counter counts events over a sliding window of buckets.
type counter struct {
	width  int64 // nanoseconds of a bucket
	counts [buckets]uint32
	stamps [buckets]int64 // bucket index of each slot
}

func newCounter(window time.Duration) counter {
	return counter{width: max(int64(window)/buckets, 1)}
}

// add counts an event at now and returns the count over the window.
func (c *counter) add(now time.Time) int {
	idx := now.UnixNano() / c.width
	slot := idx % buckets
	if c.stamps[slot] != idx {
		c.stamps[slot], c.counts[slot] = idx, 0
	}
	c.counts[slot]++
	return c.count(now)
}

// count returns the count over the window at now.
func (c *counter) count(now time.Time) int {
	idx := now.UnixNano() / c.width
	var n int
	for i := range c.counts {
		if c.stamps[i] > idx-buckets && c.stamps[i] <= idx {
			n += int(c.counts[i])
		}
	}
	return n
}
