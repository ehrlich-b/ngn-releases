//go:build amd64 && !purego && !race

package engine

// Start fetching the whole four-way cluster while the caller still has child
// setup to do. This is only a hardware hint: it never reads or changes records.
func (c *Cache) prefetch(hash uint64) {
	prefetchTTCluster(&c.clusters[c.index(hash)])
}

//go:noescape
func prefetchTTCluster(cluster *ttCluster)

// Fetch both search caches while the caller prepares the child frame.
func (s *v2State) prefetchChild(tt *Cache, key uint64) {
	prefetchSearchEntries(&tt.clusters[tt.index(key)], &s.evalCache[key&(1<<v2EvalCacheBits-1)])
}

//go:noescape
func prefetchSearchEntries(cluster *ttCluster, eval *v2EvalEntry)
