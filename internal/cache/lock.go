package cache

import "sync"

// getOrCreateMu returns a *sync.RWMutex singleton keyed by upstream URL.
// Concurrent goroutines calling this with the same upstream always receive
// the same *RWMutex instance (MAP-03: concurrent read access, exclusive write).
//
// The map itself is protected by muMap. Plain Mutex (not RWMutex) is used
// for the map gate because lookups are very brief and reader/writer split
// adds overhead without meaningful contention reduction at this layer.
func (c *Cache) getOrCreateMu(upstream string) *sync.RWMutex {
	c.muMap.Lock()
	defer c.muMap.Unlock()
	mu, ok := c.rwmu[upstream]
	if ok {
		return mu
	}
	mu = &sync.RWMutex{}
	c.rwmu[upstream] = mu
	return mu
}
